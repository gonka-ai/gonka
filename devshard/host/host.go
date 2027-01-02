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

// See docs/host.md, "Executor receipt".
var receiptMarshal = proto.MarshalOptions{Deterministic: true}

const finishGossipGraceRotations uint64 = 2

type InferencePayload struct {
	Prompt      []byte
	Model       string
	InputLength uint64
	MaxTokens   uint64
	StartedAt   int64
}

type HostRequest struct {
	Diffs                        []types.Diff
	Nonce                        uint64
	Payload                      *InferencePayload
	ForceHeightSyncAnchor        bool
	LogprobsOptimizationOverride *bool
	HeightSyncEscrow             *heightsync.EscrowHeightSyncHints
	ChatFrames                   *ChatFrameSchedule
	PromptHash                   []byte
	FrameSignerAllowed           func(address string) bool
	FrameSignerAllowedAny        func(ctx context.Context, addrs []string) bool
}

type ChatFrameSchedule struct {
	Join      uint32 `json:"join,omitempty"`
	SignEvery uint32 `json:"sign_every,omitempty"`
}

type HostResponse struct {
	StateSig           []byte
	StateHash          []byte
	Nonce              uint64
	Receipt            []byte
	ConfirmedAt        int64
	ObservedHeight     uint64
	ObservedBlockHash  []byte
	ObservedTimeMs     int64
	EnvelopeHeight     uint64
	HasEnvelope        bool
	Mempool            []*types.DevshardTx
	ExecutionJob       *devshard.ExecuteRequest
	CachedResponseBody []byte
	StreamBytesRead    int64
	InferenceID        uint64
	PromptHash         []byte
	ReceiptExpected    bool
	ReceiptReason      observability.Reason
	ExecutionExpected  bool

	ReceivedResponseHashes [][32]byte
	ChatFrames             ChatFrameCheck
}

type ChatFrameCheck struct {
	Frames                 uint64
	Signed                 uint64
	Invalid                string
	TokenCounts            []uint64
	TokenCount             uint64
	ContentTokens          uint64
	TokenCountMismatch     bool
	TokenCountEvent        int
	TokenCountEventClaimed uint64
	TokenCountEventActual  uint64
	DoneWithoutFinish      bool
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
	lookupStored      bool
}

type StoredResponse func(ctx context.Context, escrowID string, inferenceID, epochID uint64) ([]byte, error)

type AcceptanceChecker interface {
	Check(st types.EscrowState, applied []*types.DevshardTx) error
}

const (
	defaultValidationWorkers   = 20
	defaultValidationQueueSize = 20_000
	validationCooldown         = 30 * time.Second

	defaultExecutionBudget = 32 * time.Minute

	finishObsMinRetention = 2 * time.Hour
	finishObsPruneEvery   = time.Minute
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

// See docs/host.md, "Handling a request".
type Host struct {
	mu                 sync.Mutex
	writer             diffWriter
	sm                 *state.StateMachine
	signer             signing.Signer
	verifier           signing.Verifier
	engine             devshard.InferenceEngine
	validator          devshard.ValidationEngine
	validationRecorder devshard.ValidationCompletionRecorder
	escrowID           string
	epochID            uint64
	slotIDs            map[uint32]bool
	group              []types.SlotAssignment
	mempool            *Mempool
	checker            AcceptanceChecker
	store              storage.Storage
	gsp                gossipRelay
	availability       devshard.AvailabilityProvider

	snapshotInFlight      atomic.Bool
	validationObsInFlight atomic.Int32

	slotToAddr  map[uint32]string
	addrToSlots map[string][]uint32

	sortedSlots        []uint32
	executing          map[uint64]struct{}
	validating         map[uint64]struct{}
	validationCooldown map[uint64]time.Time
	validationQueue    chan validateJob
	storedResponse     StoredResponse
	ownSeed            int64

	validationLifecycleMu sync.RWMutex
	validationStartOnce   sync.Once
	validationCloseOnce   sync.Once
	validationClosed      bool
	validationCtx         context.Context
	validationCancel      context.CancelFunc
	validationWorkers     sync.WaitGroup

	maxNonce devshard.MaxNonceProvider

	oracle blocks.BlockOracle

	answerNow   func() time.Time
	answerAfter func(time.Duration) <-chan time.Time
	answerHolds answerHolds

	peerSeen     *heightsync.PeerSeen
	heartbeatCfg heightsync.HeartbeatConfig

	repairCfg       heightsync.RepairConfig
	repairBudget    *heightsync.RepairBudget
	repairResponder *heightsync.RepairResponderBudget
	repairProbe     heightsync.RepairProbeFn
	repairInFlight  atomic.Bool
	closeReady      *heightsync.CloseReady

	finishObs         map[uint64]inferenceFinishObs
	finishObsPrunedAt time.Time

	ownFinishWrites       sync.WaitGroup
	ownFinishStoreMissing atomic.Bool
	ownFinishReloadDue    atomic.Bool
}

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

	if len(slotIDs) == 0 {
		warmKeys := sm.WarmKeys()
		for slotID, warmAddr := range warmKeys {
			if warmAddr == addr {
				slotIDs[slotID] = true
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
	if sm.LatestNonce() > 0 {
		h.reloadOwnFinishes()
	}
	return h, nil
}

func (h *Host) installOwedValidations() {
	mySlots := h.slotIDs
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
	})
	h.ownFinishWrites.Wait()
}

func (h *Host) HostMempool() *Mempool { return h.mempool }

type HostOption func(*Host)

func WithStorage(s storage.Storage) HostOption {
	return func(h *Host) { h.store = s }
}

func WithEpochID(epochID uint64) HostOption {
	return func(h *Host) { h.epochID = epochID }
}

func WithStoredResponse(load StoredResponse) HostOption {
	return func(h *Host) { h.storedResponse = load }
}

func WithVerifier(v signing.Verifier) HostOption {
	return func(h *Host) { h.verifier = v }
}

type gossipRelay interface {
	BroadcastTxs(ctx context.Context, txs []*types.DevshardTx)
	PruneBelow(nonce uint64)
}

func WithGossip(g gossipRelay) HostOption {
	return func(h *Host) { h.gsp = g }
}

func WithValidator(v devshard.ValidationEngine) HostOption {
	return func(h *Host) { h.validator = v }
}

func WithValidationCompletionRecorder(r devshard.ValidationCompletionRecorder) HostOption {
	return func(h *Host) { h.validationRecorder = r }
}

func WithAvailabilityProvider(p devshard.AvailabilityProvider) HostOption {
	return func(h *Host) { h.availability = p }
}

func WithMaxNonceProvider(p devshard.MaxNonceProvider) HostOption {
	return func(h *Host) { h.maxNonce = p }
}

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

var ErrNoChainOracle = errors.New("host: no chain oracle configured")

var testChainTip blocks.BlockOracle

func SetTestChainTip(o blocks.BlockOracle) { testChainTip = o }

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

func WithChainOracle(o blocks.BlockOracle) HostOption {
	return func(h *Host) {
		if o != nil {
			h.oracle = o
		}
	}
}

func WithHeartbeatConfig(cfg heightsync.HeartbeatConfig) HostOption {
	return func(h *Host) {
		h.heartbeatCfg = cfg
	}
}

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

func (h *Host) StateHead() (uint64, []byte, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	root, err := h.sm.ComputeStateRoot()
	return h.sm.LatestNonce(), root, err
}

func (h *Host) MempoolTxs() []*types.DevshardTx {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.mempool.Txs()
}

func (h *Host) InferenceMempoolTxs(inferenceID uint64, limit int) []*types.DevshardTx {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.mempool.inferenceTxs(inferenceID, limit)
}

// See docs/host.md, "Mempool and recovery gossip".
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
func (h *Host) SlotIDs() map[uint32]bool      { return h.slotIDs }

func (h *Host) PrimarySlot() uint32 { return h.sortedSlots[0] }

func (h *Host) IsGroupMemberAddr(addr string) bool {
	_, ok := h.addrToSlots[addr]
	return ok
}

func (h *Host) OwedValidationIDs() []uint64 {
	return h.sm.OwedValidationIDs()
}

func (h *Host) SnapshotState() types.EscrowState {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.sm.SnapshotState()
}

func (h *Host) SnapshotForTimeout(inferenceID uint64) (types.EscrowState, *types.InferenceRecord, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.sm.SnapshotWithInference(inferenceID)
}

func (h *Host) IsWarmKeyAddress(addr string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.sm.IsWarmKeyAddress(addr)
}

func (h *Host) Signer() signing.Signer { return h.signer }

// See docs/host.md, "Signatures and finalization".
func (h *Host) SlotActors() signing.SlotActors {
	authz := make(map[[2]string]bool, 2)
	return signing.SlotActors{
		SlotKeys: h.slotToAddr,
		WarmKeys: h.sm.WarmKeys(),
		AcceptWarm: func(_ uint32, recovered, expected string) bool {
			pair := [2]string{recovered, expected}
			ok, seen := authz[pair]
			if !seen {
				ok = h.sm.CheckWarmKey(recovered, expected)
				authz[pair] = ok
			}
			return ok
		},
	}
}

func (h *Host) HeightSyncEscrowHints(defaultK, defaultSlots uint64) *heightsync.EscrowHeightSyncHints {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.sm.HeightSyncEscrowHints(defaultK, defaultSlots)
}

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

func (h *Host) ChainOracle() blocks.BlockOracle { return h.oracle }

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
	if err := ctx.Err(); err != nil {
		h.mu.Unlock()
		return nil, err
	}

	needOracle := h.oracleNeededLocked(req, newlyApplied)
	h.mu.Unlock()
	hdr, hdrErr := h.latestHeaderIf(ctx, needOracle)
	h.mu.Lock()

	h.maybeAckHeartbeatsLocked(newlyApplied, hdr, hdrErr)
	h.noteCloseReadyLocked(newlyApplied, hdr, hdrErr)

	receipt, confirmedAt, job, cachedBody, receiptOutcome, err := h.signReceipt(ctx, req, hdr, hdrErr, appliedNonce(newlyApplied, req.Nonce))
	if err != nil {
		h.mu.Unlock()
		return nil, err
	}

	stateSig, root, nonce, err := h.signIfAccepted(lastAppliedTxs)
	if err != nil {
		h.mu.Unlock()
		return nil, observability.Classify(observability.ReasonStateSignErr, observability.WhereHostSignState, err)
	}
	if stateSig == nil {
		observability.Log(ctx, observability.LevelInfo, "state signature withheld", observability.StageReceipt, observability.WhereHostSignState, h.escrowID, observability.ReasonStateSignatureWithheld, nil,
			"inference_id", receiptOutcome.inferenceID,
			"nonce", nonce)
	}

	validationJobs := h.collectValidationJobs()

	var staleFinishes []*types.DevshardTx
	if diffsApplied {
		staleFinishes = h.collectStaleFinishesLocked()
	}

	h.mu.Unlock()

	h.reloadOwnFinishesIfDue()

	if body := h.resolveStoredResponse(ctx, &receiptOutcome); body != nil {
		cachedBody = body
	}

	for _, vj := range validationJobs {
		h.enqueueValidation(vj)
	}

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
		Mempool:            h.mempool.Txs(),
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

// See docs/host.md, "Nonce limit".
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

// See docs/host-diff-writer.md, "Gaps and stale replicas".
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

func (h *Host) ApplyCatchUpDiffs(diffs []types.Diff) {
	h.mu.Lock()
	_, _ = h.applyDiffsLocked(context.Background(), diffs)
	staleFinishes := h.collectStaleFinishesLocked()
	h.mu.Unlock()

	if len(staleFinishes) > 0 && h.gsp != nil {
		go h.broadcastTxsBestEffort(staleFinishes)
	}
}

func (h *Host) broadcastTxsBestEffort(txs []*types.DevshardTx) {
	h.gsp.BroadcastTxs(context.Background(), txs)
}

func (h *Host) collectStaleFinishesLocked() []*types.DevshardTx {
	if h.gsp == nil {
		return nil
	}
	grace := finishGossipGraceRotations * uint64(len(h.group))
	return h.mempool.StaleFinishes(h.sm.LatestNonce(), grace)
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

func (h *Host) signIfAccepted(applied []*types.DevshardTx) (stateSig, root []byte, nonce uint64, err error) {
	nonce = h.sm.LatestNonce()
	root, err = h.sm.ComputeStateRoot()
	if err != nil {
		return nil, nil, 0, fmt.Errorf("compute state root: %w", err)
	}

	if h.checker != nil {
		if err := h.checker.Check(h.sm.SnapshotState(), applied); err != nil {
			return nil, root, nonce, nil
		}
	}

	sig, err := h.signState(nonce, root)
	if err != nil {
		return nil, nil, 0, fmt.Errorf("sign state root: %w", err)
	}
	stateSig = sig

	if h.store != nil {
		for slotID := range h.slotIDs {
			if err := h.store.AddSignature(h.escrowID, nonce, slotID, sig); err != nil {
				logging.Debug("store own sig failed", "subsystem", "host", "nonce", nonce, "error", err)
			}
		}
		h.checkFinalization(nonce)
	}

	return stateSig, root, nonce, nil
}

var errConfirmAwaitingHeader = errors.New("confirm awaiting a block header")

// See docs/host.md, "Executor receipt".
func (h *Host) confirmStartLocked(inferenceID uint64, rec types.InferenceRecord, hdr *blocks.Header, hdrErr error) (*types.MsgConfirmStart, error) {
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

// See docs/host.md, "Authorization comes from applied state".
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

	inferenceID := req.Nonce
	outcome.inferenceID = inferenceID
	executorSlot := h.group[inferenceID%uint64(len(h.group))].SlotID
	if !h.slotIDs[executorSlot] {
		return nil, 0, nil, nil, outcome, nil
	}
	outcome.receiptExpected = true

	rec, ok := h.sm.GetInference(inferenceID)
	if !ok {
		outcome.reason = observability.ReasonInferenceDisappeared
		return nil, 0, nil, nil, outcome, nil
	}

	if err := VerifyPayloadForSession(req.Payload, rec.PromptHash, rec.Model, rec.InputLength, rec.MaxTokens, h.sm.ProtocolVersion()); err != nil {
		return nil, 0, nil, nil, outcome, observability.Classify(observability.ReasonPayloadVerifyErr, observability.WhereHostSignReceipt, err)
	}
	outcome.promptHash = append([]byte(nil), rec.PromptHash...)

	_, alreadyExecuting := h.executing[inferenceID]
	if rec.Status != types.StatusPending {
		finishQueued := h.mempool.HasFinish(inferenceID)
		switch {
		case alreadyExecuting:
			outcome.reason = observability.ReasonAlreadyExecuting
		case h.storedResponse != nil && replayableStatus(rec.Status, finishQueued):
			outcome.lookupStored = true
		case h.storedResponse != nil && rec.Status == types.StatusStarted:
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

	if alreadyExecuting {
		outcome.reason = observability.ReasonAlreadyExecuting
		return sig, confirmedAt, nil, nil, outcome, nil
	}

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

func appliedNonce(diffs []types.Diff, nonce uint64) bool {
	for _, diff := range diffs {
		if diff.Nonce == nonce {
			return true
		}
	}
	return false
}

// See docs/host.md, "A repeated request".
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

func (h *Host) executeAsync(ctx context.Context, job *devshard.ExecuteRequest) {
	execCtx, cancel := h.ExecutionContext(ctx)
	go func() {
		defer cancel()
		_, _ = h.RunExecution(execCtx, job)
	}()
}

// See docs/host.md, "The run is detached from the request".
func (h *Host) ExecutionContext(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(ctx), h.executionBudget())
}

func (h *Host) RunExecutionDetached(ctx context.Context, job *devshard.ExecuteRequest) {
	job.ResponseWriter = nil
	h.executeAsync(ctx, job)
}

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

// See docs/host.md, "Execution".
func (h *Host) RunExecution(ctx context.Context, job *devshard.ExecuteRequest) (*devshard.ExecuteResult, error) {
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
	proposerSig, err := h.signProposer(finishMsg)
	if err != nil {
		return result, observability.FailReceiptOrphan(ctx, h.escrowID,
			observability.ReasonSignFinishErr, observability.WhereHostPublishFinish,
			observability.StageFinished, "sign finish msg failed", err, "inference_id", inferenceID)
	}
	finishMsg.ProposerSig = proposerSig

	finishTx := &types.DevshardTx{Tx: &types.DevshardTx_FinishInference{
		FinishInference: finishMsg,
	}}
	h.mempool.Add(MempoolEntry{Tx: finishTx, ProposedAt: diffNonce})
	h.persistOwnFinishAsync(inferenceID, finishTx)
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

// See docs/host.md, "What is queued".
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
			validatorSlot:   h.sortedSlots[0],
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

var validationEnqueueStopped atomic.Bool

// See docs/host.md, "Shutdown and rolling update".
func StopValidationEnqueue() {
	validationEnqueueStopped.Store(true)
}

func resetValidationEnqueueForTest() {
	validationEnqueueStopped.Store(false)
}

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

func (h *Host) ownMempoolValidationIDs() map[uint64]struct{} {
	var ids map[uint64]struct{}
	for _, tx := range h.mempool.Txs() {
		var id uint64
		if v := tx.GetValidation(); v != nil && h.slotIDs[v.ValidatorSlot] {
			id = v.InferenceId
		} else if v := tx.GetValidationVote(); v != nil && h.slotIDs[v.VoterSlot] {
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
	for _, tx := range h.mempool.Txs() {
		if v := tx.GetValidation(); v != nil && v.InferenceId == infID {
			if h.slotIDs[v.ValidatorSlot] {
				return true
			}
		}
		if v := tx.GetValidationVote(); v != nil && v.InferenceId == infID {
			if h.slotIDs[v.VoterSlot] {
				return true
			}
		}
	}
	return false
}

// See docs/host.md, "Leases and cooldown".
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
	if validationEnqueueStopped.Load() {
		return
	}
	ctx, _ = logging.WithRequestID(ctx, fmt.Sprintf("validate-%d", job.inferenceID))
	observability.IncValidation(observability.StageValidationStarted, observability.MetricStatusOK)
	observability.Log(ctx, observability.LevelInfo, "validation started", observability.StageValidationStarted, observability.WhereHostValidate, h.escrowID, "", nil,
		"inference_id", job.inferenceID,
		"executor_address", job.executorAddress,
		"validator_slot", job.validatorSlot,
		"validation_flow", string(job.flow))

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
			return
		}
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

func (h *Host) holdValidationCooldown(inferenceID uint64) {
	h.mu.Lock()
	h.validationCooldown[inferenceID] = time.Time{}
	h.mu.Unlock()
}

func (h *Host) inferenceValidatable(rec *types.InferenceRecord) bool {
	if rec == nil {
		return false
	}
	if rec.Status != types.StatusFinished && rec.Status != types.StatusChallenged {
		return false
	}
	if h.slotIDs[rec.ExecutorSlot] {
		return false
	}
	for slot := range h.slotIDs {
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

// See docs/host.md, "Signatures and finalization".
func (h *Host) AccumulateGossipSig(nonce uint64, stateHash, sig []byte, senderSlot uint32) error {
	h.mu.Lock()
	defer h.mu.Unlock()

	if h.verifier == nil || h.store == nil {
		return fmt.Errorf("host not configured for sig accumulation (verifier=%v, store=%v)", h.verifier != nil, h.store != nil)
	}

	expected, ok := h.slotToAddr[senderSlot]
	if !ok {
		return fmt.Errorf("sender slot %d not in group", senderSlot)
	}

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
	if !h.SlotActors().Allows(senderSlot, addr) {
		return fmt.Errorf("sig from slot %d: expected %s, got %s", senderSlot, expected, addr)
	}

	records, err := h.store.GetDiffs(h.escrowID, nonce, nonce)
	if err != nil || len(records) == 0 {
		return fmt.Errorf("no stored diff at nonce %d", nonce)
	}
	if !bytes.Equal(records[0].StateHash, stateHash) {
		return fmt.Errorf("state hash mismatch at nonce %d: stored %x, gossip %x", nonce, records[0].StateHash, stateHash)
	}

	storeAddr := addr
	if addr != expected {
		storeAddr = expected
	}
	for _, slot := range h.addrToSlots[storeAddr] {
		if err := h.store.AddSignature(h.escrowID, nonce, slot, sig); err != nil {
			return err
		}
	}
	h.checkFinalization(nonce)
	return nil
}

func (h *Host) ApplyRecoveredDiffs(ctx context.Context, diffs []types.Diff) ([]types.GossipSig, error) {
	h.mu.Lock()
	defer h.mu.Unlock()

	var sigs []types.GossipSig

	for _, diff := range diffs {
		if err := h.applyAndPersistReconciling(ctx, diff); err != nil {
			return sigs, fmt.Errorf("apply recovered diff nonce %d: %w", diff.Nonce, err)
		}

		stateSig, root, nonce, err := h.signIfAccepted(nil)
		if err != nil {
			return sigs, fmt.Errorf("sign recovered state: %w", err)
		}

		if stateSig != nil && h.store != nil {
			for slotID := range h.slotIDs {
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

func (h *Host) LastFinalized() (uint64, error) {
	if h.store == nil {
		return 0, fmt.Errorf("no storage configured")
	}
	return h.store.LastFinalized(h.escrowID)
}

func (h *Host) checkFinalization(nonce uint64) {
	if h.store == nil {
		return
	}
	sigs, err := h.store.GetSignatures(h.escrowID, nonce)
	if err != nil {
		return
	}
	threshold := 2*len(h.group)/3 + 1
	if len(sigs) >= threshold {
		if err := h.store.MarkFinalized(h.escrowID, nonce); err != nil {
			logging.Debug("mark finalized failed", "subsystem", "host", "nonce", nonce, "error", err)
			return
		}
		if h.gsp != nil {
			h.gsp.PruneBelow(nonce)
		}
	}
}

func (h *Host) GetSignatures(nonce uint64) (map[uint32][]byte, error) {
	if h.store == nil {
		return nil, fmt.Errorf("no storage configured")
	}
	return h.store.GetSignatures(h.escrowID, nonce)
}

func (h *Host) signState(nonce uint64, root []byte) ([]byte, error) {
	sigContent := &types.StateSignatureContent{
		StateRoot: root,
		EscrowId:  h.escrowID,
		Nonce:     nonce,
	}
	sigData, err := proto.Marshal(sigContent)
	if err != nil {
		return nil, fmt.Errorf("marshal state sig content: %w", err)
	}
	return h.signer.Sign(sigData)
}

func (h *Host) signProposer(msg proto.Message) ([]byte, error) {
	data, err := types.CanonicalSignedBytes(msg)
	if err != nil {
		return nil, fmt.Errorf("marshal proposer msg: %w", err)
	}
	return h.signer.Sign(data)
}

// See docs/host.md, "Payload must cover the reservation".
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
