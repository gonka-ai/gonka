package state

import (
	"bytes"
	"crypto/sha256"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/gtank/ristretto255"
	"github.com/productscience/inference/devshardversion"
	"google.golang.org/protobuf/proto"

	"devshard/heightsync"
	"devshard/logging"
	"devshard/signing"
	"devshard/storage"
	"devshard/types"
)

func safeMul(a, b uint64) (uint64, bool) {
	if a == 0 || b == 0 {
		return 0, true
	}
	result := a * b
	if result/a != b {
		return 0, false
	}
	return result, true
}

func safeAdd(a, b uint64) (uint64, bool) {
	result := a + b
	if result < a {
		return 0, false
	}
	return result, true
}

func tokenCost(a, b, price uint64) (uint64, error) {
	sum, ok := safeAdd(a, b)
	if !ok {
		return 0, types.ErrCostOverflow
	}
	cost, ok := safeMul(sum, price)
	if !ok {
		return 0, types.ErrCostOverflow
	}
	return cost, nil
}

// See docs/state-machine.md, "Start".
const MinReservationTokens = 1

func ReservedCost(inputLength, maxTokens, tokenPrice uint64) (uint64, error) {
	return tokenCost(inputLength, maxTokens, tokenPrice)
}

func copyInferenceRecord(v *types.InferenceRecord) *types.InferenceRecord {
	if v == nil {
		return nil
	}
	cp := *v
	if v.PromptHash != nil {
		cp.PromptHash = append([]byte(nil), v.PromptHash...)
	}
	if v.ResponseHash != nil {
		cp.ResponseHash = append([]byte(nil), v.ResponseHash...)
	}
	if v.ServedHash != nil {
		cp.ServedHash = append([]byte(nil), v.ServedHash...)
	}
	return &cp
}

func copyInferences(src map[uint64]*types.InferenceRecord) map[uint64]*types.InferenceRecord {
	dst := make(map[uint64]*types.InferenceRecord, len(src))
	for k, v := range src {
		dst[k] = copyInferenceRecord(v)
	}
	return dst
}

type WarmKeyResolver func(warmAddr, coldAddr string) (bool, error)

// See docs/state-machine.md, "Apply must be deterministic".
type StateMachine struct {
	mu                 sync.RWMutex
	state              *types.EscrowState
	verifier           signing.Verifier
	userAddress        string
	committedEntries   map[uint64][]byte
	liveEntrySum       ristretto255.Element
	sealedNonces       map[uint64]uint64
	inferenceStore     storage.Storage
	replayingPersisted bool

	slotToAddress      map[uint32]string
	addressToSlotCount map[string]uint32
	addressToSlots     map[string][]uint32
	totalSlots         uint32

	warmResolver           WarmKeyResolver
	headerTimes            HeaderTimeSource
	deferred               []*types.DevshardTx
	headerWait             time.Duration
	headerSourceHook       func(HeaderTimeSource)
	headerStampWatchCancel func()
	stampTimeMismatchHook  func(leg string, height uint64, hash []byte, stampMs, mapMs int64)

	stampWallClock func() time.Time

	heartbeatCfg    heightsync.HeartbeatConfig
	turnTracker     *heightsync.TurnTracker
	heightSyncFloor *heightsync.FloorIndex
	heightSyncMarks *heightsync.MarkLog
	floorReady      bool

	obsDeferred *[]deferredObsWrite

	marksDeferred *[]heightsync.AttributableMark

	journal *mutationJournal

	owedPredicate OwedValidationPredicate
	owed          map[uint64]struct{}
}

type deferredObsWrite struct {
	id    uint64
	row   storage.InferenceRow
	drain bool
}

type ValidatedDiff struct {
	Root      []byte
	WarmAfter map[uint32]string
	Applied   []*types.DevshardTx
	Deferred  []*types.DevshardTx
	nonce     uint64
	journal   *mutationJournal
	obs       []deferredObsWrite
	marks     []heightsync.AttributableMark
}

func (vd *ValidatedDiff) Nonce() uint64 { return vd.nonce }

type SMOption func(*StateMachine)

func WithWarmKeyResolver(r WarmKeyResolver) SMOption {
	return func(sm *StateMachine) { sm.warmResolver = r }
}

func WithStateRootAndProtocolVersion(version string) SMOption {
	return func(sm *StateMachine) {
		sm.state.StateRootAndProtocolVersion = version
	}
}

func WithVersion(version string) SMOption {
	return WithStateRootAndProtocolVersion(version)
}

func SetFixtureProtocolVersion(version string) {
	types.SetFixtureProtocolVersion(version)
}

func FixtureProtocolVersion() string {
	return types.FixtureProtocolVersion()
}

func WithHeartbeatConfig(cfg heightsync.HeartbeatConfig) SMOption {
	return func(sm *StateMachine) { sm.heartbeatCfg = cfg }
}

func WithHeaderTimes(src HeaderTimeSource) SMOption {
	return func(sm *StateMachine) { sm.headerTimes = src }
}

func WithStampWallClock(now func() time.Time) SMOption {
	return func(sm *StateMachine) { sm.stampWallClock = now }
}

func WithHeaderWait(d time.Duration) SMOption {
	return func(sm *StateMachine) { sm.headerWait = d }
}

func (sm *StateMachine) SetHeaderTimes(src HeaderTimeSource) {
	if sm == nil {
		return
	}
	sm.mu.Lock()
	if src == nil {
		src = fallbackHeaderTimes
	}
	sm.headerTimes = src
	hook := sm.headerSourceHook
	sm.mu.Unlock()
	sm.wireHeaderStampWatch(src)
	if hook != nil {
		hook(src)
	}
}

func (sm *StateMachine) SetHeaderSourceHook(fn func(HeaderTimeSource)) {
	if sm == nil {
		return
	}
	sm.mu.Lock()
	sm.headerSourceHook = fn
	src := sm.headerTimes
	sm.mu.Unlock()
	if fn != nil {
		fn(src)
	}
}

func (sm *StateMachine) HeaderTimes() HeaderTimeSource {
	if sm == nil {
		return nil
	}
	sm.mu.RLock()
	defer sm.mu.RUnlock()
	return sm.headerTimes
}

func (sm *StateMachine) LookupHeaderTimeMs(height uint64, hash []byte) (int64, bool) {
	if height == 0 || !heightsync.StampPresent(hash) {
		return 0, false
	}
	return sm.StampHeaderTime(height, hash)
}

func AppliedHeaderTimes(opts ...SMOption) HeaderTimeSource {
	sm := &StateMachine{}
	for _, opt := range opts {
		if opt != nil {
			opt(sm)
		}
	}
	return sm.headerTimes
}

func (sm *StateMachine) HeartbeatConfig() heightsync.HeartbeatConfig {
	return sm.heartbeatCfg
}

func (sm *StateMachine) ProtocolVersion() string {
	sm.mu.RLock()
	defer sm.mu.RUnlock()
	if sm.state == nil {
		return ""
	}
	return sm.state.StateRootAndProtocolVersion
}

func (sm *StateMachine) EffectiveV2Composition() bool {
	return true
}

func NewStateMachine(
	escrowID string,
	config types.SessionConfig,
	group []types.SlotAssignment,
	balance uint64,
	userAddress string,
	verifier signing.Verifier,
	store storage.Storage,
	opts ...SMOption,
) (*StateMachine, error) {
	if store == nil {
		return nil, fmt.Errorf("inference store is required")
	}
	slotToAddr := make(map[uint32]string, len(group))
	addrToSlotCount := make(map[string]uint32, len(group))
	for _, s := range group {
		slotToAddr[s.SlotID] = s.ValidatorAddress
		addrToSlotCount[s.ValidatorAddress]++
	}
	config = types.NormalizeSessionConfig(config, len(group))

	groupCopy := make([]types.SlotAssignment, len(group))
	copy(groupCopy, group)

	hostStats := make(map[uint32]*types.HostStats, len(group))
	for _, s := range group {
		hostStats[s.SlotID] = &types.HostStats{}
	}

	addrToSlots := make(map[string][]uint32, len(addrToSlotCount))
	for slot, addr := range slotToAddr {
		addrToSlots[addr] = append(addrToSlots[addr], slot)
	}
	for _, slots := range addrToSlots {
		slices.Sort(slots)
	}

	if balance < config.CreateDevshardFee {
		return nil, fmt.Errorf("%w: create devshard fee %d exceeds escrow amount %d",
			types.ErrInsufficientBalance, config.CreateDevshardFee, balance)
	}
	initialBalance := balance - config.CreateDevshardFee

	version := types.EffectiveStateRootAndProtocolVersion
	if pinned := types.FixtureProtocolVersion(); pinned != "" {
		version = pinned
	}
	sm := &StateMachine{
		state: &types.EscrowState{
			EscrowID:                    escrowID,
			StateRootAndProtocolVersion: version,
			Config:                      config,
			Group:                       groupCopy,
			Balance:                     initialBalance,
			Fees:                        config.CreateDevshardFee,
			Inferences:                  make(map[uint64]*types.InferenceRecord),
			HostStats:                   hostStats,
			WarmKeys:                    make(map[uint32]string),
		},
		verifier:           verifier,
		userAddress:        userAddress,
		slotToAddress:      slotToAddr,
		addressToSlotCount: addrToSlotCount,
		addressToSlots:     addrToSlots,
		totalSlots:         uint32(len(group)),
		committedEntries:   make(map[uint64][]byte),
		sealedNonces:       make(map[uint64]uint64),
		inferenceStore:     store,
		heartbeatCfg:       heightsync.DefaultHeartbeatConfig(),
		heightSyncMarks:    heightsync.NewMarkLog(),
	}
	sm.liveEntrySum.Zero()
	for _, o := range opts {
		o(sm)
	}
	if sm.headerTimes == nil {
		sm.headerTimes = fallbackHeaderTimes
	}
	sm.wireHeaderStampWatch(sm.headerTimes)
	sm.turnTracker = heightsync.NewTurnTracker(uint64(len(groupCopy)), 0, sm.heartbeatCfg)
	sm.heightSyncFloor = heightsync.NewFloorIndex()
	sm.floorReady = true

	logging.Info("NewStateMachine", "subsystem", "state",
		"escrow_id", escrowID,
		"group_size", len(group),
		"state_root_and_protocol_version", sm.state.StateRootAndProtocolVersion,
		"balance", initialBalance,
		"create_devshard_fee", config.CreateDevshardFee,
		"token_price", config.TokenPrice,
		"vote_threshold", config.VoteThreshold,
		"validation_rate", config.ValidationRate,
		"user_address", userAddress,
	)

	return sm, nil
}

// See docs/state-machine.md, "Rejecting a diff".
func (sm *StateMachine) ApplyDiff(diff types.Diff) ([]byte, error) {
	if err := sm.verifyDiffUserSig(diff); err != nil {
		return nil, err
	}
	var root []byte
	err := sm.withResolvedDecision(diff.Nonce, diff.Txs, false, func() error {
		var err error
		root, err = sm.applyCore(diff.Nonce, diff.Txs, diff.PostStateRoot, "host")
		return err
	})
	return root, err
}

// See docs/state-machine.md, "Persist-first".
func (sm *StateMachine) ValidateDiff(diff types.Diff) (*ValidatedDiff, error) {
	if err := sm.verifyDiffUserSig(diff); err != nil {
		return nil, err
	}
	var vd *ValidatedDiff
	err := sm.withResolvedDecision(diff.Nonce, diff.Txs, false, func() error {
		var obs []deferredObsWrite
		var marks []heightsync.AttributableMark
		sm.obsDeferred = &obs
		sm.marksDeferred = &marks
		root, j, err := sm.applyCoreJournaled(diff.Nonce, diff.Txs, diff.PostStateRoot, "host")
		sm.obsDeferred = nil
		sm.marksDeferred = nil
		if err != nil {
			return err
		}
		warmAfter := copyStringMap(sm.state.WarmKeys)
		sm.detachJournalLocked(j)
		vd = &ValidatedDiff{
			Root: root, WarmAfter: warmAfter, nonce: diff.Nonce, journal: j, obs: obs, marks: marks,
		}
		return nil
	})
	return vd, err
}

func (sm *StateMachine) ValidateDiffs(diffs []types.Diff) ([]*ValidatedDiff, error) {
	var sigErr error
	for i, diff := range diffs {
		if err := sm.verifyDiffUserSig(diff); err != nil {
			diffs, sigErr = diffs[:i], err
			break
		}
	}

	sm.mu.Lock()
	out, err := sm.tryValidateDiffsLocked(diffs)
	sm.mu.Unlock()
	if err != nil {
		return out, err
	}
	return out, sigErr
}

func (sm *StateMachine) tryValidateDiffsLocked(diffs []types.Diff) (out []*ValidatedDiff, err error) {
	defer func() {
		for i := len(out) - 1; i >= 0; i-- {
			sm.undoJournalLocked(out[i].journal)
		}
	}()
	for _, diff := range diffs {
		var obs []deferredObsWrite
		var marks []heightsync.AttributableMark
		sm.obsDeferred = &obs
		sm.marksDeferred = &marks
		root, j, aerr := sm.applyCoreJournaled(diff.Nonce, diff.Txs, diff.PostStateRoot, "host")
		sm.obsDeferred = nil
		sm.marksDeferred = nil
		if aerr != nil {
			return out, aerr
		}
		warmAfter := copyStringMap(sm.state.WarmKeys)
		sm.detachJournalLocked(j)
		sm.installJournalLocked(j)
		out = append(out, &ValidatedDiff{
			Root: root, WarmAfter: warmAfter, nonce: diff.Nonce, journal: j, obs: obs, marks: marks,
		})
	}
	return out, nil
}

func (sm *StateMachine) verifyDiffUserSig(diff types.Diff) error {
	return VerifyDiffUserSig(sm.verifier, sm.userAddress, sm.state.EscrowID, diff)
}

func (sm *StateMachine) VerifyDiffUserSig(diff types.Diff) error {
	return sm.verifyDiffUserSig(diff)
}

func (sm *StateMachine) ApplyLocal(nonce uint64, txs []*types.DevshardTx) ([]byte, error) {
	var root []byte
	err := sm.withResolvedDecision(nonce, txs, false, func() error {
		var err error
		root, err = sm.applyCore(nonce, txs, nil, "user")
		return err
	})
	return root, err
}

func (sm *StateMachine) ApplyLocalPersisted(nonce uint64, txs []*types.DevshardTx) ([]byte, error) {
	return sm.ApplyLocalPersistedRecord(types.DiffRecord{Diff: types.Diff{Nonce: nonce, Txs: txs}})
}

// See docs/state-machine.md, "Replaying a stored diff".
func (sm *StateMachine) ApplyLocalPersistedRecord(rec types.DiffRecord) ([]byte, error) {
	var root []byte
	err := sm.withResolvedDecision(rec.Nonce, rec.Txs, true, func() error {
		var err error
		root, err = sm.applyCore(rec.Nonce, rec.Txs, nil, "user")
		return err
	})
	return root, err
}

func (sm *StateMachine) ApplyLocalBestEffort(nonce uint64, txs []*types.DevshardTx) ([]byte, []*types.DevshardTx, error) {
	var root []byte
	var applied []*types.DevshardTx
	err := sm.withResolvedDecision(nonce, txs, false, func() error {
		var err error
		root, applied, err = sm.localBestEffortLocked(nonce, txs)
		return err
	})
	return root, applied, err
}

func (sm *StateMachine) PreviewLocalBestEffort(nonce uint64, txs []*types.DevshardTx) (*ValidatedDiff, error) {
	return sm.previewLocalBestEffort(nonce, txs, nil)
}

func (sm *StateMachine) PreviewPendingBestEffort(nonce uint64, txs []*types.DevshardTx, maxBytes int, required map[*types.DevshardTx]struct{}) (*ValidatedDiff, []*types.DevshardTx, error) {
	budget := pendingApplyBudget{remaining: maxBytes, required: required}
	if len(required) != 0 {
		for _, tx := range txs {
			if _, mandatory := required[tx]; mandatory {
				budget.remaining -= proto.Size(tx)
			}
		}
	}
	if budget.remaining < 0 {
		return nil, nil, fmt.Errorf("mandatory diff transactions exceed %d bytes", maxBytes)
	}
	vd, err := sm.previewLocalBestEffort(nonce, txs, &budget)
	return vd, budget.held, err
}

type pendingApplyBudget struct {
	remaining int
	required  map[*types.DevshardTx]struct{}
	held      []*types.DevshardTx
}

func (sm *StateMachine) previewLocalBestEffort(nonce uint64, txs []*types.DevshardTx, budget *pendingApplyBudget) (*ValidatedDiff, error) {
	sm.mu.Lock()
	defer sm.mu.Unlock()

	var obs []deferredObsWrite
	var marks []heightsync.AttributableMark
	sm.obsDeferred = &obs
	sm.marksDeferred = &marks
	root, applied, j, err := sm.localBestEffortJournaled(nonce, txs, budget)
	sm.obsDeferred = nil
	sm.marksDeferred = nil
	if err != nil {
		return nil, err
	}
	if j == nil {
		return &ValidatedDiff{Deferred: sm.takeDeferredLocked(), nonce: nonce}, nil
	}
	warmAfter := copyStringMap(sm.state.WarmKeys)
	sm.detachJournalLocked(j)
	return &ValidatedDiff{Root: root, WarmAfter: warmAfter, Applied: applied, Deferred: sm.takeDeferredLocked(), nonce: nonce, journal: j, obs: obs, marks: marks}, nil
}

// See docs/state-machine.md, "Persist-first".
func (sm *StateMachine) CommitValidated(vd *ValidatedDiff) bool {
	sm.mu.Lock()
	defer sm.mu.Unlock()

	if vd.journal == nil || vd.nonce != sm.state.LatestNonce+1 {
		return false
	}
	sm.redoJournalLocked(vd.journal)
	sm.flushDeferredObsLocked(vd.obs)
	sm.heightSyncMarks.AppendAll(vd.marks)
	return true
}

func (sm *StateMachine) flushDeferredObsLocked(writes []deferredObsWrite) {
	for _, w := range writes {
		if err := sm.inferenceStore.InsertSealedInference(sm.state.EscrowID, w.row); err != nil {
			logging.Warn("failed to persist deferred inference obs; continuing (best-effort, recovery rebuilds from diffs)",
				"subsystem", "state",
				"escrow_id", sm.state.EscrowID,
				"inference_id", w.id,
				"error", err,
			)
			continue
		}
		if w.drain {
			if err := sm.inferenceStore.DrainInferenceValidationObs(sm.state.EscrowID, w.id); err != nil {
				logging.Warn("failed to drain deferred validation obs; continuing (best-effort)",
					"subsystem", "state",
					"escrow_id", sm.state.EscrowID,
					"inference_id", w.id,
					"error", err,
				)
			}
		}
	}
}

func logDroppedTx(nonce uint64, tx *types.DevshardTx, err error) {
	if confirm := tx.GetConfirmStart(); confirm != nil {
		logging.Warn("dropped confirm start", "subsystem", "state",
			"nonce", nonce, "inference_id", confirm.InferenceId, "error", err)
		return
	}
	logging.Debug("dropped tx", "subsystem", "state", "nonce", nonce, "error", err)
}

func (sm *StateMachine) dropOrDeferLocked(nonce uint64, tx *types.DevshardTx, err error) {
	logDroppedTx(nonce, tx, err)
	if errors.Is(err, types.ErrHeaderPending) {
		sm.deferred = append(sm.deferred, tx)
	}
}

func (sm *StateMachine) takeDeferredLocked() []*types.DevshardTx {
	out := sm.deferred
	sm.deferred = nil
	return out
}

func heightSyncTraffic(tx *types.DevshardTx) bool {
	return tx != nil && (tx.GetHeartbeat() != nil || tx.GetHeightAck() != nil)
}

// See docs/state-machine.md, "Composing a diff".
func (sm *StateMachine) localBestEffortLocked(nonce uint64, txs []*types.DevshardTx) ([]byte, []*types.DevshardTx, error) {
	root, applied, j, err := sm.localBestEffortJournaled(nonce, txs, nil)
	sm.publishOwedIfTouchedLocked(j)
	return root, applied, err
}

// See docs/state-machine.md, "Composing a diff".
func (sm *StateMachine) localBestEffortJournaled(nonce uint64, txs []*types.DevshardTx, budget *pendingApplyBudget) ([]byte, []*types.DevshardTx, *mutationJournal, error) {
	sm.deferred = nil
	expectedNonce := sm.state.LatestNonce + 1
	if nonce != expectedNonce {
		return nil, nil, nil, fmt.Errorf("%w: expected %d, got %d", types.ErrInvalidNonce, expectedNonce, nonce)
	}

	startCount := 0
	for _, tx := range txs {
		if start := tx.GetStartInference(); start != nil {
			startCount++
			if start.InferenceId != nonce {
				return nil, nil, nil, types.ErrInvalidInferenceID
			}
		}
	}
	if startCount > 1 {
		return nil, nil, nil, types.ErrMultipleStartMsgs
	}
	if countForceHeightSyncTurn(txs) > 1 {
		return nil, nil, nil, types.ErrMultipleForceHeightSyncTurnMsgs
	}

	if !sm.floorReady {
		return nil, nil, nil, types.ErrFloorNotRestored
	}

	scope := sm.pushMarkScopeLocked()
	defer scope.discard()

	j, err := sm.beginJournalLocked()
	if err != nil {
		return nil, nil, nil, err
	}
	defer sm.closeJournalLocked(j)

	var applied, logPlaneTxs []*types.DevshardTx
	var logPlaneReject error
	cut := false
	for _, tx := range txs {
		var size int
		if budget != nil {
			if _, required := budget.required[tx]; !required {
				if !cut {
					size = proto.Size(tx)
					cut = size > budget.remaining
				}
				if cut {
					budget.held = append(budget.held, tx)
					continue
				}
			}
		}
		if sm.state.Phase == types.PhaseFinalizing && heightSyncTraffic(tx) {
			sm.dropOrDeferLocked(nonce, tx, types.ErrSessionFinalizing)
			continue
		}
		trial := logPlaneTxs
		if tx.GetRevealSeed() == nil {
			trial = append(trial, tx)
		}
		if len(trial) != len(logPlaneTxs) {
			reason, err := sm.logPlaneErrLocked(nonce, trial)
			if err != nil {
				heightsync.ObserveLogPlaneReject(reason)
				if tx.GetStartInference() != nil {
					return nil, nil, nil, err
				}
				logPlaneReject = err
				continue
			}
		}
		if err := sm.ackHashMismatchLocked(tx.GetHeightAck()); err != nil {
			sm.dropOrDeferLocked(nonce, tx, err)
			continue
		}
		if ack := tx.GetHeightAck(); ack != nil {
			if err := sm.checkStampNotFutureLocked("compose", "ack", ack.GetObservedHeight(), ack.GetObservedTimeMs()); err != nil {
				sm.dropOrDeferLocked(nonce, tx, err)
				continue
			}
		}
		if err := sm.checkTxExecutorStampClockLocked("compose", tx); err != nil {
			sm.dropOrDeferLocked(nonce, tx, err)
			continue
		}
		if err := sm.checkHostRaiseWithinTipLocked(tx); err != nil {
			sm.dropOrDeferLocked(nonce, tx, err)
			continue
		}
		if err := sm.applyTxAtomicLocked(tx, nonce); err != nil {
			if tx.GetStartInference() != nil {
				return nil, nil, nil, fmt.Errorf("mandatory start inference: %w", err)
			}
			sm.dropOrDeferLocked(nonce, tx, err)
			continue
		}
		if budget != nil {
			budget.remaining -= size
		}
		applied = append(applied, tx)
		logPlaneTxs = trial
	}
	if budget != nil && len(applied) == 0 {
		return nil, nil, nil, nil
	}
	if len(applied) == 0 && logPlaneReject != nil {
		return nil, nil, nil, logPlaneReject
	}
	sm.observeHeightSyncLocked(nonce, applied)

	if sm.state.Phase == types.PhaseActive {
		if sm.state.Balance < sm.state.Config.FeePerNonce {
			return nil, nil, nil, types.ErrInsufficientBalance
		}
		sm.state.Balance -= sm.state.Config.FeePerNonce
		sm.state.Fees += sm.state.Config.FeePerNonce
	}

	sm.state.LatestNonce = nonce
	sm.clearExpiredHeightSyncFlags()

	if sm.state.Phase == types.PhaseFinalizing && sm.state.FinalizeNonce == 0 {
		sm.state.FinalizeNonce = nonce
	}
	if sm.state.Phase == types.PhaseFinalizing {
		deadlinePassed := sm.state.LatestNonce >= sm.state.FinalizeNonce+uint64(len(sm.state.Group))
		if deadlinePassed {
			sm.state.Phase = types.PhaseSettlement
			if err := sm.drainLiveIntoSealedAccLocked(sm.state.LatestNonce); err != nil {
				return nil, nil, nil, fmt.Errorf("drain live into sealed_acc: %w", err)
			}
		}
	}

	if sm.state.Phase == types.PhaseActive && shouldAutoSealAtNonce(sm.autoSealIntervalLocked(), nonce) {
		if _, _, err := sm.autoSealLocked("user", nonce); err != nil {
			return nil, nil, nil, fmt.Errorf("auto-seal: %w", err)
		}
	}

	root, err := sm.computeStateRootLocked()
	if err != nil {
		return nil, nil, nil, fmt.Errorf("compute state root: %w", err)
	}

	logging.Debug("applied diff (best-effort)", "subsystem", "state",
		"nonce", nonce, "applied", len(applied), "candidates", len(txs),
		"balance", sm.state.Balance,
		"group_size", len(sm.state.Group),
		"host_stats_count", len(sm.state.HostStats),
		"config_token_price", sm.state.Config.TokenPrice,
		"config_fee_per_nonce", sm.state.Config.FeePerNonce,
	)
	scope.commit()
	j.kept = true
	return root, applied, j, nil
}

func (sm *StateMachine) applyTxAtomicLocked(tx *types.DevshardTx, nonce uint64) error {
	sp := sm.beginSavepointLocked()
	parentObs := sm.obsDeferred
	var obs []deferredObsWrite
	sm.obsDeferred = &obs
	defer func() { sm.obsDeferred = parentObs }()
	marksLen := 0
	if sm.marksDeferred != nil {
		marksLen = len(*sm.marksDeferred)
	}
	if err := sm.applyTx(tx, nonce); err != nil {
		sm.rollbackSavepointLocked(sp)
		if sm.marksDeferred != nil {
			*sm.marksDeferred = (*sm.marksDeferred)[:marksLen]
		}
		return err
	}
	sm.releaseSavepointLocked(sp)
	if parentObs != nil {
		*parentObs = append(*parentObs, obs...)
	} else {
		sm.flushDeferredObsLocked(obs)
	}
	return nil
}

func copyStringMap(m map[uint32]string) map[uint32]string {
	if len(m) == 0 {
		return nil
	}
	cp := make(map[uint32]string, len(m))
	maps.Copy(cp, m)
	return cp
}

type markScope struct {
	sm    *StateMachine
	owned bool
	buf   []heightsync.AttributableMark
	done  bool
}

func (sm *StateMachine) pushMarkScopeLocked() *markScope {
	s := &markScope{sm: sm}
	if sm.marksDeferred == nil {
		sm.marksDeferred = &s.buf
		s.owned = true
	}
	return s
}

func (s *markScope) discard() {
	if s == nil || s.done {
		return
	}
	s.done = true
	if s.owned {
		s.sm.marksDeferred = nil
	}
}

func (s *markScope) commit() {
	if s == nil || s.done {
		return
	}
	if s.owned {
		s.sm.heightSyncMarks.AppendAll(s.buf)
	}
	s.discard()
}

func (sm *StateMachine) applyCore(nonce uint64, txs []*types.DevshardTx, postStateRoot []byte, side string) ([]byte, error) {
	root, j, err := sm.applyCoreJournaled(nonce, txs, postStateRoot, side)
	sm.publishOwedIfTouchedLocked(j)
	return root, err
}

func (sm *StateMachine) applyCoreJournaled(nonce uint64, txs []*types.DevshardTx, postStateRoot []byte, side string) ([]byte, *mutationJournal, error) {
	expectedNonce := sm.state.LatestNonce + 1
	if nonce != expectedNonce {
		return nil, nil, fmt.Errorf("%w: expected %d, got %d", types.ErrInvalidNonce, expectedNonce, nonce)
	}

	startCount := 0
	for _, tx := range txs {
		if start := tx.GetStartInference(); start != nil {
			startCount++
			if start.InferenceId != nonce {
				return nil, nil, types.ErrInvalidInferenceID
			}
		}
	}
	if startCount > 1 {
		return nil, nil, types.ErrMultipleStartMsgs
	}
	if countForceHeightSyncTurn(txs) > 1 {
		return nil, nil, types.ErrMultipleForceHeightSyncTurnMsgs
	}

	if !sm.floorReady {
		return nil, nil, types.ErrFloorNotRestored
	}

	scope := sm.pushMarkScopeLocked()
	defer scope.discard()

	if err := sm.checkLogPlaneLocked(nonce, txs); err != nil {
		return nil, nil, err
	}

	j, err := sm.beginJournalLocked()
	if err != nil {
		return nil, nil, err
	}
	defer sm.closeJournalLocked(j)

	for _, tx := range txs {
		if err := sm.applyTx(tx, nonce); err != nil {
			return nil, nil, err
		}
	}
	sm.observeHeightSyncLocked(nonce, txs)

	if sm.state.Phase == types.PhaseActive {
		if sm.state.Balance < sm.state.Config.FeePerNonce {
			return nil, nil, types.ErrInsufficientBalance
		}
		sm.state.Balance -= sm.state.Config.FeePerNonce
		sm.state.Fees += sm.state.Config.FeePerNonce
	}

	sm.state.LatestNonce = nonce
	sm.clearExpiredHeightSyncFlags()

	if sm.state.Phase == types.PhaseFinalizing && sm.state.FinalizeNonce == 0 {
		sm.state.FinalizeNonce = nonce
	}

	if sm.state.Phase == types.PhaseFinalizing {
		deadlinePassed := sm.state.LatestNonce >= sm.state.FinalizeNonce+uint64(len(sm.state.Group))
		if deadlinePassed {
			sm.state.Phase = types.PhaseSettlement
			if err := sm.drainLiveIntoSealedAccLocked(sm.state.LatestNonce); err != nil {
				return nil, nil, fmt.Errorf("drain live into sealed_acc: %w", err)
			}
		}
	}

	var sealClockWin StateClockWindow
	if sm.state.Phase == types.PhaseActive && shouldAutoSealAtNonce(sm.autoSealIntervalLocked(), nonce) {
		var err error
		_, sealClockWin, err = sm.autoSealLocked(side, nonce)
		if err != nil {
			return nil, nil, fmt.Errorf("auto-seal: %w", err)
		}
	}

	parts, err := sm.rootComponentsLocked()
	if err != nil {
		return nil, nil, fmt.Errorf("compute state root: %w", err)
	}
	root := parts.root

	if len(postStateRoot) > 0 && !bytes.Equal(root, postStateRoot) {
		inputs := sm.rootInputsFromComponents(nonce, parts)
		sm.logStateRootMismatchDiagnosticLocked(StateRootMismatchOpts{
			Side:          "devshardd",
			Nonce:         nonce,
			DiffPostState: postStateRoot,
			ComputedState: root,
			SealClock:     sealClockWin,
		})
		return nil, nil, &RootDivergenceError{
			Inputs:   inputs,
			DiffRoot: append([]byte(nil), postStateRoot...),
			Computed: append([]byte(nil), root...),
		}
	}

	logging.Debug("applied diff", "subsystem", "state", "nonce", nonce, "txs", len(txs))
	scope.commit()
	j.kept = true
	return root, j, nil
}

func (sm *StateMachine) LatestNonce() uint64 {
	sm.mu.RLock()
	defer sm.mu.RUnlock()
	return sm.state.LatestNonce
}

func (sm *StateMachine) FinalizeNonce() uint64 {
	sm.mu.RLock()
	defer sm.mu.RUnlock()
	return sm.state.FinalizeNonce
}

func (sm *StateMachine) Phase() types.SessionPhase {
	sm.mu.RLock()
	defer sm.mu.RUnlock()
	return sm.state.Phase
}

func (sm *StateMachine) Balance() uint64 {
	sm.mu.RLock()
	defer sm.mu.RUnlock()
	return sm.state.Balance
}

func (sm *StateMachine) Config() types.SessionConfig {
	sm.mu.RLock()
	defer sm.mu.RUnlock()
	return sm.state.Config
}

// See docs/state-machine.md, "Locking and hot-path reads".
func (sm *StateMachine) SnapshotState() types.EscrowState {
	sm.mu.RLock()
	defer sm.mu.RUnlock()
	return *cloneEscrowState(sm.state)
}

func (sm *StateMachine) SnapshotStateNoInferences() types.EscrowState {
	sm.mu.RLock()
	defer sm.mu.RUnlock()
	return snapshotNoInferencesLocked(sm.state)
}

func (sm *StateMachine) SnapshotWithInference(id uint64) (types.EscrowState, *types.InferenceRecord, bool) {
	sm.mu.RLock()
	defer sm.mu.RUnlock()
	st := snapshotNoInferencesLocked(sm.state)
	rec, ok := sm.state.Inferences[id]
	if !ok || rec == nil {
		return st, nil, false
	}
	return st, copyInferenceRecord(rec), true
}

func snapshotNoInferencesLocked(src *types.EscrowState) types.EscrowState {
	s := *src
	s.Inferences = nil

	s.Group = make([]types.SlotAssignment, len(src.Group))
	copy(s.Group, src.Group)

	s.HostStats = make(map[uint32]*types.HostStats, len(src.HostStats))
	for k, v := range src.HostStats {
		cp := *v
		s.HostStats[k] = &cp
	}

	s.WarmKeys = make(map[uint32]string, len(src.WarmKeys))
	maps.Copy(s.WarmKeys, src.WarmKeys)

	return s
}

func (sm *StateMachine) HostStatsFor(slot uint32) (types.HostStats, bool) {
	sm.mu.RLock()
	defer sm.mu.RUnlock()
	stats, ok := sm.state.HostStats[slot]
	if !ok || stats == nil {
		return types.HostStats{}, false
	}
	return *stats, true
}

func (sm *StateMachine) ExportState() *types.EscrowState {
	sm.mu.RLock()
	defer sm.mu.RUnlock()
	return cloneEscrowState(sm.state)
}

func (sm *StateMachine) RestoreState(state *types.EscrowState) error {
	return sm.RestoreStateWithFloor(state, nil)
}

func (sm *StateMachine) RestoreStateWithFloor(state *types.EscrowState, floor *heightsync.FloorIndex) error {
	if state == nil {
		return nil
	}
	if err := validateAssignedSnapshot(state); err != nil {
		return err
	}
	restored := cloneEscrowState(state)
	hs := foldHeightSync(sm.inferenceStore, restored, sm.heartbeatCfg, floor)
	sm.mu.Lock()
	defer sm.mu.Unlock()
	sm.state = restored
	sm.rebuildCommittedEntriesLocked()
	return hs.installLocked(sm)
}

func cloneEscrowState(src *types.EscrowState) *types.EscrowState {
	s := *src

	s.Group = make([]types.SlotAssignment, len(src.Group))
	copy(s.Group, src.Group)

	s.HostStats = make(map[uint32]*types.HostStats, len(src.HostStats))
	for k, v := range src.HostStats {
		cp := *v
		s.HostStats[k] = &cp
	}

	s.WarmKeys = make(map[uint32]string, len(src.WarmKeys))
	maps.Copy(s.WarmKeys, src.WarmKeys)

	s.Inferences = copyInferences(src.Inferences)

	if len(src.SealedAcc) > 0 {
		s.SealedAcc = append([]byte(nil), src.SealedAcc...)
	}

	return &s
}

func (sm *StateMachine) SnapshotInferences() map[uint64]*types.InferenceRecord {
	sm.mu.RLock()
	defer sm.mu.RUnlock()
	return copyInferences(sm.state.Inferences)
}

func (sm *StateMachine) Inference(id uint64) (*types.InferenceRecord, bool) {
	sm.mu.RLock()
	defer sm.mu.RUnlock()
	rec, ok := sm.state.Inferences[id]
	if !ok || rec == nil {
		return nil, false
	}
	return copyInferenceRecord(rec), true
}

func (sm *StateMachine) InferenceExecutorSlot(id uint64) (uint32, bool) {
	sm.mu.RLock()
	defer sm.mu.RUnlock()
	rec, ok := sm.state.Inferences[id]
	if !ok || rec == nil {
		return 0, false
	}
	return rec.ExecutorSlot, true
}

func (sm *StateMachine) InferenceStatusCounts() (int, map[types.InferenceStatus]int) {
	sm.mu.RLock()
	defer sm.mu.RUnlock()
	counts := make(map[types.InferenceStatus]int)
	for _, rec := range sm.state.Inferences {
		counts[rec.Status]++
	}
	return len(sm.state.Inferences), counts
}

func (sm *StateMachine) isDuplicateInferenceID(id uint64) bool {
	if _, ok := sm.state.Inferences[id]; ok {
		return true
	}
	if _, ok := sm.committedEntries[id]; ok {
		return true
	}
	_, sealed := sm.sealedNonces[id]
	return sealed
}

func (sm *StateMachine) isInferenceEvictedFromLive(id uint64) bool {
	if _, live := sm.state.Inferences[id]; live {
		return false
	}
	if _, ok := sm.committedEntries[id]; ok {
		return true
	}
	_, sealed := sm.sealedNonces[id]
	return sealed
}

func (sm *StateMachine) ComputeStateRoot() ([]byte, error) {
	sm.mu.RLock()
	defer sm.mu.RUnlock()
	return sm.computeStateRootLocked()
}

func (sm *StateMachine) WarmKeys() map[uint32]string {
	sm.mu.RLock()
	defer sm.mu.RUnlock()
	if len(sm.state.WarmKeys) == 0 {
		return nil
	}
	cp := make(map[uint32]string, len(sm.state.WarmKeys))
	maps.Copy(cp, sm.state.WarmKeys)
	return cp
}

func (sm *StateMachine) IsWarmKeyAddress(addr string) bool {
	sm.mu.RLock()
	defer sm.mu.RUnlock()
	for _, warmAddr := range sm.state.WarmKeys {
		if warmAddr == addr {
			return true
		}
	}
	return false
}

func (sm *StateMachine) applyTx(tx *types.DevshardTx, diffNonce uint64) error {
	switch inner := tx.GetTx().(type) {
	case *types.DevshardTx_StartInference:
		return sm.applyStartInference(inner.StartInference, diffNonce)
	case *types.DevshardTx_ConfirmStart:
		return sm.applyConfirmStart(inner.ConfirmStart, diffNonce)
	case *types.DevshardTx_FinishInference:
		return sm.applyFinishInference(inner.FinishInference)
	case *types.DevshardTx_Validation:
		return sm.applyValidation(inner.Validation)
	case *types.DevshardTx_ValidationVote:
		return sm.applyValidationVote(inner.ValidationVote)
	case *types.DevshardTx_TimeoutInference:
		return sm.applyTimeout(inner.TimeoutInference)
	case *types.DevshardTx_ErrorMiss:
		return sm.applyErrorMiss(inner.ErrorMiss)
	case *types.DevshardTx_RevealSeed:
		return sm.applyRevealSeed(inner.RevealSeed)
	case *types.DevshardTx_FinalizeRound:
		return sm.applyFinalizeRound()
	case *types.DevshardTx_ForceHeightSyncTurn:
		return sm.applyForceHeightSyncTurn(inner.ForceHeightSyncTurn, diffNonce)
	case *types.DevshardTx_Heartbeat:
		return sm.applyHeartbeat(inner.Heartbeat)
	case *types.DevshardTx_HeightAck:
		return sm.applyHeightAck(inner.HeightAck)
	default:
		return types.ErrEmptyTx
	}
}

// See docs/state-machine.md, "Start".
func (sm *StateMachine) applyStartInference(msg *types.MsgStartInference, diffNonce uint64) error {
	if sm.state.Phase != types.PhaseActive {
		return types.ErrSessionFinalizing
	}

	if v := strings.TrimSpace(msg.GetProtocolVersion()); v != "" && v != sm.state.StateRootAndProtocolVersion {
		return fmt.Errorf("%w: start %s session %s", types.ErrProtocolVersionMismatch, v, sm.state.StateRootAndProtocolVersion)
	}

	if !sm.replayingPersisted && msg.MaxTokens < MinReservationTokens {
		return fmt.Errorf("%w: max_tokens %d, floor %d", types.ErrMaxTokensBelowFloor, msg.MaxTokens, MinReservationTokens)
	}

	if sm.isDuplicateInferenceID(msg.InferenceId) {
		return types.ErrDuplicateInferenceID
	}

	anchor, err := sm.checkFloorStampLocked("start", diffNonce, msg.ObservedHeight, msg.ObservedBlockHash)
	if err != nil {
		return err
	}
	if err := sm.checkObservedStampTimeLocked("start", msg.ObservedHeight, msg.ObservedBlockHash, msg.ObservedTimeMs); err != nil {
		return err
	}

	executorSlot := sm.state.Group[msg.InferenceId%uint64(len(sm.state.Group))].SlotID

	reservedCost, err := ReservedCost(msg.InputLength, msg.MaxTokens, sm.state.Config.TokenPrice)
	if err != nil {
		return err
	}
	if sm.state.Balance < reservedCost {
		return types.ErrRequestExceedsBalance
	}

	sm.state.Balance -= reservedCost

	rec := &types.InferenceRecord{
		Status:             types.StatusPending,
		ExecutorSlot:       executorSlot,
		Model:              msg.Model,
		PromptHash:         msg.PromptHash,
		InputLength:        msg.InputLength,
		MaxTokens:          msg.MaxTokens,
		ReservedCost:       reservedCost,
		StartedAt:          msg.StartedAt,
		StartedAtHeight:    anchor.Height,
		StartedAtBlockHash: append([]byte(nil), anchor.Hash...),
	}
	if msg.ObservedTimeMs > 0 {
		rec.StartedAtTimeMs = max(msg.ObservedTimeMs, anchor.TimeMs)
		sm.warnStartTimeAwayFromFloorLocked(msg, diffNonce, anchor, rec.StartedAtTimeMs)
	}

	sm.putInferenceLocked(msg.InferenceId, rec)
	if err := sm.updateCommittedEntryLocked(msg.InferenceId, rec); err != nil {
		return err
	}
	if devshardversion.UsesAssignedCount(sm.state.StateRootAndProtocolVersion) {
		hs := sm.hostStatsForWriteLocked(executorSlot)
		next, ok := safeAdd(hs.Assigned, 1)
		if !ok {
			return fmt.Errorf("assigned inference count overflow for slot %d", executorSlot)
		}
		hs.Assigned = next
	}
	logging.Debug("inference -> pending", "subsystem", "state",
		"inference_id", msg.InferenceId,
		"executor_slot", executorSlot,
		"model", msg.Model,
		"reserved_cost", reservedCost,
	)
	return nil
}

func (sm *StateMachine) applyConfirmStart(msg *types.MsgConfirmStart, diffNonce uint64) error {
	rec, ok := sm.inferenceForWriteLocked(msg.InferenceId)
	if !ok {
		if sm.isInferenceEvictedFromLive(msg.InferenceId) {
			return fmt.Errorf("%w: inference %d is sealed", types.ErrInvalidTransition, msg.InferenceId)
		}
		return fmt.Errorf("%w: inference %d", types.ErrInferenceNotFound, msg.InferenceId)
	}
	if rec.Status != types.StatusPending {
		return fmt.Errorf("%w: expected pending, got %d", types.ErrInvalidTransition, rec.Status)
	}
	if err := sm.checkReceiptLocked(rec, msg, sm.hostSignerAllowedLocked); err != nil {
		return err
	}
	anchor, err := sm.confirmAnchorLocked(msg, diffNonce)
	if err != nil {
		return err
	}
	if err := sm.checkObservedStampTimeLocked("confirm", msg.ObservedHeight, msg.ObservedBlockHash, msg.ObservedTimeMs); err != nil {
		return err
	}
	if err := sm.checkConfirmObservedTimeLocked("apply", rec, anchor.Height, anchor.Hash, msg.ObservedTimeMs); err != nil {
		return err
	}
	if err := sm.checkExecutorStampClockLocked("apply", "confirm", msg.ObservedHeight, msg.ObservedTimeMs); err != nil {
		return err
	}

	rec.Status = types.StatusStarted
	rec.ConfirmedAt = msg.ConfirmedAt
	rec.ConfirmedAtHeight = anchor.Height
	if heightsync.StampPresent(anchor.Hash) {
		rec.ConfirmedAtBlockHash = append([]byte(nil), anchor.Hash...)
	} else {
		rec.ConfirmedAtBlockHash = nil
	}
	if msg.ObservedTimeMs > 0 {
		rec.ConfirmedAtTimeMs = msg.ObservedTimeMs
	}
	logging.Debug("inference pending -> started", "subsystem", "state",
		"inference_id", msg.InferenceId,
		"executor_slot", rec.ExecutorSlot,
		"confirmed_at_height", anchor.Height,
	)
	return sm.updateCommittedEntryLocked(msg.InferenceId, rec)
}

func (sm *StateMachine) confirmAnchorLocked(msg *types.MsgConfirmStart, diffNonce uint64) (heightsync.FloorPoint, error) {
	if msg.ObservedHeight > 0 && heightsync.StampPresent(msg.ObservedBlockHash) {
		return heightsync.FloorPoint{
			Height: msg.ObservedHeight,
			Hash:   append([]byte(nil), msg.ObservedBlockHash...),
		}, nil
	}
	return sm.floorPointLocked(diffNonce)
}

// See docs/state-machine.md, "Confirm".
func (sm *StateMachine) checkReceiptLocked(rec *types.InferenceRecord, msg *types.MsgConfirmStart, allowed func(uint32, string) bool) error {
	if err := checkStartStamp(rec, msg.ObservedHeight, msg.ObservedBlockHash); err != nil {
		return err
	}
	receiptContent := &types.ExecutorReceiptContent{
		InferenceId:       msg.InferenceId,
		PromptHash:        rec.PromptHash,
		Model:             rec.Model,
		InputLength:       rec.InputLength,
		MaxTokens:         rec.MaxTokens,
		EscrowId:          sm.state.EscrowID,
		ObservedHeight:    msg.ObservedHeight,
		ObservedBlockHash: msg.ObservedBlockHash,
		ObservedTimeMs:    msg.ObservedTimeMs,
		StartedAt:         rec.StartedAt,
		ConfirmedAt:       msg.ConfirmedAt,
	}
	receiptData, err := deterministicMarshal.Marshal(receiptContent)
	if err != nil {
		return fmt.Errorf("marshal executor receipt: %w", err)
	}

	recovered, err := sm.verifier.RecoverAddress(receiptData, msg.ExecutorSig)
	if err != nil {
		return fmt.Errorf("%w: %v", types.ErrInvalidExecutorSig, err)
	}

	if !allowed(rec.ExecutorSlot, recovered) {
		return fmt.Errorf("%w: expected executor %s (slot %d), got %s",
			types.ErrInvalidExecutorSig, sm.slotToAddress[rec.ExecutorSlot], rec.ExecutorSlot, recovered)
	}
	return nil
}

func (sm *StateMachine) VerifyConfirmStart(msg *types.MsgConfirmStart) error {
	rec, err := sm.evidenceRecord(msg)
	if err != nil {
		return err
	}
	if rec.Status != types.StatusPending {
		return fmt.Errorf("%w: expected pending, got %d", types.ErrInvalidTransition, rec.Status)
	}
	return sm.CheckEvidence(rec, &types.DevshardTx{Tx: &types.DevshardTx_ConfirmStart{ConfirmStart: msg}})
}

func (sm *StateMachine) VerifyExecutorReceipt(msg *types.MsgConfirmStart) error {
	rec, err := sm.evidenceRecord(msg)
	if err != nil {
		return err
	}
	switch rec.Status {
	case types.StatusPending:
		return sm.CheckEvidence(rec, &types.DevshardTx{Tx: &types.DevshardTx_ConfirmStart{ConfirmStart: msg}})
	case types.StatusStarted:
		return sm.checkAppliedReceipt(rec, msg)
	default:
		return fmt.Errorf("%w: expected pending or started, got %d", types.ErrInvalidTransition, rec.Status)
	}
}

func (sm *StateMachine) evidenceRecord(msg *types.MsgConfirmStart) (*types.InferenceRecord, error) {
	if msg == nil {
		return nil, fmt.Errorf("%w: nil confirm", types.ErrInvalidExecutorSig)
	}
	sm.mu.RLock()
	defer sm.mu.RUnlock()
	rec, ok := sm.state.Inferences[msg.InferenceId]
	if !ok {
		if sm.isInferenceEvictedFromLive(msg.InferenceId) {
			return nil, fmt.Errorf("%w: inference %d is sealed", types.ErrInvalidTransition, msg.InferenceId)
		}
		return nil, fmt.Errorf("%w: inference %d", types.ErrInferenceNotFound, msg.InferenceId)
	}
	cp := *rec
	return &cp, nil
}

func (sm *StateMachine) checkAppliedReceipt(rec *types.InferenceRecord, msg *types.MsgConfirmStart) error {
	var unbound string
	sm.mu.RLock()
	expected, ok := sm.slotToAddress[rec.ExecutorSlot]
	err := sm.checkReceiptLocked(rec, msg, func(slot uint32, recovered string) bool {
		if sm.hostSignerCachedLocked(slot, recovered) {
			return true
		}
		if _, bound := sm.state.WarmKeys[slot]; bound {
			return false
		}
		unbound = recovered
		return true
	})
	sm.mu.RUnlock()
	if !ok {
		return fmt.Errorf("%w: slot %d", types.ErrSlotNotInGroup, rec.ExecutorSlot)
	}
	if err != nil {
		return err
	}
	if rec.ConfirmedAtHeight != msg.ObservedHeight || (rec.ConfirmedAtHeight == 0 && heightsync.StampPresent(msg.ObservedBlockHash)) {
		return fmt.Errorf("%w: confirm stamp %d, confirmed height %d", types.ErrStampNotFloor, msg.ObservedHeight, rec.ConfirmedAtHeight)
	}
	if unbound != "" && !sm.CheckWarmKey(unbound, expected) {
		return fmt.Errorf("%w: expected executor %s (slot %d), got %s", types.ErrInvalidExecutorSig, expected, rec.ExecutorSlot, unbound)
	}
	return nil
}

func (sm *StateMachine) applyFinishInference(msg *types.MsgFinishInference) error {
	rec, ok := sm.inferenceForWriteLocked(msg.InferenceId)
	if !ok {
		if sm.isInferenceEvictedFromLive(msg.InferenceId) {
			return fmt.Errorf("%w: inference %d is sealed", types.ErrInvalidTransition, msg.InferenceId)
		}
		return fmt.Errorf("%w: inference %d", types.ErrInferenceNotFound, msg.InferenceId)
	}
	if rec.Status != types.StatusStarted {
		return fmt.Errorf("%w: expected started, got %d", types.ErrInvalidTransition, rec.Status)
	}
	actualCost, err := sm.checkFinishLocked(rec, msg, sm.hostSignerAllowedLocked)
	if err != nil {
		return err
	}
	if err := sm.checkObservedStampTimeLocked("finish", msg.ObservedHeight, msg.ObservedBlockHash, msg.ObservedTimeMs); err != nil {
		return err
	}
	if err := sm.checkExecutorStampClockLocked("apply", "finish", msg.ObservedHeight, msg.ObservedTimeMs); err != nil {
		return err
	}

	surplus := rec.ReservedCost - actualCost
	sm.state.Balance += surplus

	rec.Status = types.StatusFinished
	rec.ResponseHash = msg.ResponseHash
	rec.ServedHash = msg.ServedHash
	rec.InputTokens = msg.InputTokens
	rec.OutputTokens = msg.OutputTokens
	rec.ActualCost = actualCost

	hs := sm.hostStatsForWriteLocked(rec.ExecutorSlot)
	hs.Cost += actualCost
	hs.Finished++

	logging.Debug("inference started -> finished", "subsystem", "state",
		"inference_id", msg.InferenceId,
		"executor_slot", msg.ExecutorSlot,
		"input_tokens", msg.InputTokens,
		"output_tokens", msg.OutputTokens,
		"actual_cost", actualCost,
	)
	return sm.updateCommittedEntryLocked(msg.InferenceId, rec)
}

func (sm *StateMachine) VerifyFinishInference(msg *types.MsgFinishInference) error {
	rec, err := sm.finishRecord(msg)
	if err != nil {
		return err
	}
	if rec.Status != types.StatusStarted {
		return fmt.Errorf("%w: expected started, got %d", types.ErrInvalidTransition, rec.Status)
	}
	return sm.CheckEvidence(rec, &types.DevshardTx{Tx: &types.DevshardTx_FinishInference{FinishInference: msg}})
}

func (sm *StateMachine) VerifyFinishCandidate(msg *types.MsgFinishInference) error {
	rec, err := sm.finishRecord(msg)
	if err != nil {
		return err
	}
	if rec.Status != types.StatusPending && rec.Status != types.StatusStarted {
		return fmt.Errorf("%w: expected pending or started, got %d", types.ErrInvalidTransition, rec.Status)
	}
	rec.Status = types.StatusStarted
	return sm.CheckEvidence(rec, &types.DevshardTx{Tx: &types.DevshardTx_FinishInference{FinishInference: msg}})
}

func (sm *StateMachine) finishRecord(msg *types.MsgFinishInference) (*types.InferenceRecord, error) {
	if msg == nil {
		return nil, fmt.Errorf("%w: nil finish", types.ErrInvalidProposerSig)
	}
	sm.mu.RLock()
	defer sm.mu.RUnlock()
	rec, ok := sm.state.Inferences[msg.InferenceId]
	if !ok {
		return nil, fmt.Errorf("%w: inference %d", types.ErrInvalidTransition, msg.InferenceId)
	}
	cp := *rec
	return &cp, nil
}

func (sm *StateMachine) checkFinishLocked(rec *types.InferenceRecord, msg *types.MsgFinishInference, allowed func(uint32, string) bool) (uint64, error) {
	if msg.ExecutorSlot != rec.ExecutorSlot {
		return 0, fmt.Errorf("%w: expected %d, got %d", types.ErrWrongExecutorSlot, rec.ExecutorSlot, msg.ExecutorSlot)
	}
	if len(msg.ResponseHash) != sha256.Size || len(msg.ServedHash) != sha256.Size {
		return 0, fmt.Errorf("%w: response %d bytes, served %d bytes", types.ErrInvalidFinishHash, len(msg.ResponseHash), len(msg.ServedHash))
	}
	if len(msg.ObservedBlockHash) > heightsync.MaxObservedBlockHashBytes {
		return 0, fmt.Errorf("%w: observed block hash %d bytes", types.ErrInvalidFinishHash, len(msg.ObservedBlockHash))
	}
	expected, ok := sm.slotToAddress[msg.ExecutorSlot]
	if !ok {
		return 0, fmt.Errorf("%w: slot %d", types.ErrSlotNotInGroup, msg.ExecutorSlot)
	}
	recovered, err := sm.recoveredProposerAddress(msg)
	if err != nil {
		return 0, err
	}
	if !allowed(msg.ExecutorSlot, recovered) {
		return 0, fmt.Errorf("%w: expected %s, got %s", types.ErrInvalidProposerSig, expected, recovered)
	}
	if msg.EscrowId != sm.state.EscrowID {
		return 0, fmt.Errorf("%w: expected %s, got %s", types.ErrEscrowIDMismatch, sm.state.EscrowID, msg.EscrowId)
	}
	actualCost, err := tokenCost(msg.InputTokens, msg.OutputTokens, sm.state.Config.TokenPrice)
	if err != nil {
		return 0, err
	}
	return min(actualCost, rec.ReservedCost), nil
}

// See docs/state-machine.md, "Validation and validation votes".
func (sm *StateMachine) applyValidation(msg *types.MsgValidation) error {
	rec, ok := sm.inferenceForWriteLocked(msg.InferenceId)
	if !ok {
		if sealNonce, sealed := sm.sealedNonces[msg.InferenceId]; sealed && sealNonce > 0 {
			return fmt.Errorf("%w: inference %d", types.ErrInferenceSealed, msg.InferenceId)
		}
		return fmt.Errorf("%w: inference %d", types.ErrInferenceNotFound, msg.InferenceId)
	}

	if _, ok := sm.slotToAddress[msg.ValidatorSlot]; !ok {
		return fmt.Errorf("%w: slot %d", types.ErrSlotNotInGroup, msg.ValidatorSlot)
	}
	if msg.ValidatorSlot == rec.ExecutorSlot || sm.slotToAddress[msg.ValidatorSlot] == sm.slotToAddress[rec.ExecutorSlot] {
		return types.ErrSelfValidation
	}

	if found, _ := sm.addressHasValidated(rec, msg.ValidatorSlot); found {
		return nil
	}

	switch rec.Status {
	case types.StatusFinished, types.StatusChallenged, types.StatusValidated, types.StatusInvalidated:
	default:
		return fmt.Errorf("%w: expected finished or later, got %d", types.ErrInvalidTransition, rec.Status)
	}

	if msg.EscrowId != sm.state.EscrowID {
		return fmt.Errorf("%w: expected %s, got %s", types.ErrEscrowIDMismatch, sm.state.EscrowID, msg.EscrowId)
	}

	cloned := proto.Clone(msg).(*types.MsgValidation)
	cloned.ProposerSig = nil
	if err := sm.verifyProposerSig(cloned, msg.ProposerSig, sm.slotToAddress[msg.ValidatorSlot], msg.ValidatorSlot); err != nil {
		return err
	}

	validatorAddr := sm.slotToAddress[msg.ValidatorSlot]
	weight := sm.addressToSlotCount[validatorAddr]

	switch rec.Status {
	case types.StatusFinished:
		rec.ValidatedBy.Set(msg.ValidatorSlot)
		if msg.Valid {
			rec.VotesValid += weight
			sm.hostStatsForWriteLocked(rec.ExecutorSlot).Validated++
		} else {
			rec.VotesInvalid += weight
			rec.Status = types.StatusChallenged
			suspended := rec.ValidatedBy.Count() - 1
			hs := sm.hostStatsForWriteLocked(rec.ExecutorSlot)
			if hs.Validated < suspended {
				hs.Validated = 0
			} else {
				hs.Validated -= suspended
			}
			sm.persistLiveInferenceObsBestEffortLocked(msg.InferenceId, rec)
			logging.Debug("inference finished -> challenged", "subsystem", "state",
				"inference_id", msg.InferenceId,
				"validator_slot", msg.ValidatorSlot,
			)
		}
	case types.StatusChallenged:
		for _, slot := range sm.addressToSlots[validatorAddr] {
			rec.ValidatedBy.Set(slot)
		}
		if msg.Valid {
			rec.VotesValid += weight
		} else {
			rec.VotesInvalid += weight
		}
		sm.resolveChallengeTalliesLocked(msg.InferenceId, rec)
	default:
		rec.ValidatedBy.Set(msg.ValidatorSlot)
	}

	return sm.updateCommittedEntryLocked(msg.InferenceId, rec)
}

func (sm *StateMachine) resolveChallengeTalliesLocked(inferenceID uint64, rec *types.InferenceRecord) {
	if rec == nil || rec.Status != types.StatusChallenged {
		return
	}
	threshold := sm.state.Config.VoteThreshold
	if rec.VotesInvalid > threshold {
		rec.Status = types.StatusInvalidated
		hs := sm.hostStatsForWriteLocked(rec.ExecutorSlot)
		hs.Invalid++
		if hs.Cost < rec.ActualCost {
			hs.Cost = 0
		} else {
			hs.Cost -= rec.ActualCost
		}
		sm.state.Balance += rec.ActualCost
		sm.persistLiveInferenceObsBestEffortLocked(inferenceID, rec)
		logging.Debug("inference challenged -> invalidated", "subsystem", "state",
			"inference_id", inferenceID,
			"votes_valid", rec.VotesValid,
			"votes_invalid", rec.VotesInvalid,
		)
	} else if rec.VotesValid > threshold {
		rec.Status = types.StatusValidated
		sm.hostStatsForWriteLocked(rec.ExecutorSlot).Validated++
		sm.persistLiveInferenceObsBestEffortLocked(inferenceID, rec)
		logging.Debug("inference challenged -> validated", "subsystem", "state",
			"inference_id", inferenceID,
			"votes_valid", rec.VotesValid,
			"votes_invalid", rec.VotesInvalid,
		)
	}
}

func (sm *StateMachine) addressHasValidated(rec *types.InferenceRecord, slotID uint32) (bool, uint32) {
	addr := sm.slotToAddress[slotID]
	for _, slot := range sm.addressToSlots[addr] {
		if rec.ValidatedBy.IsSet(slot) {
			return true, slot
		}
	}
	return false, 0
}

func (sm *StateMachine) applyValidationVote(msg *types.MsgValidationVote) error {
	rec, ok := sm.inferenceForWriteLocked(msg.InferenceId)
	if !ok {
		if sealNonce, sealed := sm.sealedNonces[msg.InferenceId]; sealed && sealNonce > 0 {
			return fmt.Errorf("%w: inference %d", types.ErrInferenceSealed, msg.InferenceId)
		}
		return fmt.Errorf("%w: inference %d", types.ErrInferenceNotFound, msg.InferenceId)
	}
	if _, ok := sm.slotToAddress[msg.VoterSlot]; !ok {
		return fmt.Errorf("%w: slot %d", types.ErrSlotNotInGroup, msg.VoterSlot)
	}
	if sm.slotToAddress[msg.VoterSlot] == sm.slotToAddress[rec.ExecutorSlot] {
		return types.ErrSelfValidation
	}

	if rec.Status == types.StatusValidated || rec.Status == types.StatusInvalidated {
		return nil
	}

	if rec.Status != types.StatusChallenged {
		return fmt.Errorf("%w: expected challenged, got %d", types.ErrInvalidTransition, rec.Status)
	}

	voterAddr := sm.slotToAddress[msg.VoterSlot]
	if found, existingSlot := sm.addressHasValidated(rec, msg.VoterSlot); found {
		return fmt.Errorf("%w: slot %d (address %s already participated via slot %d)",
			types.ErrDuplicateVote, msg.VoterSlot, voterAddr, existingSlot)
	}

	if msg.EscrowId != sm.state.EscrowID {
		return fmt.Errorf("%w: expected %s, got %s", types.ErrEscrowIDMismatch, sm.state.EscrowID, msg.EscrowId)
	}

	clonedVV := proto.Clone(msg).(*types.MsgValidationVote)
	clonedVV.ProposerSig = nil
	if err := sm.verifyProposerSig(clonedVV, msg.ProposerSig, sm.slotToAddress[msg.VoterSlot], msg.VoterSlot); err != nil {
		return err
	}

	weight := sm.addressToSlotCount[voterAddr]
	for _, slot := range sm.addressToSlots[voterAddr] {
		rec.ValidatedBy.Set(slot)
	}
	if msg.VoteValid {
		rec.VotesValid += weight
	} else {
		rec.VotesInvalid += weight
	}
	sm.resolveChallengeTalliesLocked(msg.InferenceId, rec)

	return sm.updateCommittedEntryLocked(msg.InferenceId, rec)
}

// See docs/state-machine.md, "Timeout".
func (sm *StateMachine) applyTimeout(msg *types.MsgTimeoutInference) error {
	rec, ok := sm.inferenceForWriteLocked(msg.InferenceId)
	if !ok {
		if sm.isInferenceEvictedFromLive(msg.InferenceId) {
			return fmt.Errorf("%w: inference %d is sealed", types.ErrInvalidTransition, msg.InferenceId)
		}
		return fmt.Errorf("%w: inference %d", types.ErrInferenceNotFound, msg.InferenceId)
	}

	if err := sm.checkTimeoutReasonLocked(rec, msg.Reason); err != nil {
		return err
	}

	acceptCount := uint32(0)
	seenAddrs := make(map[string]bool, len(msg.Votes))
	for _, vote := range msg.Votes {
		voterAddr, ok := sm.slotToAddress[vote.VoterSlot]
		if !ok {
			return fmt.Errorf("%w: slot %d", types.ErrSlotNotInGroup, vote.VoterSlot)
		}

		if seenAddrs[voterAddr] {
			return fmt.Errorf("%w: slot %d", types.ErrDuplicateVote, vote.VoterSlot)
		}
		seenAddrs[voterAddr] = true

		voteContent := &types.TimeoutVoteContent{
			EscrowId:    sm.state.EscrowID,
			InferenceId: msg.InferenceId,
			Reason:      msg.Reason,
			Accept:      vote.Accept,
		}
		voteData, err := types.CanonicalSignedBytes(voteContent)
		if err != nil {
			return fmt.Errorf("marshal timeout vote: %w", err)
		}

		recovered, err := sm.verifier.RecoverAddress(voteData, vote.Signature)
		if err != nil {
			return fmt.Errorf("%w: vote from slot %d: %v", types.ErrInvalidVoteSig, vote.VoterSlot, err)
		}

		if !sm.hostSignerAllowedLocked(vote.VoterSlot, recovered) {
			return fmt.Errorf("%w: vote from slot %d: expected %s, got %s",
				types.ErrInvalidVoteSig, vote.VoterSlot, voterAddr, recovered)
		}

		if vote.Accept {
			acceptCount += sm.addressToSlotCount[voterAddr]
		}
	}

	threshold := sm.state.Config.VoteThreshold
	if acceptCount <= threshold {
		return fmt.Errorf("%w: need >%d accept votes, got %d", types.ErrInsufficientVotes, threshold, acceptCount)
	}

	rec.Status = types.StatusTimedOut
	sm.hostStatsForWriteLocked(rec.ExecutorSlot).Missed++
	sm.state.Balance += rec.ReservedCost

	logging.Debug("inference -> timed_out", "subsystem", "state",
		"inference_id", msg.InferenceId,
		"executor_slot", rec.ExecutorSlot,
		"reason", msg.Reason.String(),
	)
	return sm.updateCommittedEntryLocked(msg.InferenceId, rec)
}

// See docs/state-machine.md, "Finish and error miss".
func (sm *StateMachine) applyErrorMiss(msg *types.MsgErrorMiss) error {
	rec, ok := sm.inferenceForWriteLocked(msg.InferenceId)
	if !ok {
		if sm.isInferenceEvictedFromLive(msg.InferenceId) {
			return fmt.Errorf("%w: inference %d is sealed", types.ErrInvalidTransition, msg.InferenceId)
		}
		return fmt.Errorf("%w: inference %d", types.ErrInferenceNotFound, msg.InferenceId)
	}
	if rec.Status != types.StatusFinished {
		return fmt.Errorf("%w: error-miss requires finished, got %d", types.ErrInvalidTransition, rec.Status)
	}

	acceptCount := uint32(0)
	seenAddrs := make(map[string]bool, len(msg.Votes))
	for _, vote := range msg.Votes {
		voterAddr, ok := sm.slotToAddress[vote.VoterSlot]
		if !ok {
			return fmt.Errorf("%w: slot %d", types.ErrSlotNotInGroup, vote.VoterSlot)
		}
		if seenAddrs[voterAddr] {
			return fmt.Errorf("%w: slot %d", types.ErrDuplicateVote, vote.VoterSlot)
		}
		seenAddrs[voterAddr] = true

		voteContent := &types.ErrorMissVoteContent{
			EscrowId:     sm.state.EscrowID,
			InferenceId:  msg.InferenceId,
			Accept:       vote.Accept,
			ResponseHash: rec.ResponseHash,
		}
		voteData, err := types.CanonicalSignedBytes(voteContent)
		if err != nil {
			return fmt.Errorf("marshal error-miss vote: %w", err)
		}
		recovered, err := sm.verifier.RecoverAddress(voteData, vote.Signature)
		if err != nil {
			return fmt.Errorf("%w: vote from slot %d: %v", types.ErrInvalidVoteSig, vote.VoterSlot, err)
		}
		if !sm.hostSignerAllowedLocked(vote.VoterSlot, recovered) {
			return fmt.Errorf("%w: vote from slot %d: expected %s, got %s",
				types.ErrInvalidVoteSig, vote.VoterSlot, voterAddr, recovered)
		}
		if vote.Accept {
			acceptCount += sm.addressToSlotCount[voterAddr]
		}
	}

	threshold := sm.state.Config.VoteThreshold
	if acceptCount <= threshold {
		return fmt.Errorf("%w: need >%d accept votes, got %d", types.ErrInsufficientVotes, threshold, acceptCount)
	}

	rec.Status = types.StatusTimedOut
	hs := sm.hostStatsForWriteLocked(rec.ExecutorSlot)
	hs.Missed++
	sm.state.Balance += rec.ActualCost
	if hs.Cost < rec.ActualCost {
		hs.Cost = 0
	} else {
		hs.Cost -= rec.ActualCost
	}
	if hs.Finished > 0 {
		hs.Finished--
	}
	if passes := rec.ValidatedBy.Count(); hs.Validated < passes {
		hs.Validated = 0
	} else {
		hs.Validated -= passes
	}

	logging.Debug("inference -> timed_out", "subsystem", "state",
		"inference_id", msg.InferenceId,
		"executor_slot", rec.ExecutorSlot,
		"reason", "error_miss",
	)
	return sm.updateCommittedEntryLocked(msg.InferenceId, rec)
}

func (sm *StateMachine) applyRevealSeed(msg *types.MsgRevealSeed) error {
	logging.Debug("ignoring deprecated reveal-seed tx",
		"subsystem", "state",
		"escrow_id", sm.state.EscrowID,
		"slot_id", msg.GetSlotId(),
	)
	return nil
}

func (sm *StateMachine) applyFinalizeRound() error {
	if sm.state.Phase != types.PhaseActive {
		return types.ErrAlreadyFinalizing
	}
	sm.state.Phase = types.PhaseFinalizing
	return nil
}

func (sm *StateMachine) liveTimeoutDueAtDrainLocked(rec *types.InferenceRecord, sealNonce uint64) (bool, error) {
	if rec == nil {
		return false, nil
	}
	reason := types.TimeoutReason_TIMEOUT_REASON_REFUSED
	switch rec.Status {
	case types.StatusPending:
	case types.StatusStarted:
		reason = types.TimeoutReason_TIMEOUT_REASON_EXECUTION
	default:
		return false, nil
	}
	remaining, err := sm.timeoutRemainingCarriedLocked(rec, reason, sealNonce)
	if err != nil {
		if errors.Is(err, types.ErrTimeoutNotArmed) {
			return false, nil
		}
		return false, err
	}
	return remaining == 0, nil
}

// See docs/state-machine.md, "A record still pending or started at the drain".
func (sm *StateMachine) settleLiveRecordLocked(rec *types.InferenceRecord, timeoutDue bool) {
	switch rec.Status {
	case types.StatusStarted, types.StatusPending:
		if !timeoutDue {
			rec.Status = types.StatusTimedOut
			sm.state.Balance += rec.ReservedCost
			return
		}
		rec.ActualCost = rec.ReservedCost
		rec.Status = types.StatusFinished
		sm.hostStatsForWriteLocked(rec.ExecutorSlot).Cost += rec.ReservedCost
	case types.StatusChallenged:
	default:
	}
}

func BuildDiffContent(escrowID string, nonce uint64, txs []*types.DevshardTx, postStateRoot []byte) *types.DiffContent {
	return &types.DiffContent{
		Nonce:         nonce,
		Txs:           txs,
		EscrowId:      escrowID,
		PostStateRoot: postStateRoot,
	}
}

func (sm *StateMachine) VerifyFinishProposerSig(msg *types.MsgFinishInference) error {
	recovered, err := sm.recoveredProposerAddress(msg)
	if err != nil {
		return err
	}
	sm.mu.RLock()
	expected, ok := sm.slotToAddress[msg.ExecutorSlot]
	allowed := sm.hostSignerCachedLocked(msg.ExecutorSlot, recovered)
	_, hasCached := sm.state.WarmKeys[msg.ExecutorSlot]
	sm.mu.RUnlock()
	if !ok {
		return fmt.Errorf("%w: slot %d", types.ErrSlotNotInGroup, msg.ExecutorSlot)
	}
	if allowed {
		return nil
	}
	if !hasCached && sm.CheckWarmKey(recovered, expected) {
		return nil
	}
	return fmt.Errorf("%w: expected %s, got %s", types.ErrInvalidProposerSig, expected, recovered)
}

// See docs/state-machine.md, "Judging challenge evidence".
func (sm *StateMachine) RejectFinishProposerSigLocal(msg *types.MsgFinishInference) error {
	recovered, err := sm.recoveredProposerAddress(msg)
	if err != nil {
		return err
	}

	sm.mu.RLock()
	expected, ok := sm.slotToAddress[msg.ExecutorSlot]
	allowed := sm.hostSignerCachedLocked(msg.ExecutorSlot, recovered)
	_, hasCached := sm.state.WarmKeys[msg.ExecutorSlot]
	canResolve := sm.warmResolver != nil
	sm.mu.RUnlock()
	if !ok {
		return fmt.Errorf("%w: slot %d", types.ErrSlotNotInGroup, msg.ExecutorSlot)
	}
	if allowed {
		return nil
	}
	if hasCached || !canResolve {
		return fmt.Errorf("%w: expected %s, got %s", types.ErrInvalidProposerSig, expected, recovered)
	}
	return nil
}

func (sm *StateMachine) recoveredProposerAddress(msg *types.MsgFinishInference) (string, error) {
	if msg == nil {
		return "", fmt.Errorf("%w: nil finish", types.ErrInvalidProposerSig)
	}
	cloned := proto.Clone(msg).(*types.MsgFinishInference)
	cloned.ProposerSig = nil
	data, err := types.CanonicalSignedBytes(cloned)
	if err != nil {
		return "", fmt.Errorf("marshal for proposer sig: %w", err)
	}
	recovered, err := sm.verifier.RecoverAddress(data, msg.ProposerSig)
	if err != nil {
		return "", fmt.Errorf("%w: %v", types.ErrInvalidProposerSig, err)
	}
	return recovered, nil
}

func (sm *StateMachine) verifyProposerSig(msgWithoutSig proto.Message, sig []byte, expectedAddress string, slotID uint32) error {
	data, err := types.CanonicalSignedBytes(msgWithoutSig)
	if err != nil {
		return fmt.Errorf("marshal for proposer sig: %w", err)
	}

	recovered, err := sm.verifier.RecoverAddress(data, sig)
	if err != nil {
		return fmt.Errorf("%w: %v", types.ErrInvalidProposerSig, err)
	}

	if sm.hostSignerAllowedLocked(slotID, recovered) {
		return nil
	}
	return fmt.Errorf("%w: expected %s, got %s", types.ErrInvalidProposerSig, expectedAddress, recovered)
}

// See docs/state-machine.md, "Who may sign for a slot".
func (sm *StateMachine) hostSignerCachedLocked(slotID uint32, recovered string) bool {
	return signing.SlotActors{
		SlotKeys: sm.slotToAddress,
		WarmKeys: sm.state.WarmKeys,
	}.Allows(slotID, recovered)
}

func (sm *StateMachine) hostSignerAllowedLocked(slotID uint32, recovered string) bool {
	return signing.SlotActors{
		SlotKeys:   sm.slotToAddress,
		WarmKeys:   sm.state.WarmKeys,
		AcceptWarm: sm.ResolveWarmKey,
	}.Allows(slotID, recovered)
}

func (sm *StateMachine) HostSignerAllowed(slotID uint32, recovered string) bool {
	sm.mu.RLock()
	cached := sm.hostSignerCachedLocked(slotID, recovered)
	expected, inGroup := sm.slotToAddress[slotID]
	_, bound := sm.state.WarmKeys[slotID]
	sm.mu.RUnlock()
	if cached {
		return true
	}
	if !inGroup || bound {
		return false
	}
	return sm.CheckWarmKey(recovered, expected)
}

func (sm *StateMachine) HostSignerAllowedAddr(expected, recovered string) bool {
	if expected == "" || recovered == "" {
		return false
	}
	if sm.HostSignerBoundAddr(expected, recovered) {
		return true
	}
	return sm.CheckWarmKey(recovered, expected)
}

func (sm *StateMachine) HostSignerBoundAddr(expected, recovered string) bool {
	if expected == "" || recovered == "" {
		return false
	}
	if recovered == expected {
		return true
	}
	sm.mu.RLock()
	defer sm.mu.RUnlock()
	for _, slot := range sm.addressToSlots[expected] {
		if sm.hostSignerCachedLocked(slot, recovered) {
			return true
		}
	}
	return false
}

func (sm *StateMachine) ResolveWarmKey(slotID uint32, recovered, expected string) bool {
	if warm, ok := sm.state.WarmKeys[slotID]; ok {
		return warm == recovered
	}
	if sm.warmResolver == nil {
		return false
	}
	ok, err := sm.warmResolver(recovered, expected)
	if err != nil || !ok {
		return false
	}
	sm.setWarmKeyLocked(slotID, recovered)
	return true
}

func (sm *StateMachine) InjectWarmKeys(delta map[uint32]string) {
	sm.mu.Lock()
	defer sm.mu.Unlock()
	for slotID, addr := range delta {
		if _, exists := sm.state.WarmKeys[slotID]; !exists {
			sm.state.WarmKeys[slotID] = addr
		}
	}
}

func (sm *StateMachine) CheckWarmKey(warmAddr, coldAddr string) bool {
	ok, err := sm.CheckWarmKeyResult(warmAddr, coldAddr)
	return err == nil && ok
}

func (sm *StateMachine) CheckWarmKeyResult(warmAddr, coldAddr string) (bool, error) {
	if sm.warmResolver == nil {
		return false, nil
	}
	return sm.warmResolver(warmAddr, coldAddr)
}

func (sm *StateMachine) TotalSlots() uint32 {
	return sm.totalSlots
}

func (sm *StateMachine) QuorumThreshold() uint32 {
	return 2*sm.totalSlots/3 + 1
}

func (sm *StateMachine) SlotAddress(slotID uint32) string {
	return sm.slotToAddress[slotID]
}

func (sm *StateMachine) AddressSlotCount(addr string) uint32 {
	return sm.addressToSlotCount[addr]
}

func (sm *StateMachine) LiveAndSealedCounts() (live, sealed int) {
	if sm == nil {
		return 0, 0
	}
	sm.mu.RLock()
	live, sealed = len(sm.state.Inferences), len(sm.sealedNonces)
	sm.mu.RUnlock()
	return live, sealed
}

func (sm *StateMachine) LiveInferenceIDs() map[uint64]struct{} {
	sm.mu.RLock()
	defer sm.mu.RUnlock()
	out := make(map[uint64]struct{}, len(sm.state.Inferences))
	for id := range sm.state.Inferences {
		out[id] = struct{}{}
	}
	return out
}

func (sm *StateMachine) GetInference(id uint64) (types.InferenceRecord, bool) {
	sm.mu.RLock()
	defer sm.mu.RUnlock()
	rec, ok := sm.state.Inferences[id]
	if !ok {
		return types.InferenceRecord{}, false
	}
	return *rec, ok
}

func (sm *StateMachine) VoteThreshold() uint32 {
	return sm.state.Config.VoteThreshold
}

func SortedSlotIDs(group []types.SlotAssignment) []uint32 {
	ids := make([]uint32, len(group))
	for i, s := range group {
		ids[i] = s.SlotID
	}
	slices.Sort(ids)
	return ids
}
