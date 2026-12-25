package host

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/productscience/inference/x/inference/calculations"
	"google.golang.org/protobuf/proto"

	"common/chainoracle/blocks"
	"devshard"
	"devshard/heightsync"
	"devshard/logging"
	"devshard/observability"
	"devshard/signing"
	"devshard/state"
	"devshard/storage"
	"devshard/types"
)

// receiptMarshal is the ExecutorReceiptContent preimage encoding. Must match
// state.StateMachine.checkReceiptLocked (deterministic) so wall + stamp fields
// verify byte-identically.
var receiptMarshal = proto.MarshalOptions{Deterministic: true}

// finishGossipGraceRotations is the number of full slot rotations to wait
// before re-broadcasting a locally-proposed MsgFinishInference that the user
// sequencer has not yet included in a diff. With round-robin host selection
// (nonce % len(group)), one rotation = len(group) nonces, so the effective
// grace is finishGossipGraceRotations * len(group) nonces.
//
// Two rotations gives the user two natural chances to pick up the Finish
// from the executor host's devshard_meta tail (once per rotation) before we
// fall back to peer-to-peer recovery gossip. Increase if direct-contact
// recovery should be preferred more strongly; decrease for snappier gossip.
const finishGossipGraceRotations uint64 = 2

// InferencePayload carries the actual request data for the current inference.
// The host verifies these against the signed MsgStartInference in the diff.
type InferencePayload struct {
	Prompt      []byte
	Model       string
	InputLength uint64
	MaxTokens   uint64
	StartedAt   int64
}

// HostRequest carries diffs from the user to a host.
type HostRequest struct {
	Diffs   []types.Diff
	Nonce   uint64            // nonce of the current request
	Payload *InferencePayload // nil if no new inference (e.g., Finalize, empty diffs)
	// ForceHeightSyncAnchor asks transport to emit Anchor even when cadence would Omit
	// (legacy single-message override when escrow state does not carry a forced turn).
	ForceHeightSyncAnchor        bool
	LogprobsOptimizationOverride *bool
	// HeightSyncEscrow carries MsgForceHeightSyncTurn-derived state (not serialized on HTTP JSON).
	HeightSyncEscrow *heightsync.EscrowHeightSyncHints
	// ChatFrames is how the executor cuts and signs the Chat stream. Nil
	// means the gateway disabled join/sign for this request. A non-nil value
	// (including zero Join/SignEvery) asks the executor to sign; zero fields
	// use the executor defaults.
	ChatFrames *ChatFrameSchedule
	// PromptHash, FrameSignerAllowed, and FrameSignerAllowedAny let the gateway
	// check the executor's Chat frame signatures. None is serialized.
	// FrameSignerAllowedAny, when set, receives all recovered candidate
	// addresses together so local cold/bound-warm keys can be checked before
	// any remote CheckWarmKey lookup.
	PromptHash            []byte
	FrameSignerAllowed    func(address string) bool
	FrameSignerAllowedAny func(ctx context.Context, addrs []string) bool
}

// ChatFrameSchedule is the gateway's request for how Chat frames are cut and
// signed. A nil *ChatFrameSchedule on HostRequest means signing is off. The
// zero value of the struct (non-nil pointer) is the executor's default:
// join 5, one signature per 61 content tokens.
type ChatFrameSchedule struct {
	// Join is how many content tokens share one gzip chunk after the first
	// chunk. Zero is the default.
	Join uint32 `json:"join,omitempty"`
	// SignEvery is how many content tokens share one signature. Zero is the
	// default. A value below types.MinChatFrameSignEvery is raised to it so a
	// window of the shortest content events still clears the verifier's
	// 512-byte cadence. The tail is signed even when this many tokens have
	// not been counted.
	SignEvery uint32 `json:"sign_every,omitempty"`
}

// HostResponse carries the host's reply back to the user.
type HostResponse struct {
	StateSig          []byte // nil = withheld
	StateHash         []byte // always set after applying diffs
	Nonce             uint64 // current nonce after applying diffs
	Receipt           []byte // executor receipt sig, nil if not executor
	ConfirmedAt       int64  // executor wall-clock timestamp, 0 if not executor
	ObservedHeight    uint64 // executor stamp; 0 if unstamped
	ObservedBlockHash []byte
	ObservedTimeMs    int64 // header time for the stamp; 0 if unset
	// EnvelopeHeight is the response-leg HeightSyncSection.mainnet_height when
	// the hop attached a section (HasEnvelope). Honest compose uses it to drop
	// a host-signed raise that does not match this hop's envelope (spec §14).
	EnvelopeHeight     uint64
	HasEnvelope        bool
	Mempool            []*types.DevshardTx
	ExecutionJob       *devshard.ExecuteRequest // non-nil if this host is the executor and execution is deferred
	CachedResponseBody []byte                   // non-nil when reconnecting to a response already stored
	StreamBytesRead    int64                    // total bytes read from the host HTTP response body (SSE streams only)
	InferenceID        uint64
	// PromptHash is the started record's prompt hash for InferenceID. The
	// executor's Chat frame signatures start from it.
	PromptHash        []byte
	ReceiptExpected   bool
	ReceiptReason     observability.Reason
	ExecutionExpected bool

	ReceivedResponseHashes [][32]byte
	// ChatFrames is what the gateway saw of the executor's frame signatures.
	ChatFrames ChatFrameCheck
}

// ChatFrameCheck is the gateway's view of one Chat stream's frame signatures.
type ChatFrameCheck struct {
	Frames uint64 // frames read
	Signed uint64 // frames whose signature verified
	// Invalid is the first failure: a signature that does not verify, a key
	// that is not the executor's, or incomplete coverage (signatures verified,
	// then finished events left unsigned). Empty when every signature
	// held and the signed prefix covers the finished stream. The gateway
	// still delivers the reply; Invalid is local classify/log, not a slash.
	Invalid string
	// TokenCounts is the content-token count on each signature that verified,
	// in order. TokenCount and ContentTokens are the newest pair, or the first
	// pair that disagreed. TokenCountMismatch is set when a verified count is
	// not the number of content tokens in the bytes it covers. When a specific
	// event in the verified window disagreed, TokenCountEvent holds its 1-based
	// index in that window (0 when none / cumulative-only mismatch) alongside
	// TokenCountEventClaimed and TokenCountEventActual. The gateway logs that
	// and still delivers the stream.
	TokenCounts            []uint64
	TokenCount             uint64
	ContentTokens          uint64
	TokenCountMismatch     bool
	TokenCountEvent        int
	TokenCountEventClaimed uint64
	TokenCountEventActual  uint64
	// DoneWithoutFinish is set when the stream carried [DONE] and no event
	// carried a finish_reason. An error object is a close of its own and does
	// not set this. The gateway logs it and still delivers the stream.
	DoneWithoutFinish bool
}

type receiptOutcome struct {
	inferenceID       uint64
	receiptExpected   bool
	reason            observability.Reason
	executionExpected bool
	observedHeight    uint64
	observedHash      []byte
	promptHash        []byte
	observedTimeMs    int64
	// lookupStored means the inference already ran here and the caller loads
	// its stored body outside the host lock. No execution claim is held.
	lookupStored bool
}

// StoredResponse loads a response this host already persisted for an inference.
// A nil body means it was not stored.
type StoredResponse func(ctx context.Context, escrowID string, inferenceID, epochID uint64) ([]byte, error)

// AcceptanceChecker is an optional hook that lets the host withhold its
// signature when a diff contains content the host considers unacceptable
// (e.g. suspicious timestamps, insufficient max_cost). Return a non-nil
// error to withhold; nil to allow signing.
type AcceptanceChecker interface {
	Check(st types.EscrowState, applied []*types.DevshardTx) error
}

const (
	defaultValidationWorkers   = 20
	defaultValidationQueueSize = 20_000
	validationCooldown         = 30 * time.Second

	// defaultExecutionBudget bounds a detached execution when the session config
	// carries no ExecutionTimeout (zero is a legal value that
	// NormalizeSessionConfig deliberately preserves).
	defaultExecutionBudget = 32 * time.Minute

	finishObsMinRetention = 2 * time.Hour
	// finishObsPruneEvery bounds how often the finishObs map is swept; a
	// per-Finish sweep is O(entries) under h.mu.
	finishObsPruneEvery = time.Minute
)

type inferenceFinishObs struct {
	nonce uint64
	at    time.Time
}

type disappearedFinishObs struct {
	finishNonce  uint64
	finishAt     int64
	currentNonce uint64
	currentAt    int64
}

// Host processes user requests: applies diffs, executes inference, signs state.
type Host struct {
	mu                 sync.Mutex
	writer             diffWriter
	sm                 *state.StateMachine
	signer             signing.Signer
	verifier           signing.Verifier
	engine             devshard.InferenceEngine
	validator          devshard.ValidationEngine // optional, nil = no validation
	validationRecorder devshard.ValidationCompletionRecorder
	escrowID           string
	epochID            uint64
	slotIDs            map[uint32]bool
	group              []types.SlotAssignment
	mempool            *Mempool
	checker            AcceptanceChecker
	store              storage.Storage // optional, nil = no persistence
	gsp                gossipRelay     // optional, nil = no gossip pruning
	availability       devshard.AvailabilityProvider

	snapshotInFlight      atomic.Bool  // prevents overlapping async snapshot writes
	validationObsInFlight atomic.Int32 // caps concurrent async validation-obs writes

	// Lookup maps built from group at construction time.
	slotToAddr  map[uint32]string   // slotID -> validator address
	addrToSlots map[string][]uint32 // address -> all slotIDs owned

	sortedSlots        []uint32 // deterministic slot order for this host
	signingCandidates  map[uint32]bool
	sortedSigningSlots []uint32
	executing          map[uint64]struct{} // inference IDs with in-flight execution
	finishing          map[uint64]struct{} // payload complete, Finish publication pending
	// Completed work awaiting live authority to publish its Finish. It is
	// retried by ordinary mempool reads; persisted payloads cover process loss.
	pendingFinishes       map[uint64]*types.MsgFinishInference
	pendingFinishCursor   uint64
	finishRecoveries      map[uint64]*finishRecovery
	finishRecoveryClosed  bool
	finishRecoveryWorkers sync.WaitGroup
	validating            map[uint64]struct{} // inference IDs with queued or in-flight validation
	// validationCooldown is inference ID -> not-before. The zero time holds the
	// inference until it leaves the validatable set; any other time expires.
	validationCooldown map[uint64]time.Time
	validationQueue    chan validateJob
	// storedResponse reads the response payload written at the end of execution.
	// Nil means this host has no payload store (tests); reconnect cannot replay.
	storedResponse StoredResponse
	ownSeed        int64 // deterministic seed derived from signer + escrowID

	validationLifecycleMu sync.RWMutex
	validationStartOnce   sync.Once
	validationCloseOnce   sync.Once
	validationClosed      bool
	validationCtx         context.Context
	validationCancel      context.CancelFunc
	validationWorkers     sync.WaitGroup

	maxNonce devshard.MaxNonceProvider // nil = do not enforce

	// oracle is optional mainnet height source. LatestHeight returns ErrNoChainOracle when nil.
	oracle blocks.BlockOracle

	// answerNow and answerAfter are the verifier's wall clock and timer.
	// Tests set them. Production leaves both nil: waitAnswer uses time.Now
	// and time.NewTimer (stopped on early return).
	answerNow   func() time.Time
	answerAfter func(time.Duration) <-chan time.Time
	answerHolds answerHolds

	// peerSeen and heartbeatCfg serve host-signed height acks (spec §10.4).
	// peerSeen is the spec §11.2 bitmap (Diff acks and repair HEIGHT).
	// heartbeatCfg supplies D.
	peerSeen     *heightsync.PeerSeen
	heartbeatCfg heightsync.HeartbeatConfig

	repairCfg       heightsync.RepairConfig
	repairBudget    *heightsync.RepairBudget
	repairResponder *heightsync.RepairResponderBudget
	repairProbe     heightsync.RepairProbeFn
	repairInFlight  atomic.Bool
	closeReady      *heightsync.CloseReady

	// finishObs is host-local observability: Finish nonce and wall clock when
	// this host applied MsgFinishInference. Used when validation later finds
	// the live record gone (sealed/drained). Not part of consensus.
	finishObs         map[uint64]inferenceFinishObs
	finishObsPrunedAt time.Time
}

// SnapshotInterval controls how often hosts persist full state snapshots.
const SnapshotInterval = 500

func NewHost(
	sm *state.StateMachine,
	signer signing.Signer,
	engine devshard.InferenceEngine,
	escrowID string,
	group []types.SlotAssignment,
	checker AcceptanceChecker,
	opts ...HostOption,
) (*Host, error) {
	if err := types.ValidateGroup(group); err != nil {
		return nil, err
	}
	addr := signer.Address()
	slotIDs := make(map[uint32]bool)
	slotToAddr := make(map[uint32]string, len(group))
	addrToSlots := make(map[string][]uint32, len(group))
	for _, s := range group {
		slotToAddr[s.SlotID] = s.ValidatorAddress
		addrToSlots[s.ValidatorAddress] = append(addrToSlots[s.ValidatorAddress], s.SlotID)
		if s.ValidatorAddress == addr {
			slotIDs[s.SlotID] = true
		}
	}

	// A warm signer owns the slots the history binds it to, or, before the
	// gateway has bound it, the slots whose cold key granted it according to
	// the grant source. Neither read writes state.
	if len(slotIDs) == 0 {
		history := sm.WarmKeyHistory()
		for slotID := range history {
			for _, live := range history.Live(slotID) {
				if live == addr {
					slotIDs[slotID] = true
				}
			}
		}
	}
	if len(slotIDs) == 0 {
		for _, s := range group {
			if sm.CheckWarmKey(addr, s.ValidatorAddress) {
				slotIDs[s.SlotID] = true
			}
		}
	}

	if len(slotIDs) == 0 {
		return nil, fmt.Errorf("%w: %s", types.ErrHostNotInGroup, addr)
	}

	sortedSlots := slices.Sorted(maps.Keys(slotIDs))

	// Signing roles may move between slots of the same cold participant.
	// Keep the participant domain fixed while checking each slot dynamically.
	candidates := make(map[uint32]bool)
	for slot := range slotIDs {
		for _, owned := range addrToSlots[slotToAddr[slot]] {
			candidates[owned] = true
		}
	}
	sortedCandidates := slices.Sorted(maps.Keys(candidates))

	// Derive deterministic seed from signer + escrowID.
	seedSig, err := signer.Sign([]byte(escrowID))
	if err != nil {
		return nil, fmt.Errorf("derive seed: %w", err)
	}
	ownSeed, err := state.DeriveSeed(seedSig)
	if err != nil {
		return nil, fmt.Errorf("derive seed: %w", err)
	}

	h := &Host{
		sm:                 sm,
		signer:             signer,
		engine:             engine,
		escrowID:           escrowID,
		slotIDs:            slotIDs,
		group:              group,
		mempool:            NewMempool(),
		checker:            checker,
		slotToAddr:         slotToAddr,
		addrToSlots:        addrToSlots,
		sortedSlots:        sortedSlots,
		signingCandidates:  candidates,
		sortedSigningSlots: sortedCandidates,
		executing:          make(map[uint64]struct{}),
		validating:         make(map[uint64]struct{}),
		validationCooldown: make(map[uint64]time.Time),
		finishObs:          make(map[uint64]inferenceFinishObs),
		ownSeed:            ownSeed,
		peerSeen:           heightsync.NewPeerSeen(uint32(len(group)), 0),
		heartbeatCfg:       heightsync.DefaultHeartbeatConfig(),
		repairCfg:          heightsync.DefaultRepairConfig(),
	}
	for _, opt := range opts {
		opt(h)
	}
	if h.oracle == nil {
		h.oracle = testChainTip
	}
	h.repairBudget = heightsync.NewRepairBudget(h.repairCfg, uint32(len(group)), h.PrimarySlot(), h.heartbeatCfg.Interval)
	h.repairResponder = heightsync.NewRepairResponderBudget(h.repairCfg, uint32(len(group)), h.heartbeatCfg.Interval)
	h.closeReady = heightsync.NewCloseReady(h.PrimarySlot(), h.heartbeatCfg)
	h.installOwedValidations()
	return h, nil
}

// installOwedValidations registers this host's obligation rule on its state
// machine and fills the set from inferences already live (recovery). Later
// diffs maintain the set at each record write.
func (h *Host) installOwedValidations() {
	mySlots := h.SlotIDs()
	mySlotCount := uint32(len(mySlots))
	totalSlots := h.sm.TotalSlots()
	seed := h.ownSeed
	h.sm.SetOwedValidationPredicate(func(id uint64, rec *types.InferenceRecord, rate uint32) bool {
		if rec == nil {
			return false
		}
		executorSlots := h.sm.AddressSlotCount(h.slotToAddr[rec.ExecutorSlot])
		return state.OwedValidation(seed, id, rec, mySlots, mySlotCount, executorSlots, totalSlots, rate)
	})
}

// Start launches background workers owned by this host. Callers should invoke
// Start only after the host is registered somewhere that will also Close it.
func (h *Host) Start() {
	if h.validator == nil {
		return
	}
	h.validationStartOnce.Do(func() {
		h.validationLifecycleMu.Lock()
		defer h.validationLifecycleMu.Unlock()
		if h.validationClosed {
			return
		}
		ctx, cancel := context.WithCancel(context.Background())
		h.validationCtx = ctx
		h.validationCancel = cancel
		q := make(chan validateJob, defaultValidationQueueSize)
		h.validationQueue = q
		h.startValidationWorkers(q, defaultValidationWorkers)
	})
}

// Close cancels in-flight validation and stored-Finish recovery and waits for
// workers to unwind. Cancel
// aborts ML immediately; the wait is only so Release can DELETE the pending
// lease while storage is still open. It is safe to call multiple times and
// safe to call on hosts that were never started.
func (h *Host) Close() {
	h.validationCloseOnce.Do(func() {
		h.validationLifecycleMu.Lock()
		h.validationClosed = true
		if h.validationCancel != nil {
			h.validationCancel()
			h.validationCancel = nil
		}
		if h.validationQueue != nil {
			close(h.validationQueue)
			h.validationQueue = nil
		}
		h.validationLifecycleMu.Unlock()
		h.validationWorkers.Wait()
		h.mu.Lock()
		h.finishRecoveryClosed = true
		for _, recovery := range h.finishRecoveries {
			recovery.cancel()
		}
		h.mu.Unlock()
		h.finishRecoveryWorkers.Wait()
	})
}

// HostMempool returns the host's mempool. Use this to construct a
// StalenessChecker after host creation, then set it via WithChecker option
// or pass it during construction.
func (h *Host) HostMempool() *Mempool { return h.mempool }

// HostOption configures optional Host behavior.
type HostOption func(*Host)

// WithStorage sets the storage backend for diff persistence.
func WithStorage(s storage.Storage) HostOption {
	return func(h *Host) { h.store = s }
}

// WithEpochID pins the host to the mainnet epoch stored on its DevshardEscrow.
// Payload storage and validation use this epoch to route across epoch changes.
func WithEpochID(epochID uint64) HostOption {
	return func(h *Host) { h.epochID = epochID }
}

// WithStoredResponse sets the loader used to replay a response that execution
// already persisted. The host does not keep a second copy in memory.
func WithStoredResponse(load StoredResponse) HostOption {
	return func(h *Host) { h.storedResponse = load }
}

// WithVerifier sets the signature verifier for gossip sig accumulation.
func WithVerifier(v signing.Verifier) HostOption {
	return func(h *Host) { h.verifier = v }
}

// gossipRelay is the host-side gossip surface. *gossip.Gossip implements it.
type gossipRelay interface {
	BroadcastTxs(ctx context.Context, txs []*types.DevshardTx)
	PruneBelow(nonce uint64)
}

// WithGossip sets the gossip instance for pruning on finalization.
func WithGossip(g gossipRelay) HostOption {
	return func(h *Host) { h.gsp = g }
}

// WithValidator sets the validation engine for validating other hosts' inferences.
func WithValidator(v devshard.ValidationEngine) HostOption {
	return func(h *Host) { h.validator = v }
}

// WithValidationCompletionRecorder sets the recorder called after MsgValidation
// is successfully queued by the async validation path.
func WithValidationCompletionRecorder(r devshard.ValidationCompletionRecorder) HostOption {
	return func(h *Host) { h.validationRecorder = r }
}

func WithAvailabilityProvider(p devshard.AvailabilityProvider) HostOption {
	return func(h *Host) { h.availability = p }
}

// WithMaxNonceProvider enforces chain max_nonce on the host, reserving
// FinalizeNonceReserve(groupSize) nonces so settlement can succeed on-chain.
func WithMaxNonceProvider(p devshard.MaxNonceProvider) HostOption {
	return func(h *Host) { h.maxNonce = p }
}

// WithGrace adds a StalenessChecker to the host's acceptance chain.
// If a checker was already set via the constructor, both are composed
// via CompositeChecker.
//
// Production HostManager intentionally does not use this option: settlement
// protection comes from deterministic drain accounting (settleLiveRecordLocked
// credits reserved on both Started and Pending), not signature withholding.
// WithGrace must not be paired with finish-gossip recovery — gossip is a
// best-effort convenience for the user to sequence a real Finish at actual
// cost; withholding would freeze settlement instead.
func WithGrace(grace uint64) HostOption {
	return func(h *Host) {
		sc := NewStalenessChecker(h.mempool, grace)
		if h.checker != nil {
			h.checker = NewCompositeChecker(sc, h.checker)
		} else {
			h.checker = sc
		}
	}
}

// ErrNoChainOracle is returned by Host.LatestHeight when no BlockOracle was configured.
var ErrNoChainOracle = errors.New("host: no chain oracle configured")

// testChainTip is empty in production. Tests set it so a host built without
// WithChainOracle still has a header to stamp on an executor receipt.
// WithChainOracle wins when the caller passes one.
var testChainTip blocks.BlockOracle

// SetTestChainTip installs the oracle NewHost uses when WithChainOracle is
// omitted. Production leaves it unset.
func SetTestChainTip(o blocks.BlockOracle) { testChainTip = o }

// StaticTipOracle reports one height and hash for every read.
func StaticTipOracle(height int64) blocks.BlockOracle {
	return staticTipOracle{height: height}
}

type staticTipOracle struct{ height int64 }

func (o staticTipOracle) Latest(context.Context) (*blocks.Header, error) {
	return blocks.HashOnlyHeader(o.height, time.Unix(1, 0).UTC(), "fake-chain", []byte{0xaa}), nil
}

func (o staticTipOracle) At(ctx context.Context, _ int64) (*blocks.Header, error) {
	return o.Latest(ctx)
}

func (o staticTipOracle) Prove(context.Context, string, int64) (*blocks.Proof, error) {
	return nil, blocks.ErrProveNotImplemented
}

func (o staticTipOracle) Subscribe(context.Context, int64) (<-chan *blocks.Header, error) {
	ch := make(chan *blocks.Header)
	close(ch)
	return ch, nil
}

// WithChainOracle injects a mainnet BlockOracle. LatestHeight returns ErrNoChainOracle when omitted.
func WithChainOracle(o blocks.BlockOracle) HostOption {
	return func(h *Host) {
		if o != nil {
			h.oracle = o
		}
	}
}

// WithHeartbeatConfig overlays compiled heartbeat defaults used for sync_state (D).
func WithHeartbeatConfig(cfg heightsync.HeartbeatConfig) HostOption {
	return func(h *Host) {
		h.heartbeatCfg = cfg
	}
}

// WithRepairConfig overlays repair-probe stagger / R_max. Stagger 0 means no
// wait (tests); production uses DefaultRepairConfig (1s).
func WithRepairConfig(cfg heightsync.RepairConfig) HostOption {
	return func(h *Host) {
		h.repairCfg = cfg
	}
}

func (h *Host) StateRoot() ([]byte, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.sm.ComputeStateRoot()
}

// StateHead is the applied nonce and the state root a verifier checks before
// sending the diffs the executor does not have yet.
func (h *Host) StateHead() (uint64, []byte, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	root, err := h.sm.ComputeStateRoot()
	return h.sm.LatestNonce(), root, err
}

func (h *Host) MempoolTxs() []*types.DevshardTx {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.authorizedMempoolTxs()
}

// InferenceMempoolTxs returns a bounded snapshot of transactions that satisfy
// the host wire-size limit. The local Finish for inferenceID comes first.
func (h *Host) InferenceMempoolTxs(inferenceID uint64, limit int) []*types.DevshardTx {
	h.mu.Lock()
	defer h.mu.Unlock()
	var allowed map[*types.DevshardTx]bool
	if types.RequiresMainnetHeightProof(h.sm.ProtocolVersion()) {
		allowed = make(map[*types.DevshardTx]bool)
		for _, tx := range h.authorizedMempoolTxs() {
			allowed[tx] = true
		}
	}
	return h.mempool.inferenceTxs(inferenceID, limit, allowed)
}

// AddTx inserts a tx into the local mempool (ProposedAt = 0). Used to copy
// recovery txs from a challenge-receipt response into a verifier's pool.
//
// The challenge checked a state snapshot and ran without h.mu. A copy whose
// record has moved on since is dropped: the diff that carried it was already
// applied, so RemoveIncluded would never clear it and it would ride every
// response. Checking under h.mu orders this against that apply.
func (h *Host) AddTx(tx *types.DevshardTx) {
	if tx == nil {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if id, ok := h.settledRecoveryTxLocked(tx); ok {
		logging.Debug("dropped recovery tx for a settled inference", "subsystem", "host",
			"escrow", h.escrowID, "inference_id", id, "tx_hash", types.TxHash(tx))
		return
	}
	h.mempool.AddTx(tx)
}

// settledRecoveryTxLocked reports a ConfirmStart or FinishInference that can no
// longer apply to its record. Other txs are never settled here.
func (h *Host) settledRecoveryTxLocked(tx *types.DevshardTx) (uint64, bool) {
	if cs := tx.GetConfirmStart(); cs != nil {
		rec, ok := h.sm.GetInference(cs.InferenceId)
		return cs.InferenceId, !ok || rec.Status != types.StatusPending
	}
	if fi := tx.GetFinishInference(); fi != nil {
		rec, ok := h.sm.GetInference(fi.InferenceId)
		return fi.InferenceId, !ok || (rec.Status != types.StatusPending && rec.Status != types.StatusStarted)
	}
	return 0, false
}

func (h *Host) EscrowID() string { return h.escrowID }

func (h *Host) ProtocolVersion() string { return h.sm.ProtocolVersion() }

// MemoryCounts is the size of the maps that retain an escrow in this process.
// Lengths only: nothing is copied and no record is visited.
type MemoryCounts struct {
	EscrowID   string
	Live       int
	Sealed     int
	Mempool    int
	Executing  int
	Validating int
}

func (h *Host) MemoryCounts() MemoryCounts {
	if h == nil {
		return MemoryCounts{}
	}
	out := MemoryCounts{EscrowID: h.escrowID}
	if h.sm != nil {
		out.Live, out.Sealed = h.sm.LiveAndSealedCounts()
	}
	if h.mempool != nil {
		out.Mempool = h.mempool.Len()
	}
	h.mu.Lock()
	out.Executing = len(h.executing)
	out.Validating = len(h.validating)
	h.mu.Unlock()
	return out
}
func (h *Host) EpochID() uint64               { return h.epochID }
func (h *Host) Group() []types.SlotAssignment { return h.group }

// SlotIDs is participant membership, not current signing authority. V7 keeps
// every slot of its cold participants available for an explicit later bind.
func (h *Host) SlotIDs() map[uint32]bool {
	if h.sm != nil && types.RequiresMainnetHeightProof(h.sm.ProtocolVersion()) {
		return h.signingCandidates
	}
	return h.slotIDs
}

// PrimarySlot returns the lowest slot ID owned by this host.
// Deterministic: derived from sortedSlots which is sorted at construction time.
func (h *Host) PrimarySlot() uint32 { return h.sortedSlots[0] }

// SigningSlot selects a currently authorized slot for a new locally proposed
// message. PrimarySlot is stable identity for scheduling, not signing authority.
func (h *Host) SigningSlot() (uint32, error) {
	if !types.RequiresMainnetHeightProof(h.sm.ProtocolVersion()) {
		return h.PrimarySlot(), nil
	}
	actors := h.SlotActors()
	for _, slot := range h.sortedSigningSlots {
		if actors.Allows(slot, h.signer.Address()) {
			return slot, nil
		}
	}
	return 0, types.ErrWarmKeyUnconfirmed
}

// CanSignSlot is live admission for a message whose role fixes its slot.
func (h *Host) CanSignSlot(slot uint32) bool {
	if !types.RequiresMainnetHeightProof(h.sm.ProtocolVersion()) {
		return h.slotIDs[slot]
	}
	return h.signingCandidates[slot] && h.SlotActors().Allows(slot, h.signer.Address())
}

// StateSigningSlot labels an existing state signature at its exact nonce.
func (h *Host) StateSigningSlot(nonce uint64) (uint32, error) {
	slots := h.stateSigningSlots(nonce)
	if len(slots) == 0 {
		return 0, types.ErrWarmKeyUnconfirmed
	}
	return slots[0], nil
}

// IsGroupMemberAddr returns true if addr is a group member (owns at least one slot).
// Safe to call without locking -- addrToSlots is immutable after construction.
func (h *Host) IsGroupMemberAddr(addr string) bool {
	_, ok := h.addrToSlots[addr]
	return ok
}

// OwedValidationIDs returns the inferences this host still owes a validation
// for: finished ones it sampled and challenged ones, excluding work it executed
// or already validated. Cheaper than SnapshotState: no records are copied.
func (h *Host) OwedValidationIDs() []uint64 {
	return h.sm.OwedValidationIDs()
}

// SnapshotState returns a deep copy of the current state.
func (h *Host) SnapshotState() types.EscrowState {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.sm.SnapshotState()
}

// WarmKeyBoundTo reports whether the history binds addr, at the next nonce,
// to a slot of validator.
func (h *Host) WarmKeyBoundTo(addr, validator string) bool {
	return h.sm.HostSignerBoundAddr(validator, addr)
}

// SnapshotForTimeout copies the escrow summary and one inference record under
// the same lock. The returned state has a nil inference map.
func (h *Host) SnapshotForTimeout(inferenceID uint64) (types.EscrowState, *types.InferenceRecord, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.sm.SnapshotWithInference(inferenceID)
}

// IsWarmKeyAddress returns true if addr has a live binding in the current state.
func (h *Host) IsWarmKeyAddress(addr string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.sm.IsWarmKeyAddress(addr)
}

func (h *Host) Signer() signing.Signer { return h.signer }

// SlotActors is the host-signature identity set for admission at the next
// nonce: cold keys, the binding history, the grant source for a key the
// history does not cover (one the sequencer may bind in its next diff) and
// the grant source against a bound key whose grant has ended. Same rule as
// HeightAck L2 and confirm/finish, plus the local-admission fallback.
//
// The returned value memoises its grant-source lookups, so a caller that
// checks two identities for one request -- the repair handler checks the
// signer and the HTTP sender -- should reuse one value rather than call this
// twice. The memo is not synchronised; treat the value as request-scoped.
func (h *Host) SlotActors() signing.SlotActors {
	return h.sm.HostSlotActors()
}

// SlotActorsAt checks a signature at its signed nonce. V7 uses that diff's
// authenticated checkpoint, including for late signatures after a revoke.
func (h *Host) SlotActorsAt(nonce uint64) signing.SlotActors {
	return h.sm.HostSlotActorsAt(nonce)
}

// HeightSyncEscrowHints returns escrow-derived height-sync cadence hints after applied diffs.
func (h *Host) HeightSyncEscrowHints(defaultK, defaultSlots uint64) *heightsync.EscrowHeightSyncHints {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.sm.HeightSyncEscrowHints(defaultK, defaultSlots)
}

// LatestHeight returns the highest mainnet block height known to the injected oracle.
func (h *Host) LatestHeight(ctx context.Context) (int64, error) {
	if h.oracle == nil {
		return 0, ErrNoChainOracle
	}
	hdr, err := h.oracle.Latest(ctx)
	if err != nil {
		return 0, err
	}
	if hdr == nil {
		return 0, fmt.Errorf("host: chain oracle returned nil header")
	}
	return hdr.Height, nil
}

// ChainOracle returns the injected BlockOracle or nil if unwired.
func (h *Host) ChainOracle() blocks.BlockOracle { return h.oracle }

// RequiresMainnetHeightProof reports whether this escrow uses carried proofs.
func (h *Host) RequiresMainnetHeightProof() bool {
	return types.RequiresMainnetHeightProof(h.sm.ProtocolVersion())
}

// OutstandingLocalHeightAcks selects pending ACKs that still contribute to
// their retained heartbeat turn. Relayed ACKs are independent of this host's response.
func (h *Host) OutstandingLocalHeightAcks(txs []*types.DevshardTx) []*types.DevshardTx {
	slots := h.SlotIDs()
	var outstanding []*types.DevshardTx
	for _, tx := range txs {
		ack := tx.GetHeightAck()
		if ack != nil && slots[ack.SlotId] && h.sm.HeightSyncAckOutstanding(ack.RefNonce, ack.SlotId) {
			outstanding = append(outstanding, tx)
		}
	}
	return outstanding
}

func (h *Host) HandleRequest(ctx context.Context, req HostRequest) (*HostResponse, error) {
	h.mu.Lock()

	if requestBlockedWhenUnavailable(req) && !h.completionRequestsEnabled() {
		avail := h.currentAvailability()
		logging.Debug("completion rejected: devshard_requests_enabled=false",
			"subsystem", "host",
			"enabled", avail.Enabled,
			"epochID", avail.EpochID,
			"availabilityTime", avail.Time,
		)
		h.mu.Unlock()
		return nil, devshard.ErrRequestsDisabled
	}

	// (a) Apply all new diffs.
	var lastAppliedTxs []*types.DevshardTx
	diffsApplied := len(req.Diffs) > 0
	if diffsApplied {
		lastAppliedTxs = req.Diffs[len(req.Diffs)-1].Txs
	}
	newlyApplied, err := h.applyDiffsLocked(ctx, req.Diffs)
	if err != nil {
		h.mu.Unlock()
		if errors.Is(err, types.ErrNonceLimitExceeded) {
			return nil, err
		}
		return nil, observability.Classify(observability.ReasonApplyErr, observability.WhereHostApplyDiff, err)
	}
	// The diffs stay applied, but a caller that is gone gets no receipt: an
	// execution nobody will read would only orphan the inference.
	if err := ctx.Err(); err != nil {
		h.mu.Unlock()
		return nil, err
	}

	needOracle := h.oracleNeededLocked(req, newlyApplied)
	var tip mainnetTipObservation
	proofOracle, hasProofClock := h.oracle.(interface {
		LatestForProofObservation(context.Context) (*blocks.Header, time.Time, error)
	})
	reuseTip := needOracle && hasProofClock && types.RequiresMainnetHeightProof(h.sm.ProtocolVersion())
	if reuseTip {
		cp := h.sm.MainnetCheckpoint()
		tip.checkpointHeight, tip.checkpointHash = cp.Height, cp.Hash
	}
	h.mu.Unlock()
	var hdr *blocks.Header
	var hdrErr error
	if reuseTip {
		hdr, tip.validUntil, hdrErr = proofOracle.LatestForProofObservation(ctx)
		if hdrErr == nil && hdr != nil && !blocks.IsDummyHeader(hdr) {
			tip.header, tip.receivedAt = hdr, time.Now()
		}
	} else {
		hdr, hdrErr = h.latestHeaderIf(ctx, needOracle)
	}
	h.mu.Lock()

	// (a2) Answer heartbeats addressed to this host's slot (spec §10.4).
	// Acks go into the mempool of this response; they are never a general stamp.
	h.maybeAckHeartbeatsLocked(newlyApplied, hdr, hdrErr)
	h.noteCloseReadyLocked(newlyApplied, hdr, hdrErr)

	// (b) Sign executor receipt (sync, under mutex).
	receipt, confirmedAt, job, cachedBody, receiptOutcome, err := h.signReceipt(ctx, req, hdr, hdrErr, appliedNonce(newlyApplied, req.Nonce))
	if err != nil {
		h.mu.Unlock()
		return nil, err
	}

	// (c) Sign state (with acceptance check + mempool staleness).
	stateSig, root, nonce, err := h.signIfAccepted(ctx, lastAppliedTxs, tip)
	if err != nil {
		h.mu.Unlock()
		return nil, observability.Classify(observability.ReasonStateSignErr, observability.WhereHostSignState, err)
	}
	if stateSig == nil {
		observability.Log(ctx, observability.LevelInfo, "state signature withheld", observability.StageReceipt, observability.WhereHostSignState, h.escrowID, observability.ReasonStateSignatureWithheld, nil,
			"inference_id", receiptOutcome.inferenceID,
			"nonce", nonce)
	}

	// (d) Collect validation candidates under mutex.
	validationJobs := h.collectValidationJobs()

	// (e) Collect locally-proposed Finish txs that the user has not yet
	// absorbed into a diff. Computed under mutex; broadcast outside it.
	var staleFinishes []*types.DevshardTx
	if diffsApplied {
		staleFinishes = h.collectStaleFinishesLocked()
	}

	h.mu.Unlock()

	if body := h.resolveStoredResponse(ctx, &receiptOutcome); body != nil {
		cachedBody = body
	}

	// (f) Execution job for caller to run via RunExecution.
	// Execution is always deferred so the caller can send the receipt
	// before inference starts (SSE flow).

	// (g) Validate other hosts' inferences outside mutex.
	for _, vj := range validationJobs {
		h.enqueueValidation(vj)
	}

	// (h) Recovery gossip: re-broadcast locally produced Finish that the
	// user sequencer skipped. gossip.BroadcastTxs dedups by tx hash so
	// repeated triggers across diffs are harmless.
	if len(staleFinishes) > 0 && h.gsp != nil {
		go h.broadcastTxsBestEffort(staleFinishes)
	}

	if h.repairProbe != nil {
		go h.MaybeRepair(context.WithoutCancel(ctx))
	}

	return &HostResponse{
		StateSig:           stateSig,
		StateHash:          root,
		Nonce:              nonce,
		Receipt:            receipt,
		ConfirmedAt:        confirmedAt,
		ObservedHeight:     receiptOutcome.observedHeight,
		ObservedBlockHash:  append([]byte(nil), receiptOutcome.observedHash...),
		ObservedTimeMs:     receiptOutcome.observedTimeMs,
		Mempool:            h.MempoolTxs(),
		ExecutionJob:       job,
		CachedResponseBody: cachedBody,
		InferenceID:        receiptOutcome.inferenceID,
		PromptHash:         receiptOutcome.promptHash,
		ReceiptExpected:    receiptOutcome.receiptExpected,
		ReceiptReason:      receiptOutcome.reason,
		ExecutionExpected:  receiptOutcome.executionExpected,
	}, nil
}

func requestBlockedWhenUnavailable(req HostRequest) bool {
	if req.Payload != nil {
		return true
	}
	for _, diff := range req.Diffs {
		for _, tx := range diff.Txs {
			if tx.GetStartInference() != nil ||
				tx.GetTimeoutInference() != nil ||
				tx.GetErrorMiss() != nil ||
				tx.GetValidation() != nil ||
				tx.GetValidationVote() != nil {
				return true
			}
		}
	}
	return false
}

func (h *Host) CompletionRequestsEnabled() bool {
	return h.completionRequestsEnabled()
}

func (h *Host) completionRequestsEnabled() bool {
	return h.currentAvailability().Enabled
}

func (h *Host) currentAvailability() devshard.AvailabilityStatus {
	if h.availability == nil {
		return devshard.AvailabilityStatus{Enabled: true}
	}
	return h.availability.CurrentAvailability()
}

// checkDiffNonceLimitLocked enforces chain max_nonce before applying a new diff.
// Caller must hold h.mu.
func (h *Host) checkDiffNonceLimitLocked(diff types.Diff) error {
	currentNonce := h.sm.LatestNonce()
	if diff.Nonce <= currentNonce {
		return nil
	}
	maxNonce := h.chainMaxNonce()
	if maxNonce == 0 {
		return nil
	}
	max := uint64(maxNonce)
	if diff.Nonce > max {
		return fmt.Errorf("%w: nonce %d exceeds chain maximum %d", types.ErrNonceLimitExceeded, diff.Nonce, maxNonce)
	}
	if h.sm.Phase() != types.PhaseActive {
		return nil
	}
	if !types.DiffHasActiveCompletionWork(diff) {
		return nil
	}
	activeCap := types.MaxActiveNonce(maxNonce, len(h.group))
	if diff.Nonce > activeCap {
		reserve := types.FinalizeNonceReserve(len(h.group))
		return fmt.Errorf("%w: nonce %d exceeds active cap %d (reserved %d for finalization/settlement)",
			types.ErrNonceLimitExceeded, diff.Nonce, activeCap, reserve)
	}
	return nil
}

func (h *Host) chainMaxNonce() uint32 {
	if h.maxNonce == nil {
		return 0
	}
	return h.maxNonce.MaxNonce()
}

// maybeSaveSnapshotLocked copies the current state when shouldSnapshot is true.
// JSON marshaling and storage I/O happen asynchronously outside h.mu.
// Caller must hold h.mu.
func (h *Host) maybeSaveSnapshotLocked(nonce uint64, shouldSnapshot, settledNow bool) {
	if h.store == nil || nonce == 0 || !shouldSnapshot {
		return
	}
	if !settledNow && !h.snapshotInFlight.CompareAndSwap(false, true) {
		return
	}

	store := h.store
	escrowID := h.escrowID
	state := h.sm.ExportState()
	committedEntries := h.sm.ExportCommittedEntries()
	sealedNonces := h.sm.ExportSealedNonces()
	heightSyncFloor := h.sm.ExportHeightSyncFloor()

	go func() {
		if !settledNow {
			defer h.snapshotInFlight.Store(false)
		}
		writeSnapshot(store, escrowID, nonce, state, committedEntries, sealedNonces, heightSyncFloor)
	}()
}

func writeSnapshot(store storage.Storage, escrowID string, nonce uint64, state *types.EscrowState, committedEntries map[uint64][]byte, sealedNonces map[uint64]uint64, heightSyncFloor *types.FloorIndexProto) {
	data, err := MarshalStateSnapshotWithCommitted(state, committedEntries, sealedNonces, heightSyncFloor)
	if err != nil {
		logging.Warn("failed to marshal host snapshot", "escrow_id", escrowID, "nonce", nonce, "error", err)
		return
	}
	if err := store.SaveSnapshot(escrowID, nonce, data); err != nil {
		logging.Warn("failed to persist host snapshot", "escrow_id", escrowID, "nonce", nonce, "error", err)
	}
}

// ApplyCatchUpDiffs applies diffs the host hasn't seen yet.
// Already-applied diffs (nonce <= current) are silently skipped.
func (h *Host) ApplyCatchUpDiffs(diffs []types.Diff) {
	h.mu.Lock()
	_, _ = h.applyDiffsLocked(context.Background(), diffs)
	staleFinishes := h.collectStaleFinishesLocked()
	h.mu.Unlock()

	if len(staleFinishes) > 0 && h.gsp != nil {
		go h.broadcastTxsBestEffort(staleFinishes)
	}
}

// broadcastTxsBestEffort keeps gossip asynchronous/non-blocking for the host
// hot path. BroadcastTxs is intentionally fire-and-forget.
func (h *Host) broadcastTxsBestEffort(txs []*types.DevshardTx) {
	h.gsp.BroadcastTxs(context.Background(), txs)
}

// collectStaleFinishesLocked returns locally proposed MsgFinishInference txs
// that the user sequencer has not yet included in a diff after the grace
// period. Caller must hold h.mu. See Mempool.StaleFinishes for the criterion.
//
// Recovery gossip (broadcastTxsBestEffort) is independent of WithGrace: it
// gives the payer another path to pick up a Finish before settlement drain
// auto-credits at reserved cost. It does not gate signing.
func (h *Host) collectStaleFinishesLocked() []*types.DevshardTx {
	if h.gsp == nil {
		return nil
	}
	grace := finishGossipGraceRotations * uint64(len(h.group))
	stale := h.mempool.StaleFinishes(h.sm.LatestNonce(), grace)
	if len(stale) == 0 || !types.RequiresMainnetHeightProof(h.sm.ProtocolVersion()) {
		return stale
	}
	return h.filterAuthorizedLocked(stale, h.sm.HostSlotActorsWithBudget(100*time.Millisecond))
}

func (h *Host) recordFinishObsLocked(inferenceID, finishNonce uint64, at time.Time) {
	if h.finishObs == nil {
		h.finishObs = make(map[uint64]inferenceFinishObs)
	}
	h.finishObs[inferenceID] = inferenceFinishObs{nonce: finishNonce, at: at}
	if at.Sub(h.finishObsPrunedAt) >= finishObsPruneEvery {
		h.pruneFinishObsLocked(at)
	}
}

func (h *Host) pruneFinishObsLocked(now time.Time) {
	h.finishObsPrunedAt = now
	retention := h.finishObsRetention()
	for id, obs := range h.finishObs {
		if now.Sub(obs.at) > retention {
			delete(h.finishObs, id)
		}
	}
}

func (h *Host) finishObsRetention() time.Duration {
	cfg := h.sm.Config()
	timeout := cfg.ExecutionTimeout
	if timeout < 0 {
		timeout = 0
	}
	sec := int64(cfg.InferenceSealGraceSeconds) + timeout
	d := time.Duration(sec*2) * time.Second
	if d < finishObsMinRetention {
		return finishObsMinRetention
	}
	return d
}

func (h *Host) disappearedFinishObs(inferenceID uint64) disappearedFinishObs {
	h.mu.Lock()
	defer h.mu.Unlock()
	out := disappearedFinishObs{
		currentNonce: h.sm.LatestNonce(),
		currentAt:    time.Now().Unix(),
	}
	if obs, ok := h.finishObs[inferenceID]; ok {
		out.finishNonce = obs.nonce
		out.finishAt = obs.at.Unix()
		delete(h.finishObs, inferenceID)
	}
	return out
}

// signIfAccepted computes state root, checks acceptance, signs if allowed,
// stores sig and checks finalization. Caller must hold h.mu.
func (h *Host) signIfAccepted(ctx context.Context, applied []*types.DevshardTx, observations ...mainnetTipObservation) (stateSig, root []byte, nonce uint64, err error) {
	h.authorizedMempoolTxs() // stale revoked proposals must not withhold an otherwise valid state signature
	nonce = h.sm.LatestNonce()
	root, err = h.sm.ComputeStateRoot()
	if err != nil {
		return nil, nil, 0, fmt.Errorf("compute state root: %w", err)
	}

	if h.checker != nil {
		if err := h.checker.Check(h.sm.SnapshotState(), applied); err != nil {
			return nil, root, nonce, nil // withhold
		}
	}

	sig, signingSlots, err := h.signState(ctx, nonce, root, observations...)
	if err != nil {
		if errors.Is(err, types.ErrHeaderPending) || errors.Is(err, types.ErrWarmKeyUnconfirmed) {
			// Freshness and signer authority gate state signatures, not execution of an already
			// authenticated diff. Aborting here would strand a receipt that
			// signReceipt has already queued, without running its execution job.
			// Recovery must also be able to pass old checkpoints on its way
			// to a fresh diff; never sign those intermediate roots.
			logging.Debug("state signature withheld: checkpoint or signer unavailable", "subsystem", "host", "nonce", nonce, "error", err)
			return nil, root, nonce, nil
		}
		return nil, nil, 0, fmt.Errorf("sign state root: %w", err)
	}
	stateSig = sig

	if h.store != nil {
		for _, slotID := range signingSlots {
			if err := h.store.AddSignature(h.escrowID, nonce, slotID, sig); err != nil {
				logging.Debug("store own sig failed", "subsystem", "host", "nonce", nonce, "error", err)
			}
		}
		h.checkFinalization(nonce)
	}

	return stateSig, root, nonce, nil
}

// errConfirmAwaitingHeader means this response carries no receipt. The host
// has no usable header and no floor to carry, so there is nothing honest to
// stamp. A later request for the same nonce signs once a header exists.
var errConfirmAwaitingHeader = errors.New("confirm awaiting a block header")

// confirmStartLocked returns the executor receipt for a pending inference as a
// MsgConfirmStart queued in the mempool. A receipt this host already queued is
// returned as is, so every retry hands out the same bytes: whichever copy lands
// in a diff, RemoveIncluded clears the queued one. Otherwise it signs a new
// receipt at max(the header it just read, F(inferenceID)). An empty result
// returns errConfirmAwaitingHeader and queues nothing. Caller must hold h.mu.
func (h *Host) confirmStartLocked(inferenceID uint64, rec types.InferenceRecord, hdr *blocks.Header, hdrErr error) (*types.MsgConfirmStart, error) {
	if types.RequiresMainnetHeightProof(h.sm.ProtocolVersion()) && !h.CanSignSlot(rec.ExecutorSlot) {
		return nil, types.ErrWarmKeyUnconfirmed
	}
	if queued := h.mempool.QueuedConfirmStart(inferenceID); queued != nil {
		return queued, nil
	}
	tipH, tipHash := headerStamp(hdr, hdrErr)
	obsH, obsHash := h.referenceStamp(inferenceID, tipH, tipHash)
	if obsH == 0 || !heightsync.StampPresent(obsHash) {
		return nil, errConfirmAwaitingHeader
	}
	var tipTime int64
	if obsH == tipH {
		tipTime = headerStampTime(hdr, hdrErr)
	}
	if tipTime <= 0 {
		tipTime = h.floorStampCandidate(inferenceID, obsH)
	}
	obsTime, err := h.resolveStampTime(obsH, obsHash, tipTime)
	if err != nil {
		return nil, err
	}
	confirmedAt := time.Now().Unix()
	receiptData, err := receiptMarshal.Marshal(&types.ExecutorReceiptContent{
		InferenceId:       inferenceID,
		PromptHash:        rec.PromptHash,
		Model:             rec.Model,
		InputLength:       rec.InputLength,
		MaxTokens:         rec.MaxTokens,
		EscrowId:          h.escrowID,
		ObservedHeight:    obsH,
		ObservedBlockHash: obsHash,
		ObservedTimeMs:    obsTime,
		StartedAt:         rec.StartedAt,
		ConfirmedAt:       confirmedAt,
	})
	if err != nil {
		return nil, observability.Classify(observability.ReasonReceiptMarshalErr, observability.WhereHostSignReceipt, fmt.Errorf("marshal executor receipt: %w", err))
	}
	sig, err := h.signer.Sign(receiptData)
	if err != nil {
		return nil, observability.Classify(observability.ReasonReceiptSignErr, observability.WhereHostSignReceipt, fmt.Errorf("sign executor receipt: %w", err))
	}
	confirm := &types.MsgConfirmStart{
		InferenceId:       inferenceID,
		ExecutorSig:       sig,
		ObservedHeight:    obsH,
		ObservedBlockHash: obsHash,
		ObservedTimeMs:    obsTime,
		ConfirmedAt:       confirmedAt,
	}
	h.mempool.Add(MempoolEntry{
		Tx:         &types.DevshardTx{Tx: &types.DevshardTx_ConfirmStart{ConfirmStart: confirm}},
		ProposedAt: h.sm.LatestNonce(),
	})
	return confirm, nil
}

func (h *Host) findDiff(diffs []types.Diff, nonce uint64) *types.Diff {
	for i := range diffs {
		if diffs[i].Nonce == nonce {
			return &diffs[i]
		}
	}
	return nil
}

// signReceipt verifies the payload and signs the executor receipt (sync, under mutex).
// Returns the receipt sig, the local time it was handed out, and an ExecuteRequest if this host is the executor.
// A reconnect does not get the body here: resolveStoredResponse loads it from payload storage.
//
// Authorization comes from applied escrow state for req.Nonce, not from MsgStartInference
// bytes in the request. applyAndPersist may skip stale diffs without verifying them; those
// skipped bytes must never authorize execution.
// startedHere reports that this request applied the inference's start. Only an
// inference that existed before the request can have a response stored by an
// earlier execution, so only those pay for a payload-storage read.
//
// Caller must hold h.mu.
func (h *Host) signReceipt(ctx context.Context, req HostRequest, hdr *blocks.Header, hdrErr error, startedHere bool) ([]byte, int64, *devshard.ExecuteRequest, []byte, receiptOutcome, error) {
	outcome := receiptOutcome{reason: observability.ReasonNotExecutor}
	if req.Payload == nil {
		outcome.reason = observability.ReasonPayloadAbsent
		return nil, 0, nil, nil, outcome, nil
	}
	if h.findDiff(req.Diffs, req.Nonce) == nil {
		outcome.reason = observability.ReasonTargetDiffAbsent
		return nil, 0, nil, nil, outcome, nil
	}

	// Protocol: inference_id == nonce. Authorize only from applied state.
	inferenceID := req.Nonce
	outcome.inferenceID = inferenceID
	executorSlot := h.group[inferenceID%uint64(len(h.group))].SlotID
	if !h.CanSignSlot(executorSlot) {
		// Here reason is default observability.ReasonNotExecutor
		return nil, 0, nil, nil, outcome, nil
	}
	outcome.receiptExpected = true

	// HandleRequest applies diffs before signReceipt. A newly applied
	// MsgStartInference creates Inferences[id] in memory (and reserves cost).
	// If the target diff was stale/skipped, ApplyDiff never ran and ok is false.
	rec, ok := h.sm.GetInference(inferenceID)
	if !ok {
		outcome.reason = observability.ReasonInferenceDisappeared
		return nil, 0, nil, nil, outcome, nil
	}

	// Verify payload against the applied record (not unverified request-diff fields).
	if err := VerifyPayloadForSession(req.Payload, rec.PromptHash, rec.Model, rec.InputLength, rec.MaxTokens, h.sm.ProtocolVersion()); err != nil {
		return nil, 0, nil, nil, outcome, observability.Classify(observability.ReasonPayloadVerifyErr, observability.WhereHostSignReceipt, err)
	}
	outcome.promptHash = append([]byte(nil), rec.PromptHash...)

	_, alreadyExecuting := h.executing[inferenceID]
	// ConfirmStart applies only while the inference is pending. Returning a
	// receipt for any later status makes the gateway queue one anyway.
	if rec.Status != types.StatusPending {
		finishQueued := h.mempool.HasFinish(inferenceID)
		switch {
		case alreadyExecuting:
			outcome.reason = observability.ReasonAlreadyExecuting
		case h.storedResponse != nil && replayableStatus(rec.Status, finishQueued):
			outcome.lookupStored = true
		case h.storedResponse != nil && rec.Status == types.StatusStarted:
			// Started with no finish anywhere here: an earlier process ran
			// the model and lost its finish. Publish it from storage. The
			// model never runs for a started inference.
			job := h.newExecuteRequest(inferenceID, rec, req.Payload)
			job.LogprobsOptimizationOverride = req.LogprobsOptimizationOverride
			job.Recovery = devshard.RecoveryStoredOnly
			h.executing[inferenceID] = struct{}{}
			outcome.executionExpected = true
			outcome.reason = observability.ReasonOK
			return nil, 0, job, nil, outcome, nil
		default:
			outcome.reason = observability.ReasonInferenceDisappeared
		}
		return nil, 0, nil, nil, outcome, nil
	}

	// The ConfirmStart is queued in the mempool so it survives HTTP failures:
	// if the response is lost (e.g. 503), the next request delivers it.
	confirm, err := h.confirmStartLocked(inferenceID, rec, hdr, hdrErr)
	if errors.Is(err, errConfirmAwaitingHeader) {
		outcome.reason = observability.ReasonNoReceipt
		return nil, 0, nil, nil, outcome, nil
	}
	if err != nil {
		return nil, 0, nil, nil, outcome, err
	}
	sig, confirmedAt := confirm.ExecutorSig, confirm.ConfirmedAt
	outcome.observedHeight = confirm.ObservedHeight
	outcome.observedHash = confirm.ObservedBlockHash
	outcome.observedTimeMs = confirm.ObservedTimeMs

	// Dedup: return receipt (proves executor alive) but skip execution.
	if alreadyExecuting {
		outcome.reason = observability.ReasonAlreadyExecuting
		return sig, confirmedAt, nil, nil, outcome, nil
	}

	// A queued finish means this process already ran the model. Replay the
	// stored body and never execute again: a second run would queue a second
	// finish. No claim is taken because nothing will start.
	if h.storedResponse != nil && h.mempool.HasFinish(inferenceID) {
		outcome.lookupStored = true
		return sig, confirmedAt, nil, nil, outcome, nil
	}

	job := h.newExecuteRequest(inferenceID, rec, req.Payload)
	job.LogprobsOptimizationOverride = req.LogprobsOptimizationOverride
	if !startedHere && h.storedResponse != nil {
		job.Recovery = devshard.RecoveryStoredFirst
	}
	h.executing[inferenceID] = struct{}{}
	outcome.executionExpected = true
	outcome.reason = observability.ReasonOK
	return sig, confirmedAt, job, nil, outcome, nil
}

func (h *Host) newExecuteRequest(inferenceID uint64, rec types.InferenceRecord, payload *InferencePayload) *devshard.ExecuteRequest {
	return &devshard.ExecuteRequest{
		InferenceID: inferenceID,
		Model:       rec.Model,
		Prompt:      payload.Prompt,
		PromptHash:  rec.PromptHash,
		InputLength: rec.InputLength,
		MaxTokens:   rec.MaxTokens,
		EscrowID:    h.escrowID,
		EpochID:     h.epochID,
	}
}

// appliedNonce reports whether diffs includes the diff at nonce. The diff at
// an inference's nonce carries its start, so this tells a fresh inference
// from one an earlier request or process already held.
func appliedNonce(diffs []types.Diff, nonce uint64) bool {
	for _, diff := range diffs {
		if diff.Nonce == nonce {
			return true
		}
	}
	return false
}

// replayableStatus reports whether a non-pending inference may replay its
// stored body. Finished and later statuses carry an applied finish. Started
// replays only while this host's finish is still queued. TimedOut never
// replays: the work was not settled.
func replayableStatus(status types.InferenceStatus, finishQueued bool) bool {
	switch status {
	case types.StatusFinished, types.StatusChallenged, types.StatusValidated, types.StatusInvalidated:
		return true
	case types.StatusStarted:
		return finishQueued
	default:
		return false
	}
}

// resolveStoredResponse loads the body for a reconnect that signReceipt marked
// replayable. It runs outside h.mu and never starts execution. A read failure
// or a miss sends the response without a body: the request also carries the
// state signature and mempool, which must not be lost to a payload-store error.
func (h *Host) resolveStoredResponse(ctx context.Context, outcome *receiptOutcome) []byte {
	if outcome == nil || !outcome.lookupStored || h.storedResponse == nil {
		return nil
	}
	outcome.executionExpected = false
	body, err := h.loadStoredResponse(ctx, outcome.inferenceID)
	if err != nil {
		logging.Warn("stored response read failed",
			"subsystem", "host",
			"escrow_id", h.escrowID,
			"inference_id", outcome.inferenceID,
			"error", err)
	}
	if len(body) == 0 {
		outcome.reason = observability.ReasonInferenceDisappeared
		return nil
	}
	outcome.reason = observability.ReasonCachedResponse
	return body
}

// loadStoredResponse reads the response payload at the escrow epoch, then the
// neighboring epochs. Execution stores under the chain phase epoch, which is
// usually the escrow epoch or the one after it.
func (h *Host) loadStoredResponse(ctx context.Context, inferenceID uint64) ([]byte, error) {
	for _, epoch := range storedResponseEpochs(h.epochID) {
		body, err := h.storedResponse(ctx, h.escrowID, inferenceID, epoch)
		if err != nil {
			return nil, err
		}
		if len(body) > 0 {
			return body, nil
		}
	}
	return nil, nil
}

func storedResponseEpochs(epochID uint64) []uint64 {
	epochs := []uint64{epochID, epochID + 1}
	if epochID > 0 {
		epochs = append(epochs, epochID-1)
	}
	return epochs
}

// executeAsync runs inference and adds MsgFinishInference to the mempool.
// Delegates to RunExecution. A later request replays the body from payload storage.
// The caller must not wait for the inference: it holds a request context whose
// deadline is far shorter than a long generation, and the executor receipt is
// already signed. Detaching from cancellation keeps MsgFinishInference on track
// even after the challenging host hangs up.
//
// The detached context still carries a deadline. ReleaseExecution only runs when
// RunExecution returns, so under a plain uncancellable context a wedged engine
// would hold h.executing[id] for the process lifetime and permanently block this
// inference; engine node-acquire loops also treat ctx as their only exit.
func (h *Host) executeAsync(ctx context.Context, job *devshard.ExecuteRequest) {
	execCtx, cancel := h.ExecutionContext(ctx)
	go func() {
		defer cancel()
		_, _ = h.RunExecution(execCtx, job)
	}()
}

// ExecutionContext detaches a signed execution from the request that started
// it. Once the receipt is out the inference is owed: a client that leaves must
// not stop the model run, the payload store, or the Finish.
func (h *Host) ExecutionContext(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(ctx), h.executionBudget())
}

// RunExecutionDetached runs job in the background with no client attached.
func (h *Host) RunExecutionDetached(ctx context.Context, job *devshard.ExecuteRequest) {
	job.ResponseWriter = nil
	h.executeAsync(ctx, job)
}

// executionBudget is the wall clock a detached execution may use. Past
// ExecutionTimeout verifiers accept an execution timeout for the inference, so
// work continuing beyond it can no longer be settled.
func (h *Host) executionBudget() time.Duration {
	if secs := h.sm.Config().ExecutionTimeout; secs > 0 {
		return time.Duration(secs) * time.Second
	}
	return defaultExecutionBudget
}

func (h *Host) ReleaseExecution(inferenceID uint64) {
	h.mu.Lock()
	delete(h.executing, inferenceID)
	h.mu.Unlock()
}

// RunExecution executes an inference job and adds MsgFinishInference to the mempool.
// This is the deferred execution path -- used when DeferExecution=true in HandleRequest.
// The caller typically streams results to the client before calling this.
func (h *Host) RunExecution(ctx context.Context, job *devshard.ExecuteRequest) (*devshard.ExecuteResult, error) {
	// Find the internal job metadata for cleanup/mempool.
	inferenceID := job.InferenceID
	executorSlot := h.group[inferenceID%uint64(len(h.group))].SlotID
	diffNonce := h.LatestNonce()

	defer h.ReleaseExecution(inferenceID)

	result, err := h.engine.Execute(ctx, *job)
	if errors.Is(err, devshard.ErrNoStoredResponse) {
		logging.Debug("no stored response to recover",
			"subsystem", "host",
			"escrow_id", h.escrowID,
			"inference_id", inferenceID)
		return nil, observability.Classify(observability.ReasonInferenceDisappeared, observability.WhereHostExecute, err)
	}
	if err != nil {
		reason, where := observability.ErrorReason(err, observability.ReasonExecuteErr, observability.WhereHostExecute)
		return nil, observability.FailReceiptOrphan(ctx, h.escrowID, reason, where,
			observability.StageFinished, "execute failed", err, "inference_id", inferenceID)
	}
	if types.RequiresMainnetHeightProof(h.sm.ProtocolVersion()) {
		h.mu.Lock()
		if h.finishing == nil {
			h.finishing = make(map[uint64]struct{})
		}
		h.finishing[inferenceID] = struct{}{}
		h.mu.Unlock()
		defer func() { h.mu.Lock(); delete(h.finishing, inferenceID); h.mu.Unlock() }()
	}

	tipH, tipHash, tipTime := h.observedTipWithTime(ctx)
	var envH uint64
	var envHash []byte
	if job != nil {
		envH, envHash = job.ResponseEnvelopeHeight, job.ResponseEnvelopeHash
	}
	obsH, obsHash := heightsync.FinishObserved(envH, envHash, tipH, tipHash)
	candidate := int64(0)
	if obsH == tipH && bytes.Equal(obsHash, tipHash) {
		candidate = tipTime
	}
	preLiftH := obsH
	obsH, obsHash = h.referenceStamp(inferenceID, obsH, obsHash)
	if obsH != preLiftH || candidate <= 0 {
		if floorTime := h.floorStampCandidate(inferenceID, obsH); floorTime > 0 {
			candidate = floorTime
		} else if obsH != preLiftH {
			candidate = 0
		}
	}
	obsTime, timeErr := h.resolveStampTime(obsH, obsHash, candidate)
	if timeErr != nil {
		return result, observability.FailReceiptOrphan(ctx, h.escrowID,
			observability.ReasonSignFinishErr, observability.WhereHostPublishFinish,
			observability.StageFinished, "stamp time mismatch", timeErr, "inference_id", inferenceID)
	}
	finishMsg := &types.MsgFinishInference{
		InferenceId:       inferenceID,
		ResponseHash:      result.ResponseHash,
		ServedHash:        result.ServedHash,
		InputTokens:       result.InputTokens,
		OutputTokens:      result.OutputTokens,
		ExecutorSlot:      executorSlot,
		EscrowId:          h.escrowID,
		ObservedHeight:    obsH,
		ObservedBlockHash: obsHash,
		ObservedTimeMs:    obsTime,
	}
	proposerSig, err := h.signProposerContext(ctx, finishMsg)
	if err != nil {
		if types.RequiresMainnetHeightProof(h.sm.ProtocolVersion()) {
			h.mu.Lock()
			if h.pendingFinishes == nil {
				h.pendingFinishes = make(map[uint64]*types.MsgFinishInference)
			}
			h.pendingFinishes[inferenceID] = finishMsg
			h.mu.Unlock()
		}
		return result, observability.FailReceiptOrphan(ctx, h.escrowID,
			observability.ReasonSignFinishErr, observability.WhereHostPublishFinish,
			observability.StageFinished, "sign finish msg failed", err, "inference_id", inferenceID)
	}
	finishMsg.ProposerSig = proposerSig

	h.mempool.Add(MempoolEntry{
		Tx: &types.DevshardTx{Tx: &types.DevshardTx_FinishInference{
			FinishInference: finishMsg,
		}},
		ProposedAt: diffNonce,
	})
	if result.PartialResponse {
		reason := observability.Reason(result.PartialResponseReason)
		if reason == "" {
			reason = observability.ReasonPartialResponseInterrupted
		}
		partialWhere := result.PartialResponseWhere
		observability.Log(ctx, observability.LevelWarn, "finish published from partial response", observability.StageFinished, observability.WhereHostPublishFinish, h.escrowID, reason, nil,
			"inference_id", inferenceID,
			"partial_where", partialWhere)
	}
	observability.SetMempoolSize(h.escrowID, h.mempool.Len())

	return result, nil
}

// validateJob captures data needed to run validateAsync outside the mutex.
type validateJob struct {
	inferenceID     uint64
	validatorSlot   uint32
	flow            validationFlow
	model           string
	promptHash      []byte
	responseHash    []byte
	servedHash      []byte
	inputTokens     uint64
	outputTokens    uint64
	escrowID        string
	executorAddress string
	epochID         uint64
}

type validationFlow string

const (
	validationFlowShouldValidate validationFlow = "should_validate"
	validationFlowChallenged     validationFlow = "challenged"
)

// collectValidationJobs finds inferences this host still owes a validation for.
// Membership (status, sampling, self-execution, prior participation) lives in
// the state machine's owed set, maintained as records are written. This walk
// only applies host-local filters: model support, in-flight work, cooldown,
// and mempool. Caller must hold h.mu.
func (h *Host) collectValidationJobs() []validateJob {
	h.validationLifecycleMu.RLock()
	q := h.validationQueue
	closed := h.validationClosed
	h.validationLifecycleMu.RUnlock()
	if h.validator == nil || q == nil || closed || validationEnqueueStopped.Load() {
		return nil
	}
	if !h.completionRequestsEnabled() {
		return nil
	}

	available := cap(q) - len(q)
	if available <= 0 {
		return nil
	}
	validatorSlot, slotErr := h.SigningSlot()
	if slotErr != nil {
		return nil
	}
	owed := h.sm.OwedValidationIDs()
	if len(h.validationCooldown) > 0 {
		owedSet := make(map[uint64]struct{}, len(owed))
		for _, id := range owed {
			owedSet[id] = struct{}{}
		}
		for id := range h.validationCooldown {
			if _, ok := owedSet[id]; !ok {
				delete(h.validationCooldown, id)
			}
		}
	}
	var (
		jobs    []validateJob
		queued  map[uint64]struct{}
		scanned bool
		now     = time.Now()
	)

	for _, infID := range owed {
		if _, inFlight := h.validating[infID]; inFlight {
			continue
		}
		if until, cooling := h.validationCooldown[infID]; cooling {
			// A zero time is a hold, not an expiry. A skipped lease is never
			// reclaimed, so it stays out until the inference leaves the owed set.
			if until.IsZero() || now.Before(until) {
				continue
			}
			delete(h.validationCooldown, infID)
		}
		if !scanned {
			queued, scanned = h.ownMempoolValidationIDs(), true
		}
		if _, ok := queued[infID]; ok {
			continue
		}
		rec, ok := h.sm.GetInference(infID)
		if !ok || !h.inferenceValidatable(&rec) {
			continue
		}
		if !devshard.CanValidate(h.validator, rec.Model) {
			continue
		}

		flow := validationFlowChallenged
		if rec.Status == types.StatusFinished {
			flow = validationFlowShouldValidate
		}
		h.validating[infID] = struct{}{}
		jobs = append(jobs, validateJob{
			inferenceID:     infID,
			validatorSlot:   validatorSlot,
			flow:            flow,
			model:           rec.Model,
			promptHash:      rec.PromptHash,
			responseHash:    rec.ResponseHash,
			servedHash:      rec.ServedHash,
			inputTokens:     rec.InputTokens,
			outputTokens:    rec.OutputTokens,
			escrowID:        h.escrowID,
			executorAddress: h.slotToAddr[rec.ExecutorSlot],
			epochID:         h.epochID,
		})
		available--
		if available == 0 {
			break
		}
	}

	return jobs
}

func (h *Host) startValidationWorkers(q <-chan validateJob, count int) {
	h.validationWorkers.Add(count)
	for i := 0; i < count; i++ {
		go func() {
			defer h.validationWorkers.Done()
			for job := range q {
				h.validateAsync(h.validationJobContext(), job)
			}
		}()
	}
}

func (h *Host) validationJobContext() context.Context {
	h.validationLifecycleMu.RLock()
	ctx := h.validationCtx
	h.validationLifecycleMu.RUnlock()
	if ctx == nil {
		return context.Background()
	}
	return ctx
}

func (h *Host) validationIsClosed() bool {
	h.validationLifecycleMu.RLock()
	defer h.validationLifecycleMu.RUnlock()
	return h.validationClosed
}

// validationEnqueueStopped is process-wide. /rpc/release sets it before
// outbound peers close so this generation does not Acquire a lease the
// new generation should take.
var validationEnqueueStopped atomic.Bool

// StopValidationEnqueue stops this process from taking new validation leases.
// A Validate call that has already started keeps running.
func StopValidationEnqueue() {
	validationEnqueueStopped.Store(true)
}

func resetValidationEnqueueForTest() {
	validationEnqueueStopped.Store(false)
}

// EnqueueDueValidations offers collectValidationJobs work to the validation
// queue. GET /mempool catch-up uses this so an HA survivor can re-acquire
// after the owner Released on graceful stop, without waiting for a new chat.
func (h *Host) EnqueueDueValidations() {
	h.mu.Lock()
	jobs := h.collectValidationJobs()
	h.mu.Unlock()
	for _, job := range jobs {
		h.enqueueValidation(job)
	}
}

func (h *Host) enqueueValidation(job validateJob) {
	h.validationLifecycleMu.RLock()
	q := h.validationQueue
	closed := h.validationClosed || validationEnqueueStopped.Load()
	if q == nil || closed {
		h.validationLifecycleMu.RUnlock()
		h.mu.Lock()
		delete(h.validating, job.inferenceID)
		h.mu.Unlock()
		return
	}

	select {
	case q <- job:
		h.validationLifecycleMu.RUnlock()
		observability.IncValidation(observability.StageValidationPicked, observability.MetricStatusQueued)
		observability.SetValidationQueueDepth(h.escrowID, len(q))
	default:
		h.validationLifecycleMu.RUnlock()
		h.mu.Lock()
		delete(h.validating, job.inferenceID)
		h.mu.Unlock()
		observability.IncValidation(observability.StageValidationPicked, observability.MetricStatusError)
		observability.IncValidationQueueDrop()
		observability.Log(context.Background(), observability.LevelWarn, "validation queue full; retry later", observability.StageValidationPicked, observability.WhereHostValidationQueue, h.escrowID, observability.ReasonQueueFull, nil, "inference_id", job.inferenceID)
	}
}

// hasMempoolValidationOrVote returns true if a MsgValidation or
// MsgValidationVote for infID from this host is already in the mempool.
// Caller must hold h.mu.
// ownMempoolValidationIDs is hasMempoolValidationOrVote for every inference at
// once: the ids this host already has a validation or vote queued for.
func (h *Host) ownMempoolValidationIDs() map[uint64]struct{} {
	var ids map[uint64]struct{}
	for _, tx := range h.authorizedMempoolTxs() {
		var id uint64
		if v := tx.GetValidation(); v != nil && h.SlotIDs()[v.ValidatorSlot] {
			id = v.InferenceId
		} else if v := tx.GetValidationVote(); v != nil && h.SlotIDs()[v.VoterSlot] {
			id = v.InferenceId
		} else {
			continue
		}
		if ids == nil {
			ids = make(map[uint64]struct{})
		}
		ids[id] = struct{}{}
	}
	return ids
}

func (h *Host) hasMempoolValidationOrVote(infID uint64) bool {
	for _, tx := range h.authorizedMempoolTxs() {
		if v := tx.GetValidation(); v != nil && v.InferenceId == infID {
			if h.SlotIDs()[v.ValidatorSlot] {
				return true
			}
		}
		if v := tx.GetValidationVote(); v != nil && v.InferenceId == infID {
			if h.SlotIDs()[v.VoterSlot] {
				return true
			}
		}
	}
	return false
}

// validateAsync emits MsgValidation when status is Finished, MsgValidationVote
// when Challenged. Re-reads status after Validate returns to catch races where
// another host challenged the inference while this validator was running.
// Called outside the mutex.
func (h *Host) validateAsync(ctx context.Context, job validateJob) {
	defer func() {
		h.mu.Lock()
		delete(h.validating, job.inferenceID)
		h.mu.Unlock()
		h.validationLifecycleMu.RLock()
		queue := h.validationQueue
		h.validationLifecycleMu.RUnlock()
		if queue != nil {
			observability.SetValidationQueueDepth(h.escrowID, len(queue))
		}
	}()
	// Queued work that has not entered Validate must not take a lease after
	// this generation was released. A call already inside Validate continues.
	if validationEnqueueStopped.Load() {
		return
	}
	currentSlot, slotErr := h.SigningSlot()
	if slotErr != nil {
		return
	}
	job.validatorSlot = currentSlot

	ctx, _ = logging.WithRequestID(ctx, fmt.Sprintf("validate-%d", job.inferenceID))
	observability.IncValidation(observability.StageValidationStarted, observability.MetricStatusOK)
	observability.Log(ctx, observability.LevelInfo, "validation started", observability.StageValidationStarted, observability.WhereHostValidate, h.escrowID, "", nil,
		"inference_id", job.inferenceID,
		"executor_address", job.executorAddress,
		"validator_slot", job.validatorSlot,
		"validation_flow", string(job.flow))

	// A job can become obsolete while waiting in the queue. Check before
	// acquiring a lease, fetching payloads, or dispatching to MLNode.
	h.mu.Lock()
	rec, exists := h.sm.GetInference(job.inferenceID)
	eligible := exists && h.inferenceValidatable(&rec) && !h.hasMempoolValidationOrVote(job.inferenceID)
	h.mu.Unlock()
	if !eligible || !devshard.CanValidate(h.validator, job.model) {
		return
	}

	ctx, _ = logging.WithRequestID(ctx, fmt.Sprintf("validate-%d", job.inferenceID))
	observability.IncValidation(observability.StageValidationStarted, observability.MetricStatusOK)
	observability.Log(ctx, observability.LevelInfo, "validation started", observability.StageValidationStarted, observability.WhereHostValidate, h.escrowID, "", nil,
		"inference_id", job.inferenceID,
		"executor_address", job.executorAddress,
		"validator_slot", job.validatorSlot,
		"validation_flow", string(job.flow))

	result, err := h.validator.Validate(ctx, devshard.ValidateRequest{
		InferenceID:     job.inferenceID,
		Model:           job.model,
		PromptHash:      job.promptHash,
		ResponseHash:    job.responseHash,
		ServedHash:      job.servedHash,
		InputTokens:     job.inputTokens,
		OutputTokens:    job.outputTokens,
		EscrowID:        job.escrowID,
		ExecutorAddress: job.executorAddress,
		EpochID:         job.epochID,
	})
	if err != nil {
		var conflict *devshard.LeaseConflict
		errors.As(err, &conflict)
		leased := conflict != nil || errors.Is(err, devshard.ErrValidationAlreadyLeased)
		if !h.validationIsClosed() {
			// A row that is still there, or that we failed to read, waits out
			// the cooldown. Only a row already gone is retried on the next request.
			// A skipped row is terminal for this epoch, so the hold lasts until
			// the inference leaves the validatable set.
			switch {
			case conflict != nil && conflict.Status == devshard.LeaseStatusSkipped:
				h.holdValidationCooldown(job.inferenceID)
			case !leased || conflict == nil || !conflict.ReleasedBeforeRead():
				h.stampValidationCooldown(job.inferenceID)
			}
			if !leased {
				h.releaseValidationLease(ctx, job.inferenceID)
			}
		}
		if errors.Is(err, devshard.ErrValidationDeferred) {
			observability.IncValidation(observability.StageValidationFinished, observability.MetricStatusDeferred)
			observability.Log(ctx, observability.LevelInfo, "validation deferred: no credit", observability.StageValidationFinished, observability.WhereHostValidate, h.escrowID, "", nil,
				"inference_id", job.inferenceID, "model", job.model)
			return // Keep the obligation eligible after cooldown.
		}
		// Payload already pruned on the executor: the validation window is
		// effectively over for us. Drop silently -- no MsgValidation, no
		// challenge, no error in the executor receipt path.
		if errors.Is(err, devshard.ErrValidationSkipped) {
			logging.Info("validation skipped: payload pruned",
				"subsystem", "host",
				"inference_id", job.inferenceID,
				"executor_address", job.executorAddress,
				"epoch_id", job.epochID,
			)
			return
		}
		if conflict != nil {
			h.logValidationLeaseConflict(ctx, job, conflict)
			return
		}
		reason, where := observability.ErrorReason(err, observability.ReasonValidateErr, observability.WhereHostValidate)
		observability.FailValidationFinished(ctx, h.escrowID, reason, where, "validate failed", err,
			"inference_id", job.inferenceID,
			"executor_address", job.executorAddress,
			"validator_slot", job.validatorSlot,
			"validation_flow", string(job.flow))
		return
	}

	rec, ok := h.sm.GetInference(job.inferenceID)
	if !ok {
		h.stampValidationCooldown(job.inferenceID)
		h.releaseValidationLease(ctx, job.inferenceID)
		obs := h.disappearedFinishObs(job.inferenceID)
		observability.FailValidationFinished(ctx, h.escrowID,
			observability.ReasonInferenceDisappeared, observability.WhereHostValidate,
			"validate: inference disappeared", nil,
			"inference_id", job.inferenceID,
			"executor_address", job.executorAddress,
			"validator_slot", job.validatorSlot,
			"validation_flow", string(job.flow),
			"finish_nonce", obs.finishNonce,
			"finish_at", obs.finishAt,
			"current_nonce", obs.currentNonce,
			"current_at", obs.currentAt)
		return
	}
	observability.IncValidation(observability.StageValidationFinished, observability.MetricStatusOK)

	currentSlot, slotErr = h.SigningSlot()
	if slotErr != nil {
		h.stampValidationCooldown(job.inferenceID)
		h.releaseValidationLease(ctx, job.inferenceID)
		return
	}
	job.validatorSlot = currentSlot
	var tx *types.DevshardTx
	var validationTx string
	switch rec.Status {
	case types.StatusFinished:
		msg := &types.MsgValidation{
			InferenceId:   job.inferenceID,
			ValidatorSlot: job.validatorSlot,
			Valid:         result.Valid,
			EscrowId:      h.escrowID,
		}
		proposerSig, err := h.signProposer(msg)
		if err != nil {
			h.stampValidationCooldown(job.inferenceID)
			h.releaseValidationLease(ctx, job.inferenceID)
			observability.LogValidationOrphan(ctx, h.escrowID,
				observability.ReasonSignValidationErr, observability.WhereHostPublishValidation,
				observability.StageVotePublished, "sign validation msg failed", err,
				"inference_id", job.inferenceID,
				"executor_address", job.executorAddress,
				"validator_slot", job.validatorSlot,
				"validation_flow", string(job.flow),
				"validation_result", validationResultLabel(result.Valid),
				"validation_reason", result.Reason,
				"result_valid", result.Valid)
			return
		}
		msg.ProposerSig = proposerSig
		tx = &types.DevshardTx{Tx: &types.DevshardTx_Validation{Validation: msg}}
		validationTx = "validation"
	case types.StatusChallenged:
		msg := &types.MsgValidationVote{
			InferenceId: job.inferenceID,
			VoterSlot:   job.validatorSlot,
			VoteValid:   result.Valid,
			EscrowId:    h.escrowID,
		}
		proposerSig, err := h.signProposer(msg)
		if err != nil {
			h.stampValidationCooldown(job.inferenceID)
			h.releaseValidationLease(ctx, job.inferenceID)
			observability.LogValidationOrphan(ctx, h.escrowID,
				observability.ReasonSignVoteErr, observability.WhereHostPublishValidation,
				observability.StageVotePublished, "sign validation vote failed", err,
				"inference_id", job.inferenceID,
				"executor_address", job.executorAddress,
				"validator_slot", job.validatorSlot,
				"validation_flow", string(job.flow),
				"validation_result", validationResultLabel(result.Valid),
				"validation_reason", result.Reason,
				"vote_valid", result.Valid)
			return
		}
		msg.ProposerSig = proposerSig
		tx = &types.DevshardTx{Tx: &types.DevshardTx_ValidationVote{ValidationVote: msg}}
		validationTx = "validation_vote"
	default:
		h.stampValidationCooldown(job.inferenceID)
		h.releaseValidationLease(ctx, job.inferenceID)
		observability.IncValidation(observability.StageVotePublished, observability.MetricStatusError)
		observability.Log(ctx, observability.LevelInfo, "validation skipped after status changed", observability.StageVotePublished, observability.WhereHostPublishValidation, h.escrowID, observability.ReasonValidationStatusChanged, nil,
			"inference_id", job.inferenceID,
			"executor_address", job.executorAddress,
			"validator_slot", job.validatorSlot,
			"validation_flow", string(job.flow),
			"validation_result", validationResultLabel(result.Valid),
			"validation_reason", result.Reason,
			"result_valid", result.Valid)
		return
	}

	if h.validationRecorder != nil {
		if err := h.validationRecorder.AllowValidationSubmit(ctx, h.escrowID, job.inferenceID); err != nil {
			if errors.Is(err, devshard.ErrValidationLeaseTTLExceeded) {
				h.stampValidationCooldown(job.inferenceID)
			}
			h.releaseValidationLease(ctx, job.inferenceID)
			logging.Info("validation submit abandoned after lease check",
				"subsystem", "host",
				"inference_id", job.inferenceID,
				"error", err,
			)
			return
		}
	}

	h.mu.Lock()
	h.mempool.Add(MempoolEntry{
		Tx:         tx,
		ProposedAt: h.sm.LatestNonce(),
	})
	observability.SetMempoolSize(h.escrowID, h.mempool.Len())
	h.mu.Unlock()
	observability.IncValidation(observability.StageVotePublished, observability.MetricStatusOK)
	fields := []any{
		"inference_id", job.inferenceID,
		"executor_address", job.executorAddress,
		"validator_slot", job.validatorSlot,
		"validation_flow", string(job.flow),
		"validation_tx", validationTx,
		"validation_result", validationResultLabel(result.Valid),
		"validation_reason", result.Reason,
		"result_valid", result.Valid,
	}
	fields = append(fields, result.Details...)
	observability.Log(ctx, observability.LevelInfo, "validation tx published", observability.StageVotePublished, observability.WhereHostPublishValidation, h.escrowID, observability.ReasonOK, nil, fields...)

	if h.validationRecorder != nil {
		if err := h.validationRecorder.MarkValidationSubmitted(ctx, h.escrowID, job.inferenceID); err != nil {
			if errors.Is(err, devshard.ErrValidationLeaseAbandoned) {
				logging.Info("mark validation submitted skipped: lease abandoned", "subsystem", "host", "inference_id", job.inferenceID, "error", err)
			} else {
				logging.Error("mark validation submitted failed", "subsystem", "host", "inference_id", job.inferenceID, "error", err)
			}
		}
	}
}

// leaseConflictSeverity grades a lease conflict. Only two of the outcomes are
// actionable: a skipped row, which nothing will ever reclaim, and a pending row
// held past the TTL, which means the holder died without releasing or the retry
// loop has fallen behind.
func leaseConflictSeverity(conflict *devshard.LeaseConflict) (observability.Level, string) {
	switch {
	case conflict.Status == devshard.LeaseStatusSkipped:
		return observability.LevelWarn, "validation stopped: lease marked skipped for this epoch"
	case conflict.Status == devshard.LeaseStatusSubmitted:
		return observability.LevelInfo, "validation stopped: lease already submitted"
	case conflict.Stale:
		return observability.LevelWarn, "validation stopped: lease held past TTL"
	default:
		return observability.LevelInfo, "validation stopped: lease already held"
	}
}

// logValidationLeaseConflict reports an attempt that stopped because a lease
// row was already in place. It stays off FailValidationFinished because most of
// these outcomes are healthy: a submitted row means the duplicate-submit guard
// did its job, and a young pending row means a validation is in flight.
func (h *Host) logValidationLeaseConflict(ctx context.Context, job validateJob, conflict *devshard.LeaseConflict) {
	observability.IncValidation(observability.StageValidationFinished, observability.MetricStatusLeased)

	level, msg := leaseConflictSeverity(conflict)
	kv := []any{
		"inference_id", job.inferenceID,
		"executor_address", job.executorAddress,
		"validator_slot", job.validatorSlot,
		"validation_flow", string(job.flow),
		"lease_status", conflict.Status,
		"lease_owner", conflict.Owner,
		"lease_instance_id", conflict.InstanceID,
		"lease_hostname", conflict.Hostname,
		"lease_stale", conflict.Stale,
	}
	if !conflict.ClaimedAt.IsZero() {
		kv = append(kv,
			"lease_claimed_at", conflict.ClaimedAt.UTC().Format(time.RFC3339),
			"lease_age", time.Since(conflict.ClaimedAt).Truncate(time.Second).String())
	}
	if conflict.Detail != "" {
		kv = append(kv, "lease_detail", conflict.Detail)
	}
	observability.Log(ctx, level, msg, observability.StageValidationFinished,
		observability.WhereHostValidate, h.escrowID, observability.ReasonValidationLeased, conflict, kv...)
}

func (h *Host) stampValidationCooldown(inferenceID uint64) {
	h.mu.Lock()
	h.validationCooldown[inferenceID] = time.Now().Add(validationCooldown)
	h.mu.Unlock()
}

// holdValidationCooldown keeps the inference out of the validation queue until
// it is no longer a candidate. Used for a skipped lease, which nothing reclaims.
func (h *Host) holdValidationCooldown(inferenceID uint64) {
	h.mu.Lock()
	h.validationCooldown[inferenceID] = time.Time{}
	h.mu.Unlock()
}

// inferenceValidatable reports whether collectValidationJobs would consider rec.
// A cooldown hold is dropped once this is false.
func (h *Host) inferenceValidatable(rec *types.InferenceRecord) bool {
	if rec == nil {
		return false
	}
	if rec.Status != types.StatusFinished && rec.Status != types.StatusChallenged {
		return false
	}
	if h.SlotIDs()[rec.ExecutorSlot] {
		return false
	}
	for slot := range h.SlotIDs() {
		if rec.ValidatedBy.IsSet(slot) {
			return false
		}
	}
	return true
}

func (h *Host) releaseValidationLease(ctx context.Context, inferenceID uint64) {
	if h.validationRecorder == nil {
		return
	}
	if err := h.validationRecorder.ReleaseValidationLease(ctx, h.escrowID, inferenceID); err != nil {
		logging.Error("release validation lease failed",
			"subsystem", "host",
			"inference_id", inferenceID,
			"error", err,
		)
	}
}

func validationResultLabel(valid bool) string {
	if valid {
		return "valid"
	}
	return "invalid"
}

// AccumulateGossipSig verifies and stores a signature received via gossip.
// The sig must recover to group[senderSlot] and the stateHash must match the
// stored DiffRecord for that nonce.
func (h *Host) AccumulateGossipSig(nonce uint64, stateHash, sig []byte, senderSlot uint32) error {
	h.mu.Lock()
	defer h.mu.Unlock()

	if h.verifier == nil || h.store == nil {
		return fmt.Errorf("host not configured for sig accumulation (verifier=%v, store=%v)", h.verifier != nil, h.store != nil)
	}

	// A shared HA store can be ahead of this replica's applied machine. A
	// durable root alone does not authenticate the signer at that nonce.
	if types.RequiresMainnetHeightProof(h.sm.ProtocolVersion()) && nonce > h.sm.LatestNonce() {
		return fmt.Errorf("gossip nonce %d has not been applied locally", nonce)
	}

	expected, ok := h.slotToAddr[senderSlot]
	if !ok {
		return fmt.Errorf("sender slot %d not in group", senderSlot)
	}

	// Verify sig recovers to the expected address.
	sigContent := &types.StateSignatureContent{
		StateRoot: stateHash,
		EscrowId:  h.escrowID,
		Nonce:     nonce,
	}
	sigData, mErr := proto.Marshal(sigContent)
	if mErr != nil {
		return fmt.Errorf("marshal sig content: %w", mErr)
	}
	addr, err := h.verifier.RecoverAddress(sigData, sig)
	if err != nil {
		return fmt.Errorf("recover address: %w", err)
	}
	actors := h.SlotActorsAt(nonce)
	if !actors.Allows(senderSlot, addr) {
		return fmt.Errorf("sig from slot %d: expected %s, got %s", senderSlot, expected, addr)
	}

	// Verify stateHash matches stored record.
	records, err := h.store.GetDiffs(h.escrowID, nonce, nonce)
	if err != nil || len(records) == 0 {
		return fmt.Errorf("no stored diff at nonce %d", nonce)
	}
	if !bytes.Equal(records[0].StateHash, stateHash) {
		return fmt.Errorf("state hash mismatch at nonce %d: stored %x, gossip %x", nonce, records[0].StateHash, stateHash)
	}

	// Store sig for all slots owned by this validator address (use cold address for lookup).
	storeAddr := addr
	if addr != expected {
		storeAddr = expected
	}
	for _, slot := range h.addrToSlots[storeAddr] {
		if types.RequiresMainnetHeightProof(h.sm.ProtocolVersion()) && !actors.Allows(slot, addr) {
			continue
		}
		if err := h.store.AddSignature(h.escrowID, nonce, slot, sig); err != nil {
			return err
		}
	}
	h.checkFinalization(nonce)
	return nil
}

// ApplyRecoveredDiffs applies diffs fetched during gossip recovery.
// Returns GossipSig for each successfully applied nonce.
func (h *Host) ApplyRecoveredDiffs(ctx context.Context, diffs []types.Diff) ([]types.GossipSig, error) {
	h.mu.Lock()
	defer h.mu.Unlock()

	var sigs []types.GossipSig

	for _, diff := range diffs {
		if err := h.applyAndPersistReconciling(ctx, diff); err != nil {
			return sigs, fmt.Errorf("apply recovered diff nonce %d: %w", diff.Nonce, err)
		}

		// Sign state with acceptance check (same path as HandleRequest).
		stateSig, root, nonce, err := h.signIfAccepted(ctx, nil)
		if err != nil {
			return sigs, fmt.Errorf("sign recovered state: %w", err)
		}

		if stateSig != nil && h.store != nil {
			for _, slotID := range h.stateSigningSlots(nonce) {
				sigs = append(sigs, types.GossipSig{
					Nonce:     nonce,
					StateHash: root,
					Sig:       stateSig,
					SlotID:    slotID,
				})
			}
		}
	}

	return sigs, nil
}

// ChallengeReceipt is called by a verifying host to challenge the executor.
// It applies missing diffs, checks if this host is the executor for the given
// inference, verifies the payload fields, signs an executor receipt, and triggers
// async execution. Returns the receipt signature and confirmed_at timestamp,
// or nil if this host cannot produce a receipt (not executor, inference not pending, etc).
//
// On payload validation error, returns (nil, 0, nil) -- not an error, because the
// executor IS reachable. The verifier should already have caught bad payloads
// before forwarding (defense-in-depth).
func (h *Host) ChallengeReceipt(ctx context.Context, inferenceID uint64, payload *InferencePayload, diffs []types.Diff) ([]byte, int64, error) {
	wires, err := diffWiresFromDiffs(diffs)
	if err != nil {
		return nil, 0, err
	}
	return h.ChallengeReceiptWire(ctx, inferenceID, payload, wires, diffs)
}

func (h *Host) LatestNonce() uint64 {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.sm.LatestNonce()
}

// LastFinalized returns the highest nonce marked as finalized (>2/3 sigs).
func (h *Host) LastFinalized() (uint64, error) {
	if h.store == nil {
		return 0, fmt.Errorf("no storage configured")
	}
	return h.store.LastFinalized(h.escrowID)
}

// checkFinalization checks if a nonce has enough sigs (>2/3) and marks it finalized.
func (h *Host) checkFinalization(nonce uint64) {
	if h.store == nil {
		return
	}
	sigs, err := h.store.GetSignatures(h.escrowID, nonce)
	if err != nil {
		return
	}
	weight := len(sigs)
	if types.RequiresMainnetHeightProof(h.sm.ProtocolVersion()) {
		// Shared rows can have been written by another replica. Validate the
		// actual signatures before counting participant weight, not row count.
		if nonce > h.sm.LatestNonce() {
			return
		}
		records, err := h.store.GetDiffs(h.escrowID, nonce, nonce)
		if err != nil || len(records) != 1 {
			return
		}
		content, err := proto.Marshal(&types.StateSignatureContent{StateRoot: records[0].StateHash, EscrowId: h.escrowID, Nonce: nonce})
		if err != nil {
			return
		}
		verifier := h.verifier
		if verifier == nil {
			verifier = signing.NewSecp256k1Verifier()
		}
		actors := h.SlotActorsAt(nonce)
		counted := make(map[string]bool)
		weight = 0
		for slot, sig := range sigs {
			recovered, err := verifier.RecoverAddress(content, sig)
			if err != nil || !actors.Allows(slot, recovered) {
				continue
			}
			cold := h.slotToAddr[slot]
			if !counted[cold] {
				counted[cold] = true
				weight += len(h.addrToSlots[cold])
			}
		}
	}
	threshold := 2*len(h.group)/3 + 1
	if weight >= threshold {
		if err := h.store.MarkFinalized(h.escrowID, nonce); err != nil {
			logging.Debug("mark finalized failed", "subsystem", "host", "nonce", nonce, "error", err)
			return
		}
		if h.gsp != nil {
			h.gsp.PruneBelow(nonce)
		}
	}
}

// GetSignatures returns accumulated signatures for a nonce from storage.
func (h *Host) GetSignatures(nonce uint64) (map[uint32][]byte, error) {
	if h.store == nil {
		return nil, fmt.Errorf("no storage configured")
	}
	return h.store.GetSignatures(h.escrowID, nonce)
}

// stateSigningSlots rechecks startup slot ownership against the exact state
// nonce. A replica can outlive its warm grant or a sequenced nonce revoke.
// Host membership is immutable; the state machine synchronizes its own reads.
func (h *Host) stateSigningSlots(nonce uint64) []uint32 {
	if !types.RequiresMainnetHeightProof(h.sm.ProtocolVersion()) {
		return h.sortedSlots
	}
	actors := h.SlotActorsAt(nonce)
	var slots []uint32
	for _, slot := range h.sortedSigningSlots {
		if actors.Allows(slot, h.signer.Address()) {
			slots = append(slots, slot)
		}
	}
	return slots
}

type mainnetTipObservation struct {
	header           *blocks.Header
	receivedAt       time.Time
	validUntil       time.Time
	checkpointHeight int64
	checkpointHash   []byte
}

// signState marshals StateSignatureContent{root, escrowID, nonce} and signs it.
func (h *Host) signState(ctx context.Context, nonce uint64, root []byte, observations ...mainnetTipObservation) ([]byte, []uint32, error) {
	if h.store != nil && types.RequiresMainnetHeightProof(h.sm.ProtocolVersion()) {
		meta, err := h.store.GetSessionMeta(h.escrowID)
		if err != nil {
			return nil, nil, fmt.Errorf("%w: host admission prefix: %v", types.ErrHeaderPending, err)
		}
		if meta.HostAdmissionNonce < nonce {
			return nil, nil, fmt.Errorf("%w: unchecked host history through nonce %d", types.ErrHeaderPending, nonce)
		}
	}
	slots := h.stateSigningSlots(nonce)
	if len(slots) == 0 {
		return nil, nil, types.ErrWarmKeyUnconfirmed
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	var requestTip func() *blocks.Header
	if len(observations) > 0 {
		requestTip = func() *blocks.Header { return h.reusableMainnetTip(observations[0], time.Now()) }
	}
	if err := h.sm.CheckMainnetHeightFreshnessWithTip(ctx, time.Now(), requestTip); err != nil {
		return nil, nil, err
	}
	sigContent := &types.StateSignatureContent{StateRoot: root, EscrowId: h.escrowID, Nonce: nonce}
	sigData, err := proto.Marshal(sigContent)
	if err != nil {
		return nil, nil, fmt.Errorf("marshal state sig content: %w", err)
	}
	sig, err := h.signer.Sign(sigData)
	return sig, slots, err
}

func (h *Host) reusableMainnetTip(observation mainnetTipObservation, now time.Time) *blocks.Header {
	until := observation.receivedAt.Add(time.Second)
	if observation.validUntil.Before(until) {
		until = observation.validUntil
	}
	if observation.header == nil || !now.Before(until) {
		return nil
	}
	cp := h.sm.MainnetCheckpoint()
	if cp.Height != observation.checkpointHeight || !bytes.Equal(cp.Hash, observation.checkpointHash) {
		return nil
	}
	return observation.header
}

// signProposer marshals msg and signs it, returning the proposer signature.
func (h *Host) signProposer(msg proto.Message) ([]byte, error) {
	return h.signProposerContext(context.Background(), msg)
}

func (h *Host) signProposerContext(ctx context.Context, msg proto.Message) ([]byte, error) {
	if types.RequiresMainnetHeightProof(h.sm.ProtocolVersion()) {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		var slot uint32
		switch m := msg.(type) {
		case *types.MsgFinishInference:
			slot = m.ExecutorSlot
		case *types.MsgValidation:
			slot = m.ValidatorSlot
		case *types.MsgValidationVote:
			slot = m.VoterSlot
		default:
			return nil, types.ErrWarmKeyUnconfirmed
		}
		if !h.signingCandidates[slot] || !h.sm.HostSlotActorsWithContext(ctx, 100*time.Millisecond).Allows(slot, h.signer.Address()) {
			return nil, types.ErrWarmKeyUnconfirmed
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}
	}
	data, err := types.CanonicalSignedBytes(msg)
	if err != nil {
		return nil, fmt.Errorf("marshal proposer msg: %w", err)
	}
	return h.signer.Sign(data)
}

// VerifyPayload checks that an InferencePayload matches the expected on-chain fields
// and that those accounting fields cover the actual prompt workload.
// Used by both executor (signReceipt) and verifier (VerifyRefusedTimeout) paths.
func VerifyPayload(p *InferencePayload, promptHash []byte, model string, inputLength, maxTokens uint64) error {
	return VerifyPayloadForSession(p, promptHash, model, inputLength, maxTokens, "")
}

func VerifyPayloadForSession(p *InferencePayload, promptHash []byte, model string, inputLength, maxTokens uint64, version string) error {
	prompt, err := devshard.InspectPromptCommitment(p.Prompt, types.EnforcesPromptShape(version))
	if err != nil {
		return fmt.Errorf("%w: %w", types.ErrPromptHashMismatch, err)
	}
	if !bytes.Equal(prompt.Hash, promptHash) {
		return types.ErrPromptHashMismatch
	}
	if p.InputLength != inputLength {
		return fmt.Errorf("%w: input_length %d vs %d", types.ErrPayloadMismatch, p.InputLength, inputLength)
	}
	if p.MaxTokens != maxTokens {
		return fmt.Errorf("%w: max_tokens %d vs %d", types.ErrPayloadMismatch, p.MaxTokens, maxTokens)
	}
	if p.Model != model {
		return fmt.Errorf("%w: model %s vs %s", types.ErrPayloadMismatch, p.Model, model)
	}
	if err := verifyPayloadWorkload(p, prompt); err != nil {
		return err
	}
	return nil
}

// verifyPayloadWorkload binds signed accounting fields to the prompt body the
// executor will run: input_length must equal prompt byte length (gateway
// convention), and declared max_tokens must cover the effective body limit.
func verifyPayloadWorkload(p *InferencePayload, prompt devshard.PromptCommitment) error {
	promptLen := uint64(len(p.Prompt))
	if p.InputLength != promptLen {
		return fmt.Errorf("%w: input_length %d != prompt bytes %d", types.ErrPayloadMismatch, p.InputLength, promptLen)
	}
	if !prompt.HasRequestShape {
		return fmt.Errorf("%w: expected a prompt JSON object", types.ErrPayloadMismatch)
	}
	bodyMaxTokens := uint64(calculations.DefaultMaxTokens)
	if prompt.TokenLimit != nil {
		bodyMaxTokens = *prompt.TokenLimit
	}
	if bodyMaxTokens > p.MaxTokens {
		return fmt.Errorf("%w: prompt max_tokens %d exceeds declared %d", types.ErrPayloadMismatch, bodyMaxTokens, p.MaxTokens)
	}
	if p.MaxTokens < state.MinReservationTokens {
		return fmt.Errorf("%w: declared max_tokens %d below floor %d", types.ErrPayloadMismatch, p.MaxTokens, state.MinReservationTokens)
	}
	return nil
}
