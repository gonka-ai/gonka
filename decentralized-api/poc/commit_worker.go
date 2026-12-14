package poc

import (
	"bytes"
	"context"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"common/logging"
	"decentralized-api/chainphase"
	"decentralized-api/cosmosclient"
	"decentralized-api/cosmosclient/tx_manager"
	"decentralized-api/poc/artifacts"

	grpctypes "github.com/cosmos/cosmos-sdk/types/grpc"
	"github.com/productscience/inference/x/inference/types"
	"google.golang.org/grpc/metadata"
)

var (
	_ storeCommitRecorder      = (*cosmosclient.InferenceCosmosClient)(nil)
	_ storeCommitGasCalibrator = (*cosmosclient.InferenceCosmosClient)(nil)
)

const (
	distributionRetryInterval = 30 * time.Second
	storeCommitQueryTimeout   = 2 * time.Second
	feeTreeRefreshTimeout     = 3 * time.Second
	// heightPollInterval is how often run() looks for a new block. The
	// interval ticker alone (poc_commit_interval_seconds, 5 s by default) is
	// out of phase with the chain's ~5.7 s blocks, so a commit can leave late
	// in a block and land a block later. Near the exchange deadline that costs
	// the stage a block: the commit sent at deadline-1 expires, or the one sent
	// at deadline-2 lands in the deadline block ahead of the fresher commit,
	// which then fails as a second commit in that block.
	heightPollInterval = 250 * time.Millisecond
)

type commitState struct {
	count    uint32
	rootHash []byte
}

type commitKey struct {
	stage   int64
	modelID string
}

type pendingCommit struct {
	state           commitState
	submittedHeight int64
	timeoutHeight   uint64 // tx timeout_height; 0 means never treat as expired
	// absentHeight is the last height at which a successful chain query did
	// not show this payload. A replacement goes out only once that height is
	// past timeoutHeight: during a query outage the first tx may have landed.
	absentHeight int64
}

type storeCommitRecorder interface {
	cosmosclient.CosmosMessageClient
	SubmitPoCV2StoreCommitWithTimeout(msg *types.MsgPoCV2StoreCommit, timeoutHeight uint64) error
	SubmitPoCChallengeStoreCommitWithTimeout(msg *types.MsgPoCChallengeStoreCommit, timeoutHeight uint64) error
}

type CommitWorker struct {
	store              *artifacts.ManagedArtifactStore
	recorder           storeCommitRecorder
	tracker            *chainphase.ChainPhaseTracker
	participantAddress string

	interval time.Duration
	// heightPoll overrides heightPollInterval in tests; zero means the default.
	heightPoll time.Duration
	stop       chan struct{}
	done       chan struct{}

	mu                sync.Mutex
	currentPocHeight  int64
	blockHeight       int64
	lastConfirmHeight int64
	// lastAcceptedBroadcastHeight is in-process best-effort: one StoreCommit
	// broadcast per observed height. It resets on process restart and is not
	// set if BroadcastTxSync fails before admission is recorded.
	lastAcceptedBroadcastHeight  int64
	lastAcceptedModelHeight      map[commitKey]int64
	lastChallengeBroadcastHeight int64
	lastChallengeModelHeight     map[commitKey]int64
	lastDistributionAttempt      time.Time
	lastCommitted                map[commitKey]commitState
	challengeLastCommitted       map[commitKey]commitState
	challengePending             map[commitKey]pendingCommit
	challengeStage               int64
	pending                      map[commitKey]pendingCommit
	permanentFailed              map[commitKey]uint32
	retryAfterHeight             map[commitKey]int64
	// storeCommitSimStage / storeCommitSimDone gate the once-per-stage dummy
	// Simulate used to measure StoreCommit intrinsic gas. A failed attempt
	// is not retried that stage; the static formula stays in effect.
	storeCommitSimStage int64
	storeCommitSimDone  bool
	// storeCommitQueried is filled by calibration so maybeSubmitCommit does
	// not repeat those LCDs on the same tick. Cleared at the start of each
	// canCommit tick so later retries query chain again.
	storeCommitQueried map[commitKey]struct{}
	epochModelsIndex   uint64
	epochModels        map[string]bool
	stageEpochModels   map[string]bool
	stageModelsUnknown bool
}

type storeCommitGasCalibrator interface {
	SimulatePoCV2StoreCommit(msg *types.MsgPoCV2StoreCommit) (uint64, error)
	SetStoreCommitIntrinsic(gas uint64, calibratedEntries uint)
	ClearStoreCommitIntrinsic()
	StoreCommitRawLeaf() (rate, base, gasPerNew uint64, loaded bool)
}

// NewCommitWorker creates and starts a new commit worker.
// The worker runs until Close() is called.
func NewCommitWorker(
	store *artifacts.ManagedArtifactStore,
	recorder storeCommitRecorder,
	tracker *chainphase.ChainPhaseTracker,
	participantAddress string,
	interval time.Duration,
) *CommitWorker {
	w := &CommitWorker{
		store:                  store,
		recorder:               recorder,
		tracker:                tracker,
		participantAddress:     participantAddress,
		interval:               interval,
		stop:                   make(chan struct{}),
		done:                   make(chan struct{}),
		lastCommitted:          make(map[commitKey]commitState),
		challengeLastCommitted: make(map[commitKey]commitState),
		challengePending:       make(map[commitKey]pendingCommit),
		pending:                make(map[commitKey]pendingCommit),
		permanentFailed:        make(map[commitKey]uint32),
		retryAfterHeight:       make(map[commitKey]int64),
	}

	// Start flush - always on (same interval as commits)
	store.StartPeriodicFlush(interval)

	go w.run()
	logging.Info("CommitWorker started", types.PoC, "interval", interval)
	return w
}

// Close stops the worker and waits for it to finish.
func (w *CommitWorker) Close() {
	close(w.stop)
	<-w.done
	w.store.StopPeriodicFlush()
	logging.Info("CommitWorker stopped", types.PoC)
}

func (w *CommitWorker) run() {
	defer close(w.done)
	ticker := time.NewTicker(w.interval)
	defer ticker.Stop()
	poll := w.heightPoll
	if poll <= 0 {
		poll = heightPollInterval
	}
	heightTicker := time.NewTicker(poll)
	defer heightTicker.Stop()

	var lastHeight int64
	for {
		select {
		case <-ticker.C:
			if height := w.observedHeight(); height > lastHeight {
				lastHeight = height
			}
			w.tick()
		case <-heightTicker.C:
			// Commit right after a new block is seen rather than on the next
			// interval tick; see heightPollInterval. Two workers process block
			// events, so the tracker can briefly go back a height: only a
			// higher height is a new block.
			if height := w.observedHeight(); height > lastHeight {
				lastHeight = height
				w.tick()
			}
		case <-w.stop:
			return
		}
	}
}

func (w *CommitWorker) observedHeight() int64 {
	epochState := w.tracker.GetCurrentEpochState()
	if epochState == nil {
		return 0
	}
	return epochState.CurrentBlock.Height
}

func (w *CommitWorker) tick() {
	epochState := w.tracker.GetCurrentEpochState()
	if epochState == nil || !epochState.IsSynced {
		return
	}

	w.mu.Lock()
	defer w.mu.Unlock()

	w.blockHeight = epochState.CurrentBlock.Height
	pocHeight := GetCurrentPocStageHeight(epochState)

	if pocHeight > 0 && w.currentPocHeight != pocHeight {
		w.currentPocHeight = pocHeight
		w.lastDistributionAttempt = time.Time{}
		w.lastConfirmHeight = 0
		w.lastAcceptedBroadcastHeight = 0
		w.lastAcceptedModelHeight = make(map[commitKey]int64)
		w.lastCommitted = make(map[commitKey]commitState)
		w.pending = make(map[commitKey]pendingCommit)
		w.permanentFailed = make(map[commitKey]uint32)
		w.retryAfterHeight = make(map[commitKey]int64)
		w.storeCommitSimStage = 0
		w.storeCommitSimDone = false
		w.storeCommitQueried = make(map[commitKey]struct{})
		if cal, ok := w.recorder.(storeCommitGasCalibrator); ok {
			cal.ClearStoreCommitIntrinsic()
		}
	}

	if pocHeight > 0 {
		w.reconcilePending(pocHeight)
		canCommit := ShouldAcceptStoreCommit(epochState, pocHeight)
		logging.Debug("CommitWorker: tick", types.PoC,
			"phase", epochState.CurrentPhase,
			"pocHeight", pocHeight,
			"canCommit", canCommit)
		if canCommit {
			w.stageEpochModels, w.stageModelsUnknown = w.confirmationStageEpochModels(epochState, pocHeight)
			w.storeCommitQueried = make(map[commitKey]struct{})
			w.maybeCalibrateStoreCommitGas(pocHeight)
			w.maybeSubmitCommit(pocHeight, StoreCommitTimeoutHeight(epochState, pocHeight))
		}
	}

	w.maybeSubmitChallengeCommit(epochState)

	if ShouldHaveDistributedWeights(epochState) && pocHeight > 0 {
		shouldRetry := w.lastDistributionAttempt.IsZero() ||
			time.Since(w.lastDistributionAttempt) > distributionRetryInterval
		if shouldRetry && w.hasPendingWeightDistribution(pocHeight) {
			w.submitWeightDistribution(pocHeight)
		}
	}
}

func (w *CommitWorker) maybeCalibrateStoreCommitGas(pocHeight int64) {
	if w.storeCommitSimDone && w.storeCommitSimStage == pocHeight {
		return
	}
	cal, ok := w.recorder.(storeCommitGasCalibrator)
	if !ok {
		return
	}
	rate, base, gasPerNew, loaded := cal.StoreCommitRawLeaf()
	if !loaded {
		return
	}
	if w.participantAddress == "" {
		return
	}
	stageStores, err := w.store.GetStoresForStage(pocHeight)
	if err != nil || len(stageStores) == 0 {
		return
	}
	modelIDs := make([]string, 0, len(stageStores))
	seen := make(map[string]struct{}, len(stageStores))
	for _, stageStore := range stageStores {
		if stageStore.ModelID == "" {
			continue
		}
		if _, dup := seen[stageStore.ModelID]; dup {
			continue
		}
		if w.stageEpochModels != nil && !w.stageEpochModels[stageStore.ModelID] {
			continue
		}
		seen[stageStore.ModelID] = struct{}{}
		modelIDs = append(modelIDs, stageStore.ModelID)
	}
	if len(modelIDs) == 0 {
		return
	}
	sort.Strings(modelIDs)

	stageHasCommit := false
	for _, modelID := range modelIDs {
		resp, ok := w.queryStoreCommit(pocHeight, modelID)
		if !ok {
			return
		}
		w.rememberStoreCommitQuery(pocHeight, modelID, resp)
		if resp != nil && resp.Found {
			stageHasCommit = true
		}
	}
	if stageHasCommit {
		// Restart mid-window: dummy count=1 would fail "count must
		// increase". Keep the static formula for this stage.
		w.storeCommitSimStage = pocHeight
		w.storeCommitSimDone = true
		logging.Debug("CommitWorker: skip StoreCommit gas sim; stage already has a commit", types.PoC,
			"pocHeight", pocHeight)
		return
	}

	dummyHash := bytes.Repeat([]byte{0x01}, 32)
	entries := make([]*types.PoCV2CommitEntry, 0, len(modelIDs))
	for _, modelID := range modelIDs {
		entries = append(entries, &types.PoCV2CommitEntry{
			ModelId:   modelID,
			Count:     1,
			RootHash:  dummyHash,
			TreeDepth: 24,
		})
	}
	msg := &types.MsgPoCV2StoreCommit{
		PocStageStartBlockHeight: pocHeight,
		Entries:                  entries,
	}
	used, err := cal.SimulatePoCV2StoreCommit(msg)
	w.storeCommitSimStage = pocHeight
	w.storeCommitSimDone = true
	if err != nil {
		logging.Warn("CommitWorker: StoreCommit gas simulate failed; using static formula", types.PoC,
			"pocHeight", pocHeight, "models", len(modelIDs), "error", err)
		return
	}
	dummyCount := uint64(len(entries))
	intrinsic, ok := tx_manager.StoreCommitIntrinsicFromSim(used, rate, base, gasPerNew, dummyCount)
	if !ok {
		logging.Warn("CommitWorker: StoreCommit simulate gas too small to peel surcharge; using static formula", types.PoC,
			"pocHeight", pocHeight, "simulated", used, "rate", rate, "base", base, "gasPerNew", gasPerNew, "dummyCount", dummyCount)
		return
	}
	cal.SetStoreCommitIntrinsic(intrinsic, uint(len(entries)))
	logging.Info("CommitWorker: measured StoreCommit intrinsic gas", types.PoC,
		"pocHeight", pocHeight, "models", len(modelIDs), "simulated", used, "intrinsic", intrinsic,
		"rate", rate, "base", base, "gasPerNew", gasPerNew)
}

// storeCommitRetryBlocks bounds how long one admitted StoreCommit holds its
// model, also used for challenge commits.
// The pending model is blocked until currentHeight > timeout_height; with the
// exchange deadline as timeout, a tx that never lands (dropped from the
// mempool, expired by its unordered timeout timestamp, failed in DeliverTx, or
// sent by a process that restarted) blocks every higher count for the rest of
// the window, and the stage keeps the last confirmed count. After
// timeout_height the tx can no longer be included, so a replacement still
// cannot collide with it (1137). The replacement also waits for a chain query
// after timeout_height that does not show the first tx (reconcilePending).
const storeCommitRetryBlocks int64 = 3

// finalCommitWindowBlocks is how many blocks before the deadline commits are sent every block.
const finalCommitWindowBlocks = 3

// storeCommitTimeoutHeight caps the per-broadcast timeout at
// height+storeCommitRetryBlocks. It never passes the last block before the final window,
// so a late mid-stage commit expires instead of landing beside the first final-window one.
func storeCommitTimeoutHeight(height int64, deadline uint64) uint64 {
	if height <= 0 || deadline <= finalCommitWindowBlocks {
		return deadline
	}
	timeout := uint64(height + storeCommitRetryBlocks)
	if last := deadline - finalCommitWindowBlocks; timeout > last {
		return last
	}
	return timeout
}

// Normally, batch models and wait until confirmed or expired and missing on chain.
// In the last 3 blocks, retry unconfirmed models separately once per block.
// Each of those can land only in the next block; stop sending at the deadline.
func (w *CommitWorker) maybeSubmitCommit(pocHeight int64, deadline uint64) {
	if w.lastCommitted == nil {
		w.lastCommitted = make(map[commitKey]commitState)
	}
	if w.pending == nil {
		w.pending = make(map[commitKey]pendingCommit)
	}
	if w.permanentFailed == nil {
		w.permanentFailed = make(map[commitKey]uint32)
	}
	if w.retryAfterHeight == nil {
		w.retryAfterHeight = make(map[commitKey]int64)
	}

	stageStores, err := w.store.GetStoresForStage(pocHeight)
	if err != nil {
		logging.Debug("CommitWorker: no stores for height", types.PoC, "pocHeight", pocHeight, "error", err)
		return
	}
	if len(stageStores) == 0 {
		logging.Debug("CommitWorker: no stores for height", types.PoC, "pocHeight", pocHeight)
		return
	}

	height := w.blockHeight
	if height > 0 && deadline > 0 && uint64(height) >= deadline {
		return
	}
	finalWindow := inFinalCommitWindow(height, deadline)
	timeoutHeight := storeCommitTimeoutHeight(height, deadline)
	if finalWindow {
		timeoutHeight = finalWindowTimeoutHeight(height)
	}
	if w.lastAcceptedModelHeight == nil {
		w.lastAcceptedModelHeight = make(map[commitKey]int64)
	}
	if !finalWindow && height > 0 && height == w.lastAcceptedBroadcastHeight {
		logging.Debug("CommitWorker: already admitted a StoreCommit this height", types.PoC,
			"pocHeight", pocHeight, "height", height)
		return
	}

	entries := make([]*types.PoCV2CommitEntry, 0, len(stageStores))
	submittedStates := make(map[commitKey]commitState, len(stageStores))
	for _, stageStore := range stageStores {
		if stageStore.Store == nil {
			continue
		}
		flushBeforeCommit(stageStore, pocHeight)
		count, rootHash := stageStore.Store.GetFlushedRoot()
		if count == 0 || rootHash == nil {
			continue
		}
		treeDepth := stageStore.Store.FlushedDepth()
		if treeDepth == 0 {
			continue
		}

		key := commitKey{stage: pocHeight, modelID: stageStore.ModelID}
		last, hasLast := w.lastCommitted[key]
		if finalWindow && w.lastAcceptedModelHeight[key] == height {
			continue
		}
		if failed, ok := w.permanentFailed[key]; ok && count == failed {
			continue
		}
		if until, ok := w.retryAfterHeight[key]; ok && height > 0 && height <= until {
			continue
		}

		if finalWindow {
			if w.participantAddress == "" {
				continue
			}
			resp, ok := w.queryStoreCommit(pocHeight, stageStore.ModelID)
			if !ok || resp == nil {
				continue
			}
			w.rememberStoreCommitQuery(pocHeight, stageStore.ModelID, resp)
			last, hasLast = w.lastCommitted[key]
		} else if !hasLast && w.participantAddress != "" {
			// Reuse calibration queries when bootstrapping confirmed counts.
			if _, inFlight := w.pending[key]; !inFlight {
				if _, already := w.storeCommitQueried[key]; already {
					if st, ok := w.lastCommitted[key]; ok {
						last = st
						hasLast = true
					}
				} else if resp, ok := w.queryStoreCommit(pocHeight, stageStore.ModelID); ok {
					w.rememberStoreCommitQuery(pocHeight, stageStore.ModelID, resp)
					if resp.Found {
						last = w.lastCommitted[key]
						hasLast = true
					}
				} else {
					continue
				}
			}
		}

		if pending, ok := w.pending[key]; ok && !finalWindow && !samePayloadRetryable(pending, pending.absentHeight) {
			continue
		}

		if hasLast {
			if last.count == count && (last.rootHash == nil || bytes.Equal(last.rootHash, rootHash)) {
				continue
			}
			if count <= last.count {
				continue
			}
		}

		entries = append(entries, &types.PoCV2CommitEntry{
			ModelId:   stageStore.ModelID,
			Count:     count,
			RootHash:  rootHash,
			TreeDepth: treeDepth,
		})
		submittedStates[key] = commitState{
			count:    count,
			rootHash: bytes.Clone(rootHash),
		}
	}
	entries = keepEpochModelEntries(entries, w.stageEpochModels, pocHeight)
	if len(entries) == 0 {
		return
	}

	for _, batch := range commitBatches(entries, finalWindow || w.stageModelsUnknown) {
		states := make(map[commitKey]commitState, len(batch))
		for _, entry := range batch {
			key := commitKey{stage: pocHeight, modelID: entry.ModelId}
			states[key] = submittedStates[key]
		}
		w.submitCommit(pocHeight, timeoutHeight, batch, states)
	}
}

func (w *CommitWorker) submitCommit(pocHeight int64, timeoutHeight uint64, entries []*types.PoCV2CommitEntry, submittedStates map[commitKey]commitState) {
	height := w.blockHeight
	msg := &types.MsgPoCV2StoreCommit{
		PocStageStartBlockHeight: pocHeight,
		Entries:                  entries,
	}

	if setter, ok := w.recorder.(interface{ SetStoreCommitPrev(map[string]uint32) }); ok {
		// tick() already holds w.mu. Do not lock again: sync.Mutex is not
		// reentrant, and production InferenceCosmosClient implements this
		// optional method (mocks usually do not, which hid the deadlock).
		prev := make(map[string]uint32)
		for key, st := range w.lastCommitted {
			if key.stage == pocHeight {
				prev[key.modelID] = st.count
			}
		}
		setter.SetStoreCommitPrev(prev)
	}

	if err := w.recorder.SubmitPoCV2StoreCommitWithTimeout(msg, timeoutHeight); err != nil {
		if cosmosclient.IsInsufficientFeeBroadcastError(err) {
			w.refreshFeeTreeBounded()
			for key := range submittedStates {
				delete(w.permanentFailed, key)
				if height > 0 {
					w.retryAfterHeight[key] = height
				}
			}
			logging.Warn("CommitWorker: insufficient fee, will retry after fee refresh", types.PoC,
				"pocHeight", pocHeight, "error", err)
			return
		}
		if cosmosclient.IsPermanentBroadcastError(err) {
			for key, state := range submittedStates {
				w.permanentFailed[key] = state.count
			}
			logging.Warn("CommitWorker: commit rejected permanently, waiting for higher count", types.PoC,
				"pocHeight", pocHeight, "error", err)
			return
		}
		for key := range submittedStates {
			if height > 0 {
				w.retryAfterHeight[key] = height
			}
		}
		logging.Warn("CommitWorker: commit failed, will retry", types.PoC,
			"pocHeight", pocHeight, "error", err)
		return
	}

	w.lastAcceptedBroadcastHeight = height
	for key, state := range submittedStates {
		w.lastAcceptedModelHeight[key] = height
		w.pending[key] = pendingCommit{state: state, submittedHeight: height, timeoutHeight: timeoutHeight}
		delete(w.retryAfterHeight, key)
		delete(w.permanentFailed, key)
	}
	logging.Debug("CommitWorker: submitted, waiting for chain confirm", types.PoC,
		"pocHeight", pocHeight, "models", len(entries), "height", height, "timeoutHeight", timeoutHeight)
}

// flushBeforeCommit writes what the ML nodes delivered since the last
// periodic flush. A commit reports only flushed artifacts, and the periodic
// flush runs on its own ticker, up to one interval behind; without this the
// stage's last commit leaves those artifacts out of the count. If the flush
// fails, the commit carries the last flushed root, as before.
func flushBeforeCommit(stageStore artifacts.StageModelStore, pocHeight int64) {
	if stageStore.Store == nil {
		return
	}
	if err := stageStore.Store.Flush(); err != nil {
		logging.Warn("CommitWorker: flush before commit failed", types.PoC,
			"pocHeight", pocHeight, "modelId", stageStore.ModelID, "error", err)
	}
}

func inFinalCommitWindow(height int64, deadline uint64) bool {
	return height > 0 && uint64(height) < deadline && deadline-uint64(height) <= finalCommitWindowBlocks
}

// Near the deadline a commit is valid for one block only, so a late one cannot push out the newer one.
func finalWindowTimeoutHeight(height int64) uint64 {
	return uint64(height + 1)
}

func commitBatches(entries []*types.PoCV2CommitEntry, finalWindow bool) [][]*types.PoCV2CommitEntry {
	if !finalWindow {
		return [][]*types.PoCV2CommitEntry{entries}
	}
	batches := make([][]*types.PoCV2CommitEntry, 0, len(entries))
	for _, entry := range entries {
		batches = append(batches, []*types.PoCV2CommitEntry{entry})
	}
	return batches
}

func challengeCountReady(count, confirmed uint32) bool {
	return count > confirmed && uint64(count-confirmed)*100 > uint64(confirmed)*3
}

func challengeCommitTimeoutHeight(height, finish int64) uint64 {
	if finish <= 1 {
		return 0
	}
	return storeCommitTimeoutHeight(height, uint64(finish-1))
}

// Send after each model grows by more than 3% of its confirmed count.
// In the last 3 sending blocks, retry models separately regardless of growth.
func (w *CommitWorker) maybeSubmitChallengeCommit(epochState *chainphase.EpochState) {
	ch := OpenChallenges.Own(w.participantAddress)
	if ch == nil || ch.StartHeight() <= 0 {
		w.challengePending = make(map[commitKey]pendingCommit)
		w.challengeLastCommitted = make(map[commitKey]commitState)
		w.challengeStage = 0
		w.lastChallengeModelHeight = nil
		w.lastChallengeBroadcastHeight = 0
		return
	}
	if w.challengeStage != ch.StartHeight() {
		w.challengePending = make(map[commitKey]pendingCommit)
		w.challengeLastCommitted = make(map[commitKey]commitState)
		w.challengeStage = ch.StartHeight()
		w.lastChallengeModelHeight = nil
		w.lastChallengeBroadcastHeight = 0
	}
	if w.challengePending == nil {
		w.challengePending = make(map[commitKey]pendingCommit)
	}
	if w.challengeLastCommitted == nil {
		w.challengeLastCommitted = make(map[commitKey]commitState)
	}

	if w.lastChallengeModelHeight == nil {
		w.lastChallengeModelHeight = make(map[commitKey]int64)
	}
	w.reconcileChallengePending(ch)

	height := epochState.CurrentBlock.Height
	if ch.Finish <= 1 || height >= ch.Finish-1 {
		return
	}

	deadline := uint64(ch.Finish - 1)
	finalWindow := inFinalCommitWindow(height, deadline)
	pocHeight := ch.StartHeight()
	stageStores, err := w.store.GetStoresForServing(pocHeight)
	if err != nil || len(stageStores) == 0 {
		return
	}

	if !finalWindow && height > 0 && height == w.lastChallengeBroadcastHeight {
		return
	}

	// Only stores of an active stage take new artifacts; stores opened just
	// for serving have nothing to flush.
	if liveStores, err := w.store.GetStoresForStage(pocHeight); err == nil {
		for _, stageStore := range liveStores {
			flushBeforeCommit(stageStore, pocHeight)
		}
	}

	entries := make([]*types.PoCV2CommitEntry, 0, len(stageStores))
	submittedStates := make(map[commitKey]commitState, len(stageStores))
	for _, stageStore := range stageStores {
		if stageStore.Store == nil {
			continue
		}
		count, rootHash := stageStore.Store.GetFlushedRoot()
		if count == 0 || rootHash == nil {
			continue
		}
		treeDepth := stageStore.Store.FlushedDepth()
		if treeDepth == 0 {
			continue
		}
		key := commitKey{stage: pocHeight, modelID: stageStore.ModelID}
		if finalWindow && w.lastChallengeModelHeight[key] == height {
			continue
		}
		if pending, ok := w.challengePending[key]; ok && !finalWindow && !samePayloadRetryable(pending, height) {
			continue
		}
		last, hasLast := w.challengeLastCommitted[key]
		if hasLast {
			if last.count == count && (last.rootHash == nil || bytes.Equal(last.rootHash, rootHash)) {
				continue
			}
			if count <= last.count {
				continue
			}
		}
		if !finalWindow && !challengeCountReady(count, last.count) {
			continue
		}
		entries = append(entries, &types.PoCV2CommitEntry{
			ModelId:   stageStore.ModelID,
			Count:     count,
			RootHash:  rootHash,
			TreeDepth: treeDepth,
		})
		submittedStates[key] = commitState{
			count:    count,
			rootHash: bytes.Clone(rootHash),
		}
	}
	modelsUnknown := false
	if ch.Challenge != nil {
		models, ok := w.ownEpochModels(ch.Challenge.EpochIndex)
		if ok {
			entries = keepEpochModelEntries(entries, models, pocHeight)
		}
		modelsUnknown = !ok
	}
	if len(entries) == 0 {
		return
	}

	timeoutHeight := challengeCommitTimeoutHeight(height, ch.Finish)
	if finalWindow {
		timeoutHeight = finalWindowTimeoutHeight(height)
	}
	for _, batch := range commitBatches(entries, finalWindow || modelsUnknown) {
		msg := &types.MsgPoCChallengeStoreCommit{
			PocStageStartBlockHeight: pocHeight,
			Entries:                  batch,
		}
		if err := w.recorder.SubmitPoCChallengeStoreCommitWithTimeout(msg, timeoutHeight); err != nil {
			logging.Warn("CommitWorker: challenge commit failed", types.PoC,
				"pocHeight", pocHeight, "error", err)
			continue
		}
		w.lastChallengeBroadcastHeight = height
		for _, entry := range batch {
			key := commitKey{stage: pocHeight, modelID: entry.ModelId}
			w.lastChallengeModelHeight[key] = height
			w.challengePending[key] = pendingCommit{state: submittedStates[key], submittedHeight: height, timeoutHeight: timeoutHeight}
		}
		logging.Debug("CommitWorker: submitted challenge store commit", types.PoC,
			"pocHeight", pocHeight, "models", len(batch), "height", height, "timeoutHeight", timeoutHeight)
	}
}

func (w *CommitWorker) confirmationStageEpochModels(epochState *chainphase.EpochState, pocHeight int64) (map[string]bool, bool) {
	event := epochState.ActiveConfirmationPoCEvent
	if event == nil || event.TriggerHeight != pocHeight {
		return nil, false
	}
	models, ok := w.ownEpochModels(event.EpochIndex)
	if !ok {
		return nil, true
	}
	return models, false
}

func (w *CommitWorker) ownEpochModels(epochIndex uint64) (map[string]bool, bool) {
	if w.epochModels != nil && w.epochModelsIndex == epochIndex {
		return w.epochModels, true
	}
	if w.participantAddress == "" || w.recorder == nil {
		return nil, false
	}
	queryClient := w.recorder.NewInferenceQueryClient()
	ctx, cancel := context.WithTimeout(context.Background(), storeCommitQueryTimeout)
	defer cancel()
	root, err := queryClient.EpochGroupData(ctx, &types.QueryGetEpochGroupDataRequest{EpochIndex: epochIndex})
	if err != nil {
		logging.Warn("CommitWorker: epoch group query failed, commits are not limited to epoch models", types.PoC,
			"epochIndex", epochIndex, "error", err)
		return nil, false
	}
	if len(root.EpochGroupData.SubGroupModels) == 0 {
		logging.Warn("CommitWorker: epoch group has no model subgroups yet, commits are not limited to epoch models", types.PoC,
			"epochIndex", epochIndex)
		return nil, false
	}
	models := make(map[string]bool)
	for _, modelID := range root.EpochGroupData.SubGroupModels {
		sub, err := queryClient.EpochGroupData(ctx, &types.QueryGetEpochGroupDataRequest{EpochIndex: epochIndex, ModelId: modelID})
		if err != nil {
			logging.Warn("CommitWorker: model subgroup query failed, commits are not limited to epoch models", types.PoC,
				"epochIndex", epochIndex, "modelId", modelID, "error", err)
			return nil, false
		}
		for _, vw := range sub.EpochGroupData.ValidationWeights {
			if vw != nil && strings.EqualFold(vw.MemberAddress, w.participantAddress) {
				models[modelID] = true
				break
			}
		}
	}
	w.epochModelsIndex = epochIndex
	w.epochModels = models
	return models, true
}

func keepEpochModelEntries(entries []*types.PoCV2CommitEntry, epochModels map[string]bool, pocHeight int64) []*types.PoCV2CommitEntry {
	if epochModels == nil {
		return entries
	}
	kept := entries[:0:0]
	for _, entry := range entries {
		if epochModels[entry.ModelId] {
			kept = append(kept, entry)
			continue
		}
		logging.Warn("CommitWorker: skipping commit for a model outside the participant's epoch models", types.PoC,
			"pocHeight", pocHeight, "modelId", entry.ModelId)
	}
	return kept
}

func (w *CommitWorker) reconcileChallengePending(ch *types.OpenPoCChallenge) {
	if ch == nil {
		return
	}
	onChain := make(map[string]commitState, len(ch.Commits))
	for _, commit := range ch.Commits {
		if commit == nil {
			continue
		}
		onChain[commit.ModelId] = commitState{count: commit.Count, rootHash: bytes.Clone(commit.RootHash)}
		key := commitKey{stage: ch.StartHeight(), modelID: commit.ModelId}
		if commit.Count >= w.challengeLastCommitted[key].count {
			w.challengeLastCommitted[key] = onChain[commit.ModelId]
		}
	}
	for key, pending := range w.challengePending {
		if key.stage != ch.StartHeight() {
			delete(w.challengePending, key)
			continue
		}
		chain, ok := onChain[key.modelID]
		if !ok {
			continue
		}
		if chain.count > pending.state.count || sameCommitState(pending.state, chain.count, chain.rootHash) {
			delete(w.challengePending, key)
		}
	}
}

func (w *CommitWorker) reconcilePending(pocHeight int64) {
	if w.participantAddress == "" || len(w.pending) == 0 {
		return
	}
	height := w.blockHeight
	if height > 0 && height == w.lastConfirmHeight {
		return
	}
	if height > 0 {
		w.lastConfirmHeight = height
	}

	for key, pending := range w.pending {
		if key.stage != pocHeight {
			continue
		}
		resp, ok := w.queryStoreCommit(pocHeight, key.modelID)
		if !ok || resp == nil {
			// Query outage: keep pending, do not treat as absent, do not resend.
			continue
		}
		w.rememberStoreCommitQuery(pocHeight, key.modelID, resp)
		if resp.Found && resp.Count > pending.state.count {
			w.lastCommitted[key] = commitState{count: resp.Count, rootHash: bytes.Clone(resp.RootHash)}
			delete(w.pending, key)
			delete(w.retryAfterHeight, key)
			continue
		}
		if resp.Found && sameCommitState(pending.state, resp.Count, resp.RootHash) {
			w.lastCommitted[key] = pending.state
			delete(w.pending, key)
			delete(w.retryAfterHeight, key)
			logging.Debug("CommitWorker: confirmed on chain", types.PoC,
				"pocHeight", pocHeight, "modelId", key.modelID, "count", pending.state.count)
			continue
		}
		pending.absentHeight = height
		w.pending[key] = pending
	}
}

func sameCommitState(st commitState, count uint32, rootHash []byte) bool {
	if st.count != count {
		return false
	}
	if len(st.rootHash) == 0 || len(rootHash) == 0 {
		return true
	}
	return bytes.Equal(st.rootHash, rootHash)
}

// samePayloadRetryable is true when the admitted tx can no longer be
// included. TxTimeoutHeightDecorator rejects when currentHeight > timeout.
// A state query plus a short grace is not enough: the first tx can sit in
// the mempool until timeout_height and collide with a replacement (1137).
func samePayloadRetryable(pending pendingCommit, height int64) bool {
	if height <= 0 || pending.timeoutHeight == 0 {
		return false
	}
	return uint64(height) > pending.timeoutHeight
}

func (w *CommitWorker) rememberStoreCommitQuery(pocHeight int64, modelID string, resp *types.QueryPoCV2StoreCommitResponse) {
	if w.lastCommitted == nil {
		w.lastCommitted = make(map[commitKey]commitState)
	}
	if w.storeCommitQueried == nil {
		w.storeCommitQueried = make(map[commitKey]struct{})
	}
	key := commitKey{stage: pocHeight, modelID: modelID}
	w.storeCommitQueried[key] = struct{}{}
	if resp != nil && resp.Found && resp.Count >= w.lastCommitted[key].count {
		w.lastCommitted[key] = commitState{count: resp.Count, rootHash: bytes.Clone(resp.RootHash)}
	}
}

func (w *CommitWorker) queryStoreCommit(pocHeight int64, modelID string) (*types.QueryPoCV2StoreCommitResponse, bool) {
	queryClient := w.recorder.NewInferenceQueryClient()
	ctx, cancel := context.WithTimeout(context.Background(), storeCommitQueryTimeout)
	defer cancel()
	if w.blockHeight > 0 {
		ctx = metadata.AppendToOutgoingContext(ctx, grpctypes.GRPCBlockHeightHeader, strconv.FormatInt(w.blockHeight, 10))
	}
	resp, err := queryClient.PoCV2StoreCommit(ctx, &types.QueryPoCV2StoreCommitRequest{
		PocStageStartBlockHeight: pocHeight,
		ParticipantAddress:       w.participantAddress,
		ModelId:                  modelID,
	})
	if err != nil {
		logging.Debug("CommitWorker: store commit query failed", types.PoC,
			"pocHeight", pocHeight, "modelId", modelID, "error", err)
		return nil, false
	}
	return resp, true
}

func (w *CommitWorker) refreshFeeTreeBounded() {
	refresher, ok := w.recorder.(interface{ RefreshFeeTree(context.Context) error })
	if !ok {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), feeTreeRefreshTimeout)
	defer cancel()
	if err := refresher.RefreshFeeTree(ctx); err != nil {
		logging.Warn("CommitWorker: fee tree refresh failed, keeping last known-good cache", types.PoC,
			"error", err)
	}
}

func (w *CommitWorker) submitWeightDistribution(pocHeight int64) {
	if w.participantAddress == "" {
		logging.Debug("CommitWorker: no participant address", types.PoC)
		return
	}

	stageStores, err := w.store.GetStoresForStage(pocHeight)
	if err != nil {
		logging.Debug("CommitWorker: no stores for distribution", types.PoC, "pocHeight", pocHeight, "error", err)
		return
	}
	if len(stageStores) == 0 {
		logging.Debug("CommitWorker: no stores for distribution", types.PoC, "pocHeight", pocHeight)
		return
	}
	defer func() {
		w.lastDistributionAttempt = time.Now()
	}()

	queryClient := w.recorder.NewInferenceQueryClient()
	entries := make([]*types.MLNodeDistributionEntry, 0, len(stageStores))
	totalNodes := 0
	for _, stageStore := range stageStores {
		if stageStore.Store == nil {
			continue
		}
		if err := stageStore.Store.Flush(); err != nil {
			logging.Warn("CommitWorker: flush failed", types.PoC,
				"pocHeight", pocHeight, "modelId", stageStore.ModelID, "error", err)
		}

		commitResp, err := queryClient.PoCV2StoreCommit(context.Background(), &types.QueryPoCV2StoreCommitRequest{
			PocStageStartBlockHeight: pocHeight,
			ParticipantAddress:       w.participantAddress,
			ModelId:                  stageStore.ModelID,
		})
		if err != nil {
			logging.Warn("CommitWorker: failed to query last commit", types.PoC,
				"pocHeight", pocHeight, "modelId", stageStore.ModelID, "error", err)
			continue
		}
		if !commitResp.Found || commitResp.Count == 0 {
			continue
		}

		if err := stageStore.Store.PrebuildSnapshot(commitResp.Count); err != nil {
			logging.Warn("CommitWorker: prebuild failed", types.PoC,
				"pocHeight", pocHeight, "modelId", stageStore.ModelID, "count", commitResp.Count, "error", err)
		}

		distributionResp, err := queryClient.MLNodeWeightDistribution(context.Background(), &types.QueryMLNodeWeightDistributionRequest{
			PocStageStartBlockHeight: pocHeight,
			ParticipantAddress:       w.participantAddress,
			ModelId:                  stageStore.ModelID,
		})
		if err == nil && distributionResp.Found {
			continue
		}

		distribution, exact, err := stageStore.Store.GetNodeDistributionAt(commitResp.Count)
		if err != nil {
			logging.Error("CommitWorker: failed to get distribution", types.PoC,
				"pocHeight", pocHeight, "modelId", stageStore.ModelID, "count", commitResp.Count, "error", err)
			continue
		}
		if !exact {
			logging.Warn("CommitWorker: using simulated distribution (history miss)", types.PoC,
				"pocHeight", pocHeight, "modelId", stageStore.ModelID, "count", commitResp.Count)
		}
		if len(distribution) == 0 {
			continue
		}

		weights, err := getWeightDistribution(distribution, commitResp.Count)
		if err != nil {
			logging.Error("CommitWorker: failed to build weight distribution", types.PoC,
				"pocHeight", pocHeight, "modelId", stageStore.ModelID, "error", err)
			continue
		}

		entries = append(entries, &types.MLNodeDistributionEntry{
			ModelId: stageStore.ModelID,
			Weights: weights,
		})
		totalNodes += len(weights)
	}
	if len(entries) == 0 {
		logging.Debug("CommitWorker: all model distributions already on chain", types.PoC, "pocHeight", pocHeight)
		return
	}

	msg := &types.MsgMLNodeWeightDistribution{
		PocStageStartBlockHeight: pocHeight,
		Entries:                  entries,
	}

	if err := w.recorder.SubmitMLNodeWeightDistribution(msg); err != nil {
		logging.Warn("CommitWorker: distribution failed", types.PoC,
			"pocHeight", pocHeight, "error", err)
		return
	}

	logging.Info("CommitWorker: distributed weights", types.PoC,
		"pocHeight", pocHeight, "models", len(entries), "nodes", totalNodes)
}

func (w *CommitWorker) hasPendingWeightDistribution(pocHeight int64) bool {
	if w.participantAddress == "" {
		return false
	}

	stageStores, err := w.store.GetStoresForStage(pocHeight)
	if err != nil || len(stageStores) == 0 {
		return false
	}

	queryClient := w.recorder.NewInferenceQueryClient()
	for _, stageStore := range stageStores {
		if stageStore.Store == nil {
			continue
		}

		commitResp, err := queryClient.PoCV2StoreCommit(context.Background(), &types.QueryPoCV2StoreCommitRequest{
			PocStageStartBlockHeight: pocHeight,
			ParticipantAddress:       w.participantAddress,
			ModelId:                  stageStore.ModelID,
		})
		if err != nil {
			return true
		}
		if !commitResp.Found || commitResp.Count == 0 {
			continue
		}

		distributionResp, err := queryClient.MLNodeWeightDistribution(context.Background(), &types.QueryMLNodeWeightDistributionRequest{
			PocStageStartBlockHeight: pocHeight,
			ParticipantAddress:       w.participantAddress,
			ModelId:                  stageStore.ModelID,
		})
		if err != nil || !distributionResp.Found {
			return true
		}
	}

	return false
}

func getWeightDistribution(distribution map[string]uint32, targetCount uint32) ([]*types.MLNodeWeight, error) {
	if len(distribution) == 0 {
		return nil, fmt.Errorf("empty distribution")
	}
	if targetCount == 0 {
		return nil, fmt.Errorf("targetCount is 0")
	}

	var localSum uint32
	for _, count := range distribution {
		localSum += count
	}

	if localSum == 0 {
		return nil, fmt.Errorf("distribution sum is 0")
	}

	if localSum == targetCount {
		weights := make([]*types.MLNodeWeight, 0, len(distribution))
		for nodeId, count := range distribution {
			weights = append(weights, &types.MLNodeWeight{
				NodeId: nodeId,
				Weight: count,
			})
		}
		return omitZeroWeights(weights)
	}

	logging.Warn("CommitWorker: adjusting distribution proportionally", types.PoC,
		"localSum", localSum, "targetCount", targetCount)

	ratio := float64(targetCount) / float64(localSum)

	keys := make([]string, 0, len(distribution))
	for nodeId := range distribution {
		keys = append(keys, nodeId)
	}
	sort.Strings(keys)

	weights := make([]*types.MLNodeWeight, 0, len(distribution))
	var scaledSum uint32
	for _, nodeId := range keys {
		count := distribution[nodeId]
		scaled := uint32(float64(count) * ratio)
		weights = append(weights, &types.MLNodeWeight{
			NodeId: nodeId,
			Weight: scaled,
		})
		scaledSum += scaled
	}

	diff := int(targetCount) - int(scaledSum)
	for i := 0; diff > 0; i++ {
		weights[i%len(weights)].Weight++
		diff--
	}

	return omitZeroWeights(weights)
}

// omitZeroWeights drops rounded zeros before broadcast. Consensus still
// accepts a structurally valid zero from an older DAPI; this is bandwidth
// only. The retained rows still sum to targetCount.
func omitZeroWeights(weights []*types.MLNodeWeight) ([]*types.MLNodeWeight, error) {
	out := make([]*types.MLNodeWeight, 0, len(weights))
	for _, weight := range weights {
		if weight == nil || weight.Weight == 0 {
			continue
		}
		out = append(out, weight)
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("distribution sum is 0")
	}
	return out, nil
}

func formatWeightDistribution(weights []*types.MLNodeWeight) string {
	if len(weights) == 0 {
		return "{}"
	}
	parts := make([]string, len(weights))
	for i, w := range weights {
		parts[i] = fmt.Sprintf("%s:%d", w.NodeId, w.Weight)
	}
	return "{" + strings.Join(parts, ", ") + "}"
}
