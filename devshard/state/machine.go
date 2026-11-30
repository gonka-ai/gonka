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

	"github.com/gtank/ristretto255"
	"google.golang.org/protobuf/proto"

	"devshard/heightsync"
	"devshard/logging"
	"devshard/observability"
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

// tokenCost computes (a + b) * price with overflow checks.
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

// MinReservationTokens is the smallest max_tokens a MsgStartInference may reserve.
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

// copyInferences deep-copies an inferences map.
func copyInferences(src map[uint64]*types.InferenceRecord) map[uint64]*types.InferenceRecord {
	dst := make(map[uint64]*types.InferenceRecord, len(src))
	for k, v := range src {
		dst[k] = copyInferenceRecord(v)
	}
	return dst
}

// WarmKeyResolver checks whether warmAddr is authorized to act on behalf of
// coldAddr. Injected callback, wraps a cached bridge query. Called at most
// once per slot. Set to nil when warm keys are not used.
type WarmKeyResolver func(warmAddr, coldAddr string) (bool, error)

// StateMachine applies diffs and tracks session state.
// The embedded RWMutex protects mutable fields in state (Inferences,
// HostStats, WarmKeys, Balance, Phase, nonces).
// Immutable lookup maps (slotToAddress, etc.) are safe to read without locking.
type StateMachine struct {
	mu          sync.RWMutex
	state       *types.EscrowState
	verifier    signing.Verifier
	userAddress string
	// committedEntries keeps the canonical protobuf bytes for each live
	// inference: the same bytes a fresh marshal of Inferences would produce.
	// Seal and settlement drain delete an id from this map and from Inferences
	// together. liveEntrySum is that Ristretto255 sum kept as a point, so an
	// insert or delete does not decode and encode it. The 32-byte encoding
	// is produced when the state root is read. It changes only when a blob
	// is inserted, replaced, or removed.
	committedEntries map[uint64][]byte
	liveEntrySum     ristretto255.Element
	// sealedNonces remembers the nonce at which each evicted inference was
	// sealed. It is the only piece of per-id seal metadata that survives in
	// the durable sealed-inference index; everything else needed for cold-path
	// validation lives in committedEntries (and on disk in the snapshot).
	sealedNonces   map[uint64]uint64
	inferenceStore storage.Storage
	// replayingPersisted is written only under mu, by ApplyLocalPersisted.
	replayingPersisted bool

	// Lookup maps derived from group at construction time.
	slotToAddress      map[uint32]string
	addressToSlotCount map[string]uint32
	addressToSlots     map[string][]uint32 // address -> sorted slot IDs
	totalSlots         uint32

	warmResolver WarmKeyResolver // optional, nil = no warm key support
	headerTimes  HeaderTimeSource
	deferred     []*types.DevshardTx

	heartbeatCfg    heightsync.HeartbeatConfig
	turnTracker     *heightsync.TurnTracker
	heightSyncFloor *heightsync.FloorIndex
	heightSyncMarks *heightsync.MarkLog
	// floorReady is true when heightSyncFloor is a consistent fold of
	// diffs 1..LatestNonce (including genesis, where that range is empty).
	// It is not AsOf's known flag: a pruned nonce is unknown on a ready floor.
	floorReady bool

	// obsDeferred, when non-nil, redirects observability writes made during a
	// trial apply (ValidateDiff / PreviewLocalBestEffort) into a buffer instead
	// of the inference store. The buffer is flushed by CommitValidated once the
	// diff is durably persisted, so persist-first neither double-writes obs
	// (validate + apply) nor leaves obs rows for a diff that never committed.
	// Set only while sm.mu is held during a trial apply.
	obsDeferred *[]deferredObsWrite

	// marksDeferred is the same shape for height-sync marks: trial apply
	// records into the buffer, CommitValidated / a successful live apply
	// flushes to heightSyncMarks. A rejected apply discards the buffer.
	marksDeferred *[]heightsync.AttributableMark

	// strikesDeferred buffers structural-strike WARN/metrics the same way.
	// A live apply emits them on success. A trial apply (ValidateDiff /
	// PreviewLocalBestEffort) keeps them on ValidatedDiff and CommitValidated
	// emits them. Replay and a skipped commit discard them.
	strikesDeferred *[]structuralStrikeNote

	// journal is the undo log of the apply in progress, nil between applies.
	// Set only while sm.mu is held.
	journal *mutationJournal

	// owedPredicate, when set, maintains owed: live inference ids this host
	// still owes a validation for. Nil on user sequencers and on machines no
	// host has attached. The set is host-local bookkeeping, not part of the
	// state root, and is journaled with the inference map.
	owedPredicate OwedValidationPredicate
	owed          map[uint64]struct{}
}

// deferredObsWrite is a single observability-store write captured during a
// trial apply and replayed at commit time. All obs writes are observability
// only (never part of post_state_root) and best-effort on replay: recovery
// rebuilds obs from the diff journal.
type deferredObsWrite struct {
	id    uint64
	row   storage.InferenceRow
	drain bool
}

// ValidatedDiff carries the precomputed result of a trial apply so a subsequent
// CommitValidated can install the post-state without re-running applyCore.
// The detached journal holds the post value of every key the apply wrote, so
// redoing it is equivalent to re-applying (minus the obs writes, which are
// buffered in obs and flushed on commit).
type ValidatedDiff struct {
	Root      []byte
	WarmAfter map[uint32]string
	Applied   []*types.DevshardTx // populated for the best-effort (gateway) path
	Deferred  []*types.DevshardTx
	nonce     uint64
	journal   *mutationJournal
	obs       []deferredObsWrite
	marks     []heightsync.AttributableMark
	strikes   []structuralStrikeNote
}

// Nonce reports the nonce this validated diff will commit.
func (vd *ValidatedDiff) Nonce() uint64 { return vd.nonce }

// SMOption configures optional StateMachine behavior.
type SMOption func(*StateMachine)

// WithWarmKeyResolver sets a callback for warm key verification.
func WithWarmKeyResolver(r WarmKeyResolver) SMOption {
	return func(sm *StateMachine) { sm.warmResolver = r }
}

// WithStateRootAndProtocolVersion binds the state-root and settlement protocol
// tag (not the versiond runtime name). Callers must pass a non-empty value.
func WithStateRootAndProtocolVersion(version string) SMOption {
	return func(sm *StateMachine) {
		sm.state.StateRootAndProtocolVersion = version
	}
}

// WithVersion is an alias for WithStateRootAndProtocolVersion.
func WithVersion(version string) SMOption {
	return WithStateRootAndProtocolVersion(version)
}

// WithHeartbeatConfig sets log-plane heartbeat knobs (K_hb, D_ack, D). Zero
// fields fall back to compiled defaults.
func WithHeartbeatConfig(cfg heightsync.HeartbeatConfig) SMOption {
	return func(sm *StateMachine) { sm.heartbeatCfg = cfg }
}

func WithHeaderTimes(src HeaderTimeSource) SMOption {
	return func(sm *StateMachine) { sm.headerTimes = src }
}

// HeartbeatConfig is the log-plane config this machine was constructed with.
func (sm *StateMachine) HeartbeatConfig() heightsync.HeartbeatConfig {
	return sm.heartbeatCfg
}

// ProtocolVersion is the destshard runtime tag stamped at session bind.
func (sm *StateMachine) ProtocolVersion() string {
	sm.mu.RLock()
	defer sm.mu.RUnlock()
	if sm.state == nil {
		return ""
	}
	return sm.state.StateRootAndProtocolVersion
}

// EffectiveV2Composition reports whether this session uses Phase 1 v2
// state-root composition. This binary always returns true (sealed accumulator).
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

	// Charge the one-time devshard creation fee at state initialization.
	if balance < config.CreateDevshardFee {
		return nil, fmt.Errorf("%w: create devshard fee %d exceeds escrow amount %d",
			types.ErrInsufficientBalance, config.CreateDevshardFee, balance)
	}
	initialBalance := balance - config.CreateDevshardFee

	sm := &StateMachine{
		state: &types.EscrowState{
			EscrowID:                    escrowID,
			StateRootAndProtocolVersion: types.EffectiveStateRootAndProtocolVersion,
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

// ApplyDiff validates user signature and post_state_root, then applies the diff.
// Returns the computed state root.
func (sm *StateMachine) ApplyDiff(diff types.Diff) ([]byte, error) {
	if err := sm.verifyDiffUserSig(diff); err != nil {
		return nil, err
	}

	// Apply txs and verify post_state_root atomically.
	sm.mu.Lock()
	defer sm.mu.Unlock()
	return sm.applyCore(diff.Nonce, diff.Txs, diff.PostStateRoot, "host")
}

// ValidateDiff verifies the user signature and trial-applies the diff (nonce,
// txs, post_state_root), then undoes it through the journal before return. The
// live state is unchanged. Used for persist-first: validate → persist →
// CommitValidated. The returned handle carries the precomputed post-state so
// CommitValidated installs it without a second applyCore, and buffers the obs
// writes so they are flushed exactly once, on commit.
func (sm *StateMachine) ValidateDiff(diff types.Diff) (*ValidatedDiff, error) {
	if err := sm.verifyDiffUserSig(diff); err != nil {
		return nil, err
	}

	sm.mu.Lock()
	defer sm.mu.Unlock()

	var obs []deferredObsWrite
	var marks []heightsync.AttributableMark
	var strikes []structuralStrikeNote
	sm.obsDeferred = &obs
	sm.marksDeferred = &marks
	sm.strikesDeferred = &strikes
	root, j, err := sm.applyCoreJournaled(diff.Nonce, diff.Txs, diff.PostStateRoot, "host")
	sm.obsDeferred = nil
	sm.marksDeferred = nil
	sm.strikesDeferred = nil
	if err != nil {
		// applyCore undoes its journal on every error path.
		return nil, err
	}
	warmAfter := copyStringMap(sm.state.WarmKeys)
	sm.detachJournalLocked(j)
	return &ValidatedDiff{Root: root, WarmAfter: warmAfter, nonce: diff.Nonce, journal: j, obs: obs, marks: marks, strikes: strikes}, nil
}

// ValidateDiffs is ValidateDiff for a contiguous run. Each diff is
// trial-applied on top of the previous one's post-state, and the whole run is
// undone before return, so the live state is unchanged. It returns a handle
// for every diff of the valid prefix, in order, and the error that ended it.
// The handles must be committed in order with CommitValidated.
func (sm *StateMachine) ValidateDiffs(diffs []types.Diff) ([]*ValidatedDiff, error) {
	var sigErr error
	for i, diff := range diffs {
		if err := sm.verifyDiffUserSig(diff); err != nil {
			diffs, sigErr = diffs[:i], err
			break
		}
	}

	sm.mu.Lock()
	defer sm.mu.Unlock()

	out := make([]*ValidatedDiff, 0, len(diffs))
	defer func() {
		for i := len(out) - 1; i >= 0; i-- {
			sm.undoJournalLocked(out[i].journal)
		}
	}()
	for _, diff := range diffs {
		var obs []deferredObsWrite
		var marks []heightsync.AttributableMark
		var strikes []structuralStrikeNote
		sm.obsDeferred = &obs
		sm.marksDeferred = &marks
		sm.strikesDeferred = &strikes
		root, j, err := sm.applyCoreJournaled(diff.Nonce, diff.Txs, diff.PostStateRoot, "host")
		sm.obsDeferred = nil
		sm.marksDeferred = nil
		sm.strikesDeferred = nil
		if err != nil {
			return out, err
		}
		warmAfter := copyStringMap(sm.state.WarmKeys)
		sm.detachJournalLocked(j)
		sm.installJournalLocked(j)
		out = append(out, &ValidatedDiff{Root: root, WarmAfter: warmAfter, nonce: diff.Nonce, journal: j, obs: obs, marks: marks, strikes: strikes})
	}
	return out, sigErr
}

func (sm *StateMachine) verifyDiffUserSig(diff types.Diff) error {
	return VerifyDiffUserSig(sm.verifier, sm.userAddress, sm.state.EscrowID, diff)
}

// VerifyDiffUserSig checks that the escrow creator signed diff. It takes no
// lock: the verifier, creator and escrow id never change.
func (sm *StateMachine) VerifyDiffUserSig(diff types.Diff) error {
	return sm.verifyDiffUserSig(diff)
}

// ApplyLocal applies txs without signature verification. Used by the user
// to compute the post_state_root before signing the diff.
func (sm *StateMachine) ApplyLocal(nonce uint64, txs []*types.DevshardTx) ([]byte, error) {
	sm.mu.Lock()
	defer sm.mu.Unlock()
	return sm.applyCore(nonce, txs, nil, "user")
}

// ApplyLocalPersisted replays a diff this node already accepted and persisted. It is the only path that
// relaxes policy, and it relaxes it only for checks that guard the creation of new work.
func (sm *StateMachine) ApplyLocalPersisted(nonce uint64, txs []*types.DevshardTx) ([]byte, error) {
	sm.mu.Lock()
	defer sm.mu.Unlock()
	sm.replayingPersisted = true
	defer func() { sm.replayingPersisted = false }()
	return sm.applyCore(nonce, txs, nil, "user")
}

// ApplyLocalBestEffort applies txs one by one, skipping any that fail.
// Returns the post-state root and the subset of txs that were applied.
// Used by the user to compose diffs from pending txs that may be stale.
func (sm *StateMachine) ApplyLocalBestEffort(nonce uint64, txs []*types.DevshardTx) ([]byte, []*types.DevshardTx, error) {
	root, applied, _, err := sm.ApplyLocalBestEffortDeferred(nonce, txs)
	return root, applied, err
}

func (sm *StateMachine) ApplyLocalBestEffortDeferred(nonce uint64, txs []*types.DevshardTx) ([]byte, []*types.DevshardTx, []*types.DevshardTx, error) {
	sm.mu.Lock()
	defer sm.mu.Unlock()
	root, applied, err := sm.localBestEffortLocked(nonce, txs)
	deferred := sm.takeDeferredLocked()
	return root, applied, deferred, err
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

// PreviewLocalBestEffort is the validate-on-clone form of ApplyLocalBestEffort:
// it trial-applies candidates and returns a handle carrying root, the applied
// subset, warm keys and the detached journal, then undoes the apply so the live
// SM is unchanged. Used for persist-first compose: preview →
// persist → CommitValidated (which installs the post-state without recompute).
func (sm *StateMachine) PreviewLocalBestEffort(nonce uint64, txs []*types.DevshardTx) (*ValidatedDiff, error) {
	sm.mu.Lock()
	defer sm.mu.Unlock()

	var obs []deferredObsWrite
	var marks []heightsync.AttributableMark
	var strikes []structuralStrikeNote
	sm.obsDeferred = &obs
	sm.marksDeferred = &marks
	sm.strikesDeferred = &strikes
	root, applied, j, err := sm.localBestEffortJournaled(nonce, txs)
	sm.obsDeferred = nil
	sm.marksDeferred = nil
	sm.strikesDeferred = nil
	if err != nil {
		// localBestEffortLocked undoes its journal on every error path.
		return nil, err
	}
	warmAfter := copyStringMap(sm.state.WarmKeys)
	sm.detachJournalLocked(j)
	return &ValidatedDiff{Root: root, WarmAfter: warmAfter, Applied: applied, Deferred: sm.takeDeferredLocked(), nonce: nonce, journal: j, obs: obs, marks: marks, strikes: strikes}, nil
}

// CommitValidated installs a previously validated diff's post-state and flushes
// its buffered observability writes. It reports false without mutating state
// when the live nonce already advanced to or past the validated nonce (another
// writer committed the same nonce while persist was in flight); the caller must
// then treat the diff as already applied. Caller must not hold sm.mu.
func (sm *StateMachine) CommitValidated(vd *ValidatedDiff) bool {
	sm.mu.Lock()
	defer sm.mu.Unlock()

	// The journal was recorded against LatestNonce == vd.nonce-1. It is only
	// valid to redo when the live state is still at that point. Any mutation
	// to this SM advances the nonce, so an unchanged nonce means no
	// intervening change; a mismatch means someone else already committed.
	if vd.nonce != sm.state.LatestNonce+1 {
		return false
	}
	sm.redoJournalLocked(vd.journal)
	sm.flushDeferredObsLocked(vd.obs)
	sm.heightSyncMarks.AppendAll(vd.marks)
	emitStructuralStrikes(vd.strikes)
	return true
}

// flushDeferredObsLocked replays observability writes buffered during a trial
// apply. Best-effort: obs is never part of post_state_root and recovery
// rebuilds it from the diff journal, so a storage blip here must not fail the
// commit. Caller must hold sm.mu.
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

// logDroppedTx reports what best-effort composition discarded. A dropped ConfirmStart is queued once
// per inference and leaves it pending forever, so it warns; mempool txs are gossiped repeatedly and
// stale ones are ordinary, so they stay at debug.
func logDroppedTx(nonce uint64, tx *types.DevshardTx, err error) {
	if confirm := tx.GetConfirmStart(); confirm != nil {
		logging.Warn("dropped confirm start", "subsystem", "state",
			"nonce", nonce, "inference_id", confirm.InferenceId, "error", err)
		return
	}
	logging.Debug("dropped tx", "subsystem", "state", "nonce", nonce, "error", err)
}

func heightSyncTraffic(tx *types.DevshardTx) bool {
	return tx != nil && (tx.GetHeartbeat() != nil || tx.GetHeightAck() != nil)
}

// localBestEffortLocked implements ApplyLocalBestEffort. It applies txs one by
// one (skipping non-mandatory failures and log-plane-invalid height-sync txs)
// and, on success, leaves the mutable state advanced to nonce. On any error it
// undoes its journal before returning. Caller must hold sm.mu. The
// preview/undo-on-success and warm-key capture that persist-first needs are
// handled by the PreviewLocalBestEffort wrapper.
func (sm *StateMachine) localBestEffortLocked(nonce uint64, txs []*types.DevshardTx) ([]byte, []*types.DevshardTx, error) {
	root, applied, j, err := sm.localBestEffortJournaled(nonce, txs)
	sm.publishOwedIfTouchedLocked(j)
	return root, applied, err
}

// localBestEffortJournaled is localBestEffortLocked that also returns the
// closed journal of a successful apply.
func (sm *StateMachine) localBestEffortJournaled(nonce uint64, txs []*types.DevshardTx) ([]byte, []*types.DevshardTx, *mutationJournal, error) {
	sm.deferred = nil
	expectedNonce := sm.state.LatestNonce + 1
	if nonce != expectedNonce {
		return nil, nil, nil, fmt.Errorf("%w: expected %d, got %d", types.ErrInvalidNonce, expectedNonce, nonce)
	}

	// Same pre-check as applyCore: at most one MsgStartInference, with id == nonce.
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
	strikeScope := sm.pushStrikeScopeLocked()
	defer strikeScope.discard()

	// Fee charging and root computation stay atomic with this nonce, matching
	// applyCore: every error return below is undone by closeJournalLocked.
	j, err := sm.beginJournalLocked()
	if err != nil {
		return nil, nil, nil, err
	}
	defer sm.closeJournalLocked(j)

	// Height-sync txs also have to survive CheckDiffLogPlane: applyTx for
	// heartbeat/ack is admission-only, and skipping L0–L3 here would persist
	// a nonce every host will INVALID. Invalid txs are dropped from mixed
	// sets so a poisoned mempool ack cannot stall a heartbeat; if nothing
	// valid remains, fail without consuming the nonce.
	//
	// Once MsgFinalizeRound has flipped the phase, heartbeats and height acks
	// are over: skip them before the log plane so a leftover mempool ack
	// cannot abort the N+1 finalize rounds.
	var applied []*types.DevshardTx
	var logPlaneReject error
	for _, tx := range txs {
		if sm.state.Phase == types.PhaseFinalizing && heightSyncTraffic(tx) {
			logDroppedTx(nonce, tx, types.ErrSessionFinalizing)
			continue
		}
		trial := make([]*types.DevshardTx, 0, len(applied)+1)
		trial = append(trial, applied...)
		trial = append(trial, tx)
		if reason, err := sm.logPlaneErrLocked(nonce, trial); err != nil {
			// Counted once here, where the tx is actually dropped: the same
			// prefix is re-checked for every later tx in the set.
			heightsync.ObserveLogPlaneReject(reason)
			if tx.GetStartInference() != nil {
				return nil, nil, nil, err
			}
			logPlaneReject = err
			continue
		}
		if err := sm.checkRaiseResolvableLocked(nonce, tx); err != nil {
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
		applied = append(applied, tx)
	}
	if len(applied) == 0 && logPlaneReject != nil {
		return nil, nil, nil, logPlaneReject
	}
	sm.observeHeightSyncLocked(nonce, applied)

	// Charge per applied nonce only during the active phase.
	// NOTE: During the finalization round, the `txs` slice will contain a [types.MsgFinalizeRound] message,
	// the call to [StateMachine.applyTx] above will transition the state machine's phase to [types.PhaseFinalizing],
	// and this block will be skipped.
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

	// Deterministically seal inferences whose grace gates have cleared, before
	// the root is computed, so the user's signed post_state_root commits to the
	// same seal the host will fold. Reads only state (nonce + ConfirmedAt clock,
	// with Finished requiring InferenceSealGraceSeconds + ExecutionTimeout).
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
	strikeScope.commit()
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
	strikesLen := 0
	if sm.strikesDeferred != nil {
		strikesLen = len(*sm.strikesDeferred)
	}
	if err := sm.applyTx(tx, nonce); err != nil {
		sm.rollbackSavepointLocked(sp)
		if sm.marksDeferred != nil {
			*sm.marksDeferred = (*sm.marksDeferred)[:marksLen]
		}
		if sm.strikesDeferred != nil {
			*sm.strikesDeferred = (*sm.strikesDeferred)[:strikesLen]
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

// markScope buffers height-sync marks for one apply. If the caller already
// installed marksDeferred (ValidateDiff / Preview), this is a no-op wrapper.
// Otherwise marks are held until commit() on a successful apply.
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

// structuralStrikeNote is the WARN/metric payload for one applied strike.
// It is not part of the state root.
type structuralStrikeNote struct {
	kind            string
	escrowID        string
	inferenceID     uint64
	executorSlot    uint32
	executorAddress string
	strikeWeight    uint32
}

// strikeScope buffers structural-strike notes for one apply. If the caller
// already installed strikesDeferred (ValidateDiff / Preview), this is a no-op
// wrapper and the caller emits on CommitValidated. Otherwise notes are held
// until commit() on a successful live apply.
type strikeScope struct {
	sm    *StateMachine
	owned bool
	buf   []structuralStrikeNote
	done  bool
}

func (sm *StateMachine) pushStrikeScopeLocked() *strikeScope {
	s := &strikeScope{sm: sm}
	if sm.strikesDeferred == nil {
		sm.strikesDeferred = &s.buf
		s.owned = true
	}
	return s
}

func (s *strikeScope) discard() {
	if s == nil || s.done {
		return
	}
	s.done = true
	if s.owned {
		s.sm.strikesDeferred = nil
	}
}

func (s *strikeScope) commit() {
	if s == nil || s.done {
		return
	}
	if s.owned {
		emitStructuralStrikes(s.buf)
	}
	s.discard()
}

func (sm *StateMachine) noteStructuralStrikeLocked(n structuralStrikeNote) {
	if sm.replayingPersisted || sm.strikesDeferred == nil {
		return
	}
	*sm.strikesDeferred = append(*sm.strikesDeferred, n)
}

func emitStructuralStrikes(notes []structuralStrikeNote) {
	for _, n := range notes {
		logging.Warn("structural strike applied",
			"subsystem", "state",
			"kind", n.kind,
			"escrow_id", n.escrowID,
			"inference_id", n.inferenceID,
			"executor_slot", n.executorSlot,
			"executor_address", n.executorAddress,
			"strike_weight", n.strikeWeight,
		)
		observability.IncStructuralStrike(n.kind)
	}
}

// applyCore validates nonce, applies txs, updates nonce, and returns the state root.
// If postStateRoot is non-nil, the computed root must match; on mismatch the entire
// operation is rolled back (including nonce) and an error is returned.
func (sm *StateMachine) applyCore(nonce uint64, txs []*types.DevshardTx, postStateRoot []byte, side string) ([]byte, error) {
	root, j, err := sm.applyCoreJournaled(nonce, txs, postStateRoot, side)
	sm.publishOwedIfTouchedLocked(j)
	return root, err
}

// applyCoreJournaled is applyCore that also returns the closed journal of a
// successful apply, for callers that detach it.
func (sm *StateMachine) applyCoreJournaled(nonce uint64, txs []*types.DevshardTx, postStateRoot []byte, side string) ([]byte, *mutationJournal, error) {
	// 1. Validate nonce.
	expectedNonce := sm.state.LatestNonce + 1
	if nonce != expectedNonce {
		return nil, nil, fmt.Errorf("%w: expected %d, got %d", types.ErrInvalidNonce, expectedNonce, nonce)
	}

	// 2. Validate at most one MsgStartInference per diff, and inference_id == nonce.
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
	strikeScope := sm.pushStrikeScopeLocked()
	defer strikeScope.discard()

	if err := sm.checkLogPlaneLocked(nonce, txs); err != nil {
		return nil, nil, err
	}

	// 3. Journal every write so any error below undoes the whole diff.
	j, err := sm.beginJournalLocked()
	if err != nil {
		return nil, nil, err
	}
	defer sm.closeJournalLocked(j)

	// 4. Apply each tx.
	for _, tx := range txs {
		if err := sm.checkRaiseResolvableLocked(nonce, tx); err != nil {
			return nil, nil, err
		}
		if err := sm.applyTx(tx, nonce); err != nil {
			return nil, nil, err
		}
	}
	sm.observeHeightSyncLocked(nonce, txs)

	// 5. Charge per applied nonce only during the active phase.
	if sm.state.Phase == types.PhaseActive {
		if sm.state.Balance < sm.state.Config.FeePerNonce {
			return nil, nil, types.ErrInsufficientBalance
		}
		sm.state.Balance -= sm.state.Config.FeePerNonce
		sm.state.Fees += sm.state.Config.FeePerNonce
	}

	// 6. Update nonce.
	sm.state.LatestNonce = nonce
	sm.clearExpiredHeightSyncFlags()

	// Track FinalizeNonce: the nonce at which finalization started.
	if sm.state.Phase == types.PhaseFinalizing && sm.state.FinalizeNonce == 0 {
		sm.state.FinalizeNonce = nonce
	}

	if sm.state.Phase == types.PhaseFinalizing {
		// Auto-transition Finalizing -> Settlement on deadline only.
		deadlinePassed := sm.state.LatestNonce >= sm.state.FinalizeNonce+uint64(len(sm.state.Group))
		if deadlinePassed {
			sm.state.Phase = types.PhaseSettlement
			// Under v2 composition, settling is the natural moment to drain
			// any record still live into the sealed accumulator. This keeps
			// the settlement payload size bounded (no live records on the
			// wire) and lets the chain recompute rest_hash from sealed_acc
			// alone. See devshard/docs/inferences-pruning.md \u00a71.4.
			if err := sm.drainLiveIntoSealedAccLocked(sm.state.LatestNonce); err != nil {
				return nil, nil, fmt.Errorf("drain live into sealed_acc: %w", err)
			}
		}
	}

	// 6b. Deterministically seal inferences whose grace gates have cleared,
	// folding them into SealedAcc before the root is computed so the seal is
	// part of post_state_root. The decision reads only state (nonce + the
	// ConfirmedAt-derived state clock, with Finished requiring
	// InferenceSealGraceSeconds + ExecutionTimeout), so user, host and replay
	// all agree.
	var sealClockWin StateClockWindow
	if sm.state.Phase == types.PhaseActive && shouldAutoSealAtNonce(sm.autoSealIntervalLocked(), nonce) {
		var err error
		_, sealClockWin, err = sm.autoSealLocked(side, nonce)
		if err != nil {
			return nil, nil, fmt.Errorf("auto-seal: %w", err)
		}
	}

	// 7. Compute state root. Keep the component hashes so a mismatch can
	// report them without walking the live inference set a second time.
	parts, err := sm.rootComponentsLocked()
	if err != nil {
		return nil, nil, fmt.Errorf("compute state root: %w", err)
	}
	root := parts.root

	// 8. Verify post_state_root if present. On mismatch, roll back everything.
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
	strikeScope.commit()
	j.kept = true
	return root, j, nil
}

// LatestNonce returns the current nonce without deep-copying state.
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

// Phase returns the current session phase.
func (sm *StateMachine) Phase() types.SessionPhase {
	sm.mu.RLock()
	defer sm.mu.RUnlock()
	return sm.state.Phase
}

// Balance returns the current escrow balance.
func (sm *StateMachine) Balance() uint64 {
	sm.mu.RLock()
	defer sm.mu.RUnlock()
	return sm.state.Balance
}

// Config returns a copy of the session config (a small value type). Use this
// instead of SnapshotState().Config to avoid deep-copying the inference map.
func (sm *StateMachine) Config() types.SessionConfig {
	sm.mu.RLock()
	defer sm.mu.RUnlock()
	return sm.state.Config
}

// SnapshotState returns a deep copy of the current escrow state.
func (sm *StateMachine) SnapshotState() types.EscrowState {
	sm.mu.RLock()
	defer sm.mu.RUnlock()
	return *cloneEscrowState(sm.state)
}

// SnapshotStateNoInferences returns a deep copy of the escrow state with the
// (potentially large) inference map omitted. All other fields, including the
// small per-slot maps, are copied. Use it for summary/state endpoints that do
// not render individual inference records, avoiding the cost of copying up to
// tens of thousands of them.
func (sm *StateMachine) SnapshotStateNoInferences() types.EscrowState {
	sm.mu.RLock()
	defer sm.mu.RUnlock()
	return snapshotNoInferencesLocked(sm.state)
}

// SnapshotWithInference copies the escrow summary and one inference record
// under the same lock. The returned state has a nil inference map.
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
	// Shallow struct copy; SealedAcc ([]byte) is shared deliberately: it is
	// only ever replaced wholesale (append to a nil slice), never mutated in
	// place, so readers of the snapshot see a stable value.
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

// HostStatsFor returns one slot's tallies. Use it instead of
// SnapshotStateNoInferences, which copies every slot plus the group and warm-key
// maps, when a caller needs a single slot on a hot path.
func (sm *StateMachine) HostStatsFor(slot uint32) (types.HostStats, bool) {
	sm.mu.RLock()
	defer sm.mu.RUnlock()
	stats, ok := sm.state.HostStats[slot]
	if !ok || stats == nil {
		return types.HostStats{}, false
	}
	return *stats, true
}

// ExportState returns a deep-copied pointer form used by recovery snapshots.
func (sm *StateMachine) ExportState() *types.EscrowState {
	sm.mu.RLock()
	defer sm.mu.RUnlock()
	return cloneEscrowState(sm.state)
}

// RestoreState replaces the current escrow state with a deep copy from storage.
// The height-sync floor is rebuilt from the journal, or from a snapshot blob
// supplied via RestoreStateWithFloor when the journal cannot be replayed.
func (sm *StateMachine) RestoreState(state *types.EscrowState) error {
	return sm.RestoreStateWithFloor(state, nil)
}

// RestoreStateWithFloor is RestoreState with an optional snapshot floor.
// The journal is preferred so the turn tracker is reconstructed. That read
// is paged. A non-nil floor is installed when the read fails, which is the
// restore hole that previously served an empty index and skipped L0. If
// LatestNonce > 0 and neither source can reconstruct the fold, restore fails
// rather than splitting the escrow.
//
// The fold runs on a private copy without sm.mu. The state, tracker, and
// floor are swapped in together under the lock, so readers see the previous
// state until the restore is complete.
func (sm *StateMachine) RestoreStateWithFloor(state *types.EscrowState, floor *heightsync.FloorIndex) error {
	if state == nil {
		return nil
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

	// Deep copy Group.
	s.Group = make([]types.SlotAssignment, len(src.Group))
	copy(s.Group, src.Group)

	// Deep copy HostStats.
	s.HostStats = make(map[uint32]*types.HostStats, len(src.HostStats))
	for k, v := range src.HostStats {
		cp := *v
		s.HostStats[k] = &cp
	}

	// Deep copy WarmKeys.
	s.WarmKeys = make(map[uint32]string, len(src.WarmKeys))
	maps.Copy(s.WarmKeys, src.WarmKeys)

	// Deep copy Inferences.
	s.Inferences = copyInferences(src.Inferences)

	if len(src.SealedAcc) > 0 {
		s.SealedAcc = append([]byte(nil), src.SealedAcc...)
	}

	return &s
}

// SnapshotInferences returns a deep copy of just the inference map. Use it for
// endpoints that render the full inference list without paying to copy the
// rest of the escrow state.
func (sm *StateMachine) SnapshotInferences() map[uint64]*types.InferenceRecord {
	sm.mu.RLock()
	defer sm.mu.RUnlock()
	return copyInferences(sm.state.Inferences)
}

// Inference returns a deep copy of a single inference record. Use it on the
// inference hot path instead of SnapshotState, which clones every record.
func (sm *StateMachine) Inference(id uint64) (*types.InferenceRecord, bool) {
	sm.mu.RLock()
	defer sm.mu.RUnlock()
	rec, ok := sm.state.Inferences[id]
	if !ok || rec == nil {
		return nil, false
	}
	return copyInferenceRecord(rec), true
}

// InferenceExecutorSlot returns the executor slot of a live inference record.
// Unlike Inference it does not deep-copy the record, so it is cheap enough for
// per-response admission checks.
func (sm *StateMachine) InferenceExecutorSlot(id uint64) (uint32, bool) {
	sm.mu.RLock()
	defer sm.mu.RUnlock()
	rec, ok := sm.state.Inferences[id]
	if !ok || rec == nil {
		return 0, false
	}
	return rec.ExecutorSlot, true
}

// InferenceStatusCounts returns the total number of inferences and a per-status
// breakdown, computed under the read lock without deep-copying any records.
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

// isInferenceEvictedFromLive reports whether id is known but no longer in the
// live RAM map (sealed into SealedAcc; may still be in sealedNonces).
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

// ComputeStateRoot returns the current state root without modifying state.
func (sm *StateMachine) ComputeStateRoot() ([]byte, error) {
	sm.mu.RLock()
	defer sm.mu.RUnlock()
	return sm.computeStateRootLocked()
}

// WarmKeys returns the current warm key bindings (shallow copy).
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

// IsWarmKeyAddress returns true if addr is a known warm key for any slot.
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
		return sm.applyTimeout(inner.TimeoutInference, diffNonce)
	case *types.DevshardTx_ErrorMiss:
		return sm.applyErrorMiss(inner.ErrorMiss)
	case *types.DevshardTx_SignedError:
		return sm.applySignedError(inner.SignedError)
	case *types.DevshardTx_EmptyChunk:
		return sm.applyEmptyChunk(inner.EmptyChunk)
	case *types.DevshardTx_SignedCount:
		return sm.applySignedCount(inner.SignedCount)
	case *types.DevshardTx_FalseEnd:
		return sm.applyFalseEnd(inner.FalseEnd)
	case *types.DevshardTx_TokenCount:
		return sm.applyTokenCount(inner.TokenCount)
	case *types.DevshardTx_ContextLimit:
		return sm.applyContextLimit(inner.ContextLimit)
	case *types.DevshardTx_EmptyResponse:
		return sm.applyEmptyResponse(inner.EmptyResponse)
	case *types.DevshardTx_PayValidation:
		return sm.applyPayValidation(inner.PayValidation)
	case *types.DevshardTx_Challenge:
		return sm.applyChallenge(inner.Challenge)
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

func (sm *StateMachine) applyStartInference(msg *types.MsgStartInference, diffNonce uint64) error {
	if sm.state.Phase != types.PhaseActive {
		return types.ErrSessionFinalizing
	}

	if v := strings.TrimSpace(msg.GetProtocolVersion()); v != "" && v != sm.state.StateRootAndProtocolVersion {
		return fmt.Errorf("%w: start %s session %s", types.ErrProtocolVersionMismatch, v, sm.state.StateRootAndProtocolVersion)
	}

	// A sub-floor reservation is refused by the executor's payload check, so the inference would sit
	// pending until seal. Rejecting here keeps it out of state and off the balance.
	if !sm.replayingPersisted && msg.MaxTokens < MinReservationTokens {
		return fmt.Errorf("%w: max_tokens %d, floor %d", types.ErrMaxTokensBelowFloor, msg.MaxTokens, MinReservationTokens)
	}

	// Duplicate inference ID guard.
	if sm.isDuplicateInferenceID(msg.InferenceId) {
		return types.ErrDuplicateInferenceID
	}

	anchor, err := sm.checkFloorStampLocked("start", diffNonce, msg.ObservedHeight, msg.ObservedBlockHash)
	if err != nil {
		return err
	}
	startedAtMs, err := sm.floorTimeMsLocked(anchor)
	if err != nil {
		return err
	}

	// Executor slot: group[inference_id % len(group)].SlotID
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
		StartedAtHeight:    anchor.Height,
		StartedAtBlockHash: append([]byte(nil), anchor.Hash...),
		StartedAtTimeMs:    startedAtMs,
	}

	sm.putInferenceLocked(msg.InferenceId, rec)
	if err := sm.updateCommittedEntryLocked(msg.InferenceId, rec); err != nil {
		return err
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
	anchor, err := sm.floorPointLocked(diffNonce)
	if err != nil {
		return err
	}
	if err := sm.checkReceiptLocked(rec, msg, sm.hostSignerAllowedLocked); err != nil {
		return err
	}
	confirmedAtMs, err := sm.floorTimeMsLocked(anchor)
	if err != nil {
		return err
	}

	rec.Status = types.StatusStarted
	rec.ConfirmedAtHeight = anchor.Height
	rec.ConfirmedAtTimeMs = confirmedAtMs
	logging.Debug("inference pending -> started", "subsystem", "state",
		"inference_id", msg.InferenceId,
		"executor_slot", rec.ExecutorSlot,
		"confirmed_at_height", anchor.Height,
	)
	return sm.updateCommittedEntryLocked(msg.InferenceId, rec)
}

// checkReceiptLocked verifies msg.ExecutorSig over the receipt that rec and
// msg describe, and asks allowed whether the recovered key may act for the
// executor slot. Caller holds sm.mu.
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
	if err := refuseCancelled(rec); err != nil {
		return err
	}
	if rec.Status != types.StatusStarted {
		return fmt.Errorf("%w: expected started, got %d", types.ErrInvalidTransition, rec.Status)
	}
	actualCost, err := sm.checkFinishLocked(rec, msg, sm.hostSignerAllowedLocked)
	if err != nil {
		return err
	}

	// Release surplus.
	surplus := rec.ReservedCost - actualCost
	sm.state.Balance += surplus

	rec.Status = types.StatusFinished
	rec.ResponseHash = msg.ResponseHash
	rec.ServedHash = msg.ServedHash
	rec.InputTokens = msg.InputTokens
	rec.OutputTokens = msg.OutputTokens
	rec.ActualCost = actualCost

	// Update host stats.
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

// checkFinishLocked runs applyFinishInference's checks of msg against the
// started record rec, with allowed deciding whether the recovered proposer may
// act for the executor slot. It returns the cost to charge, capped at the
// reservation. Caller holds sm.mu.
func (sm *StateMachine) checkFinishLocked(rec *types.InferenceRecord, msg *types.MsgFinishInference, allowed func(uint32, string) bool) (uint64, error) {
	if msg.ExecutorSlot != rec.ExecutorSlot {
		return 0, fmt.Errorf("%w: expected %d, got %d", types.ErrWrongExecutorSlot, rec.ExecutorSlot, msg.ExecutorSlot)
	}
	if len(msg.ResponseHash) != sha256.Size || len(msg.ServedHash) != sha256.Size {
		return 0, fmt.Errorf("%w: response %d bytes, served %d bytes", types.ErrInvalidFinishHash, len(msg.ResponseHash), len(msg.ServedHash))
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
	// Cross-session replay protection.
	if msg.EscrowId != sm.state.EscrowID {
		return 0, fmt.Errorf("%w: expected %s, got %s", types.ErrEscrowIDMismatch, sm.state.EscrowID, msg.EscrowId)
	}
	actualCost, err := tokenCost(msg.InputTokens, msg.OutputTokens, sm.state.Config.TokenPrice)
	if err != nil {
		return 0, err
	}
	return min(actualCost, rec.ReservedCost), nil
}

func (sm *StateMachine) applyValidation(msg *types.MsgValidation) error {
	rec, ok := sm.inferenceForWriteLocked(msg.InferenceId)
	if !ok {
		if sealNonce, sealed := sm.sealedNonces[msg.InferenceId]; sealed && sealNonce > 0 {
			return fmt.Errorf("%w: inference %d", types.ErrInferenceSealed, msg.InferenceId)
		}
		return fmt.Errorf("%w: inference %d", types.ErrInferenceNotFound, msg.InferenceId)
	}

	// Common pre-checks.
	if _, ok := sm.slotToAddress[msg.ValidatorSlot]; !ok {
		return fmt.Errorf("%w: slot %d", types.ErrSlotNotInGroup, msg.ValidatorSlot)
	}
	if msg.ValidatorSlot == rec.ExecutorSlot || sm.slotToAddress[msg.ValidatorSlot] == sm.slotToAddress[rec.ExecutorSlot] {
		return types.ErrSelfValidation
	}

	// Idempotent: duplicate validation from same address is always a no-op.
	if found, _ := sm.addressHasValidated(rec, msg.ValidatorSlot); found {
		return nil
	}

	if err := refuseCancelled(rec); err != nil {
		return err
	}
	// Status gate.
	switch rec.Status {
	case types.StatusFinished, types.StatusChallenged, types.StatusValidated, types.StatusInvalidated:
		// OK
	default:
		return fmt.Errorf("%w: expected finished or later, got %d", types.ErrInvalidTransition, rec.Status)
	}

	// Reject cross-session messages before resolving a proposer warm key.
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
		// Phase A: only the emitting slot is set here (applyValidationVote
		// sets every slot of the address). Consumers use "any slot of this
		// address" so the asymmetry is benign.
		rec.ValidatedBy.Set(msg.ValidatorSlot)
		if msg.Valid {
			rec.VotesValid += weight
			sm.hostStatsForWriteLocked(rec.ExecutorSlot).Validated++
			sm.payValidationCleanPassLocked(rec, msg.ValidatorSlot)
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
			// Obs row is not part of post_state_root; a storage blip must not fail
			// the tx (ApplyLocalBestEffort would drop it but keep the mutation).
			// Recovery rebuilds obs from the diff journal; see autoSealLocked.
			sm.persistLiveInferenceObsBestEffortLocked(msg.InferenceId, rec)
			logging.Debug("inference finished -> challenged", "subsystem", "state",
				"inference_id", msg.InferenceId,
				"validator_slot", msg.ValidatorSlot,
			)
		}
	case types.StatusChallenged:
		// A concurrent Phase-A MsgValidation that lands after the challenge
		// opened must still count toward VoteThreshold. Recording ValidatedBy
		// without weight permanently burns a Phase-B voter and can leave the
		// inference stuck at Challenged when threshold is 1.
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
		// Already resolved: record participation only.
		rec.ValidatedBy.Set(msg.ValidatorSlot)
	}

	return sm.updateCommittedEntryLocked(msg.InferenceId, rec)
}

// resolveChallengeTalliesLocked applies VoteThreshold to a Challenged record
// after VotesValid / VotesInvalid changed. Caller holds sm.mu.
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
		sm.payValidationSplitLocked(rec)
		sm.persistLiveInferenceObsBestEffortLocked(inferenceID, rec)
		logging.Debug("inference challenged -> invalidated", "subsystem", "state",
			"inference_id", inferenceID,
			"votes_valid", rec.VotesValid,
			"votes_invalid", rec.VotesInvalid,
		)
	} else if rec.VotesValid > threshold {
		rec.Status = types.StatusValidated
		sm.hostStatsForWriteLocked(rec.ExecutorSlot).Validated++
		sm.payValidationSplitLocked(rec)
		sm.persistLiveInferenceObsBestEffortLocked(inferenceID, rec)
		logging.Debug("inference challenged -> validated", "subsystem", "state",
			"inference_id", inferenceID,
			"votes_valid", rec.VotesValid,
			"votes_invalid", rec.VotesInvalid,
		)
	}
}

// addressHasValidated checks if the address owning slotID has any slot bit set in ValidatedBy.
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

	if err := refuseCancelled(rec); err != nil {
		return err
	}
	// Skip already-resolved challenge votes (allows safe vote batching).
	if rec.Status == types.StatusValidated || rec.Status == types.StatusInvalidated {
		return nil
	}

	if rec.Status != types.StatusChallenged {
		return fmt.Errorf("%w: expected challenged, got %d", types.ErrInvalidTransition, rec.Status)
	}

	// Dedup: check ValidatedBy (unified bitmap for validators + voters).
	voterAddr := sm.slotToAddress[msg.VoterSlot]
	if found, existingSlot := sm.addressHasValidated(rec, msg.VoterSlot); found {
		return fmt.Errorf("%w: slot %d (address %s already participated via slot %d)",
			types.ErrDuplicateVote, msg.VoterSlot, voterAddr, existingSlot)
	}

	// Reject cross-session messages before resolving a voter warm key.
	if msg.EscrowId != sm.state.EscrowID {
		return fmt.Errorf("%w: expected %s, got %s", types.ErrEscrowIDMismatch, sm.state.EscrowID, msg.EscrowId)
	}

	clonedVV := proto.Clone(msg).(*types.MsgValidationVote)
	clonedVV.ProposerSig = nil
	if err := sm.verifyProposerSig(clonedVV, msg.ProposerSig, sm.slotToAddress[msg.VoterSlot], msg.VoterSlot); err != nil {
		return err
	}

	// Mark ALL slots owned by this address in ValidatedBy (unified bitmap).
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

// talliedSig is one signature in a weight tally. count is false when the
// signature is checked and adds no weight, as with Accept == false.
type talliedSig struct {
	slot  uint32
	sig   []byte
	count bool
}

// sigTally is one pass of weightOfSigsLocked. prepare runs first for each
// signature, so a challenge can require STRIKE before the group check.
// preimage runs after the slot, duplicate, and executor checks. executor is
// refused only when rejectExecutor is set. noun is "vote" or "grade".
type sigTally struct {
	sigs           []talliedSig
	prepare        func(i int) error
	preimage       func(i int) ([]byte, error)
	rejectExecutor bool
	executor       string
	noun           string
}

// weightOfSigsLocked verifies one signature per address and returns the
// slot-weighted sum of the entries with count set. Caller holds sm.mu.
// The caller compares the weight with VoteThreshold and applies its own effect.
func (sm *StateMachine) sigCountAllowedLocked(n int) error {
	slots := len(sm.slotToAddress)
	if n > slots {
		return fmt.Errorf("%w: %d signatures, %d slots", types.ErrTooManySignatures, n, slots)
	}
	return nil
}

func (sm *StateMachine) weightOfSigsLocked(t sigTally) (uint32, error) {
	if err := sm.sigCountAllowedLocked(len(t.sigs)); err != nil {
		return 0, err
	}
	seen := make(map[string]bool, len(t.sigs))
	var weight uint32
	for i, sig := range t.sigs {
		if t.prepare != nil {
			if err := t.prepare(i); err != nil {
				return 0, err
			}
		}
		addr, ok := sm.slotToAddress[sig.slot]
		if !ok {
			return 0, fmt.Errorf("%w: slot %d", types.ErrSlotNotInGroup, sig.slot)
		}
		if seen[addr] {
			return 0, fmt.Errorf("%w: slot %d", types.ErrDuplicateVote, sig.slot)
		}
		seen[addr] = true
		if t.rejectExecutor && addr == t.executor {
			return 0, types.ErrSelfValidation
		}
		data, err := t.preimage(i)
		if err != nil {
			return 0, err
		}
		recovered, err := sm.verifier.RecoverAddress(data, sig.sig)
		if err != nil {
			return 0, fmt.Errorf("%w: %s from slot %d: %v", types.ErrInvalidVoteSig, t.noun, sig.slot, err)
		}
		if !sm.hostSignerAllowedLocked(sig.slot, recovered) {
			return 0, fmt.Errorf("%w: %s from slot %d: expected %s, got %s",
				types.ErrInvalidVoteSig, t.noun, sig.slot, addr, recovered)
		}
		if sig.count {
			weight += sm.addressToSlotCount[addr]
		}
	}
	return weight, nil
}

func (sm *StateMachine) applyTimeout(msg *types.MsgTimeoutInference, diffNonce uint64) error {
	rec, ok := sm.inferenceForWriteLocked(msg.InferenceId)
	if !ok {
		if sm.isInferenceEvictedFromLive(msg.InferenceId) {
			return fmt.Errorf("%w: inference %d is sealed", types.ErrInvalidTransition, msg.InferenceId)
		}
		return fmt.Errorf("%w: inference %d", types.ErrInferenceNotFound, msg.InferenceId)
	}

	if err := refuseCancelled(rec); err != nil {
		return err
	}
	if err := sm.checkTimeoutDueLocked(rec, msg.Reason, diffNonce); err != nil {
		return err
	}

	if err := sm.sigCountAllowedLocked(len(msg.Votes)); err != nil {
		return err
	}
	sigs := make([]talliedSig, len(msg.Votes))
	for i, vote := range msg.Votes {
		sigs[i] = talliedSig{slot: vote.VoterSlot, sig: vote.Signature, count: vote.Accept}
	}
	// One signature from a multi-slot validator counts for all its slots.
	// A vote with Accept false is checked and adds no weight.
	acceptCount, err := sm.weightOfSigsLocked(sigTally{
		sigs: sigs,
		preimage: func(i int) ([]byte, error) {
			vote := msg.Votes[i]
			data, err := types.CanonicalSignedBytes(&types.TimeoutVoteContent{
				EscrowId:    sm.state.EscrowID,
				InferenceId: msg.InferenceId,
				Reason:      msg.Reason,
				Accept:      vote.Accept,
			})
			if err != nil {
				return nil, fmt.Errorf("marshal timeout vote: %w", err)
			}
			return data, nil
		},
		noun: "vote",
	})
	if err != nil {
		return err
	}

	// VoteThreshold is frozen in state.Config at session creation (see VoteThreshold()).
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

// applyChallenge cancels an inference from strike votes. EMPTY_CHUNK,
// SIGNED_COUNT_MISMATCH, TOKEN_COUNT, and CONTEXT_LIMIT are proved in the
// diff and refused. UNSPECIFIED and VALIDATION are refused; validation stays
// on MsgValidation.
// Accepts Started (Finish withheld — C10) or Finished. Soft / NONE votes are
// refused; nothing is recorded below threshold so the gateway may retry.
// There is no in-process protocol-name gate: the binary that contains
// MsgChallenge only applies sessions bound to that protocol name.
func (sm *StateMachine) applyChallenge(msg *types.MsgChallenge) error {
	switch msg.GetKind() {
	case types.ChallengeKind_CHALLENGE_KIND_EMPTY_CHUNK,
		types.ChallengeKind_CHALLENGE_KIND_SIGNED_COUNT_MISMATCH,
		types.ChallengeKind_CHALLENGE_KIND_TOKEN_COUNT,
		types.ChallengeKind_CHALLENGE_KIND_CONTEXT_LIMIT:
		return fmt.Errorf("%w: %s is proved in the diff", types.ErrUnsupportedChallengeKind, msg.GetKind())
	}
	if !types.StructuralChallengeKind(msg.GetKind()) {
		return fmt.Errorf("%w: %s", types.ErrUnsupportedChallengeKind, msg.GetKind())
	}
	rec, ok := sm.inferenceForWriteLocked(msg.InferenceId)
	if !ok {
		if sm.isInferenceEvictedFromLive(msg.InferenceId) {
			return fmt.Errorf("%w: inference %d is sealed", types.ErrInvalidTransition, msg.InferenceId)
		}
		return fmt.Errorf("%w: inference %d", types.ErrInferenceNotFound, msg.InferenceId)
	}
	if err := refuseCancelled(rec); err != nil {
		return err
	}
	switch rec.Status {
	case types.StatusStarted, types.StatusFinished:
		// ok — Started when Finish was withheld; Finished for legacy / already applied
	case types.StatusValidated, types.StatusChallenged, types.StatusInvalidated:
		return fmt.Errorf("%w: challenge refuses status %d", types.ErrInvalidTransition, rec.Status)
	default:
		return fmt.Errorf("%w: challenge requires started or finished, got %d", types.ErrInvalidTransition, rec.Status)
	}

	if err := sm.sigCountAllowedLocked(len(msg.Votes)); err != nil {
		return err
	}
	sigs := make([]talliedSig, len(msg.Votes))
	for i, vote := range msg.Votes {
		sigs[i] = talliedSig{slot: vote.VoterSlot, sig: vote.Signature, count: true}
	}
	strikeWeight, err := sm.weightOfSigsLocked(sigTally{
		sigs: sigs,
		prepare: func(i int) error {
			if msg.Votes[i].Fault != types.ChallengeFault_CHALLENGE_FAULT_STRIKE {
				return fmt.Errorf("%w: challenge vote fault must be STRIKE, got %v", types.ErrInvalidVoteSig, msg.Votes[i].Fault)
			}
			return nil
		},
		preimage: func(i int) ([]byte, error) {
			data, err := types.CanonicalSignedBytes(&types.ChallengeVoteContent{
				EscrowId:     sm.state.EscrowID,
				InferenceId:  msg.InferenceId,
				Kind:         msg.Kind,
				Fault:        msg.Votes[i].Fault,
				ResponseHash: rec.ResponseHash,
			})
			if err != nil {
				return nil, fmt.Errorf("marshal challenge vote: %w", err)
			}
			return data, nil
		},
		rejectExecutor: true,
		executor:       sm.slotToAddress[rec.ExecutorSlot],
		noun:           "vote",
	})
	if err != nil {
		return err
	}

	threshold := sm.state.Config.VoteThreshold
	if strikeWeight <= threshold {
		return fmt.Errorf("%w: need >%d strike votes, got %d", types.ErrInsufficientVotes, threshold, strikeWeight)
	}

	if err := sm.cancelFromProofLocked(rec, msg.InferenceId, types.StructuralStrikeKindLabel(msg.Kind)); err != nil {
		return err
	}

	sm.noteStructuralStrikeLocked(structuralStrikeNote{
		kind:            types.StructuralStrikeKindLabel(msg.Kind),
		escrowID:        sm.state.EscrowID,
		inferenceID:     msg.InferenceId,
		executorSlot:    rec.ExecutorSlot,
		executorAddress: sm.slotToAddress[rec.ExecutorSlot],
		strikeWeight:    strikeWeight,
	})

	return sm.updateCommittedEntryLocked(msg.InferenceId, rec)
}

func (sm *StateMachine) applyContextLimit(msg *types.MsgContextLimit) error {
	return sm.applyCancelProof(msg.GetInferenceId(), "context_limit", func(rec *types.InferenceRecord) error {
		if msg.GetEscrowId() != sm.state.EscrowID {
			return fmt.Errorf("%w: expected %s, got %s", types.ErrEscrowIDMismatch, sm.state.EscrowID, msg.GetEscrowId())
		}
		if rec.Status != types.StatusFinished {
			return fmt.Errorf("%w: context limit requires finished, got %d", types.ErrInvalidTransition, rec.Status)
		}
		if !bytes.Equal(msg.GetPromptHash(), rec.PromptHash) {
			return fmt.Errorf("context limit prompt hash does not match")
		}
		if msg.GetMaxTokens() != rec.MaxTokens {
			return fmt.Errorf("context limit max_tokens does not match")
		}
		fault, err := ContextLimitFault(msg.GetBranch(), msg.GetRendered(), rec.InputTokens, rec.MaxTokens, msg.GetMaxModelLen(), rec.Model)
		if err != nil {
			return err
		}
		if fault != types.ChallengeFault_CHALLENGE_FAULT_STRIKE {
			return fmt.Errorf("context limit tuple is not a strike")
		}
		return sm.verifyContextLimitSigs(msg, rec)
	})
}

func (sm *StateMachine) applyEmptyResponse(msg *types.MsgEmptyResponse) error {
	return sm.applyCancelProof(msg.GetInferenceId(), "empty_response", func(rec *types.InferenceRecord) error {
		if msg.GetEscrowId() != sm.state.EscrowID {
			return fmt.Errorf("%w: expected %s, got %s", types.ErrEscrowIDMismatch, sm.state.EscrowID, msg.GetEscrowId())
		}
		if len(msg.GetPayload()) > types.MaxRequestEvidenceBytes {
			return fmt.Errorf("empty response exceeds %d bytes", types.MaxRequestEvidenceBytes)
		}
		sum := sha256.Sum256(msg.GetPayload())
		if !bytes.Equal(sum[:], rec.ResponseHash) {
			return fmt.Errorf("empty response hash does not match")
		}
		if !ResponseHasNoTokens(msg.GetPayload()) {
			return fmt.Errorf("empty response has content tokens")
		}
		return nil
	})
}

func (sm *StateMachine) verifyContextLimitSigs(msg *types.MsgContextLimit, rec *types.InferenceRecord) error {
	content := &types.ContextLimitGradeContent{
		EscrowId:    msg.GetEscrowId(),
		InferenceId: msg.GetInferenceId(),
		Branch:      msg.GetBranch(),
		Rendered:    msg.GetRendered(),
		MaxModelLen: msg.GetMaxModelLen(),
		MaxTokens:   msg.GetMaxTokens(),
		PromptHash:  append([]byte(nil), msg.GetPromptHash()...),
	}
	data, err := types.CanonicalSignedBytes(content)
	if err != nil {
		return fmt.Errorf("marshal context limit grade: %w", err)
	}
	if err := sm.sigCountAllowedLocked(len(msg.GetSigs())); err != nil {
		return err
	}
	sigs := make([]talliedSig, len(msg.GetSigs()))
	for i, sig := range msg.GetSigs() {
		sigs[i] = talliedSig{slot: sig.GetVoterSlot(), sig: sig.GetSignature(), count: true}
	}
	weight, err := sm.weightOfSigsLocked(sigTally{
		sigs: sigs,
		preimage: func(int) ([]byte, error) {
			return data, nil
		},
		rejectExecutor: true,
		executor:       sm.slotToAddress[rec.ExecutorSlot],
		noun:           "grade",
	})
	if err != nil {
		return err
	}
	threshold := sm.state.Config.VoteThreshold
	if weight <= threshold {
		return fmt.Errorf("%w: need >%d grade signatures, got %d", types.ErrInsufficientVotes, threshold, weight)
	}
	return nil
}

func (sm *StateMachine) applyErrorMiss(msg *types.MsgErrorMiss) error {
	rec, ok := sm.inferenceForWriteLocked(msg.InferenceId)
	if !ok {
		if sm.isInferenceEvictedFromLive(msg.InferenceId) {
			return fmt.Errorf("%w: inference %d is sealed", types.ErrInvalidTransition, msg.InferenceId)
		}
		return fmt.Errorf("%w: inference %d", types.ErrInferenceNotFound, msg.InferenceId)
	}
	if err := refuseCancelled(rec); err != nil {
		return err
	}
	if rec.Status != types.StatusFinished {
		return fmt.Errorf("%w: error-miss requires finished, got %d", types.ErrInvalidTransition, rec.Status)
	}

	if err := sm.sigCountAllowedLocked(len(msg.Votes)); err != nil {
		return err
	}
	sigs := make([]talliedSig, len(msg.Votes))
	for i, vote := range msg.Votes {
		sigs[i] = talliedSig{slot: vote.VoterSlot, sig: vote.Signature, count: vote.Accept}
	}
	acceptCount, err := sm.weightOfSigsLocked(sigTally{
		sigs: sigs,
		preimage: func(i int) ([]byte, error) {
			vote := msg.Votes[i]
			data, err := types.CanonicalSignedBytes(&types.ErrorMissVoteContent{
				EscrowId:     sm.state.EscrowID,
				InferenceId:  msg.InferenceId,
				Accept:       vote.Accept,
				ResponseHash: rec.ResponseHash,
			})
			if err != nil {
				return nil, fmt.Errorf("marshal error-miss vote: %w", err)
			}
			return data, nil
		},
		noun: "vote",
	})
	if err != nil {
		return err
	}

	threshold := sm.state.Config.VoteThreshold
	if acceptCount <= threshold {
		return fmt.Errorf("%w: need >%d accept votes, got %d", types.ErrInsufficientVotes, threshold, acceptCount)
	}

	if err := sm.missFinishedLocked(rec, msg.InferenceId, "error_miss"); err != nil {
		return err
	}
	return sm.updateCommittedEntryLocked(msg.InferenceId, rec)
}

func (sm *StateMachine) applySignedError(msg *types.MsgSignedError) error {
	rec, ok := sm.inferenceForWriteLocked(msg.GetInferenceId())
	if !ok {
		if sm.isInferenceEvictedFromLive(msg.GetInferenceId()) {
			return fmt.Errorf("%w: inference %d is sealed", types.ErrInvalidTransition, msg.GetInferenceId())
		}
		return fmt.Errorf("%w: inference %d", types.ErrInferenceNotFound, msg.GetInferenceId())
	}
	if err := refuseCancelled(rec); err != nil {
		return err
	}
	if rec.Status != types.StatusFinished {
		return fmt.Errorf("%w: signed error requires finished, got %d", types.ErrInvalidTransition, rec.Status)
	}
	span := msg.GetSpan()
	if len(msg.GetEvent()) > types.MaxSignedErrorProofBytes || len(msg.GetResponse()) > types.MaxSignedErrorProofBytes {
		return ErrSignedErrorOversize
	}
	if span.GetCur().GetInferenceId() != msg.GetInferenceId() {
		return fmt.Errorf("signed error frame inference does not match")
	}
	if !bytes.Equal(msg.GetEvent(), span.GetSpanBytes()) {
		return fmt.Errorf("signed error event does not match the span")
	}
	allowed := func(addr string) bool {
		return sm.hostSignerAllowedLocked(rec.ExecutorSlot, addr)
	}
	if err := CheckSignedError(sm.state.EscrowID, rec.PromptHash, rec.ResponseHash, rec.ServedHash, span, msg.GetResponse(), allowed); err != nil {
		return err
	}
	if SpanIsContextLength(span.GetSpanBytes()) {
		return fmt.Errorf("context length is proved by the render check")
	}
	if err := sm.failFinishedLocked(rec, msg.GetInferenceId(), "signed_error"); err != nil {
		return err
	}
	return sm.updateCommittedEntryLocked(msg.GetInferenceId(), rec)
}

func (sm *StateMachine) applyEmptyChunk(msg *types.MsgEmptyChunk) error {
	return sm.applyCancelProof(msg.GetInferenceId(), types.StructuralStrikeKindLabel(types.ChallengeKind_CHALLENGE_KIND_EMPTY_CHUNK), func(rec *types.InferenceRecord) error {
		span := msg.GetSpan()
		if err := sm.requireProofEscrow(msg.GetEscrowId(), span); err != nil {
			return err
		}
		if len(span.GetSpanBytes()) > types.RevealedChunkCap(sm.state.Config.ChatFrameJoin) {
			return fmt.Errorf("empty chunk exceeds the chunk cap")
		}
		if cur := span.GetCur(); cur.GetInferenceId() != msg.GetInferenceId() {
			return fmt.Errorf("empty chunk span inference does not match")
		}
		allowed := func(addr string) bool {
			return sm.hostSignerAllowedLocked(rec.ExecutorSlot, addr)
		}
		fault, err := EmptyChunkFault(span, rec.PromptHash, sm.state.Config.ChatFrameJoin, allowed)
		if err != nil {
			return err
		}
		if fault != types.ChallengeFault_CHALLENGE_FAULT_STRIKE {
			return fmt.Errorf("empty chunk span is not a strike")
		}
		return nil
	})
}

func (sm *StateMachine) applySignedCount(msg *types.MsgSignedCount) error {
	return sm.applyCancelProof(msg.GetInferenceId(), "signed_count", func(rec *types.InferenceRecord) error {
		span := msg.GetSpan()
		if err := sm.requireProofEscrow(msg.GetEscrowId(), span); err != nil {
			return err
		}
		budget := types.SpanEvidenceBudget(sm.state.Config.ChatFrameJoin, sm.state.Config.ChatFrameSignEvery)
		if len(span.GetSpanBytes()) > budget {
			return fmt.Errorf("signed count exceeds the evidence budget")
		}
		if cur := span.GetCur(); cur.GetInferenceId() != msg.GetInferenceId() {
			return fmt.Errorf("signed count span inference does not match")
		}
		allowed := func(addr string) bool {
			return sm.hostSignerAllowedLocked(rec.ExecutorSlot, addr)
		}
		fault, err := SignedCountFault(span, rec.PromptHash, budget, allowed)
		if err != nil {
			return err
		}
		if fault != types.ChallengeFault_CHALLENGE_FAULT_STRIKE {
			return fmt.Errorf("signed count span is not a strike")
		}
		return nil
	})
}

func (sm *StateMachine) applyTokenCount(msg *types.MsgTokenCount) error {
	return sm.applyCancelProof(msg.GetInferenceId(), "token_count", func(rec *types.InferenceRecord) error {
		frame := msg.GetFrame()
		if msg.GetEscrowId() != sm.state.EscrowID {
			return fmt.Errorf("%w: expected %s, got %s", types.ErrEscrowIDMismatch, sm.state.EscrowID, msg.GetEscrowId())
		}
		if frame.GetEscrowId() != sm.state.EscrowID {
			return fmt.Errorf("%w: expected %s, got %s", types.ErrEscrowIDMismatch, sm.state.EscrowID, frame.GetEscrowId())
		}
		if rec.Status != types.StatusFinished {
			return fmt.Errorf("%w: token count requires finished, got %d", types.ErrInvalidTransition, rec.Status)
		}
		if frame.GetInferenceId() != msg.GetInferenceId() {
			return fmt.Errorf("token count frame inference does not match")
		}
		allowed := func(addr string) bool {
			return sm.hostSignerAllowedLocked(rec.ExecutorSlot, addr)
		}
		fault, err := TokenCountFault(rec.OutputTokens, frame, sm.state.EscrowID, msg.GetInferenceId(), allowed, nil)
		if err != nil {
			return err
		}
		if fault != types.ChallengeFault_CHALLENGE_FAULT_STRIKE {
			return fmt.Errorf("token count frame is not a strike")
		}
		return nil
	})
}

func (sm *StateMachine) applyFalseEnd(msg *types.MsgFalseEnd) error {
	return sm.applyCancelProof(msg.GetInferenceId(), "false_end", func(rec *types.InferenceRecord) error {
		span := msg.GetSpan()
		if err := sm.requireProofEscrow(msg.GetEscrowId(), span); err != nil {
			return err
		}
		budget := types.SpanEvidenceBudget(sm.state.Config.ChatFrameJoin, sm.state.Config.ChatFrameSignEvery)
		if len(span.GetSpanBytes()) > budget {
			return fmt.Errorf("false end exceeds the evidence budget")
		}
		if cur := span.GetCur(); cur.GetInferenceId() != msg.GetInferenceId() {
			return fmt.Errorf("false end span inference does not match")
		}
		allowed := func(addr string) bool {
			return sm.hostSignerAllowedLocked(rec.ExecutorSlot, addr)
		}
		fault, err := FalseEndFault(span, rec.PromptHash, budget, allowed)
		if err != nil {
			return err
		}
		if fault != types.ChallengeFault_CHALLENGE_FAULT_STRIKE {
			return fmt.Errorf("false end span is not a strike")
		}
		return nil
	})
}

// requireProofEscrow binds a cancel proof to this session. The message escrow
// and the signed frame's escrow both have to be the session escrow. A span
// signed for another escrow still verifies on its own, because the chunk
// hash chain is seeded from the frame.
func (sm *StateMachine) requireProofEscrow(msgEscrow string, span *types.ChatFrameSpanEvidence) error {
	if msgEscrow != sm.state.EscrowID {
		return fmt.Errorf("%w: expected %s, got %s", types.ErrEscrowIDMismatch, sm.state.EscrowID, msgEscrow)
	}
	if cur := span.GetCur(); cur.GetEscrowId() != sm.state.EscrowID {
		return fmt.Errorf("%w: expected %s, got %s", types.ErrEscrowIDMismatch, sm.state.EscrowID, cur.GetEscrowId())
	}
	if prev := span.GetPrev(); prev != nil && len(prev.GetContentHash()) > 0 && prev.GetEscrowId() != sm.state.EscrowID {
		return fmt.Errorf("%w: expected %s, got %s", types.ErrEscrowIDMismatch, sm.state.EscrowID, prev.GetEscrowId())
	}
	return nil
}

// applyCancelProof is the shared close for MsgEmptyChunk, MsgSignedCount,
// MsgFalseEnd, and MsgTokenCount. The first proof in a diff cancels. A later
// proof in that same diff is a no-op: it does not refund again, and it does
// not fail the diff. A proof in a later diff still finds Cancelled final.
func (sm *StateMachine) applyCancelProof(inferenceID uint64, kind string, prove func(*types.InferenceRecord) error) error {
	rec, ok := sm.inferenceForWriteLocked(inferenceID)
	if !ok {
		if sm.isInferenceEvictedFromLive(inferenceID) {
			return fmt.Errorf("%w: inference %d is sealed", types.ErrInvalidTransition, inferenceID)
		}
		return fmt.Errorf("%w: inference %d", types.ErrInferenceNotFound, inferenceID)
	}
	if rec.Status == types.StatusCancelled && sm.cancelledEarlierInApplyLocked(inferenceID) {
		return nil
	}
	if err := admitCancelLocked(rec); err != nil {
		return err
	}
	if err := prove(rec); err != nil {
		return err
	}
	if err := sm.cancelFromProofLocked(rec, inferenceID, kind); err != nil {
		return err
	}
	sm.noteStructuralStrikeLocked(structuralStrikeNote{
		kind:            kind,
		escrowID:        sm.state.EscrowID,
		inferenceID:     inferenceID,
		executorSlot:    rec.ExecutorSlot,
		executorAddress: sm.slotToAddress[rec.ExecutorSlot],
	})
	return sm.updateCommittedEntryLocked(inferenceID, rec)
}

// cancelledEarlierInApplyLocked reports that this diff already set Cancelled.
// The journal keeps the record from before the first write. A later diff
// journals a record that is already Cancelled, so that proof is still refused.
func (sm *StateMachine) cancelledEarlierInApplyLocked(id uint64) bool {
	j := sm.journal
	if j == nil {
		return false
	}
	slot, ok := j.inferences.pre[id]
	if !ok || !slot.ok || slot.v == nil {
		return false
	}
	return slot.v.Status != types.StatusCancelled
}

func admitCancelLocked(rec *types.InferenceRecord) error {
	if err := refuseCancelled(rec); err != nil {
		return err
	}
	switch rec.Status {
	case types.StatusStarted, types.StatusFinished:
		return nil
	default:
		return fmt.Errorf("%w: cancel requires a live inference, got %d", types.ErrInvalidTransition, rec.Status)
	}
}

func (sm *StateMachine) cancelFromProofLocked(rec *types.InferenceRecord, inferenceID uint64, reason string) error {
	if rec.Status == types.StatusCancelled {
		return fmt.Errorf("%w: cancelled is final", types.ErrInvalidTransition)
	}
	fromStarted := rec.Status == types.StatusStarted
	rec.Status = types.StatusCancelled
	sm.hostStatsForWriteLocked(rec.ExecutorSlot).Cancelled++
	if fromStarted {
		sm.state.Balance += rec.ReservedCost
		logging.Debug("inference -> cancelled", "subsystem", "state",
			"inference_id", inferenceID, "executor_slot", rec.ExecutorSlot, "reason", reason)
		return nil
	}
	sm.unwindExecutorPayLocked(rec)
	logging.Debug("inference -> cancelled", "subsystem", "state",
		"inference_id", inferenceID, "executor_slot", rec.ExecutorSlot, "reason", reason)
	return nil
}

// unwindExecutorPayLocked returns a finished inference's ActualCost to Balance
// and takes that credit off the executor. Cost is floored at zero, Finished
// decrements when it is non-zero, and Validated drops by the ValidatedBy
// count, floored at zero. The caller sets the status and increments its own
// counter. A cancel of a Started record refunds ReservedCost and does not
// call this.
func (sm *StateMachine) unwindExecutorPayLocked(rec *types.InferenceRecord) {
	hs := sm.hostStatsForWriteLocked(rec.ExecutorSlot)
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
}

func refuseCancelled(rec *types.InferenceRecord) error {
	if rec == nil {
		return nil
	}
	switch rec.Status {
	case types.StatusCancelled:
		return fmt.Errorf("%w: cancelled is final", types.ErrInvalidTransition)
	case types.StatusFailed:
		return fmt.Errorf("%w: failed is final", types.ErrInvalidTransition)
	default:
		return nil
	}
}

func (sm *StateMachine) failFinishedLocked(rec *types.InferenceRecord, inferenceID uint64, reason string) error {
	if err := refuseCancelled(rec); err != nil {
		return err
	}
	rec.Status = types.StatusFailed
	sm.hostStatsForWriteLocked(rec.ExecutorSlot).Failed++
	sm.unwindExecutorPayLocked(rec)
	logging.Debug("inference -> failed", "subsystem", "state",
		"inference_id", inferenceID, "executor_slot", rec.ExecutorSlot, "reason", reason)
	return nil
}

func (sm *StateMachine) missFinishedLocked(rec *types.InferenceRecord, inferenceID uint64, reason string) error {
	rec.Status = types.StatusTimedOut
	sm.hostStatsForWriteLocked(rec.ExecutorSlot).Missed++
	// Finish already returned surplus and credited ActualCost. Unwind that
	// credit so the client is refunded in full and the host is not paid.
	sm.unwindExecutorPayLocked(rec)
	logging.Debug("inference -> timed_out", "subsystem", "state",
		"inference_id", inferenceID,
		"executor_slot", rec.ExecutorSlot,
		"reason", reason,
	)
	return nil
}

func (sm *StateMachine) invalidateLocked(rec *types.InferenceRecord) error {
	fromStarted := rec.Status == types.StatusStarted
	rec.Status = types.StatusInvalidated
	hs := sm.hostStatsForWriteLocked(rec.ExecutorSlot)
	hs.Invalid++
	if fromStarted {
		sm.state.Balance += rec.ReservedCost
		return nil
	}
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
	return nil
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

// settleLiveRecordLocked applies the deterministic settlement default to a
// still-live inference at the Finalizing->Settlement drain.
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
	remaining, err := sm.timeoutRemainingLocked(rec, reason, sealNonce)
	if errors.Is(err, types.ErrHeaderPending) {
		return false, err
	}
	return err == nil && remaining == 0, nil
}

func (sm *StateMachine) settleLiveRecordLocked(rec *types.InferenceRecord, timeoutDue bool) {
	sm.releaseUnresolvedValidationLocked(rec)
	switch rec.Status {
	case types.StatusStarted, types.StatusPending:
		if !timeoutDue {
			rec.Status = types.StatusTimedOut
			sm.state.Balance += rec.ReservedCost
			return
		}
		// Credit reserved. ConfirmStart is sequenced only by the user, and
		// delivery (receipt + execute + stream) happens before promotion to
		// Started, so a still-Pending record at drain cannot be treated as
		// "no work". Genuine no-work refunds stay on
		// MsgTimeoutInference(REFUSED), which Missed++ and releases the
		// reservation. Do not Missed++ here.
		rec.ActualCost = rec.ReservedCost
		rec.Status = types.StatusFinished
		sm.hostStatsForWriteLocked(rec.ExecutorSlot).Cost += rec.ReservedCost
	case types.StatusChallenged:
		// Mid-dispute: keep current tally-driven status; seal as-is.
	default:
		// Terminal already; seal unchanged.
	}
}

// BuildDiffContent creates the proto DiffContent from nonce, txs, escrowID, and postStateRoot for signing.
func BuildDiffContent(escrowID string, nonce uint64, txs []*types.DevshardTx, postStateRoot []byte) *types.DiffContent {
	return &types.DiffContent{
		Nonce:         nonce,
		Txs:           txs,
		EscrowId:      escrowID,
		PostStateRoot: postStateRoot,
	}
}

// VerifyFinishProposerSig checks that msg.ProposerSig was produced by the
// executor slot named in the message, under the signer rule
// applyFinishInference uses. It never binds a warm key: root-committed
// bindings are installed only by applied transactions. A key the slot has not
// bound goes to the resolver without sm.mu held.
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

// RejectFinishProposerSigLocal reports a proposer-signature failure that can be
// decided from local state alone: the executor slot's cold key plus any warm
// binding already cached in state. It never consults the warm-key resolver, so
// it makes no network call and never takes the write lock.
//
// A nil return means "accepted, or not yet decidable". A mismatch is decidable
// when the slot already has a warm binding, or when no resolver is configured
// at all, because in neither case could the bridge change the answer. Otherwise
// the signature may still belong to an unresolved warm key, and that is left to
// apply-time verification via VerifyFinishProposerSig. Callers must therefore
// treat nil as "may enqueue", not as "authenticated".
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

// verifyProposerSig verifies that sig over msgWithoutSig (the proto message
// with its proposer_sig field already zeroed) was produced by an authorized
// actor for slotID. expectedAddress must be slotToAddress[slotID]; it is
// carried only so the error names the slot's cold key.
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

// hostSignerCachedLocked answers from consensus state alone: the slot's cold
// key, the slot's own warm binding, or — only while the slot is still unbound
// — a sibling slot's binding for the same validator. authz grants are
// per-address, so a sibling binding is the same fact, already checked. No
// bridge call and no mutation, so every replica decides it identically.
func (sm *StateMachine) hostSignerCachedLocked(slotID uint32, recovered string) bool {
	return signing.SlotActors{
		SlotKeys: sm.slotToAddress,
		WarmKeys: sm.state.WarmKeys,
	}.Allows(slotID, recovered)
}

// hostSignerAllowedLocked is the apply-path check: hostSignerCachedLocked plus
// the live authz fallback for a still-unbound slot. Caller holds sm.mu.
// Resolution goes through ResolveWarmKey, so a binding admitted here is written
// into state and travels to the other hosts as WarmKeyDelta. Read-only callers
// want HostSignerAllowed, which never binds.
func (sm *StateMachine) hostSignerAllowedLocked(slotID uint32, recovered string) bool {
	return signing.SlotActors{
		SlotKeys:   sm.slotToAddress,
		WarmKeys:   sm.state.WarmKeys,
		AcceptWarm: sm.ResolveWarmKey,
	}.Allows(slotID, recovered)
}

// HostSignerAllowed reports whether recovered may act for slotID. It never
// binds WarmKeys, and it makes at most one bridge call — only when state alone
// cannot decide — with sm.mu released.
func (sm *StateMachine) HostSignerAllowed(slotID uint32, recovered string) bool {
	sm.mu.RLock()
	cached := sm.hostSignerCachedLocked(slotID, recovered)
	expected, inGroup := sm.slotToAddress[slotID]
	sm.mu.RUnlock()
	if cached {
		return true
	}
	if !inGroup {
		return false
	}
	return sm.CheckWarmKey(recovered, expected)
}

// HostSignerAllowedAddr is HostSignerAllowed for any slot owned by expected.
// Used where the message names a host address rather than a slot.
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

// ResolveWarmKey checks if recovered is an authorized warm key for the given slot.
// Returns true if the key is accepted (either cached or newly verified via bridge).
// On first successful resolution the binding is cached in state.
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

// InjectWarmKeys adds warm key bindings to state without calling the resolver.
// Used during replay to restore bindings that were discovered during the original run.
// Existing bindings are not overwritten.
func (sm *StateMachine) InjectWarmKeys(delta map[uint32]string) {
	sm.mu.Lock()
	defer sm.mu.Unlock()
	for slotID, addr := range delta {
		if _, exists := sm.state.WarmKeys[slotID]; !exists {
			sm.state.WarmKeys[slotID] = addr
		}
	}
}

// CheckWarmKey checks if warmAddr is authorized to act on behalf of coldAddr
// without caching the result in state. Use for slot discovery at host startup
// to avoid mutating state before any diffs are applied.
func (sm *StateMachine) CheckWarmKey(warmAddr, coldAddr string) bool {
	if sm.warmResolver == nil {
		return false
	}
	ok, err := sm.warmResolver(warmAddr, coldAddr)
	return err == nil && ok
}

func (sm *StateMachine) TotalSlots() uint32 {
	return sm.totalSlots
}

// QuorumThreshold returns the minimum slot-weighted signature count for 2/3+1 quorum.
func (sm *StateMachine) QuorumThreshold() uint32 {
	return 2*sm.totalSlots/3 + 1
}

func (sm *StateMachine) SlotAddress(slotID uint32) string {
	return sm.slotToAddress[slotID]
}

func (sm *StateMachine) AddressSlotCount(addr string) uint32 {
	return sm.addressToSlotCount[addr]
}

// LiveAndSealedCounts reports how many inferences are in the live map and how
// many have been folded into the sealed accumulator. Both are map lengths, so
// the call does not walk the records.
func (sm *StateMachine) LiveAndSealedCounts() (live, sealed int) {
	if sm == nil {
		return 0, 0
	}
	sm.mu.RLock()
	live, sealed = len(sm.state.Inferences), len(sm.sealedNonces)
	sm.mu.RUnlock()
	return live, sealed
}

// LiveInferenceIDs returns the set of inference ids currently in live state.
// The live set is bounded (in-flight plus in-grace), so this is cheap. The host
// uses it to detect which inferences a diff sealed (live before, gone after).
func (sm *StateMachine) LiveInferenceIDs() map[uint64]struct{} {
	sm.mu.RLock()
	defer sm.mu.RUnlock()
	out := make(map[uint64]struct{}, len(sm.state.Inferences))
	for id := range sm.state.Inferences {
		out[id] = struct{}{}
	}
	return out
}

// GetInference returns a copy of the inference record for the given ID.
func (sm *StateMachine) GetInference(id uint64) (types.InferenceRecord, bool) {
	sm.mu.RLock()
	defer sm.mu.RUnlock()
	rec, ok := sm.state.Inferences[id]
	if !ok {
		return types.InferenceRecord{}, false
	}
	return *rec, ok
}

// VoteThreshold returns the session's vote threshold.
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
