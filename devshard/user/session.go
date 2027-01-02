package user

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"maps"
	"math"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"google.golang.org/protobuf/proto"

	"devshard"
	"devshard/chainoracle/blocks/headertime"
	"devshard/heightsync"
	"devshard/host"
	"devshard/logging"
	"devshard/signing"
	"devshard/state"
	"devshard/storage"
	"devshard/transport"
	"devshard/types"
)

var TimeoutBuffer = 5 * time.Second

const executionFeedPoll = 250 * time.Millisecond

var ErrNilHostResponse = errors.New("nil host response")

var ErrHostResponseRejected = errors.New("host response rejected")

type HostResponseRejectedError struct {
	HostIdx int
	Nonce   uint64
	Err     error
}

func (e *HostResponseRejectedError) Error() string {
	return fmt.Sprintf("%v: host %d at nonce %d: %v", ErrHostResponseRejected, e.HostIdx, e.Nonce, e.Err)
}

func (e *HostResponseRejectedError) Unwrap() error { return e.Err }

func (e *HostResponseRejectedError) Is(target error) bool { return target == ErrHostResponseRejected }

var ErrHostNonceAhead = errors.New("host nonce ahead of session")

var ErrLocalRootUnavailable = errors.New("local post-state root unavailable")

// See devshard/docs/user-timeouts.md, "Verifier queue".
var MaxConcurrentVerifierRPCs = 32

var VerifierQueueWaitTimeout = 120 * time.Second

var VerifyTimeoutSlowLog = 15 * time.Second

const (
	inflightSnapshotLimit = 8
	nonceOutcomeRetention = 1024
	stateRootMismatchSide = "gateway"
)

type nonceOutcome struct {
	confirmedAt               int64
	finished                  bool
	feedBehindLogged          bool
	confirmTimeMismatchLogged bool
}

var (
	ErrNonceFinishedWhileWaiting = errors.New("nonce finished while waiting for the timeout deadline")

	// See devshard/docs/user-timeouts.md, "Outcomes a caller must distinguish".
	ErrTimeoutNotApplied = errors.New("timeout was not applied")

	ErrPreparedAfterCommit = errors.New("nonce committed but its request was not prepared")
)

type TimeoutResult struct {
	Reason        string
	Outcome       string
	DetailReason  string
	Applied       bool
	Votes         int
	Accepted      bool
	ResponseHash  []byte
	VerifyRejects []string
}

var ErrInferenceMissed = errors.New("inference missed")

func HasMsgFinish(txs []*types.DevshardTx, nonce uint64) bool {
	for _, tx := range txs {
		if fi := tx.GetFinishInference(); fi != nil && fi.InferenceId == nonce {
			return true
		}
	}
	return false
}

func finishAppliedStatus(status types.InferenceStatus) bool {
	switch status {
	case types.StatusFinished, types.StatusChallenged, types.StatusValidated, types.StatusInvalidated:
		return true
	default:
		return false
	}
}

func HasMsgTimeout(txs []*types.DevshardTx, nonce uint64) bool {
	for _, tx := range txs {
		if timeout := tx.GetTimeoutInference(); timeout != nil && timeout.InferenceId == nonce {
			return true
		}
	}
	return false
}

func MarshalFinishTx(txs []*types.DevshardTx, inferenceID uint64) []byte {
	for _, tx := range txs {
		if tx == nil {
			continue
		}
		if fi := tx.GetFinishInference(); fi != nil && fi.InferenceId == inferenceID {
			b, err := proto.Marshal(tx)
			if err != nil {
				return nil
			}
			return b
		}
	}
	return nil
}

type HostClient interface {
	Send(ctx context.Context, req host.HostRequest, stream io.Writer, receiptHandler func(*host.HostResponse)) (*host.HostResponse, error)
}

type SignatureFetcher interface {
	GetSignatures(ctx context.Context, nonce uint64) (map[uint32][]byte, error)
}

// See devshard/docs/user-session.md, "In-process client".
type InProcessClient struct {
	Host *host.Host
}

func writeInProcessStreamingChunk(stream io.Writer) {
	fmt.Fprintf(stream, "data: {\"choices\":[{\"delta\":{\"role\":\"assistant\"}}]}\n\n")
	fmt.Fprintf(stream, "data: {\"choices\":[{\"delta\":{\"content\":\"stub\"}}]}\n\n")
	fmt.Fprintf(stream, "data: [DONE]\n\n")
}

func (c *InProcessClient) Send(ctx context.Context, req host.HostRequest, stream io.Writer, receiptHandler func(*host.HostResponse)) (*host.HostResponse, error) {
	resp, err := c.Host.HandleRequest(ctx, req)
	if err != nil {
		return nil, err
	}
	if receiptHandler != nil {
		receiptHandler(resp)
	}
	if resp.ExecutionJob != nil {
		result, execErr := c.Host.RunExecution(ctx, resp.ExecutionJob)
		if execErr != nil {
			logging.Error("deferred execution failed", "subsystem", "in_process_client", "error", execErr)
		} else if stream != nil && result != nil && len(result.ResponseBody) > 0 {
			writeInProcessStreamingChunk(stream)
		}
		resp.Mempool = c.Host.MempoolTxs()
	} else if stream != nil && len(resp.CachedResponseBody) > 0 {
		writeInProcessStreamingChunk(stream)
	}
	return resp, nil
}

func (c *InProcessClient) GetSignatures(_ context.Context, nonce uint64) (map[uint32][]byte, error) {
	if c == nil || c.Host == nil {
		return nil, fmt.Errorf("in-process client has no host")
	}
	return c.Host.GetSignatures(nonce)
}

type InferenceParams struct {
	Model                        string
	Prompt                       []byte
	InputLength                  uint64
	MaxTokens                    uint64
	ContextTotalHint             uint64
	StartedAt                    int64
	Stream                       bool
	ForceHeightSyncAnchor        bool
	LogprobsOptimizationOverride *bool
	ChatFramesEnabled            bool
	ChatFrames                   *host.ChatFrameSchedule
}

type warmCheckKey struct {
	warm string
	cold string
}

type warmCheckResult struct {
	done    chan struct{}
	valid   bool
	retryAt time.Time
}

type cachedSignatureSigner struct {
	signature []byte
	address   string
}

// See devshard/docs/user-session.md, "Locks and published state".
type Session struct {
	mu              sync.Mutex
	warmCheckMu     sync.Mutex
	warmChecks      map[warmCheckKey]*warmCheckResult
	onWarmCheckWait func()
	sm              *state.StateMachine
	signer          signing.Signer
	verifier        signing.Verifier
	escrowID        string
	group           []types.SlotAssignment
	addrToSlots     map[string][]uint32
	participantKeys []string
	clients         []HostClient
	nonce           uint64
	diffs           []types.Diff
	hostSyncNonce   map[int]uint64
	pendingTxs      []*types.DevshardTx
	diffTxByteLimit int
	lastDropped     types.Diff
	pendingTxKeys   map[string]struct{}
	appliedTxKeys   map[string]struct{}

	receivedStreams        map[uint64]waitingReceivedStream
	appliedFinishHashes    map[uint64]waitingAppliedFinish
	servedBindingsPrunedAt time.Time
	servedBindingHandler   ServedBindingHandler

	pinnedFinishIDs   map[uint64]int
	signatures        map[uint64]map[uint32][]byte
	signatureSigners  map[uint64]map[uint32]cachedSignatureSigner
	signedSlots       map[uint64]types.Bitmap128
	store             storage.Storage
	nonceStates       map[uint64]*nonceOutcome
	clockMismatchOnce map[clockMismatchKey]struct{}
	confirmWait       chan struct{}
	verifierQueue     *verifierHostQueue
	diffObserver      func(types.Diff)
	timeoutSink       TimeoutSink
	timeoutLaneOpen   bool
	timeoutFloorMs    int64
	timeoutHanded     map[uint64]struct{}

	signatureWriter    *signatureWriter
	stepTimer          atomic.Pointer[StepTimer]
	publishedNonce     atomic.Uint64
	sigsTrimmedThrough uint64
	hostCatchUp        map[int]catchUpTurn
	catchingUp         []atomic.Int32
	catchUpRefusals    map[int]*catchUpRefusal
	catchUpFaults      map[int]chan struct{}

	chainMaxNonce          atomic.Uint32
	composingFinalizeRound bool

	laggingSyncAt     map[int]uint64
	laggingSyncCtx    context.Context
	laggingSyncCancel context.CancelFunc
	laggingSyncClosed bool
	laggingSyncs      sync.WaitGroup

	sendCatchUpCtx    context.Context
	sendCatchUpCancel context.CancelFunc
	sendCatchUpClosed bool
	sendCatchUps      sync.WaitGroup
	sendCatchUpNext   map[int]*hostCatchUpRun

	snapshotInFlight atomic.Bool

	finalizeInFlight        atomic.Bool
	completionStore         InferenceCompletionStore
	completionDurabilityErr error
	activeInferenceSends    int

	signatureCollectMaxRetries  int
	signatureCollectBaseDelay   time.Duration
	signatureCollectHostTimeout time.Duration

	heightSyncK     uint64
	heightSyncSlots uint64

	heartbeatCfg          heightsync.HeartbeatConfig
	heartbeat             *heightsync.Heartbeat
	turnTracker           *heightsync.TurnTracker
	observedHeight        func() (height uint64, hash []byte, ok bool)
	heartbeatFlushLeft    int
	heartbeatSendFailures []int
	heartbeatRetryAt      []time.Time
	clock                 func() time.Time

	heartbeatLoopOnce sync.Once
	heartbeatClosed   bool
	heartbeatStop     context.CancelFunc
	heartbeatDone     chan struct{}
	bootstrapOnce     sync.Once
	bootstrapStop     context.CancelFunc
	bootstrapDone     chan struct{}
	bootstrapAckFlush bool
	ackFlushInFlight  atomic.Bool
	bootstrapSentAt   time.Time
	heartbeatPoke     chan struct{}

	heightSeedMu               sync.Mutex
	heightSeedMissed           atomic.Bool
	heightSeedPhase            atomic.Uint32
	heightSeedCatalogAdmitted  atomic.Bool
	heightSeedGateUntil        atomic.Int64
	floorGateOpened            atomic.Bool
	floorGate                  atomic.Pointer[floorGateSnap]
	floorGateMu                sync.Mutex
	floorGateWaiters           chan struct{}
	floorGateWaiting           atomic.Int32
	headerWatchCancel          func()
	firstInferenceStarted      atomic.Bool
	heightSeedOK               map[int]struct{}
	heightSeedLast             map[int]seedSlotRecord
	heightSeedSlotCount        int
	heightSeedWaiters          chan struct{}
	requireHeightSeed          bool
	disableHeightSyncHeartbeat bool
	lastTimeoutFloorRound      time.Time
	lastFloorSpanAt            time.Time
	heightSeedLoopOnce         sync.Once
	heightSeedClosed           bool
	heightSeedStop             context.CancelFunc
	heightSeedDoneCh           chan struct{}
	heightSeedSweeps           sync.WaitGroup

	lastContact   []time.Time
	lastPeerSeen  map[uint32][]byte
	lastSyncState map[uint32]string
	peerTips      *transport.HeightSyncPeerTips
	overlap       heightsync.ExchangeOverlap
	anchors       *heightsync.AnchorTally

	heightSyncWired        atomic.Bool
	heightSyncView         atomic.Pointer[heightSyncPublished]
	heightSyncPublishMu    sync.Mutex
	heightSyncDirty        atomic.Bool
	heightSyncLastPubNs    atomic.Int64
	heightSyncPubSeq       atomic.Uint64
	heightSyncPubCount     atomic.Uint64
	heightSyncFlush        *time.Timer
	heightSyncFlushClosed  bool
	heightSyncMinPublishNs atomic.Int64

	quietSettleDelay  time.Duration
	quietSettle       *time.Timer
	quietSettleClosed bool
}

type SessionOption func(*Session)

func WithStorage(s storage.Storage) SessionOption {
	return func(sess *Session) { sess.store = s }
}

// See devshard/docs/height-sync-session.md, "Wiring".
func WithHeightSyncCadence(k, slots uint64) SessionOption {
	return func(sess *Session) {
		sess.heightSyncK = k
		sess.heightSyncSlots = slots
	}
}

func (s *Session) SetHeightSyncCadence(k, slots uint64) {
	s.mu.Lock()
	s.heightSyncK = k
	s.heightSyncSlots = slots
	s.mu.Unlock()
	if k > 0 || slots > 0 {
		s.heightSyncWired.Store(true)
		s.publishHeightSyncViewForce()
	}
}

func (s *Session) heightSyncForceSlotsLocked() uint64 {
	return uint64(len(s.group))
}

func WithDisableHeightSyncHeartbeat(on bool) SessionOption {
	return func(sess *Session) { sess.disableHeightSyncHeartbeat = on }
}

func WithQuietSettleDelay(d time.Duration) SessionOption {
	return func(sess *Session) { sess.quietSettleDelay = d }
}

func (s *Session) SetQuietSettleDelay(d time.Duration) {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if d <= 0 {
		d = DefaultQuietSettleDelay
	}
	s.quietSettleDelay = d
}

func WithHeartbeatConfig(cfg heightsync.HeartbeatConfig) SessionOption {
	return func(sess *Session) { sess.heartbeatCfg = cfg }
}

func WithHeartbeatClock(now func() time.Time) SessionOption {
	return func(sess *Session) {
		if now != nil {
			sess.clock = now
		}
	}
}

func WithObservedHeight(fn func() (height uint64, hash []byte, ok bool)) SessionOption {
	return func(sess *Session) { sess.observedHeight = fn }
}

func (s *Session) SetObservedHeight(fn func() (height uint64, hash []byte, ok bool)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.observedHeight = fn
}

func WithCollectRetry(maxRetries int, baseDelay, hostTimeout time.Duration) SessionOption {
	return func(sess *Session) {
		sess.signatureCollectMaxRetries = maxRetries
		sess.signatureCollectBaseDelay = baseDelay
		sess.signatureCollectHostTimeout = hostTimeout
	}
}

func WithVerifierQueue(q *verifierHostQueue) SessionOption {
	return func(sess *Session) {
		if q != nil {
			sess.verifierQueue = q
		}
	}
}

func NewSession(
	sm *state.StateMachine,
	signer signing.Signer,
	escrowID string,
	group []types.SlotAssignment,
	clients []HostClient,
	verifier signing.Verifier,
	opts ...SessionOption,
) (*Session, error) {
	if err := types.ValidateGroup(group); err != nil {
		return nil, err
	}
	if len(clients) != len(group) {
		return nil, fmt.Errorf("%w: got %d clients for %d slots",
			types.ErrGroupSizeMismatch, len(clients), len(group))
	}
	addrToSlots := make(map[string][]uint32, len(group))
	for _, s := range group {
		addrToSlots[s.ValidatorAddress] = append(addrToSlots[s.ValidatorAddress], s.SlotID)
	}
	sess := &Session{
		sm:                          sm,
		signer:                      signer,
		verifier:                    verifier,
		warmChecks:                  make(map[warmCheckKey]*warmCheckResult),
		escrowID:                    escrowID,
		group:                       group,
		addrToSlots:                 addrToSlots,
		participantKeys:             make([]string, len(group)),
		clients:                     clients,
		hostSyncNonce:               make(map[int]uint64),
		catchingUp:                  make([]atomic.Int32, len(group)),
		pendingTxKeys:               make(map[string]struct{}),
		appliedTxKeys:               make(map[string]struct{}),
		pinnedFinishIDs:             make(map[uint64]int),
		signatures:                  make(map[uint64]map[uint32][]byte),
		signatureSigners:            make(map[uint64]map[uint32]cachedSignatureSigner),
		signedSlots:                 make(map[uint64]types.Bitmap128),
		nonceStates:                 make(map[uint64]*nonceOutcome),
		confirmWait:                 make(chan struct{}),
		verifierQueue:               SharedVerifierQueue,
		diffObserver:                func(types.Diff) {},
		signatureCollectMaxRetries:  3,
		signatureCollectBaseDelay:   2 * time.Second,
		signatureCollectHostTimeout: 30 * time.Second,
	}
	for i, slot := range group {
		sess.participantKeys[i] = slot.ValidatorAddress
	}
	for _, opt := range opts {
		opt(sess)
	}
	if sess.clock == nil {
		sess.clock = time.Now
	}
	if sess.quietSettleDelay <= 0 {
		sess.quietSettleDelay = DefaultQuietSettleDelay
	}
	sess.heartbeat = heightsync.NewHeartbeat(sess.heartbeatCfg)
	sess.heartbeatPoke = make(chan struct{}, 1)
	sess.heartbeat.SetTurnoverWake(sess.pokeHeartbeat)
	slots := uint64(len(group))
	sess.heartbeat.SetRoster(slots, 0)
	cfg := sess.heartbeat.Config()
	sess.turnTracker = heightsync.NewTurnTracker(slots, 0, cfg)
	sess.lastContact = make([]time.Time, len(group))
	sess.heartbeatSendFailures = make([]int, len(group))
	sess.heartbeatRetryAt = make([]time.Time, len(group))
	sess.lastPeerSeen = make(map[uint32][]byte)
	sess.lastSyncState = make(map[uint32]string)
	sess.anchors = heightsync.NewAnchorTally(cfg.AckDeadlineBlocks, 0)
	if sess.heightSyncK > 0 || sess.heightSyncSlots > 0 {
		sess.heightSyncWired.Store(true)
	}
	if sm != nil {
		sm.SetHeaderSourceHook(func(src state.HeaderTimeSource) {
			sess.watchHeaderTimes(src)
		})
	}
	sess.openTimeoutLane()
	return sess, nil
}

// See devshard/docs/user-timeouts.md, "The timeout sink".
func WithTimeoutSink(sink TimeoutSink) SessionOption {
	return func(s *Session) { s.timeoutSink = sink }
}

func txPriority(tx *types.DevshardTx) int {
	switch tx.GetTx().(type) {
	case *types.DevshardTx_ConfirmStart:
		return 0
	case *types.DevshardTx_FinishInference:
		return 1
	case *types.DevshardTx_Validation:
		return 2
	case *types.DevshardTx_ValidationVote:
		return 3
	default:
		return 4
	}
}

type MemoryCounts struct {
	EscrowID        string
	Live            int
	Sealed          int
	RetainedDiffs   int
	PendingTxs      int
	SignatureNonces int
	NonceStates     int
	AppliedTxKeys   int
	PendingTxKeys   int
	HostsCatchingUp int
}

func (s *Session) MemoryCounts() MemoryCounts {
	if s == nil {
		return MemoryCounts{}
	}
	out := MemoryCounts{EscrowID: s.escrowID}
	if s.sm != nil {
		out.Live, out.Sealed = s.sm.LiveAndSealedCounts()
	}
	s.mu.Lock()
	out.RetainedDiffs = len(s.diffs)
	out.PendingTxs = len(s.pendingTxs)
	out.SignatureNonces = len(s.signatures)
	out.NonceStates = len(s.nonceStates)
	out.AppliedTxKeys = len(s.appliedTxKeys)
	out.PendingTxKeys = len(s.pendingTxKeys)
	s.mu.Unlock()
	for i := range s.catchingUp {
		if s.catchingUp[i].Load() > 0 {
			out.HostsCatchingUp++
		}
	}
	return out
}

func (s *Session) diffsForHost(hostIdx int) ([]types.Diff, error) {
	return s.diffRangeLocked(s.hostSyncNonce[hostIdx]+1, s.nonce)
}

// See devshard/docs/user-catch-up-and-recovery.md, "What a request carries".
func (s *Session) inlineCatchUpLocked(hostIdx int, target uint64) (diffs []types.Diff, ok bool, err error) {
	if s.hostSyncNonce[hostIdx] >= target {
		if diffs, err = s.diffRangeLocked(target, target); err != nil {
			return nil, false, err
		}
		return diffs, true, nil
	}
	from := s.hostSyncNonce[hostIdx] + 1
	if from+catchUpChunkSize <= target {
		return nil, false, nil
	}
	diffs, err = s.diffRangeLocked(from, min(s.nonce, from+catchUpChunkSize-1))
	if err != nil {
		return nil, false, err
	}
	if transport.DiffsExceedWireBytes(diffs, catchUpChunkWireBytes) {
		if target >= from && target-from < uint64(len(diffs)) {
			diffs = diffs[:target-from+1]
		}
		if transport.DiffsExceedWireBytes(diffs, catchUpChunkWireBytes) {
			if len(diffs) != 1 || diffs[0].Nonce < target {
				return nil, false, nil
			}
			if transport.DiffsExceedWireBytes(diffs, transport.MaxHostRequestBytes) {
				return nil, false, fmt.Errorf("catch-up diff at nonce %d: %w", from, transport.ErrHostRequestTooLarge)
			}
		}
	}
	return diffs, true, nil
}

func (s *Session) hostCatchUpLock(hostIdx int) catchUpTurn {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.hostCatchUp == nil {
		s.hostCatchUp = make(map[int]catchUpTurn)
	}
	turn, ok := s.hostCatchUp[hostIdx]
	if !ok {
		turn = make(catchUpTurn, 1)
		s.hostCatchUp[hostIdx] = turn
	}
	return turn
}

const maxRetainedDiffs = 256

func (s *Session) firstRetainedNonceLocked() uint64 {
	if len(s.diffs) == 0 {
		return s.nonce + 1
	}
	return s.diffs[0].Nonce
}

func (s *Session) diffRangeLocked(from, to uint64) ([]types.Diff, error) {
	if from > to {
		return nil, nil
	}
	var out []types.Diff
	if first := s.firstRetainedNonceLocked(); s.store != nil && from < first {
		var err error
		out, err = s.storedDiffs(from, min(to, first-1))
		if err != nil {
			return nil, err
		}
	}
	return s.appendRetainedLocked(out, from, to), nil
}

func (s *Session) DiffsAbove(nonce uint64) ([]types.Diff, error) {
	return s.diffRange(nonce+1, s.PublishedNonce())
}

func (s *Session) diffRange(from, to uint64) ([]types.Diff, error) {
	if from > to {
		return nil, nil
	}
	s.mu.Lock()
	first := s.firstRetainedNonceLocked()
	retained := s.appendRetainedLocked(nil, from, to)
	s.mu.Unlock()
	if s.store == nil || from >= first {
		return retained, nil
	}
	stored, err := s.storedDiffs(from, min(to, first-1))
	if err != nil {
		return nil, err
	}
	return append(stored, retained...), nil
}

func (s *Session) storedDiffs(from, to uint64) ([]types.Diff, error) {
	var out []types.Diff
	err := storage.ReadDiffPages(s.store, s.escrowID, from, to, func(page []types.DiffRecord) error {
		for _, rec := range page {
			out = append(out, rec.Diff)
		}
		return nil
	})
	if err != nil {
		logging.Warn("read trimmed diffs from store", "subsystem", "session",
			"escrow", s.escrowID, "from", from, "to", to, "read", len(out), "error", err)
		return nil, err
	}
	return out, nil
}

func (s *Session) appendRetainedLocked(out []types.Diff, from, to uint64) []types.Diff {
	for _, d := range s.diffs {
		if d.Nonce >= from && d.Nonce <= to {
			out = append(out, d)
		}
	}
	return out
}

// See devshard/docs/user-catch-up-and-recovery.md, "Retention".
func (s *Session) dropDiffPrefixLocked() {
	if s.nonce%nonceOutcomeRetention == 0 {
		s.dropSealedOutcomesLocked()
	}
	floor := minHostSyncNonce(s.hostSyncNonce, len(s.group))
	if s.store != nil && len(s.diffs) > maxRetainedDiffs {
		floor = max(floor, s.diffs[len(s.diffs)-maxRetainedDiffs].Nonce-1)
	}
	s.dropSignaturesThroughLocked(floor)
	if len(s.diffs) == 0 || floor == 0 || s.diffs[0].Nonce > floor {
		return
	}
	cut := 0
	for cut < len(s.diffs) && s.diffs[cut].Nonce <= floor {
		cut++
	}
	if cut == 0 {
		return
	}
	if s.store == nil {
		s.lastDropped = s.diffs[cut-1]
	}
	if cut >= len(s.diffs) {
		s.diffs = nil
		return
	}
	kept := make([]types.Diff, len(s.diffs)-cut)
	copy(kept, s.diffs[cut:])
	s.diffs = kept
}

func (s *Session) dropSealedOutcomesLocked() {
	if s.nonce < nonceOutcomeRetention || s.sm == nil {
		return
	}
	cutoff := s.nonce - nonceOutcomeRetention
	for nonce := range s.sm.SealedAtOrBefore(slices.Collect(maps.Keys(s.nonceStates)), cutoff) {
		delete(s.nonceStates, nonce)
		s.dropClockMismatchLocked(nonce)
	}
	s.dropSealedClockMismatchesLocked(cutoff)
}

func (s *Session) dropSealedClockMismatchesLocked(cutoff uint64) {
	if len(s.clockMismatchOnce) == 0 {
		return
	}
	ids := make([]uint64, 0, len(s.clockMismatchOnce))
	seen := make(map[uint64]struct{}, len(s.clockMismatchOnce))
	for key := range s.clockMismatchOnce {
		if _, ok := seen[key.nonce]; ok {
			continue
		}
		seen[key.nonce] = struct{}{}
		ids = append(ids, key.nonce)
	}
	for nonce := range s.sm.SealedAtOrBefore(ids, cutoff) {
		s.dropClockMismatchLocked(nonce)
	}
}

func (s *Session) dropClockMismatchLocked(nonce uint64) {
	delete(s.clockMismatchOnce, clockMismatchKey{nonce: nonce, kind: "refused"})
	delete(s.clockMismatchOnce, clockMismatchKey{nonce: nonce, kind: "execution"})
}

func (s *Session) dropSignaturesThroughLocked(floor uint64) {
	if s.nonce == 0 {
		return
	}
	floor = min(floor, s.nonce-1)
	if floor <= s.sigsTrimmedThrough {
		return
	}
	s.sigsTrimmedThrough = floor
	highest := make(map[[2]string]uint64, len(s.addrToSlots))
	keep := make(map[uint64]struct{})
	for nonce, slotSigs := range s.signatures {
		var root []byte
		var rootErr error
		rootChecked := false
		for slotID, sig := range slotSigs {
			owner := s.sm.SlotAddress(slotID)
			if owner == "" {
				continue
			}
			cached, ok := s.signatureSigners[nonce][slotID]
			if !ok || !bytes.Equal(cached.signature, sig) {
				if !rootChecked {
					root, rootErr = s.expectedStateRootLocked(nonce)
					rootChecked = true
				}
				if rootErr != nil {
					keep[nonce] = struct{}{}
					break
				}
				signer, err := s.recoverStateSignatureAddress(nonce, root, sig)
				if err != nil {
					signer = ""
				}
				cached = cachedSignatureSigner{signature: bytes.Clone(sig), address: signer}
				s.rememberSignatureSignerLocked(nonce, slotID, cached)
			}
			if cached.address == "" {
				continue
			}
			key := [2]string{owner, cached.address}
			highest[key] = max(highest[key], nonce)
		}
	}
	for _, nonce := range highest {
		keep[nonce] = struct{}{}
	}
	for nonce := range s.signatures {
		if _, ok := keep[nonce]; nonce <= floor && !ok {
			delete(s.signatures, nonce)
			delete(s.signatureSigners, nonce)
		}
	}
	for nonce := range s.signedSlots {
		if _, ok := keep[nonce]; nonce <= floor && !ok {
			delete(s.signedSlots, nonce)
		}
	}
}

func (s *Session) rememberSignatureSignerLocked(nonce uint64, slot uint32, cached cachedSignatureSigner) {
	if s.signatureSigners == nil {
		s.signatureSigners = make(map[uint64]map[uint32]cachedSignatureSigner)
	}
	if s.signatureSigners[nonce] == nil {
		s.signatureSigners[nonce] = make(map[uint32]cachedSignatureSigner)
	}
	s.signatureSigners[nonce][slot] = cached
}

func (s *Session) persistSignatureLocked(nonce uint64, slot uint32, signature []byte) {
	if s.store == nil {
		return
	}
	if s.signatureWriter == nil {
		s.signatureWriter = newSignatureWriter(s.store, s.escrowID, s.timeStep)
	}
	s.signatureWriter.add(nonce, slot, signature)
}

func (s *Session) signaturesAtLocked(nonce uint64) map[uint32][]byte {
	held := s.signatures[nonce]
	if s.store != nil && nonce != 0 && nonce <= s.sigsTrimmedThrough {
		if s.signatureWriter != nil {
			s.signatureWriter.flush()
		}
		stored, err := s.store.GetSignatures(s.escrowID, nonce)
		if err != nil {
			logging.Warn("read trimmed signatures from store", "subsystem", "session",
				"escrow", s.escrowID, "nonce", nonce, "error", err)
		} else if len(stored) > 0 {
			merged := make(map[uint32][]byte, len(stored)+len(held))
			maps.Copy(merged, stored)
			maps.Copy(merged, held)
			held = merged
		}
	}
	if len(held) == 0 {
		return nil
	}
	return held
}

func (s *Session) signatureSnapshot(nonce uint64) (map[uint32][]byte, []byte, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	root, err := s.expectedStateRootLocked(nonce)
	if err != nil {
		return nil, nil, err
	}
	raw := s.signaturesAtLocked(nonce)
	sigs := make(map[uint32][]byte, len(raw))
	for slot, sig := range raw {
		sigs[slot] = append([]byte(nil), sig...)
	}
	return sigs, append([]byte(nil), root...), nil
}

func (s *Session) verifiedSignatures(nonce uint64) (map[uint32][]byte, error) {
	raw, root, err := s.signatureSnapshot(nonce)
	if err != nil {
		return nil, err
	}
	valid := make(map[uint32][]byte, len(raw))
	for slot, sig := range raw {
		addr := s.sm.SlotAddress(slot)
		if addr != "" && s.verifyStateSignature(nonce, root, sig, addr) == nil {
			valid[slot] = sig
		}
	}
	return valid, nil
}

// See devshard/docs/user-session.md, "Diagnostics and other entry points".
func (s *Session) validateCatchUp(diffs []types.Diff, targetNonce uint64, hostIdx int) {
	if len(diffs) == 0 {
		logging.Error("catch_up_empty",
			"subsystem", "session",
			"escrow", s.escrowID,
			"host_idx", hostIdx,
			"target_nonce", targetNonce,
			"session_nonce", s.nonce,
			"host_sync_nonce", s.hostSyncNonce[hostIdx],
			"diffs_len", len(s.diffs),
		)
		return
	}

	found := false
	for i, d := range diffs {
		if d.Nonce == targetNonce {
			found = true
		}
		if i > 0 && d.Nonce != diffs[i-1].Nonce+1 {
			logging.Error("catch_up_gap",
				"subsystem", "session",
				"escrow", s.escrowID,
				"host_idx", hostIdx,
				"target_nonce", targetNonce,
				"gap_after", diffs[i-1].Nonce,
				"next_nonce", d.Nonce,
				"host_sync_nonce", s.hostSyncNonce[hostIdx],
				"diffs_total", len(s.diffs),
				"catch_up_len", len(diffs),
			)
		}
	}

	if !found {
		logging.Error("catch_up_missing_target",
			"subsystem", "session",
			"escrow", s.escrowID,
			"host_idx", hostIdx,
			"target_nonce", targetNonce,
			"catch_up_first", diffs[0].Nonce,
			"catch_up_last", diffs[len(diffs)-1].Nonce,
			"host_sync_nonce", s.hostSyncNonce[hostIdx],
			"diffs_total", len(s.diffs),
		)
	}
}

func (s *Session) postStateRootForNonce(nonce uint64) ([]byte, bool, error) {
	if nonce > 0 && nonce < s.firstRetainedNonceLocked() && s.store != nil {
		recs, err := s.store.GetDiffs(s.escrowID, nonce, nonce)
		if err != nil {
			return nil, false, fmt.Errorf("%w: nonce %d: %w", ErrLocalRootUnavailable, nonce, err)
		}
		if len(recs) != 1 || recs[0].Nonce != nonce {
			return nil, false, fmt.Errorf("%w: nonce %d not in store", ErrLocalRootUnavailable, nonce)
		}
		return recs[0].PostStateRoot, true, nil
	}
	if len(s.diffs) == 0 {
		return nil, false, nil
	}
	firstNonce := s.diffs[0].Nonce
	if nonce >= firstNonce {
		idx := nonce - firstNonce
		if idx < uint64(len(s.diffs)) {
			diff := s.diffs[idx]
			if diff.Nonce == nonce {
				return diff.PostStateRoot, true, nil
			}
		}
	}
	for _, diff := range s.diffs {
		if diff.Nonce == nonce {
			return diff.PostStateRoot, true, nil
		}
	}
	if s.store == nil && nonce > 0 && s.lastDropped.Nonce == nonce {
		return s.lastDropped.PostStateRoot, true, nil
	}
	return nil, false, nil
}

func (s *Session) expectedStateRootLocked(nonce uint64) ([]byte, error) {
	root, ok, err := s.postStateRootForNonce(nonce)
	if err != nil {
		return nil, err
	}
	if ok {
		if len(root) != 32 {
			return nil, fmt.Errorf("%w: invalid local root length %d at nonce %d", types.ErrStateHashMismatch, len(root), nonce)
		}
		return root, nil
	}
	if nonce != s.nonce {
		return nil, fmt.Errorf("%w: no post-state-root at nonce %d (session nonce %d)", types.ErrStateHashMismatch, nonce, s.nonce)
	}
	root, err = s.sm.ComputeStateRoot()
	if err != nil {
		return nil, fmt.Errorf("compute local state root: %w", err)
	}
	if len(root) != 32 {
		return nil, fmt.Errorf("%w: invalid local root length %d at nonce %d", types.ErrStateHashMismatch, len(root), nonce)
	}
	return root, nil
}

// See devshard/docs/user-session.md, "What a response proves".
func (s *Session) processResponse(hostIdx int, resp *host.HostResponse, inferenceNonce uint64) error {
	var syncCap uint64
	if resp != nil && len(resp.StateHash) == 0 {
		syncCap = inferenceNonce
	}
	return s.processResponseWithSyncCap(hostIdx, resp, inferenceNonce, syncCap)
}

func (s *Session) processResponseWithSyncCap(hostIdx int, resp *host.HostResponse, inferenceNonce uint64, syncCap uint64) error {
	if resp == nil {
		return ErrNilHostResponse
	}
	resp = admissibleHostMempool(resp)
	if resp.Nonce > s.nonce {
		return fmt.Errorf("%w: host %d at nonce %d (session nonce %d)",
			ErrHostNonceAhead, hostIdx, resp.Nonce, s.nonce)
	}
	var expected []byte
	if len(resp.StateHash) > 0 || resp.StateSig != nil {
		if resp.StateSig != nil && len(resp.StateHash) != 32 {
			return fmt.Errorf("%w: host %d at nonce %d: state hash length %d with signature", types.ErrStateHashMismatch, hostIdx, resp.Nonce, len(resp.StateHash))
		}
		var err error
		expected, err = s.expectedStateRootLocked(resp.Nonce)
		if err != nil {
			return fmt.Errorf("host %d: %w", hostIdx, err)
		}
		if !bytes.Equal(expected, resp.StateHash) {
			return fmt.Errorf("%w: host %d at nonce %d (local %x, host %x)",
				types.ErrStateHashMismatch, hostIdx, resp.Nonce, expected, resp.StateHash)
		}
	}

	if resp.StateSig != nil {
		expectedAddr := s.group[hostIdx].ValidatorAddress
		signer, err := s.verifiedStateSignatureAddress(resp.Nonce, expected, resp.StateSig, expectedAddr)
		if err != nil {
			return fmt.Errorf("host %d: %w", hostIdx, err)
		}

		if _, ok := s.signatures[resp.Nonce]; !ok {
			s.signatures[resp.Nonce] = make(map[uint32][]byte)
		}
		cached := cachedSignatureSigner{signature: bytes.Clone(resp.StateSig), address: signer}
		for _, slot := range s.addrToSlots[expectedAddr] {
			s.recordSignatureLocked(resp.Nonce, slot, resp.StateSig)
			s.rememberSignatureSignerLocked(resp.Nonce, slot, cached)
			s.persistSignatureLocked(resp.Nonce, slot, resp.StateSig)
		}
	}

	s.noteContactLocked(hostIdx, s.nowLocked())
	s.noteOverlapLocked(resp)

	advanceTo := resp.Nonce
	if syncCap > 0 && advanceTo > syncCap {
		advanceTo = syncCap
	}
	if advanceTo > s.hostSyncNonce[hostIdx] {
		s.hostSyncNonce[hostIdx] = advanceTo
		s.dropDiffPrefixLocked()
	}

	if len(resp.Receipt) > 0 {
		s.acceptConfirmStartLocked(hostIdx, resp, "receipt", &types.MsgConfirmStart{
			InferenceId:       inferenceNonce,
			ExecutorSig:       resp.Receipt,
			ConfirmedAt:       resp.ConfirmedAt,
			ObservedHeight:    resp.ObservedHeight,
			ObservedBlockHash: resp.ObservedBlockHash,
			ObservedTimeMs:    resp.ObservedTimeMs,
		})
	}
	for _, tx := range resp.Mempool {
		if tx != nil && tx.GetConfirmStart() != nil {
			s.acceptConfirmStartLocked(hostIdx, resp, "mempool", tx.GetConfirmStart())
			continue
		}
		s.addPendingFromHostLocked(hostIdx, resp, tx)
	}

	s.noteResponseClaimLocked(hostIdx, resp)

	s.markFinishedLocked(s.finishProbesLocked(resp.Mempool))

	s.noteGatewayTipLocked()
	return nil
}

func (s *Session) ProcessResponse(hostIdx int, resp *host.HostResponse, inferenceNonce uint64) error {
	waitStarted := time.Now()
	s.mu.Lock()
	s.timeStep(StepLockWaitProcess, waitStarted)
	heldFrom := time.Now()
	err := s.processResponse(hostIdx, resp, inferenceNonce)
	s.timeStep(StepLockHeldProcess, heldFrom)
	s.mu.Unlock()
	s.publishHeightSyncViewOffPath()
	return err
}

type PreparedInference struct {
	diff           types.Diff
	hostIdx        int
	promptHash     []byte
	catchUp        []types.Diff
	farBehind      bool
	caughtUp       bool
	params         InferenceParams
	isProbe        bool
	onSend         func()
	onCatchUpFault func()
}

func (p *PreparedInference) NeedsCatchUp() bool { return p.farBehind }

func (p *PreparedInference) OnSend(fn func()) { p.onSend = fn }

func (p *PreparedInference) OnCatchUpFault(fn func()) { p.onCatchUpFault = fn }

type HostBinding struct {
	HostIdx        int
	Nonce          uint64
	ParticipantKey string
	ValidatorAddr  string
}

// See devshard/docs/user-session.md, "The chooser runs under s.mu".
type ParamsForHost func(b HostBinding) (params InferenceParams, probe bool, persistCtx context.Context, err error)

// See devshard/docs/user-session.md, "Composing and persisting diffs".
func (s *Session) composeDiffLocked(ctx context.Context, extraTxs []*types.DevshardTx) (types.Diff, int, error) {
	return s.composeDiffLockedInclude(ctx, extraTxs, nil, 0, false)
}

func (s *Session) composeDiffLockedInclude(ctx context.Context, extraTxs []*types.DevshardTx, includePinned []uint64, promptBytes int, pendingOnly bool) (types.Diff, int, error) {
	if s.sm == nil {
		return types.Diff{}, 0, fmt.Errorf("compose diff: missing state machine")
	}
	nonce := s.nonce + 1
	hostIdx := int(nonce % uint64(len(s.group)))

	pending, held := s.splitPendingForComposeLocked(includePinned)
	if s.pastActiveCapLocked(nonce) {
		if types.DiffHasActiveCompletionWork(types.Diff{Txs: extraTxs}) {
			return types.Diff{}, 0, fmt.Errorf("escrow %s nonce %d: %w", s.escrowID, nonce, types.ErrNonceLimitExceeded)
		}
		pending = withoutActiveCompletionWork(pending)
	}
	if s.reservedForFinalizationLocked(nonce) && !s.composingFinalizeRound {
		s.retainPendingLocked(append(held, pending...), nil)
		return types.Diff{}, 0, fmt.Errorf("escrow %s nonce %d: %w", s.escrowID, nonce, types.ErrNonceLimitExceeded)
	}
	pending, extraTxs, held = deferTimeoutsForHeldEvidence(pending, extraTxs, held)
	sort.SliceStable(pending, func(i, j int) bool {
		return txPriority(pending[i]) < txPriority(pending[j])
	})

	budget := s.diffTxByteLimit
	if budget == 0 {
		budget = maxDiffTxBytes
	}
	if pendingOnly {
		pending = slices.DeleteFunc(pending, s.invalidPendingValidation)
	}
	required := requiredDiffTxs(pending, extraTxs, includePinned, budget)
	if !pendingOnly {
		for _, tx := range extraTxs {
			required[tx] = struct{}{}
		}
	}
	candidates, wireDeferred, err := fitDiffCandidates(nonce, promptBytes, slices.Concat(pending, extraTxs), required)
	if err != nil {
		return types.Diff{}, 0, err
	}
	var overflow []*types.DevshardTx
	if !pendingOnly {
		pending = candidates[:len(candidates)-len(extraTxs)]
		pending, overflow, err = s.boundPendingToDiffBudgetLocked(pending, extraTxs, includePinned, budget)
		if err != nil {
			return types.Diff{}, 0, err
		}
		held = append(held, overflow...)
		candidates = slices.Concat(pending, extraTxs)
	}

	if !pendingOnly && !slices.ContainsFunc(candidates, func(tx *types.DevshardTx) bool {
		return tx.GetStartInference() != nil
	}) {
		if err := s.discardNextCompletionOrphanLocked(nonce); err != nil {
			return types.Diff{}, 0, err
		}
	}

	var warmBefore map[uint32]string
	if s.store != nil {
		warmBefore = s.sm.WarmKeys()
	}
	var vd *state.ValidatedDiff
	if pendingOnly {
		vd, overflow, err = s.sm.PreviewPendingBestEffort(nonce, candidates, budget, required)
		held = append(held, overflow...)
	} else {
		vd, err = s.sm.PreviewLocalBestEffort(nonce, candidates)
	}
	if err != nil {
		return types.Diff{}, 0, fmt.Errorf("local apply: %w", err)
	}
	held = append(held, wireDeferred...)
	if pendingOnly {
		if len(vd.Applied) == 0 {
			s.retainPendingLocked(append(held, vd.Deferred...), nil)
			return types.Diff{}, 0, nil
		}
		if err := s.discardNextCompletionOrphanLocked(nonce); err != nil {
			return types.Diff{}, 0, err
		}
	}
	diff, err := s.signDiff(nonce, vd.Applied, vd.Root)
	if err != nil {
		return types.Diff{}, 0, err
	}
	if !transport.InferenceRequestFits(promptBytes, []types.Diff{diff}) || transport.DiffsExceedWireBytes([]types.Diff{diff}, catchUpChunkWireBytes) {
		return types.Diff{}, 0, fmt.Errorf("nonce %d: %w", nonce, transport.ErrHostRequestTooLarge)
	}
	if s.store != nil {
		delta := types.ComputeWarmKeyDelta(warmBefore, vd.WarmAfter)
		if err := s.persistDiffRetryLocked(ctx, types.DiffRecord{
			Diff:         diff,
			StateHash:    vd.Root,
			WarmKeyDelta: delta,
		}); err != nil {
			return types.Diff{}, 0, fmt.Errorf("persist diff: %w", err)
		}
	}
	if !s.sm.CommitValidated(vd) {
		return types.Diff{}, 0, fmt.Errorf("commit diff nonce %d: state advanced concurrently", nonce)
	}
	s.diffs = append(s.diffs, diff)
	s.setNonceLocked(nonce)
	s.dropDiffPrefixLocked()
	s.retainPendingLocked(append(held, vd.Deferred...), vd.Applied)
	s.maybeSaveSnapshotLocked()
	s.observeTurnLocked(diff)
	s.diffObserver(diff)
	s.syncLaggingHostsLocked()
	s.noteFirstInferenceLocked(diff.Txs)
	s.publishFloorGateLocked()
	s.noteTimeoutDiffLocked(vd.Applied)
	return diff, hostIdx, nil
}

func (s *Session) MarkFirstInferenceStarted() {
	if s == nil {
		return
	}
	s.firstInferenceStarted.Store(true)
}

func (s *Session) noteFirstInferenceLocked(txs []*types.DevshardTx) {
	if s == nil || s.firstInferenceStarted.Load() {
		return
	}
	for _, tx := range txs {
		if tx != nil && tx.GetStartInference() != nil {
			s.firstInferenceStarted.Store(true)
			return
		}
	}
}

func fitDiffCandidates(nonce uint64, promptBytes int, candidates []*types.DevshardTx, required map[*types.DevshardTx]struct{}) (selected, deferred []*types.DevshardTx, err error) {
	wireBytes := transport.DiffContentWireBudget(nonce, promptBytes)
	standaloneBytes := transport.DiffContentWireBudget(nonce, 0)
	budget := types.NewDiffTxBudget(wireBytes)
	reserve := func(tx *types.DevshardTx) error {
		wireBytes -= types.DiffTxWireBytes(tx)
		if wireBytes < 0 {
			return fmt.Errorf("mandatory transactions: %w", transport.ErrHostRequestTooLarge)
		}
		fits, err := budget.TryAdd(tx)
		if err != nil {
			return fmt.Errorf("preflight mandatory transaction: %w", err)
		}
		if !fits {
			return fmt.Errorf("%w: mandatory transactions exceed diff budget", types.ErrDecodeLimit)
		}
		return nil
	}
	for _, tx := range candidates {
		if _, mandatory := required[tx]; mandatory {
			if err := reserve(tx); err != nil {
				return nil, nil, err
			}
		}
	}
	full := false
	for _, tx := range candidates {
		if _, mandatory := required[tx]; mandatory {
			selected = append(selected, tx)
			continue
		}
		if !full {
			fits, err := budget.TryAdd(tx)
			if err != nil {
				logging.Debug("dropped pending transaction outside diff framing", "error", err)
				continue
			}
			if fits {
				selected = append(selected, tx)
				continue
			}
			if types.DiffTxWireBytes(tx) > standaloneBytes {
				logging.Warn("pending transaction cannot fit any host request", "subsystem", "session", "tx_hash", types.TxHash(tx))
				continue
			}
			full = true
		}
		deferred = append(deferred, tx)
	}
	return selected, deferred, nil
}

func finishInferenceID(tx *types.DevshardTx) (uint64, bool) {
	if tx == nil {
		return 0, false
	}
	fi := tx.GetFinishInference()
	if fi == nil {
		return 0, false
	}
	return fi.InferenceId, true
}

func errorMissPendingID(tx *types.DevshardTx) (uint64, bool) {
	if id, ok := finishInferenceID(tx); ok {
		return id, true
	}
	if tx == nil {
		return 0, false
	}
	if to := tx.GetErrorMiss(); to != nil {
		return to.InferenceId, true
	}
	return 0, false
}

func (s *Session) pinPendingFinish(inferenceID uint64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.pinnedFinishIDs == nil {
		s.pinnedFinishIDs = make(map[uint64]int)
	}
	s.pinnedFinishIDs[inferenceID]++
}

// See devshard/docs/user-session.md, "Pinned finishes".
func (s *Session) PinPendingFinish(inferenceID uint64) {
	s.pinPendingFinish(inferenceID)
}

func (s *Session) UnpinPendingFinish(inferenceID uint64) {
	s.unpinPendingFinish(inferenceID)
}

func (s *Session) unpinPendingFinish(inferenceID uint64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := s.pinnedFinishIDs[inferenceID] - 1
	if n <= 0 {
		delete(s.pinnedFinishIDs, inferenceID)
		return
	}
	s.pinnedFinishIDs[inferenceID] = n
}

func (s *Session) SetChainMaxNonce(maxNonce uint32) {
	s.chainMaxNonce.Store(maxNonce)
}

func (s *Session) NonceCapReached() bool {
	return s.nonceCapReached()
}

func (s *Session) nonceCapReached() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.reservedForFinalizationLocked(s.nonce + 1)
}

func (s *Session) pastActiveCapLocked(nonce uint64) bool {
	maxNonce := s.chainMaxNonce.Load()
	return maxNonce != unknownChainMaxNonce && s.sm.Phase() == types.PhaseActive && nonce > types.MaxActiveNonce(maxNonce, len(s.group))
}

func (s *Session) reservedForFinalizationLocked(nonce uint64) bool {
	maxNonce := s.chainMaxNonce.Load()
	if maxNonce == unknownChainMaxNonce {
		return false
	}
	return nonce > uint64(maxNonce) || s.sm.Phase() == types.PhaseFinalizing || s.pastActiveCapLocked(nonce)
}

func withoutActiveCompletionWork(txs []*types.DevshardTx) []*types.DevshardTx {
	admitted := make([]*types.DevshardTx, 0, len(txs))
	for _, tx := range txs {
		if !types.DiffHasActiveCompletionWork(types.Diff{Txs: []*types.DevshardTx{tx}}) {
			admitted = append(admitted, tx)
		}
	}
	return admitted
}

func (s *Session) splitPendingForComposeLocked(includePinned []uint64) (candidates, held []*types.DevshardTx) {
	include := make(map[uint64]struct{}, len(includePinned))
	for _, id := range includePinned {
		include[id] = struct{}{}
	}
	for _, tx := range s.pendingTxs {
		if id, ok := errorMissPendingID(tx); ok && s.pinnedFinishIDs[id] > 0 {
			if _, ok := include[id]; !ok {
				held = append(held, tx)
				continue
			}
		}
		candidates = append(candidates, tx)
	}
	return candidates, held
}

func (s *Session) retainPendingLocked(held, applied []*types.DevshardTx) {
	s.resolveAppliedCompletionsLocked(applied)
	affected := make(map[uint64]struct{})
	for _, tx := range s.pendingTxs {
		if tx == nil {
			continue
		}
		if id, ok := hostTxInferenceID(tx); ok && (tx.GetFinishInference() != nil || tx.GetConfirmStart() != nil) {
			affected[id] = struct{}{}
		}
	}
	for _, tx := range applied {
		if key := devshardTxKey(tx); key != "" {
			s.appliedTxKeys[key] = struct{}{}
		}
		if finish := tx.GetFinishInference(); finish != nil {
			s.bindAppliedFinishLocked(finish)
			if s.sm != nil {
				if rec, ok := s.sm.Inference(finish.InferenceId); ok && finishAppliedStatus(rec.Status) {
					if outcome := s.nonceStates[finish.InferenceId]; outcome != nil {
						outcome.finished = true
					}
				}
			}
		}
	}
	if len(s.appliedTxKeys) > maxAppliedTxKeys {
		clear(s.appliedTxKeys)
	}
	s.pendingTxs = held
	clear(s.pendingTxKeys)
	for _, tx := range held {
		if key := devshardTxKey(tx); key != "" {
			s.pendingTxKeys[key] = struct{}{}
		}
	}
	if s.sm != nil {
		for nonce := range affected {
			outcome := s.nonceStates[nonce]
			if outcome == nil {
				continue
			}
			rec, ok := s.sm.Inference(nonce)
			outcome.finished = ok && finishAppliedStatus(rec.Status) || s.pendingFinishReadyLocked(nonce)
			if (!ok || rec.Status == types.StatusPending) && s.pendingConfirmLocked(nonce) == nil {
				outcome.confirmedAt = 0
			}
		}
	}
}

func (s *Session) observeTurnLocked(diff types.Diff) {
	if s.turnTracker == nil {
		return
	}
	hNow := heightsync.LogResidentHeight(diff.Txs, s.turnTracker.LastCompletedHeight())
	s.turnTracker.Observe(diff.Nonce, diff.Txs, hNow)

	now := s.nowLocked()
	for _, tx := range diff.Txs {
		if ack := tx.GetHeightAck(); ack != nil {
			if !heightsync.StampPresent(ack.ObservedBlockHash) {
				continue
			}
			if s.heartbeat.NoteClaim(ack.SlotId, now) && s.anchors != nil && ack.ObservedHeight > 0 {
				s.anchors.RecordTurnover(ack.ObservedHeight)
			}
			s.noteAckObsLocked(ack)
			continue
		}
		inferenceID, height, ok := heightsync.ExecutorStamp(tx)
		if !ok {
			continue
		}
		slot, known := s.executorSlotLocked(inferenceID)
		if !known {
			continue
		}
		if s.heartbeat.NoteStamp(slot, now) && s.anchors != nil && height > 0 {
			s.anchors.RecordTurnover(height)
		}
	}
}

func (s *Session) executorSlotLocked(inferenceID uint64) (uint32, bool) {
	if len(s.group) == 0 {
		return 0, false
	}
	return s.group[inferenceID%uint64(len(s.group))].SlotID, true
}

func (s *Session) nowLocked() time.Time {
	if s.clock == nil {
		return time.Now()
	}
	return s.clock()
}

// See devshard/docs/user-session.md, "Height claims from the log".
func (s *Session) noteResponseClaimLocked(hostIdx int, resp *host.HostResponse) {
	if s.heartbeat == nil || resp == nil {
		return
	}
	if hostIdx < 0 || hostIdx >= len(s.group) {
		return
	}
	if resp.Receipt == nil || !heightsync.StampPresent(resp.ObservedBlockHash) {
		return
	}
	if s.heartbeat.NoteStamp(s.group[hostIdx].SlotID, s.nowLocked()) && s.anchors != nil && resp.ObservedHeight > 0 {
		s.anchors.RecordTurnover(resp.ObservedHeight)
	}
	s.noteContactLocked(hostIdx, s.nowLocked())
}

func (s *Session) persistDiffRetryLocked(ctx context.Context, rec types.DiffRecord) error {
	if ctx == nil {
		ctx = context.Background()
	}
	defer s.timeStep(StepStoreAppendDiff, time.Now())
	return storage.AppendDiffWithRetry(context.WithoutCancel(ctx), s.store, s.escrowID, rec)
}

func (s *Session) maybeSaveSnapshotLocked() {
	if s.store == nil {
		return
	}
	if s.nonce == 0 || s.nonce%snapshotInterval != 0 {
		return
	}
	if !s.snapshotInFlight.CompareAndSwap(false, true) {
		return
	}

	state := s.sm.ExportState()
	committedEntries := s.sm.ExportCommittedEntries()
	sealedNonces := s.sm.ExportSealedNonces()
	heightSyncFloor := s.sm.ExportHeightSyncFloor()
	cursor := make(map[int]uint64, len(s.hostSyncNonce))
	for k, v := range s.hostSyncNonce {
		cursor[k] = v
	}
	nonce := s.nonce
	store := s.store
	escrowID := s.escrowID

	go func() {
		defer s.snapshotInFlight.Store(false)
		writeSnapshot(store, escrowID, nonce, state, cursor, committedEntries, sealedNonces, heightSyncFloor)
	}()
}

// See devshard/docs/user-catch-up-and-recovery.md, "Snapshots".
func (s *Session) FlushSnapshot() error {
	if s.store == nil {
		return nil
	}
	acquired := false
	for i := 0; i < 200; i++ {
		if s.snapshotInFlight.CompareAndSwap(false, true) {
			acquired = true
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if acquired {
		defer s.snapshotInFlight.Store(false)
	}

	s.mu.Lock()
	if s.nonce == 0 {
		s.mu.Unlock()
		return nil
	}
	stateCopy := s.sm.ExportState()
	committedEntries := s.sm.ExportCommittedEntries()
	sealedNonces := s.sm.ExportSealedNonces()
	heightSyncFloor := s.sm.ExportHeightSyncFloor()
	cursor := make(map[int]uint64, len(s.hostSyncNonce))
	for k, v := range s.hostSyncNonce {
		cursor[k] = v
	}
	nonce := s.nonce
	store := s.store
	escrowID := s.escrowID
	s.mu.Unlock()

	return writeSnapshotErr(store, escrowID, nonce, stateCopy, cursor, committedEntries, sealedNonces, heightSyncFloor)
}

func (s *Session) PrepareInference(ctx context.Context, params InferenceParams) (*PreparedInference, error) {
	return s.PrepareInferenceFn(func(HostBinding) (InferenceParams, bool, context.Context, error) {
		return params, false, ctx, nil
	})
}

// See devshard/docs/user-session.md, "The chooser runs under s.mu".
func (s *Session) PrepareInferenceFn(chooser ParamsForHost) (*PreparedInference, error) {
	if chooser == nil {
		return nil, fmt.Errorf("PrepareInferenceFn: chooser is nil")
	}
	waitStarted := time.Now()
	s.mu.Lock()
	s.timeStep(StepLockWaitPrepare, waitStarted)
	heldFrom := time.Now()
	defer func() {
		s.timeStep(StepLockHeldPrepare, heldFrom)
		s.mu.Unlock()
		s.publishHeightSyncViewOffPath()
	}()
	if s.finalizeInFlight.Load() {
		return nil, types.ErrSessionFinalizing
	}

	nonce := s.nonce + 1
	hostIdx := int(nonce % uint64(len(s.group)))
	binding := HostBinding{
		HostIdx:        hostIdx,
		Nonce:          nonce,
		ParticipantKey: s.hostParticipantKeyLocked(hostIdx),
		ValidatorAddr:  strings.TrimSpace(s.group[hostIdx].ValidatorAddress),
	}
	params, probe, persistCtx, err := chooser(binding)
	if err != nil {
		return nil, err
	}

	prompt, err := devshard.InspectPromptCommitment(params.Prompt, types.EnforcesPromptShape(s.sm.ProtocolVersion()))
	if err != nil {
		return nil, fmt.Errorf("canonical prompt hash: %w", err)
	}
	startedAt := params.StartedAt
	if startedAt <= 0 {
		startedAt = time.Now().Unix()
	}
	start := &types.MsgStartInference{
		InferenceId:     nonce,
		Model:           params.Model,
		PromptHash:      prompt.Hash,
		InputLength:     params.InputLength,
		MaxTokens:       params.MaxTokens,
		ProtocolVersion: s.sm.ProtocolVersion(),
		StartedAt:       startedAt,
	}
	if h, hash, ok := s.referenceStampLocked(nonce); ok {
		start.ObservedHeight = h
		start.ObservedBlockHash = hash
		ms, err := s.resolveStampTimeLocked(h, hash, s.floorStampCandidateLocked(nonce, h))
		if err != nil {
			return nil, err
		}
		start.ObservedTimeMs = ms
	}
	startTx := &types.DevshardTx{Tx: &types.DevshardTx_StartInference{
		StartInference: start,
	}}

	txsForDiff := []*types.DevshardTx{startTx}
	if params.ForceHeightSyncAnchor && s.heightSyncK != 0 {
		slots := s.heightSyncForceSlotsLocked()
		k := s.heightSyncK
		if k < slots {
			k = slots
		}
		if !s.sm.HeightSyncForcedTurnActive(nonce) {
			forceTx := &types.DevshardTx{Tx: &types.DevshardTx_ForceHeightSyncTurn{
				ForceHeightSyncTurn: &types.MsgForceHeightSyncTurn{
					TriggerNonce: nonce,
					EndNonce:     nonce + slots - 1,
					AnchorK:      k,
					SlotsNum:     slots,
					Reason:       "manual",
				},
			}}
			txsForDiff = []*types.DevshardTx{forceTx, startTx}
		}
	}

	if probe {
		if err := s.discardNextCompletionOrphanLocked(nonce); err != nil {
			return nil, err
		}
	} else {
		if err := s.registerCompletionLocked(nonce, params); err != nil {
			return nil, fmt.Errorf("persist inference completion: %w", err)
		}
	}
	s.stopQuietSettleLocked()
	diff, composedIdx, err := s.composeDiffLockedInclude(persistCtx, txsForDiff, nil, len(params.Prompt), false)
	if err != nil {
		if !probe {
			s.removeUncommittedCompletionLocked(nonce)
		}
		s.armQuietSettleLocked()
		return nil, err
	}
	if composedIdx != hostIdx {
		return nil, fmt.Errorf("internal: hostIdx race detected (chooser=%d composed=%d): %w", hostIdx, composedIdx, ErrPreparedAfterCommit)
	}

	s.nonceStates[nonce] = &nonceOutcome{}

	catchUp, inline, err := s.inlineCatchUpLocked(hostIdx, nonce)
	if err != nil {
		return nil, fmt.Errorf("read catch-up for host %d nonce %d: %w: %w", hostIdx, nonce, ErrPreparedAfterCommit, err)
	}
	if inline {
		s.validateCatchUp(catchUp, nonce, hostIdx)
	}
	return &PreparedInference{
		diff:       diff,
		hostIdx:    hostIdx,
		promptHash: prompt.Hash,
		catchUp:    catchUp,
		farBehind:  !inline,
		params:     params,
		isProbe:    probe,
	}, nil
}

func (p *PreparedInference) Nonce() uint64 { return p.diff.Nonce }

func (p *PreparedInference) HostIdx() int { return p.hostIdx }

func (p *PreparedInference) IsProbe() bool { return p.isProbe }

func (p *PreparedInference) Payload() *host.InferencePayload {
	return &host.InferencePayload{
		Prompt:      p.params.Prompt,
		Model:       p.params.Model,
		InputLength: p.params.InputLength,
		MaxTokens:   p.params.MaxTokens,
		StartedAt:   p.params.StartedAt,
	}
}

func (s *Session) CatchUpBeforeSend(ctx context.Context, p *PreparedInference) error {
	if p.caughtUp {
		return nil
	}
	if p.farBehind {
		catchUp, err := s.catchUpForSendWith(ctx, p.hostIdx, p.diff.Nonce, p.onCatchUpFault)
		if err != nil {
			return fmt.Errorf("catch up host %d before nonce %d: %w", p.hostIdx, p.diff.Nonce, err)
		}
		p.catchUp = catchUp
	}
	p.catchUp = s.drainOversizedBacklog(ctx, p.hostIdx, p.catchUp, p.diff.Nonce, len(p.params.Prompt), p.onCatchUpFault)
	p.farBehind, p.caughtUp = false, true
	return nil
}

// See devshard/docs/user-session.md, "Sending and responses".
func (s *Session) SendOnly(ctx context.Context, p *PreparedInference, stream io.Writer, receiptHandler func()) (*host.HostResponse, error) {
	s.mu.Lock()
	if s.finalizeInFlight.Load() {
		s.mu.Unlock()
		return nil, types.ErrSessionFinalizing
	}
	s.activeInferenceSends++
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		s.activeInferenceSends--
		s.mu.Unlock()
	}()
	if err := s.CatchUpBeforeSend(ctx, p); err != nil {
		return nil, err
	}
	catchUp := p.catchUp
	if payload := p.Payload(); payload != nil && !transport.InferenceRequestFits(len(payload.Prompt), catchUp) {
		return nil, fmt.Errorf("escrow %s nonce %d: %w", s.escrowID, p.diff.Nonce, transport.ErrHostRequestTooLarge)
	}
	if p.onSend != nil {
		p.onSend()
	}
	legacyForce := p.params.ForceHeightSyncAnchor && s.heightSyncK == 0
	resp, err := s.clients[p.hostIdx].Send(ctx, host.HostRequest{
		Diffs:                        catchUp,
		Nonce:                        p.diff.Nonce,
		ForceHeightSyncAnchor:        legacyForce,
		HeightSyncEscrow:             s.heightSyncEscrowHints(),
		Payload:                      p.Payload(),
		LogprobsOptimizationOverride: p.params.LogprobsOptimizationOverride,
		ChatFrames:                   p.params.ChatFrames,
		PromptHash:                   p.promptHash,
		FrameSignerAllowed:           s.frameSignerAllowed(p.hostIdx),
		FrameSignerAllowedAny:        s.frameSignerAllowedAny(p.hostIdx),
	}, stream, func(partial *host.HostResponse) {
		s.advanceCursorOnReceipt(p.hostIdx, partial)
		if s.confirmStartOnReceipt(p.diff.Nonce, partial) && receiptHandler != nil {
			receiptHandler()
		}
	})
	if err != nil && state.IsPostStateRootMismatchError(err) {
		s.logStateRootMismatchUserDiagnostic(p, err)
	}
	return resp, err
}

// See devshard/docs/user-session.md, "Receipts".
func (s *Session) confirmStartOnReceipt(inferenceNonce uint64, resp *host.HostResponse) bool {
	if resp == nil || len(resp.Receipt) == 0 {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.acceptConfirmStartLocked(-1, nil, "receipt", &types.MsgConfirmStart{
		InferenceId:       inferenceNonce,
		ExecutorSig:       resp.Receipt,
		ConfirmedAt:       resp.ConfirmedAt,
		ObservedHeight:    resp.ObservedHeight,
		ObservedBlockHash: resp.ObservedBlockHash,
		ObservedTimeMs:    resp.ObservedTimeMs,
	})
}

func (s *Session) advanceCursorOnReceipt(hostIdx int, resp *host.HostResponse) {
	if resp == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.advanceCursorOnReceiptLocked(hostIdx, resp)
}

func (s *Session) advanceCursorOnReceiptLocked(hostIdx int, resp *host.HostResponse) {
	if hostIdx < 0 || hostIdx >= len(s.group) || resp.Nonce == 0 || resp.Nonce > s.nonce || resp.Nonce <= s.hostSyncNonce[hostIdx] || len(resp.StateHash) == 0 {
		return
	}
	expected, err := s.expectedStateRootLocked(resp.Nonce)
	if err != nil || !bytes.Equal(expected, resp.StateHash) {
		return
	}
	s.hostSyncNonce[hostIdx] = resp.Nonce
	s.dropDiffPrefixLocked()
}

func (s *Session) acceptConfirmStartLocked(hostIdx int, resp *host.HostResponse, source string, msg *types.MsgConfirmStart) bool {
	if msg == nil || len(msg.ExecutorSig) == 0 {
		return false
	}
	if !s.sm.Config().HeightsyncTimeoutClock && msg.ConfirmedAt <= 0 {
		logging.Warn("rejected executor receipt", "subsystem", "session",
			"escrow", s.escrowID, "nonce", msg.InferenceId, "error", "confirmed_at is unset")
		return false
	}
	rec, ok := s.sm.GetInference(msg.InferenceId)
	if !ok {
		logging.Debug("dropped confirm for unknown or sealed inference", "subsystem", "session",
			"escrow", s.escrowID, "nonce", msg.InferenceId)
		return false
	}
	if rec.Status != types.StatusPending {
		logging.Debug("dropped confirm for an inference already started", "subsystem", "session",
			"escrow", s.escrowID, "nonce", msg.InferenceId, "source", source, "status", rec.Status)
		return rec.Status == types.StatusStarted && s.sm.VerifyExecutorReceipt(msg) == nil
	}
	if queued := s.pendingConfirmLocked(msg.InferenceId); queued != nil && proto.Equal(queued.GetConfirmStart(), msg) {
		return true
	}
	tx := &types.DevshardTx{Tx: &types.DevshardTx_ConfirmStart{ConfirmStart: msg}}
	if err := s.sm.CheckEvidence(&rec, tx); err != nil {
		logging.Warn("rejected executor receipt", "subsystem", "session",
			"escrow", s.escrowID, "nonce", msg.InferenceId,
			"tx_hash", types.TxHash(tx), "source", source, "error", err)
		return false
	}
	s.addPendingFromHostLocked(hostIdx, resp, tx)
	queued := s.pendingConfirmLocked(msg.InferenceId)
	if queued == nil || !bytes.Equal(queued.GetConfirmStart().GetExecutorSig(), msg.ExecutorSig) {
		return true
	}
	if outcome, tracked := s.nonceStates[msg.InferenceId]; tracked {
		if !s.sm.Config().HeightsyncTimeoutClock {
			outcome.confirmedAt = queued.GetConfirmStart().GetConfirmedAt()
		} else if outcome.confirmedAt == 0 {
			switch {
			case msg.ConfirmedAt > 0:
				outcome.confirmedAt = msg.ConfirmedAt
			case resp != nil && resp.ConfirmedAt > 0:
				outcome.confirmedAt = resp.ConfirmedAt
			default:
				outcome.confirmedAt = time.Now().Unix()
			}
		}
	}
	s.wakeConfirmWaitLocked()
	return true
}

func (s *Session) wakeConfirmWaitLocked() {
	if s.confirmWait == nil {
		return
	}
	close(s.confirmWait)
	s.confirmWait = make(chan struct{})
}

func (s *Session) heightSyncEscrowHints() *heightsync.EscrowHeightSyncHints {
	k, slots := s.heightSyncK, s.heightSyncSlots
	if k == 0 {
		k = 10
	}
	if slots == 0 {
		slots = uint64(len(s.group))
	}
	return s.sm.HeightSyncEscrowHints(k, slots)
}

func (s *Session) logStateRootMismatchUserDiagnostic(p *PreparedInference, err error) {
	if p == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.sm.LogStateRootMismatchDiagnostic(state.StateRootMismatchOpts{
		Side:          stateRootMismatchSide,
		Nonce:         p.diff.Nonce,
		DiffPostState: p.diff.PostStateRoot,
		SealClock:     s.sm.AutoSealStateClock(),
	})
	var upstream *transport.UpstreamStatusError
	if !errors.As(err, &upstream) {
		return
	}
	hostInputs, ok := state.ParseHostRootInputs(upstream.Body)
	if !ok {
		return
	}
	if localNonce := s.sm.LatestNonce(); localNonce != hostInputs.LatestNonce {
		logging.Error("state root divergence comparison",
			"subsystem", "user",
			"escrow_id", s.escrowID,
			"nonce", p.diff.Nonce,
			"host_nonce", hostInputs.LatestNonce,
			"local_nonce", localNonce,
			"host_state", hostInputs,
		)
		return
	}
	local := s.sm.ExportRootInputs(hostInputs.LatestNonce)
	logging.Error("state root divergence comparison",
		"subsystem", "user",
		"escrow_id", s.escrowID,
		"nonce", p.diff.Nonce,
		"host_nonce", hostInputs.LatestNonce,
		"differ", state.DiffRootInputs(local, hostInputs),
	)
}

func (s *Session) SendInference(ctx context.Context, params InferenceParams) (*host.HostResponse, error) {
	p, err := s.PrepareInference(ctx, params)
	if err != nil {
		return nil, err
	}
	resp, err := s.SendOnly(ctx, p, nil, nil)
	if err != nil {
		return nil, fmt.Errorf("send to host %d: %w", p.hostIdx, err)
	}
	s.mu.Lock()
	err = s.processResponse(p.hostIdx, resp, p.diff.Nonce)
	s.mu.Unlock()
	s.publishHeightSyncView()
	if err != nil {
		return nil, fmt.Errorf("process response from host %d: %w", p.hostIdx, err)
	}
	return resp, nil
}

func (s *Session) SendFinalizeRound(ctx context.Context) error {
	return s.sendDiffRound(ctx, nil, true)
}

func (s *Session) sendDiffRound(ctx context.Context, extraTxs []*types.DevshardTx, finalizeRound bool) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	s.mu.Lock()
	s.composingFinalizeRound = finalizeRound
	diff, hostIdx, err := s.composeDiffLocked(ctx, extraTxs)
	s.composingFinalizeRound = false
	if err != nil {
		s.mu.Unlock()
		return err
	}
	s.mu.Unlock()
	catchUp, err := s.catchUpForSend(ctx, hostIdx, diff.Nonce)
	if err != nil {
		logging.Warn("sendDiffRound host dead", "subsystem", "finalize", "escrow", s.escrowID,
			"nonce", diff.Nonce, "host", hostIdx, "error", err)
		return nil
	}

	logging.Info("sendDiffRound sending", "subsystem", "finalize", "escrow", s.escrowID,
		"nonce", diff.Nonce, "host", hostIdx, "catchup_count", len(catchUp))

	resp, err := s.clients[hostIdx].Send(ctx, host.HostRequest{Diffs: catchUp, Nonce: diff.Nonce, HeightSyncEscrow: s.heightSyncEscrowHints()}, nil, nil)
	if err != nil {
		logging.Warn("sendDiffRound host dead", "subsystem", "finalize", "escrow", s.escrowID,
			"nonce", diff.Nonce, "host", hostIdx, "error", err)
		return nil
	}

	logging.Info("sendDiffRound response", "subsystem", "finalize", "escrow", s.escrowID,
		"nonce", diff.Nonce, "host", hostIdx,
		"resp_nonce", resp.Nonce, "has_sig", resp.StateSig != nil)

	s.mu.Lock()
	err = s.processResponse(hostIdx, resp, diff.Nonce)
	if err == nil {
		s.logSignatureProgress(resp.Nonce)
	}
	s.mu.Unlock()
	s.publishHeightSyncView()
	if err != nil {
		return &HostResponseRejectedError{HostIdx: hostIdx, Nonce: diff.Nonce, Err: err}
	}
	return nil
}

func (s *Session) finalizeDiffRound(ctx context.Context, extraTxs []*types.DevshardTx) error {
	err := s.sendDiffRound(ctx, extraTxs, true)
	if err == nil {
		return nil
	}
	var rejected *HostResponseRejectedError
	if !errors.As(err, &rejected) || errors.Is(err, ErrNilHostResponse) || errors.Is(err, ErrLocalRootUnavailable) {
		return err
	}
	logging.Error("finalize: host response rejected, skipping host", "subsystem", "finalize", "escrow", s.escrowID,
		"host", rejected.HostIdx, "validator", s.group[rejected.HostIdx].ValidatorAddress,
		"request_nonce", rejected.Nonce, "error", rejected.Err)
	return nil
}

func (s *Session) refreshPendingTxsFromHosts(ctx context.Context) error {
	hosts := s.uniquePhysicalHosts()
	finClients, release := s.getFinalizeClients()
	defer release()
	perHost := make([]error, len(hosts))
	var wg sync.WaitGroup
	for i, h := range hosts {
		wg.Go(func() {
			perHost[i] = s.refreshPendingTxsFromHost(ctx, h, finClients[h.idx])
		})
	}
	wg.Wait()
	if err := ctx.Err(); err != nil {
		return err
	}
	return errors.Join(slices.DeleteFunc(perHost, func(err error) bool { return err == nil })...)
}

func (s *Session) refreshPendingTxsFromHost(ctx context.Context, h physicalHost, client HostClient) error {
	nonce := s.Nonce()
	resp, err := client.Send(ctx, host.HostRequest{Nonce: nonce, HeightSyncEscrow: s.heightSyncEscrowHints()}, nil, nil)
	if err != nil {
		logging.Warn("finalize resume: host unreachable, skipping host", "subsystem", "finalize", "escrow", s.escrowID,
			"host", h.idx, "validator", h.addr, "request_nonce", nonce, "error", err)
		return nil
	}
	err = s.ProcessResponse(h.idx, resp, nonce)
	if err == nil {
		return nil
	}
	if errors.Is(err, ErrNilHostResponse) || errors.Is(err, ErrLocalRootUnavailable) {
		return err
	}
	logging.Warn("finalize resume: host response rejected, skipping host", "subsystem", "finalize", "escrow", s.escrowID,
		"host", h.idx, "validator", h.addr, "request_nonce", nonce, "error", err)
	return nil
}

const catchUpChunkSize = host.CatchUpChunkSize

const (
	catchUpChunkWireBytes    = transport.MaxHostRequestBytes - types.PeerWireFramingReserve
	inlineCatchUpMeasureFrom = 16
)

var inlineCatchUpMaxBytes = 4 << 20

const catchUpChunkTimeout = 60 * time.Second

func (s *Session) drainOversizedBacklog(ctx context.Context, hostIdx int, catchUp []types.Diff, targetNonce uint64, promptBytes int, onFault func()) []types.Diff {
	backlog := catchUp
	if len(backlog) > 0 && backlog[len(backlog)-1].Nonce == targetNonce {
		backlog = backlog[:len(backlog)-1]
	}
	if len(backlog) == 0 || transport.InferenceRequestFits(promptBytes, catchUp) &&
		(len(backlog) < inlineCatchUpMeasureFrom || !transport.DiffsExceedWireBytes(backlog, inlineCatchUpMaxBytes)) {
		return catchUp
	}

	logging.Warn("catch-up too large to ride the inference, draining it first", "subsystem", "session",
		"escrow", s.escrowID, "host", hostIdx, "nonce", targetNonce,
		"backlog_diffs", len(backlog))
	if err := s.awaitHostCatchUp(ctx, hostIdx, targetNonce-1, onFault); err != nil {
		logging.Warn("draining the catch-up failed; the request carries it after all", "subsystem", "session",
			"escrow", s.escrowID, "host", hostIdx, "error", err)
		return catchUp
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	if drained, ok, err := s.inlineCatchUpLocked(hostIdx, targetNonce); err == nil && ok {
		return drained
	}
	return catchUp
}

func (s *Session) sendCatchUp(ctx context.Context, hostIdx int) error {
	client, release := s.finalizeClient(hostIdx)
	defer release()
	return s.sendCatchUpWith(ctx, hostIdx, client)
}

func (s *Session) sendCatchUpWith(ctx context.Context, hostIdx int, client HostClient) error {
	return s.sendCatchUpThrough(ctx, hostIdx, client, math.MaxUint64)
}

func (s *Session) sendCatchUpThrough(ctx context.Context, hostIdx int, client HostClient, through uint64) error {
	s.mu.Lock()
	nonce := min(s.nonce, through)
	from := s.hostSyncNonce[hostIdx] + 1
	s.mu.Unlock()

	if from > nonce {
		return nil
	}

	totalDiffs := nonce - from + 1
	totalChunks := (totalDiffs + catchUpChunkSize - 1) / catchUpChunkSize
	hostLabel := s.HostLabel(hostIdx)
	logging.Info("catch-up starting", "subsystem", "finalize", "escrow", s.escrowID,
		"nonce", nonce, "host", hostLabel, "host_idx", hostIdx,
		"total_diffs", totalDiffs, "chunks", totalChunks)

	chunkNum := 0
	for from <= nonce {
		chunkNum++
		if err := ctx.Err(); err != nil {
			logging.Warn("catch-up context cancelled", "subsystem", "finalize", "escrow", s.escrowID,
				"nonce", nonce, "host", hostLabel, "host_idx", hostIdx,
				"chunk", chunkNum, "error", err)
			return nil
		}

		chunk, readErr := s.diffRange(from, min(from+catchUpChunkSize-1, nonce))
		if readErr != nil {
			return fmt.Errorf("catch-up chunk %d to host %s: read diffs from nonce %d: %w", chunkNum, hostLabel, from, readErr)
		}
		if len(chunk) == 0 {
			return fmt.Errorf("catch-up chunk %d to host %d: no diffs from nonce %d", chunkNum, hostIdx, from)
		}
		chunk = chunk[:transport.DiffsWithinWireBytes(chunk, catchUpChunkWireBytes)]
		if len(chunk) == 1 && transport.DiffsExceedWireBytes(chunk, transport.MaxHostRequestBytes) {
			return fmt.Errorf("catch-up chunk %d to host %s at nonce %d: %w", chunkNum, hostLabel, chunk[0].Nonce, transport.ErrHostRequestTooLarge)
		}
		chunkNonce := chunk[len(chunk)-1].Nonce

		logging.Info("catch-up chunk", "subsystem", "finalize", "escrow", s.escrowID,
			"nonce", nonce, "host", hostLabel, "host_idx", hostIdx,
			"chunk", chunkNum, "of", totalChunks,
			"diffs_in_chunk", len(chunk),
			"chunk_first_nonce", chunk[0].Nonce,
			"chunk_last_nonce", chunkNonce)

		resp, err := s.sendCatchUpChunk(ctx, hostIdx, client, chunk)
		if err != nil {
			logging.Warn("catch-up chunk failed", "subsystem", "finalize", "escrow", s.escrowID,
				"nonce", nonce, "host", hostLabel, "host_idx", hostIdx,
				"chunk", chunkNum, "error", err)
			return fmt.Errorf("catch-up chunk %d to host %s: %w", chunkNum, hostLabel, err)
		}

		logging.Info("catch-up chunk response", "subsystem", "finalize", "escrow", s.escrowID,
			"nonce", nonce, "host", hostLabel, "host_idx", hostIdx,
			"chunk", chunkNum,
			"resp_nonce", resp.Nonce, "has_sig", resp.StateSig != nil)

		verified := len(resp.StateHash) > 0
		var syncCap uint64
		if !verified {
			syncCap = chunkNonce
		}
		s.mu.Lock()
		err = s.processResponseWithSyncCap(hostIdx, resp, chunkNonce, syncCap)
		if err == nil {
			s.logSignatureProgress(resp.Nonce)
		}
		s.mu.Unlock()
		if err != nil {
			s.publishHeightSyncView()
			return err
		}

		from = chunkNonce + 1
		if verified && resp.Nonce > chunkNonce {
			logging.Info("sendCatchUp skip-forward", "subsystem", "finalize", "escrow", s.escrowID,
				"nonce", nonce, "host", hostLabel, "host_idx", hostIdx,
				"resp_nonce", resp.Nonce,
				"skipping_from_nonce", from, "to_nonce", resp.Nonce+1)
			from = resp.Nonce + 1
		}
	}

	s.publishHeightSyncView()
	return nil
}

type physicalHost struct {
	idx  int
	addr string
}

func (s *Session) uniquePhysicalHosts() []physicalHost {
	n := len(s.group)
	seen := make(map[string]bool)
	hosts := make([]physicalHost, 0, n)
	for i := 0; i < n; i++ {
		addr := s.group[i].ValidatorAddress
		if seen[addr] {
			continue
		}
		seen[addr] = true
		hosts = append(hosts, physicalHost{idx: i, addr: addr})
	}
	return hosts
}

func (s *Session) CatchUpAllHosts(ctx context.Context) error {
	if phase := s.sm.Phase(); phase != types.PhaseActive {
		return fmt.Errorf("catch up all hosts: session phase %d, want active", phase)
	}
	hosts := s.uniquePhysicalHosts()
	finalizeClients, release := s.getFinalizeClients()
	defer release()
	perHost := make([]error, len(hosts))
	var wg sync.WaitGroup
	for i, target := range hosts {
		wg.Go(func() {
			if err := s.sendCatchUpWith(ctx, target.idx, finalizeClients[target.idx]); err != nil {
				perHost[i] = fmt.Errorf("host %s: %w", s.HostLabel(target.idx), err)
			}
		})
	}
	wg.Wait()

	failures := slices.DeleteFunc(perHost, func(err error) bool { return err == nil })
	logging.Info("catch up all hosts", "subsystem", "sync", "escrow", s.escrowID,
		"nonce", s.Nonce(), "unique_hosts", len(hosts), "failed", len(failures))
	return errors.Join(failures...)
}

func (s *Session) SyncHosts(ctx context.Context) error {
	if s.sm.Phase() != types.PhaseActive {
		return fmt.Errorf("sync hosts: session phase %d, want active", s.sm.Phase())
	}

	hosts := s.uniquePhysicalHosts()
	startNonce := s.Nonce()
	logging.Info("sync hosts started", "subsystem", "sync", "escrow", s.escrowID,
		"nonce", startNonce, "unique_hosts", len(hosts))

	var failures []error
	const syncCycles = 2
	for cycle := 0; cycle < syncCycles; cycle++ {
		for _, h := range hosts {
			if err := s.sendCatchUp(ctx, h.idx); err != nil {
				failures = append(failures, fmt.Errorf("cycle %d host %s: %w", cycle+1, s.HostLabel(h.idx), err))
			}
		}
		for i := 0; i < len(s.group); i++ {
			s.mu.Lock()
			hasPending := len(s.pendingTxs) > 0
			s.mu.Unlock()
			if !hasPending {
				break
			}
			if err := s.sendDiffRound(ctx, nil, false); err != nil {
				return fmt.Errorf("sync hosts cycle %d diff round: %w", cycle+1, err)
			}
		}
	}

	for _, h := range hosts {
		if err := s.sendCatchUp(ctx, h.idx); err != nil {
			failures = append(failures, fmt.Errorf("final host %s: %w", s.HostLabel(h.idx), err))
		}
	}

	logging.Info("sync hosts complete", "subsystem", "sync", "escrow", s.escrowID,
		"start_nonce", startNonce, "end_nonce", s.Nonce(), "failed", len(failures))
	return errors.Join(failures...)
}

// See devshard/docs/user-session.md, "Signatures and finalize".
func (s *Session) Finalize(ctx context.Context) error {
	if !s.finalizeInFlight.CompareAndSwap(false, true) {
		return fmt.Errorf("finalize already in progress")
	}
	defer s.finalizeInFlight.Store(false)

	phase := s.sm.Phase()
	threshold := s.sm.QuorumThreshold()
	if phase == types.PhaseSettlement {
		if s.hasQuorum(s.nonce, threshold) {
			logging.Info("finalize: already settled with quorum", "subsystem", "finalize", "escrow", s.escrowID,
				"nonce", s.nonce)
			return nil
		}
		logging.Info("finalize: settled but missing quorum, collecting signatures",
			"subsystem", "finalize", "escrow", s.escrowID, "nonce", s.nonce)
		weight, _, _ := s.CollectSignatures(ctx, s.nonce)
		if weight < threshold {
			return fmt.Errorf("insufficient signatures: %d/%d weight", weight, threshold)
		}
		return nil
	}
	if phase != types.PhaseFinalizing {
		if err := s.guardCompletion(ctx); err != nil {
			return err
		}
	}

	n := len(s.group)

	if phase == types.PhaseFinalizing {
		finalizeNonce := s.sm.FinalizeNonce()
		if finalizeNonce == 0 {
			return fmt.Errorf("%w: phase finalizing without finalize nonce (nonce=%d)", ErrLocalStateUnrecoverable, s.Nonce())
		}
		logging.Info("finalize resumed", "subsystem", "finalize", "escrow", s.escrowID,
			"group_size", n, "current_nonce", s.Nonce(), "finalize_nonce", finalizeNonce,
			"total_slots", s.sm.TotalSlots(), "threshold", threshold)
		if err := s.refreshPendingTxsFromHosts(ctx); err != nil {
			return fmt.Errorf("finalize resume: refresh pending txs: %w", err)
		}
	} else {
		logging.Info("finalize started", "subsystem", "finalize", "escrow", s.escrowID,
			"group_size", n, "current_nonce", s.nonce,
			"total_slots", s.sm.TotalSlots(), "threshold", threshold)

		finalizeTx := &types.DevshardTx{Tx: &types.DevshardTx_FinalizeRound{
			FinalizeRound: &types.MsgFinalizeRound{},
		}}
		if err := ctx.Err(); err != nil {
			return fmt.Errorf("finalize: %w (nonce=%d)", err, s.Nonce())
		}
		if err := s.finalizeDiffRound(ctx, []*types.DevshardTx{finalizeTx}); err != nil {
			return err
		}
	}

	logging.Info("finalize phase A: advancing to settlement", "subsystem", "finalize", "escrow", s.escrowID,
		"finalize_nonce", s.sm.FinalizeNonce(), "current_nonce", s.Nonce())
	rounds := 0
	for rounds <= n && s.sm.Phase() == types.PhaseFinalizing {
		if err := ctx.Err(); err != nil {
			return fmt.Errorf("finalize: %w (nonce=%d, finalize_nonce=%d)", err, s.Nonce(), s.sm.FinalizeNonce())
		}
		if err := s.finalizeDiffRound(ctx, nil); err != nil {
			return err
		}
		rounds++
	}
	if s.sm.Phase() != types.PhaseSettlement {
		return fmt.Errorf("finalize: phase %d after %d rounds, want settlement (nonce=%d, finalize_nonce=%d)",
			s.sm.Phase(), rounds, s.Nonce(), s.sm.FinalizeNonce())
	}

	finalNonce := s.nonce
	weight, _, _ := s.CollectSignatures(ctx, finalNonce)

	logging.Info("finalize quorum check", "subsystem", "finalize", "escrow", s.escrowID,
		"final_nonce", finalNonce, "sig_weight", weight,
		"threshold", threshold, "total_slots", s.sm.TotalSlots())

	if weight < threshold {
		logging.Error("finalize failed: insufficient signatures", "subsystem", "finalize", "escrow", s.escrowID,
			"final_nonce", finalNonce, "sig_weight", weight, "threshold", threshold)
		return fmt.Errorf("insufficient signatures: %d/%d weight", weight, threshold)
	}

	logging.Info("finalize complete", "subsystem", "finalize", "escrow", s.escrowID,
		"final_nonce", finalNonce, "sig_weight", weight)
	return nil
}

func (s *Session) signDiff(nonce uint64, txs []*types.DevshardTx, postStateRoot []byte) (types.Diff, error) {
	content := state.BuildDiffContent(s.escrowID, nonce, txs, postStateRoot)
	data, err := proto.Marshal(content)
	if err != nil {
		return types.Diff{}, fmt.Errorf("marshal diff content: %w", err)
	}
	if err := types.CheckDiffContentFraming(data); err != nil {
		return types.Diff{}, fmt.Errorf("preflight signed diff: %w", err)
	}
	sig, err := s.signer.Sign(data)
	if err != nil {
		return types.Diff{}, fmt.Errorf("sign diff: %w", err)
	}
	return types.Diff{Nonce: nonce, Txs: txs, UserSig: sig, PostStateRoot: postStateRoot}, nil
}

// See devshard/docs/user-session.md, "Dedup".
func devshardTxKey(tx *types.DevshardTx) string {
	if tx == nil {
		return ""
	}
	switch inner := tx.GetTx().(type) {
	case *types.DevshardTx_FinishInference:
		if inner.FinishInference == nil {
			return ""
		}
		return fmt.Sprintf("finish:%d", inner.FinishInference.InferenceId)
	case *types.DevshardTx_ConfirmStart:
		if inner.ConfirmStart == nil {
			return ""
		}
		return fmt.Sprintf("confirm:%d", inner.ConfirmStart.InferenceId)
	case *types.DevshardTx_Validation:
		if inner.Validation == nil {
			return ""
		}
		return fmt.Sprintf("validation:%d:%d", inner.Validation.InferenceId, inner.Validation.ValidatorSlot)
	case *types.DevshardTx_ValidationVote:
		if inner.ValidationVote == nil {
			return ""
		}
		return fmt.Sprintf("vote:%d:%d", inner.ValidationVote.InferenceId, inner.ValidationVote.VoterSlot)
	case *types.DevshardTx_RevealSeed:
		if inner.RevealSeed == nil {
			return ""
		}
		return fmt.Sprintf("reveal_seed:%d", inner.RevealSeed.SlotId)
	case *types.DevshardTx_HeightAck:
		if inner.HeightAck == nil {
			return ""
		}
		return fmt.Sprintf("height_ack:%d:%d", inner.HeightAck.RefNonce, inner.HeightAck.SlotId)
	default:
		return ""
	}
}

func hostMayProposeTx(tx *types.DevshardTx) bool {
	if tx == nil {
		return false
	}
	switch inner := tx.GetTx().(type) {
	case *types.DevshardTx_FinishInference:
		return inner.FinishInference != nil
	case *types.DevshardTx_ConfirmStart:
		return inner.ConfirmStart != nil
	case *types.DevshardTx_Validation:
		return inner.Validation != nil
	case *types.DevshardTx_ValidationVote:
		return inner.ValidationVote != nil
	case *types.DevshardTx_HeightAck:
		return inner.HeightAck != nil
	default:
		return false
	}
}

func hostRecoveryDedupKey(tx *types.DevshardTx) string {
	if !hostMayProposeTx(tx) {
		return ""
	}
	return devshardTxKey(tx)
}

func (s *Session) addPendingTx(tx *types.DevshardTx) {
	if tx == nil {
		return
	}
	key := devshardTxKey(tx)
	if key != "" {
		if s.txKeyQueuedOrApplied(key) {
			return
		}
		s.pendingTxKeys[key] = struct{}{}
	}
	s.pendingTxs = append(s.pendingTxs, tx)
}

func (s *Session) txKeyQueuedOrApplied(key string) bool {
	if _, dup := s.pendingTxKeys[key]; dup {
		return true
	}
	_, applied := s.appliedTxKeys[key]
	return applied
}

func hostTxInferenceID(tx *types.DevshardTx) (uint64, bool) {
	switch {
	case tx.GetConfirmStart() != nil:
		return tx.GetConfirmStart().InferenceId, true
	case tx.GetFinishInference() != nil:
		return tx.GetFinishInference().InferenceId, true
	case tx.GetValidation() != nil:
		return tx.GetValidation().InferenceId, true
	case tx.GetValidationVote() != nil:
		return tx.GetValidationVote().InferenceId, true
	default:
		return 0, false
	}
}

// See devshard/docs/user-session.md, "What may be queued".
func (s *Session) rejectUnverifiedHostTx(tx *types.DevshardTx) error {
	inferenceID, scoped := hostTxInferenceID(tx)
	if !scoped {
		return nil
	}
	if s.sm == nil {
		return types.ErrInferenceNotFound
	}
	executorSlot, ok := s.sm.InferenceExecutorSlot(inferenceID)
	if !ok {
		return types.ErrInferenceNotFound
	}
	fi := tx.GetFinishInference()
	if fi == nil {
		return nil
	}
	if fi.ExecutorSlot != executorSlot {
		return types.ErrWrongExecutorSlot
	}
	if fi.EscrowId != s.escrowID {
		return types.ErrEscrowIDMismatch
	}
	return s.sm.RejectFinishProposerSigLocal(fi)
}

type finishProbe struct {
	id          uint64
	rec         *types.InferenceRecord
	confirm, tx *types.DevshardTx
	closed      bool
}

func (s *Session) finishProbesLocked(mempool []*types.DevshardTx) []finishProbe {
	var out []finishProbe
	for _, tx := range mempool {
		fi := tx.GetFinishInference()
		if fi == nil || s.sm == nil {
			continue
		}
		outcome, tracked := s.nonceStates[fi.InferenceId]
		if !tracked || outcome.finished {
			continue
		}
		rec, ok := s.sm.Inference(fi.InferenceId)
		if !ok {
			continue
		}
		p := finishProbe{id: fi.InferenceId, tx: tx, rec: rec}
		switch rec.Status {
		case types.StatusFinished, types.StatusChallenged, types.StatusValidated, types.StatusInvalidated:
			p.closed = true
		case types.StatusStarted:
		case types.StatusPending:
			p.confirm = s.pendingConfirmLocked(fi.InferenceId)
		default:
			continue
		}
		out = append(out, p)
	}
	return out
}

// See devshard/docs/user-session.md, "When a finish closes a nonce".
func (s *Session) markFinishedLocked(probes []finishProbe) {
	for _, p := range probes {
		outcome, tracked := s.nonceStates[p.id]
		if !tracked || outcome.finished {
			continue
		}
		outcome.finished = p.closed || s.evidenceApplies(p.rec, p.confirm, p.tx)
	}
}

func (s *Session) evidenceApplies(rec *types.InferenceRecord, confirm, tx *types.DevshardTx) bool {
	if s.sm == nil {
		return false
	}
	seq := state.EvidenceSequence(rec, confirm, tx)
	if len(seq) == 0 {
		return false
	}
	return s.sm.CheckEvidenceCached(rec, seq...) == nil
}

func (s *Session) pendingConfirmForLocked(rec *types.InferenceRecord, tx *types.DevshardTx) *types.DevshardTx {
	fi := tx.GetFinishInference()
	if fi == nil || rec == nil || rec.Status != types.StatusPending {
		return nil
	}
	return s.pendingConfirmLocked(fi.InferenceId)
}

func (s *Session) pendingConfirmLocked(inferenceID uint64) *types.DevshardTx {
	for _, tx := range s.pendingTxs {
		if cs := tx.GetConfirmStart(); cs != nil && cs.InferenceId == inferenceID {
			return tx
		}
	}
	return nil
}

func (s *Session) nonceClosed(nonce uint64) bool {
	rec, ok := s.sm.GetInference(nonce)
	return ok && rec.Status != types.StatusPending && rec.Status != types.StatusStarted
}

func (s *Session) nonceStarted(nonce uint64) bool {
	rec, ok := s.sm.GetInference(nonce)
	return ok && rec.Status == types.StatusStarted
}

func (s *Session) closedByPendingFinish(ctx context.Context, nonce uint64) bool {
	s.mu.Lock()
	queued := HasMsgFinish(s.pendingTxs, nonce)
	s.mu.Unlock()
	if !queued || s.SendPendingDiff(ctx) != nil {
		return false
	}
	return s.nonceClosed(nonce)
}

const recoveryHostIdx = -1

func (s *Session) addPendingFromHostLocked(hostIdx int, resp *host.HostResponse, tx *types.DevshardTx) {
	if tx == nil {
		return
	}
	tx = canonicalHostTx(tx)
	if size := proto.Size(tx); size > maxHostTxBytes {
		logging.Warn("dropped oversized host-proposed tx",
			"subsystem", "session", "escrow", s.escrowID, "host_idx", hostIdx,
			"tx_type", fmt.Sprintf("%T", tx.GetTx()), "tx_bytes", size)
		return
	}
	if !hostMayProposeTx(tx) {
		logging.Warn("dropped user-proposed tx from host mempool",
			"subsystem", "session", "escrow", s.escrowID, "host_idx", hostIdx,
			"tx_type", fmt.Sprintf("%T", tx.GetTx()))
		return
	}
	if tx.GetHeightAck() != nil && s.sm != nil && s.sm.Phase() != types.PhaseActive {
		return
	}
	if ack := tx.GetHeightAck(); ack != nil && s.sm.HeightAckHashDisagrees(ack) != nil {
		return
	}
	key := devshardTxKey(tx)
	replace := -1
	if key != "" && s.txKeyQueuedOrApplied(key) {
		if replace = s.replaceableQueuedLocked(key, tx); replace < 0 {
			return
		}
	}
	if err := s.rejectUnverifiedHostTx(tx); err != nil {
		if errors.Is(err, types.ErrInferenceNotFound) {
			logging.Debug("dropped host tx for unknown or sealed inference",
				"subsystem", "session", "escrow", s.escrowID, "host_idx", hostIdx,
				"tx_type", fmt.Sprintf("%T", tx.GetTx()))
		} else {
			logging.Warn("dropped host Finish not signed by inference executor",
				"subsystem", "session", "escrow", s.escrowID, "host_idx", hostIdx,
				"error", err)
		}
		return
	}
	if resp != nil && resp.HasEnvelope {
		floor, _, _ := s.sm.HeightSyncFloorAsOf(s.nonce + 1)
		stamp, _, _ := heightsync.RefStamp(tx)
		kept, n := heightsync.FilterHostRaises(floor, resp.EnvelopeHeight, true, s.ownSlotsLocked(hostIdx), []*types.DevshardTx{tx})
		if n > 0 {
			logging.Warn("omitted host-signed raise: stamp does not match response envelope",
				"subsystem", "heightsync", "escrow", s.escrowID, "host_idx", hostIdx,
				"floor", floor, "envelope", resp.EnvelopeHeight, "stamp", stamp)
			return
		}
		if len(kept) == 0 {
			return
		}
		tx = kept[0]
	}
	if replace >= 0 {
		s.pendingTxs[replace] = tx
		return
	}
	s.addPendingTx(tx)
}

func (s *Session) replaceableQueuedLocked(key string, tx *types.DevshardTx) int {
	if _, applied := s.appliedTxKeys[key]; applied || s.sm == nil {
		return -1
	}
	if tx.GetConfirmStart() == nil && tx.GetFinishInference() == nil {
		return -1
	}
	for i, queued := range s.pendingTxs {
		if devshardTxKey(queued) != key {
			continue
		}
		if proto.Equal(queued, tx) {
			return -1
		}
		inferenceID, _ := hostTxInferenceID(tx)
		rec, ok := s.sm.Inference(inferenceID)
		if !ok || s.evidenceApplies(rec, s.pendingConfirmForLocked(rec, queued), queued) ||
			!s.evidenceApplies(rec, s.pendingConfirmForLocked(rec, tx), tx) {
			return -1
		}
		return i
	}
	return -1
}

func (s *Session) ownSlotsLocked(hostIdx int) map[uint32]struct{} {
	if hostIdx < 0 || hostIdx >= len(s.group) {
		return nil
	}
	slots := s.addrToSlots[s.group[hostIdx].ValidatorAddress]
	out := make(map[uint32]struct{}, len(slots))
	for _, sl := range slots {
		out[sl] = struct{}{}
	}
	return out
}

const maxAppliedTxKeys = 100_000

func (s *Session) clearPendingTxs() {
	s.pendingTxs = nil
	clear(s.pendingTxKeys)
	if len(s.appliedTxKeys) > maxAppliedTxKeys {
		clear(s.appliedTxKeys)
	}
}

func (s *Session) recordSignatureLocked(nonce uint64, slot uint32, signature []byte) {
	signed := s.signedSlots[nonce]
	signed.Set(slot)
	s.signedSlots[nonce] = signed
	if s.signatures[nonce] == nil {
		s.signatures[nonce] = make(map[uint32][]byte)
	}
	s.signatures[nonce][slot] = signature
}

func (s *Session) SignedSlots() map[uint64]types.Bitmap128 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return maps.Clone(s.signedSlots)
}

func (s *Session) SignaturesAt(nonce uint64) map[uint32][]byte {
	s.mu.Lock()
	defer s.mu.Unlock()
	held := s.signaturesAtLocked(nonce)
	copied := make(map[uint32][]byte, len(held))
	for slot, signature := range held {
		copied[slot] = append([]byte(nil), signature...)
	}
	return copied
}

func (s *Session) Signatures() map[uint64]map[uint32][]byte {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.signatures
}

func (s *Session) SettlementSignatures(nonce uint64) (map[uint32][]byte, error) {
	sigs, err := s.verifiedSignatures(nonce)
	if err != nil {
		return nil, err
	}
	settlementSigs := make(map[uint32][]byte, len(sigs))
	for slot, sig := range sigs {
		addr := s.sm.SlotAddress(slot)
		for _, ownedSlot := range s.addrToSlots[addr] {
			settlementSigs[ownedSlot] = sig
		}
	}
	weight := uint32(len(settlementSigs))
	threshold := s.sm.QuorumThreshold()
	if weight < threshold {
		return nil, fmt.Errorf("insufficient valid signatures: %d/%d weight", weight, threshold)
	}
	return settlementSigs, nil
}

func (s *Session) Nonce() uint64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.nonce
}

func (s *Session) PublishedNonce() uint64 { return s.publishedNonce.Load() }

func (s *Session) setNonceLocked(nonce uint64) {
	s.nonce = nonce
	s.publishedNonce.Store(nonce)
}

func (s *Session) Balance() uint64 {
	return s.sm.Balance()
}

func (s *Session) TokenPrice() uint64 {
	return s.sm.Config().TokenPrice
}

func (s *Session) FeePerNonce() uint64 {
	return s.sm.Config().FeePerNonce
}

func (s *Session) Diffs() []types.Diff {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.diffs
}

func (s *Session) PendingTxs() []*types.DevshardTx {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.pendingTxs
}

type StateSizes struct {
	Diffs           int
	DiffBytes       int64
	SignatureNonces int
	NonceStates     int
	PendingTxs      int
	AppliedTxKeys   int
}

func (s *Session) StateSizes() StateSizes {
	s.mu.Lock()
	diffs := s.diffs
	escrowID := s.escrowID
	sizes := StateSizes{
		Diffs:           len(diffs),
		SignatureNonces: len(s.signatures),
		NonceStates:     len(s.nonceStates),
		PendingTxs:      len(s.pendingTxs),
		AppliedTxKeys:   len(s.appliedTxKeys),
	}
	s.mu.Unlock()

	var diffBytes int64
	for _, diff := range diffs {
		content := state.BuildDiffContent(escrowID, diff.Nonce, diff.Txs, diff.PostStateRoot)
		diffBytes += int64(proto.Size(content) + len(diff.UserSig))
	}
	sizes.DiffBytes = diffBytes
	return sizes
}

func (s *Session) FinishTxFor(inferenceID uint64) []byte {
	s.mu.Lock()
	defer s.mu.Unlock()
	return MarshalFinishTx(s.pendingTxs, inferenceID)
}

func (s *Session) StateMachine() *state.StateMachine { return s.sm }

func (s *Session) sigWeight(sigs map[uint32][]byte) uint32 {
	counted := make(map[string]bool, len(s.addrToSlots))
	var weight uint32
	for slotID := range sigs {
		addr := s.sm.SlotAddress(slotID)
		if counted[addr] {
			continue
		}
		counted[addr] = true
		weight += s.sm.AddressSlotCount(addr)
	}
	return weight
}

func (s *Session) hasQuorum(nonce uint64, threshold uint32) bool {
	sigs, err := s.verifiedSignatures(nonce)
	if err != nil || len(sigs) == 0 {
		return false
	}
	return s.sigWeight(sigs) >= threshold
}

func (s *Session) hostSigned(nonce uint64, addr string) bool {
	sigs, root, err := s.signatureSnapshot(nonce)
	if err != nil {
		return false
	}
	for _, slot := range s.addrToSlots[addr] {
		if sig, ok := sigs[slot]; ok && s.verifyStateSignature(nonce, root, sig, addr) == nil {
			return true
		}
	}
	return false
}

func (s *Session) HasQuorumAt(nonce uint64) bool {
	return s.hasQuorum(nonce, s.sm.QuorumThreshold())
}

func (s *Session) forgetHostState(hostIdx int, err error) {
	if !transport.IsSessionNotFound(err) {
		return
	}
	s.RewindHostCatchUp(hostIdx, "host lost the escrow")
}

// See devshard/docs/user-catch-up-and-recovery.md, "Lost host state and full-roster sync".
func (s *Session) RewindHostCatchUp(hostIdx int, cause string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	cursor, tracked := s.hostSyncNonce[hostIdx]
	if hostIdx < 0 || hostIdx >= len(s.group) || !tracked || cursor == 0 {
		return false
	}
	var earliest uint64
	if s.store == nil && len(s.diffs) > 0 {
		earliest = s.diffs[0].Nonce - 1
	}
	if cursor <= earliest {
		return false
	}
	logging.Warn("rewinding a host's catch-up cursor", "subsystem", "session", "cause", cause,
		"escrow", s.escrowID, "host", hostIdx, "cursor", cursor, "rewound_to", earliest)
	s.hostSyncNonce[hostIdx] = earliest
	return true
}

// See devshard/docs/user-session.md, "Admission-free paths".
func (s *Session) getFinalizeClients() (clients []HostClient, release func()) {
	clients = make([]HostClient, len(s.clients))
	copies := make([]HostClient, 0, len(s.clients))
	for i, c := range s.clients {
		clients[i] = c
		if stripped, ok := withoutAdmission(c); ok {
			clients[i] = stripped
			copies = append(copies, stripped)
		}
	}
	return clients, func() { closeHostClients(copies) }
}

func (s *Session) finalizeClient(hostIdx int) (client HostClient, release func()) {
	client = s.clients[hostIdx]
	if stripped, ok := withoutAdmission(client); ok {
		return stripped, func() { releaseHostClient(stripped) }
	}
	return client, func() {}
}

func withoutAdmission(client HostClient) (HostClient, bool) {
	bypasser, ok := client.(interface{ WithoutAdmission() any })
	if !ok {
		return nil, false
	}
	stripped, ok := bypasser.WithoutAdmission().(HostClient)
	return stripped, ok
}

func (s *Session) verifyStateSignature(nonce uint64, postRoot, signature []byte, expectedAddr string) error {
	_, err := s.verifiedStateSignatureAddress(nonce, postRoot, signature, expectedAddr)
	return err
}

func (s *Session) verifiedStateSignatureAddress(nonce uint64, postRoot, signature []byte, expectedAddr string) (string, error) {
	recovered, err := s.recoverStateSignatureAddress(nonce, postRoot, signature)
	if err != nil {
		return "", err
	}
	if recovered != expectedAddr && !s.warmKeyAuthorized(recovered, expectedAddr) {
		return "", fmt.Errorf("%w: expected %s, got %s", types.ErrInvalidStateSig, expectedAddr, recovered)
	}
	return recovered, nil
}

const (
	warmCheckNegativeTTL  = 30 * time.Second
	maxWarmCheckNegatives = 256
)

func (s *Session) frameSignerAllowed(hostIdx int) func(string) bool {
	if hostIdx < 0 || hostIdx >= len(s.group) {
		return nil
	}
	expected := s.group[hostIdx].ValidatorAddress
	return func(recovered string) bool {
		return recovered == expected || s.warmKeyAuthorized(recovered, expected)
	}
}

// See devshard/docs/user-session.md, "Chat frame signers".
func (s *Session) frameSignerAllowedAny(hostIdx int) func(context.Context, []string) bool {
	if hostIdx < 0 || hostIdx >= len(s.group) {
		return nil
	}
	expected := s.group[hostIdx].ValidatorAddress
	return func(ctx context.Context, addrs []string) bool {
		if len(addrs) == 0 {
			return false
		}
		for _, addr := range addrs {
			if addr == expected || (s.sm != nil && s.sm.HostSignerBoundAddr(expected, addr)) {
				return true
			}
		}
		if s.warmCheckCachedValidAny(addrs, expected) {
			return true
		}
		if ctx != nil && ctx.Err() != nil {
			return false
		}
		for _, addr := range addrs {
			if ctx != nil && ctx.Err() != nil {
				return false
			}
			if s.warmKeyAuthorizedContext(ctx, addr, expected) {
				return true
			}
		}
		return false
	}
}

func (s *Session) warmCheckCachedValidAny(addrs []string, cold string) bool {
	s.warmCheckMu.Lock()
	defer s.warmCheckMu.Unlock()
	if len(s.warmChecks) == 0 {
		return false
	}
	for _, addr := range addrs {
		if check := s.warmChecks[warmCheckKey{warm: addr, cold: cold}]; check != nil && check.done == nil && check.valid {
			return true
		}
	}
	return false
}

func (s *Session) warmKeyAuthorized(warm, cold string) bool {
	return s.warmKeyAuthorizedContext(context.Background(), warm, cold)
}

func (s *Session) warmKeyAuthorizedContext(ctx context.Context, warm, cold string) bool {
	if s.sm == nil {
		return false
	}
	if s.sm.HostSignerBoundAddr(cold, warm) {
		return true
	}
	key := warmCheckKey{warm: warm, cold: cold}
	for {
		now := time.Now()
		s.warmCheckMu.Lock()
		check := s.warmChecks[key]
		if check != nil {
			if check.done != nil {
				done := check.done
				s.warmCheckMu.Unlock()
				if s.onWarmCheckWait != nil {
					s.onWarmCheckWait()
				}
				if ctx != nil {
					select {
					case <-done:
					case <-ctx.Done():
						return false
					}
				} else {
					<-done
				}
				continue
			}
			if check.valid || now.Before(check.retryAt) {
				valid := check.valid
				s.warmCheckMu.Unlock()
				return valid
			}
		}
		if ctx != nil && ctx.Err() != nil {
			s.warmCheckMu.Unlock()
			return false
		}
		if s.warmChecks == nil {
			s.warmChecks = make(map[warmCheckKey]*warmCheckResult)
		}
		check = &warmCheckResult{done: make(chan struct{})}
		s.warmChecks[key] = check
		done := check.done
		s.warmCheckMu.Unlock()

		if ctx == nil || ctx.Done() == nil {
			s.finishWarmCheck(key, check)
		} else {
			go s.finishWarmCheck(key, check)
			select {
			case <-done:
			case <-ctx.Done():
				return false
			}
		}
		s.warmCheckMu.Lock()
		accepted := check.valid
		s.warmCheckMu.Unlock()
		return accepted
	}
}

func (s *Session) finishWarmCheck(key warmCheckKey, check *warmCheckResult) {
	valid, err := s.sm.CheckWarmKeyResult(key.warm, key.cold)
	doneAt := time.Now()
	s.warmCheckMu.Lock()
	defer s.warmCheckMu.Unlock()
	close(check.done)
	check.done = nil
	if err != nil {
		if s.warmChecks[key] == check {
			delete(s.warmChecks, key)
		}
		return
	}
	check.valid = valid
	if !check.valid {
		check.retryAt = doneAt.Add(warmCheckNegativeTTL)
		s.pruneWarmCheckNegativesLocked(doneAt, key)
	}
}

func (s *Session) pruneWarmCheckNegativesLocked(now time.Time, keep warmCheckKey) {
	if len(s.warmChecks) <= maxWarmCheckNegatives {
		return
	}
	negCount := 0
	var oldestKey warmCheckKey
	var oldestAt time.Time
	hasOldest := false
	for k, c := range s.warmChecks {
		if c == nil || c.done != nil || c.valid {
			continue
		}
		if k != keep && !now.Before(c.retryAt) {
			delete(s.warmChecks, k)
			continue
		}
		negCount++
		if k != keep && (!hasOldest || c.retryAt.Before(oldestAt)) {
			oldestKey = k
			oldestAt = c.retryAt
			hasOldest = true
		}
	}
	if negCount <= maxWarmCheckNegatives {
		return
	}
	if negCount-maxWarmCheckNegatives == 1 && hasOldest {
		delete(s.warmChecks, oldestKey)
		return
	}
	type negEntry struct {
		key     warmCheckKey
		retryAt time.Time
	}
	negatives := make([]negEntry, 0, negCount)
	for k, c := range s.warmChecks {
		if c == nil || c.done != nil || c.valid || k == keep {
			continue
		}
		negatives = append(negatives, negEntry{key: k, retryAt: c.retryAt})
	}
	slices.SortFunc(negatives, func(a, b negEntry) int {
		return a.retryAt.Compare(b.retryAt)
	})
	excess := negCount - maxWarmCheckNegatives
	for i := 0; i < excess && i < len(negatives); i++ {
		delete(s.warmChecks, negatives[i].key)
	}
}

func (s *Session) recoverStateSignatureAddress(nonce uint64, postRoot, signature []byte) (string, error) {
	sigData, err := proto.Marshal(&types.StateSignatureContent{
		StateRoot: postRoot,
		EscrowId:  s.escrowID,
		Nonce:     nonce,
	})
	if err != nil {
		return "", fmt.Errorf("marshal state sig content: %w", err)
	}
	recovered, err := s.verifier.RecoverAddress(sigData, signature)
	if err != nil {
		return "", fmt.Errorf("%w: %v", types.ErrInvalidStateSig, err)
	}
	return recovered, nil
}

func (s *Session) verifyTimeoutVote(inferenceID uint64, reason types.TimeoutReason, vote *types.TimeoutVote, expectedAddr string) error {
	voteData, err := types.CanonicalSignedBytes(&types.TimeoutVoteContent{
		EscrowId:    s.escrowID,
		InferenceId: inferenceID,
		Reason:      reason,
		Accept:      vote.Accept,
	})
	if err != nil {
		return fmt.Errorf("marshal timeout vote content: %w", err)
	}
	recovered, err := s.verifier.RecoverAddress(voteData, vote.Signature)
	if err != nil {
		return fmt.Errorf("%w: %v", types.ErrInvalidVoteSig, err)
	}
	if recovered != expectedAddr && !s.sm.HostSignerAllowed(vote.VoterSlot, recovered) {
		return fmt.Errorf("%w: expected %s, got %s", types.ErrInvalidVoteSig, expectedAddr, recovered)
	}
	if owner := s.sm.SlotAddress(vote.VoterSlot); owner != expectedAddr {
		return fmt.Errorf("%w: slot %d is owned by %s, not by responder %s",
			types.ErrInvalidVoteSig, vote.VoterSlot, owner, expectedAddr)
	}
	return nil
}

func (s *Session) errorMissResponseHash(inferenceID uint64, finishTx []byte) []byte {
	if rec, ok := s.sm.GetInference(inferenceID); ok && rec.Status == types.StatusFinished {
		return rec.ResponseHash
	}
	tx := &types.DevshardTx{}
	if err := types.UnmarshalHostTx(finishTx, tx); err != nil {
		return nil
	}
	if fi := tx.GetFinishInference(); fi != nil && fi.InferenceId == inferenceID {
		return fi.ResponseHash
	}
	return nil
}

func (s *Session) verifyErrorMissVote(inferenceID uint64, responseHash []byte, vote *types.ErrorMissVote, expectedAddr string) error {
	voteData, err := types.CanonicalSignedBytes(&types.ErrorMissVoteContent{
		EscrowId:     s.escrowID,
		InferenceId:  inferenceID,
		Accept:       vote.Accept,
		ResponseHash: responseHash,
	})
	if err != nil {
		return fmt.Errorf("marshal error-miss vote content: %w", err)
	}
	recovered, err := s.verifier.RecoverAddress(voteData, vote.Signature)
	if err != nil {
		return fmt.Errorf("%w: %v", types.ErrInvalidVoteSig, err)
	}
	if recovered != expectedAddr && !s.sm.HostSignerAllowed(vote.VoterSlot, recovered) {
		return fmt.Errorf("%w: expected %s, got %s", types.ErrInvalidVoteSig, expectedAddr, recovered)
	}
	if owner := s.sm.SlotAddress(vote.VoterSlot); owner != expectedAddr {
		return fmt.Errorf("%w: slot %d is owned by %s, not by responder %s",
			types.ErrInvalidVoteSig, vote.VoterSlot, owner, expectedAddr)
	}
	return nil
}

func (s *Session) fetchSignature(ctx context.Context, hostIdx int, nonce uint64, client HostClient) bool {
	fetcher, ok := client.(SignatureFetcher)
	if !ok {
		return false
	}

	sigs, err := fetcher.GetSignatures(ctx, nonce)
	if err != nil {
		logging.Info("fetchSignature GET failed", "subsystem", "finalize", "escrow", s.escrowID,
			"nonce", nonce, "host", hostIdx, "error", err)
		return false
	}
	if len(sigs) == 0 {
		return false
	}

	expectedAddr := s.group[hostIdx].ValidatorAddress
	s.mu.Lock()
	defer s.mu.Unlock()

	postRoot, err := s.expectedStateRootLocked(nonce)
	if errors.Is(err, ErrLocalRootUnavailable) {
		logging.Warn("fetchSignature: read post-state root", "subsystem", "finalize",
			"escrow", s.escrowID, "nonce", nonce, "host", hostIdx, "error", err)
		return false
	}
	if err != nil {
		logging.Info("fetchSignature: no post-state-root for nonce", "subsystem", "finalize",
			"escrow", s.escrowID, "nonce", nonce, "host", hostIdx, "error", err)
		return false
	}

	for slotID := range sigs {
		addr := s.sm.SlotAddress(slotID)
		if addr != expectedAddr {
			continue
		}
		signer, err := s.verifiedStateSignatureAddress(nonce, postRoot, sigs[slotID], expectedAddr)
		if err != nil {
			logging.Warn("fetchSignature: rejected unverified signature", "subsystem", "finalize",
				"escrow", s.escrowID, "nonce", nonce, "host", hostIdx, "slot", slotID, "error", err)
			return false
		}
		if _, ok := s.signatures[nonce]; !ok {
			s.signatures[nonce] = make(map[uint32][]byte)
		}
		cached := cachedSignatureSigner{signature: bytes.Clone(sigs[slotID]), address: signer}
		for _, slot := range s.addrToSlots[expectedAddr] {
			s.recordSignatureLocked(nonce, slot, sigs[slotID])
			s.rememberSignatureSignerLocked(nonce, slot, cached)
			s.persistSignatureLocked(nonce, slot, sigs[slotID])
		}
		logging.Info("fetched existing signature", "subsystem", "finalize", "escrow", s.escrowID,
			"nonce", nonce, "host", hostIdx, "address", expectedAddr)
		s.logSignatureProgress(nonce)
		return true
	}
	logging.Info("fetchSignature: no signature from expected host", "subsystem", "finalize",
		"escrow", s.escrowID, "nonce", nonce, "host", hostIdx)
	return false
}

// See devshard/docs/user-session.md, "Signatures and finalize".
func (s *Session) CollectSignatures(ctx context.Context, nonce uint64) (weight, threshold, total uint32) {
	return s.collectSignatures(ctx, nonce, false)
}

// CollectSpareSignatures asks every host that has no signature stored at
// nonce, once each, and does not stop at local quorum. Settlement calls it
// after the chain rejected a bundle with "insufficient quorum": the stored
// set then holds local quorum, so CollectSignatures and Finalize ask no one,
// and a retry would resubmit the same bundle. Each host gets one GET
// /signatures (bounded by the per-host timeout) and, failing that, one
// catch-up (bounded by ctx); signatures it returns are verified and stored
// as usual.
// Returns the signature weight at nonce afterwards. Thread-safe.
func (s *Session) CollectSpareSignatures(ctx context.Context, nonce uint64) (weight, threshold, total uint32) {
	return s.collectSignatures(ctx, nonce, true)
}

func (s *Session) collectSignatures(ctx context.Context, nonce uint64, spare bool) (weight, threshold, total uint32) {
	total = s.sm.TotalSlots()
	threshold = s.sm.QuorumThreshold()
	n := len(s.group)
	// stopAtQuorum ends collection once local quorum is reached. A spare
	// pass runs only because local quorum was not enough on chain.
	stopAtQuorum := !spare
	maxRetries := s.signatureCollectMaxRetries
	if spare {
		maxRetries = 0
	}

	logging.Info("collecting signatures", "subsystem", "finalize", "escrow", s.escrowID,
		"nonce", nonce, "hosts", n, "threshold", threshold, "spare", spare)

	finClients, releaseFinClients := s.getFinalizeClients()
	defer releaseFinClients()

	type hostEntry struct {
		idx  int
		addr string
	}
	seen := make(map[string]bool)
	var hosts []hostEntry
	for i := 0; i < n; i++ {
		addr := s.group[i].ValidatorAddress
		if seen[addr] {
			continue
		}
		seen[addr] = true
		hosts = append(hosts, hostEntry{i, addr})
	}

	collectCtx, collectCancel := context.WithCancel(ctx)
	defer collectCancel()

	var missing []hostEntry
	for _, h := range hosts {
		if !s.hostSigned(nonce, h.addr) {
			missing = append(missing, h)
		}
	}

	logging.Info("collecting signatures: fan-out", "subsystem", "finalize", "escrow", s.escrowID,
		"nonce", nonce, "missing_hosts", len(missing), "total_hosts", len(hosts))

	var wg sync.WaitGroup
	for _, h := range missing {
		wg.Add(1)
		go func(h hostEntry) {
			defer wg.Done()

			for attempt := 0; attempt <= maxRetries; attempt++ {
				if stopAtQuorum && s.hasQuorum(nonce, threshold) {
					return
				}
				if collectCtx.Err() != nil {
					return
				}

				if attempt > 0 {
					delay := s.signatureCollectBaseDelay * time.Duration(1<<(attempt-1))
					if delay > 30*time.Second {
						delay = 30 * time.Second
					}
					logging.Info("collect signature retry", "subsystem", "finalize", "escrow", s.escrowID,
						"nonce", nonce, "host", h.idx, "attempt", attempt, "delay", delay.String())
					select {
					case <-collectCtx.Done():
						return
					case <-time.After(delay):
					}
				}

				if s.hostSigned(nonce, h.addr) {
					return
				}

				fetchCtx, fetchCancel := context.WithTimeout(collectCtx, s.signatureCollectHostTimeout)
				if s.fetchSignature(fetchCtx, h.idx, nonce, finClients[h.idx]) {
					fetchCancel()
					if stopAtQuorum && s.hasQuorum(nonce, threshold) {
						collectCancel()
					}
					return
				}
				fetchCancel()

				if err := s.sendCatchUpWith(collectCtx, h.idx, finClients[h.idx]); err != nil {
					logging.Warn("collect signatures: send catch-up error", "subsystem", "finalize", "escrow", s.escrowID,
						"nonce", nonce, "host", h.idx, "attempt", attempt, "error", err)
					if errors.Is(err, ErrHostAbsentFromChain) {
						return
					}
				}

				if stopAtQuorum && s.hasQuorum(nonce, threshold) {
					collectCancel()
					return
				}
			}
		}(h)
	}
	wg.Wait()

	if sigs, err := s.verifiedSignatures(nonce); err == nil && len(sigs) > 0 {
		weight = s.sigWeight(sigs)
	}

	if weight < threshold {
		var missing []string
		for _, h := range hosts {
			if !s.hostSigned(nonce, h.addr) {
				missing = append(missing, fmt.Sprintf("%d(%s)", h.idx, shortAddress(h.addr)))
			}
		}
		logging.Warn("collect signatures: missing hosts after all attempts", "subsystem", "finalize", "escrow", s.escrowID,
			"nonce", nonce, "weight", weight, "threshold", threshold,
			"missing_count", len(missing), "missing", strings.Join(missing, ","))
	}

	return weight, threshold, total
}

type SignatureStatusEntry struct {
	Nonce     uint64 `json:"nonce"`
	SigWeight uint32 `json:"sig_weight"`
	Total     uint32 `json:"total_slots"`
	HasQuorum bool   `json:"has_quorum"`
}

func (s *Session) SignatureStatus() (entries []SignatureStatusEntry, highestQuorum uint64, hasAny bool) {
	s.mu.Lock()
	candidates := make([]uint64, 0, len(s.signatures))
	for nonce := range s.signatures {
		candidates = append(candidates, nonce)
	}
	s.mu.Unlock()

	total := s.sm.TotalSlots()
	threshold := s.sm.QuorumThreshold()

	addrMaxNonce := make(map[string]uint64)
	nonces := make([]uint64, 0, len(candidates))
	for _, nonce := range candidates {
		slotSigs, err := s.verifiedSignatures(nonce)
		if err != nil || len(slotSigs) == 0 {
			continue
		}
		nonces = append(nonces, nonce)
		for slotID := range slotSigs {
			addr := s.sm.SlotAddress(slotID)
			if nonce > addrMaxNonce[addr] {
				addrMaxNonce[addr] = nonce
			}
		}
	}

	sort.Slice(nonces, func(i, j int) bool { return nonces[i] < nonces[j] })

	nonceWeight := make(map[uint64]uint32, len(addrMaxNonce))
	for addr, maxN := range addrMaxNonce {
		nonceWeight[maxN] += s.sm.AddressSlotCount(addr)
	}

	entries = make([]SignatureStatusEntry, len(nonces))
	var cumWeight uint32
	for i := len(nonces) - 1; i >= 0; i-- {
		n := nonces[i]
		cumWeight += nonceWeight[n]
		entries[i] = SignatureStatusEntry{
			Nonce:     n,
			SigWeight: cumWeight,
			Total:     total,
			HasQuorum: cumWeight >= threshold,
		}
		if cumWeight >= threshold && (!hasAny || n > highestQuorum) {
			highestQuorum = n
			hasAny = true
		}
	}

	return entries, highestQuorum, hasAny
}

func (s *Session) logSignatureProgress(nonce uint64) {
	slotSigs := s.signaturesAtLocked(nonce)
	if len(slotSigs) == 0 {
		return
	}
	weight := s.sigWeight(slotSigs)
	threshold := s.sm.QuorumThreshold()

	logging.Info("signature progress", "subsystem", "finalize", "escrow", s.escrowID,
		"nonce", nonce, "weight", weight,
		"threshold", threshold, "total", s.sm.TotalSlots())
}

func timeoutInferenceTx(inferenceID uint64, reason types.TimeoutReason, votes []*types.TimeoutVote) *types.DevshardTx {
	return &types.DevshardTx{
		Tx: &types.DevshardTx_TimeoutInference{TimeoutInference: &types.MsgTimeoutInference{
			InferenceId: inferenceID,
			Reason:      reason,
			Votes:       votes,
		}},
	}
}

func errorMissTx(inferenceID uint64, votes []*types.ErrorMissVote) *types.DevshardTx {
	return &types.DevshardTx{
		Tx: &types.DevshardTx_ErrorMiss{ErrorMiss: &types.MsgErrorMiss{
			InferenceId: inferenceID,
			Votes:       votes,
		}},
	}
}

func (s *Session) AddPendingTimeoutTx(inferenceID uint64, reason types.TimeoutReason, votes []*types.TimeoutVote) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.addPendingTx(timeoutInferenceTx(inferenceID, reason, votes))
}

func (s *Session) SendPendingDiff(ctx context.Context) error {
	_, err := s.sendPendingDiff(ctx, nil, nil)
	return err
}

func (s *Session) sendPendingDiff(ctx context.Context, extraTxs []*types.DevshardTx, includePinned []uint64) (types.Diff, error) {
	s.mu.Lock()
	diff, hostIdx, err := s.composeDiffLockedInclude(ctx, extraTxs, includePinned, 0, true)
	if err != nil && !errors.Is(err, types.ErrNonceLimitExceeded) {
		for _, tx := range extraTxs {
			if tx.GetTimeoutInference() != nil {
				s.addPendingTx(tx)
			}
		}
	}
	s.mu.Unlock()
	if err != nil || diff.Nonce == 0 {
		return diff, err
	}

	finalizeClients, release := s.getFinalizeClients()
	defer release()
	var lastErr error
	for offset := 0; offset < len(finalizeClients); offset++ {
		candidateIdx := (hostIdx + offset) % len(finalizeClients)

		catchUp, catchUpErr := s.catchUpForSend(ctx, candidateIdx, diff.Nonce)
		if catchUpErr != nil {
			lastErr = fmt.Errorf("catch up host %d for pending diff: %w", candidateIdx, catchUpErr)
			if ctx.Err() != nil {
				return diff, lastErr
			}
			continue
		}

		resp, sendErr := finalizeClients[candidateIdx].Send(ctx, host.HostRequest{
			Diffs: catchUp,
			Nonce: diff.Nonce,
		}, nil, nil)
		if sendErr != nil {
			lastErr = fmt.Errorf("send pending diff to host %d: %w", candidateIdx, sendErr)
			if ctx.Err() != nil {
				return diff, lastErr
			}
			continue
		}

		s.mu.Lock()
		processErr := s.processResponse(candidateIdx, resp, diff.Nonce)
		s.mu.Unlock()
		s.publishHeightSyncView()
		if processErr != nil {
			return diff, fmt.Errorf("process pending diff response from host %d: %w", candidateIdx, processErr)
		}
		return diff, nil
	}

	return diff, fmt.Errorf("send pending diff nonce %d to any host: %w", diff.Nonce, lastErr)
}

const DefaultQuietSettleDelay = 5 * time.Minute

const TestQuietSettleDelay = 5 * time.Second

// See devshard/docs/user-session.md, "Quiet settle".
func (s *Session) ArmQuietSettle() {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.armQuietSettleLocked()
}

func (s *Session) armQuietSettleLocked() {
	if s.quietSettleClosed || s.quietSettle != nil || !s.hasUnpinnedPendingLocked() || s.reservedForFinalizationLocked(s.nonce+1) {
		return
	}
	d := s.quietSettleDelay
	if d <= 0 {
		d = DefaultQuietSettleDelay
	}
	var timer *time.Timer
	timer = time.AfterFunc(d, func() { s.fireQuietSettle(&timer) })
	s.quietSettle = timer
}

func (s *Session) fireQuietSettle(timer **time.Timer) {
	s.mu.Lock()
	if s.quietSettleClosed || s.quietSettle != *timer {
		s.mu.Unlock()
		return
	}
	s.quietSettle = nil
	pending := s.hasUnpinnedPendingLocked()
	s.mu.Unlock()
	if !pending {
		return
	}
	if err := s.DrainUnpinnedPending(context.Background()); err != nil {
		logging.Warn("quiet settle did not deliver host txs",
			"subsystem", "session", "escrow", s.escrowID, "error", err)
	}
}

func (s *Session) stopQuietSettleLocked() {
	if s.quietSettle == nil {
		return
	}
	s.quietSettle.Stop()
	s.quietSettle = nil
}

func (s *Session) stopQuietSettle() {
	if s == nil {
		return
	}
	s.mu.Lock()
	s.quietSettleClosed = true
	t := s.quietSettle
	s.quietSettle = nil
	s.mu.Unlock()
	if t != nil {
		t.Stop()
	}
}

func (s *Session) hasUnpinnedPendingLocked() bool {
	candidates, _ := s.splitPendingForComposeLocked(nil)
	return len(candidates) > 0
}

func (s *Session) DrainUnpinnedPending(ctx context.Context) error {
	if s == nil {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	s.mu.Lock()
	span, err := s.drainUnpinnedPendingLocked()
	s.mu.Unlock()
	s.publishHeightSyncView()
	sendErr := s.dispatchDrainedDiffs(ctx, span)
	if err != nil {
		return err
	}
	return sendErr
}

func (s *Session) dispatchDrainedDiffs(ctx context.Context, span []composedDiff) error {
	var last error
	for _, item := range span {
		if err := s.sendDrainedDiff(ctx, item); err != nil {
			last = err
			if ctx.Err() != nil {
				return err
			}
		}
	}
	return last
}

func (s *Session) sendDrainedDiff(ctx context.Context, item composedDiff) error {
	finalizeClients, release := s.getFinalizeClients()
	defer release()
	if len(finalizeClients) == 0 {
		return fmt.Errorf("send drained diff nonce %d: no hosts", item.diff.Nonce)
	}
	var lastErr error
	for offset := 0; offset < len(finalizeClients); offset++ {
		candidateIdx := (item.hostIdx + offset) % len(finalizeClients)
		catchUp, catchUpErr := s.catchUpForSend(ctx, candidateIdx, item.diff.Nonce)
		if catchUpErr != nil {
			lastErr = fmt.Errorf("catch up host %d for drained diff: %w", candidateIdx, catchUpErr)
			if ctx.Err() != nil {
				return lastErr
			}
			continue
		}
		resp, sendErr := finalizeClients[candidateIdx].Send(ctx, host.HostRequest{
			Diffs: catchUp,
			Nonce: item.diff.Nonce,
		}, nil, nil)
		if sendErr != nil {
			lastErr = fmt.Errorf("send drained diff to host %d: %w", candidateIdx, sendErr)
			if ctx.Err() != nil {
				return lastErr
			}
			continue
		}
		s.mu.Lock()
		processErr := s.processResponse(candidateIdx, resp, item.diff.Nonce)
		s.mu.Unlock()
		s.publishHeightSyncView()
		if processErr != nil {
			return fmt.Errorf("process drained diff response from host %d: %w", candidateIdx, processErr)
		}
		return nil
	}
	return fmt.Errorf("send drained diff nonce %d to any host: %w", item.diff.Nonce, lastErr)
}

func (s *Session) TimeoutVerifiers() map[int]TimeoutVerifier {
	result := make(map[int]TimeoutVerifier, len(s.clients))
	for i, c := range s.clients {
		if tv, ok := c.(TimeoutVerifier); ok {
			result[i] = tv
		}
	}
	return result
}

func (s *Session) Clients() []HostClient { return s.clients }

func (s *Session) HostLabel(hostIdx int) string {
	if hostIdx < 0 || hostIdx >= len(s.group) {
		return fmt.Sprintf("%d", hostIdx)
	}
	return shortAddress(s.group[hostIdx].ValidatorAddress)
}

func (s *Session) SetParticipantKeys(keys []string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(keys) != len(s.group) {
		return
	}
	s.participantKeys = append([]string(nil), keys...)
}

func (s *Session) ParticipantKeys() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	seen := make(map[string]struct{}, len(s.participantKeys))
	keys := make([]string, 0, len(s.participantKeys))
	for i, key := range s.participantKeys {
		if key == "" && i < len(s.group) {
			key = s.group[i].ValidatorAddress
		}
		if key == "" {
			continue
		}
		if _, ok := seen[key]; ok {
			continue
		}
		seen[key] = struct{}{}
		keys = append(keys, key)
	}
	return keys
}

func (s *Session) HostParticipantKey(hostIdx int) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.hostParticipantKeyLocked(hostIdx)
}

func (s *Session) HostParticipantKeyList() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]string, len(s.group))
	for i := range s.group {
		out[i] = s.hostParticipantKeyLocked(i)
	}
	return out
}

func (s *Session) SetDiffObserver(observer func(types.Diff)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if observer == nil {
		observer = func(types.Diff) {}
	}
	s.diffObserver = observer
}

func (s *Session) hostParticipantKeyLocked(hostIdx int) string {
	if hostIdx < 0 || hostIdx >= len(s.group) {
		return ""
	}
	if hostIdx < len(s.participantKeys) && strings.TrimSpace(s.participantKeys[hostIdx]) != "" {
		return strings.TrimSpace(s.participantKeys[hostIdx])
	}
	return strings.TrimSpace(s.group[hostIdx].ValidatorAddress)
}

func (s *Session) IsNonceFinished(nonce uint64) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.sm != nil {
		if rec, ok := s.sm.Inference(nonce); ok {
			if finishAppliedStatus(rec.Status) {
				return true
			}
			if rec.Status == types.StatusTimedOut {
				return false
			}
		}
		if s.pendingFinishReadyLocked(nonce) {
			return true
		}
	}
	if outcome := s.nonceStates[nonce]; outcome != nil {
		return outcome.finished
	}
	return false
}

func (s *Session) IsNonceCanonicalFinished(nonce uint64) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.sm == nil {
		return false
	}
	rec, ok := s.sm.Inference(nonce)
	return ok && finishAppliedStatus(rec.Status)
}

func (s *Session) pendingFinishReadyLocked(nonce uint64) bool {
	if s.sm == nil {
		return false
	}
	rec, ok := s.sm.Inference(nonce)
	if !ok || rec.Status != types.StatusStarted && rec.Status != types.StatusPending {
		return false
	}
	confirm := s.pendingConfirmLocked(nonce)
	for _, tx := range s.pendingTxs {
		if fi := tx.GetFinishInference(); fi != nil && fi.InferenceId == nonce && s.evidenceApplies(rec, confirm, tx) {
			return true
		}
	}
	return false
}

func (s *Session) HandleTimeout(ctx context.Context, nonce uint64, sendTime time.Time, payload *host.InferencePayload) (TimeoutResult, error) {
	for {
		reason, ready, skipped, err := s.WaitTimeoutDeadline(ctx, nonce, sendTime)
		if !ready {
			return skipped, err
		}
		result, needsWait, err := s.VoteTimeout(ctx, nonce, sendTime, payload, reason)
		if needsWait {
			continue
		}
		return result, err
	}
}

type TimeoutCheck struct {
	Ready   bool
	Handoff bool
	Skipped TimeoutResult
	Err     error
}

func (s *Session) TimeoutReady(ctx context.Context, nonce uint64, kind types.TimeoutReason) TimeoutCheck {
	return s.timeoutReady(ctx, nonce, kind, true)
}

func (s *Session) timeoutReady(ctx context.Context, nonce uint64, kind types.TimeoutReason, publishConfirm bool) TimeoutCheck {
	logFields := func(extra ...any) []any {
		return append([]any{"escrow", s.escrowID, "nonce", nonce, "host", s.timeoutHostLabel(nonce)}, extra...)
	}
	closed := TimeoutResult{Outcome: TimeoutOutcomeSkipped, DetailReason: TimeoutDetailNonceClosed}
	switch {
	case s.nonceClosed(nonce):
		logging.Stage(ctx, "timeout_skipped", logFields("reason", TimeoutDetailNonceClosed)...)
		return TimeoutCheck{Skipped: closed}
	case s.nonceCapReached():
		logging.Stage(ctx, "timeout_skipped", logFields("reason", TimeoutDetailNonceCapReached)...)
		return TimeoutCheck{Skipped: TimeoutResult{Outcome: TimeoutOutcomeSkipped, DetailReason: TimeoutDetailNonceCapReached}}
	case s.timeoutUnarmed(nonce):
		logging.Stage(ctx, "timeout_skipped", logFields("reason", TimeoutDetailNotArmed)...)
		return TimeoutCheck{Skipped: TimeoutResult{Outcome: TimeoutOutcomeSkipped, DetailReason: TimeoutDetailNotArmed}}
	}
	if s.closedByPendingFinish(ctx, nonce) {
		logging.Stage(ctx, "timeout_skipped", logFields("reason", TimeoutDetailNonceClosed)...)
		return TimeoutCheck{Skipped: closed}
	}
	if publishConfirm && kind == types.TimeoutReason_TIMEOUT_REASON_REFUSED && s.queuedConfirm(nonce) {
		if err := s.SendPendingDiff(ctx); err != nil && ctx.Err() != nil {
			return TimeoutCheck{Skipped: TimeoutResult{Outcome: TimeoutOutcomeSkipped, DetailReason: TimeoutDetailContextCanceled}, Err: ctx.Err()}
		}
		if s.nonceStarted(nonce) {
			logging.Stage(ctx, "timeout_skipped", logFields("reason", TimeoutDetailConfirmedBeforeVote)...)
			return TimeoutCheck{Handoff: true, Skipped: TimeoutResult{Outcome: TimeoutOutcomeSkipped, DetailReason: TimeoutDetailConfirmedBeforeVote}}
		}
	}
	return TimeoutCheck{Ready: true}
}

func (s *Session) queuedConfirm(nonce uint64) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.pendingConfirmLocked(nonce) != nil
}

// See devshard/docs/user-timeouts.md, "Waiting and voting".
func (s *Session) WaitTimeoutDeadline(ctx context.Context, nonce uint64, sendTime time.Time) (reason types.TimeoutReason, ready bool, skipped TimeoutResult, err error) {
	for {
		reasonLabel, deadline := s.TimeoutDeadline(nonce, sendTime)
		hostID := s.timeoutHostLabel(nonce)
		logFields := func(extra ...any) []any {
			return append([]any{"escrow", s.escrowID, "nonce", nonce, "host", hostID}, extra...)
		}
		closed := TimeoutResult{Outcome: TimeoutOutcomeSkipped, DetailReason: TimeoutDetailNonceClosed}

		if reasonLabel == "execution" {
			if _, rec, ok := s.sm.SnapshotWithInference(nonce); !ok {
				return 0, false, TimeoutResult{}, fmt.Errorf("execution timeout inference %d not found", nonce)
			} else if rec.Status == types.StatusPending {
				if err := s.SendPendingDiff(ctx); err != nil {
					if ctx.Err() != nil {
						return 0, false, TimeoutResult{Outcome: TimeoutOutcomeSkipped, DetailReason: TimeoutDetailContextCanceled}, ctx.Err()
					}
					logging.Stage(ctx, "timeout_recovery_send_failed", logFields("reason", reasonLabel, "error", err)...)
				}
				if !s.nonceStarted(nonce) {
					reasonLabel, deadline = s.TimeoutDeadline(nonce, sendTime)
					if reasonLabel != "refused" {
						reasonLabel = "refused"
						deadline = s.refusalDeadlineFor(nonce, sendTime, *rec)
					}
				}
			}
		}
		kind := types.TimeoutReason_TIMEOUT_REASON_REFUSED
		if reasonLabel == "execution" {
			kind = types.TimeoutReason_TIMEOUT_REASON_EXECUTION
		}
		check := s.timeoutReady(ctx, nonce, kind, false)
		switch {
		case check.Handoff:
			continue
		case check.Err != nil || !check.Ready:
			return 0, false, check.Skipped, check.Err
		case check.Ready && !deadlineNotReached(reasonLabel, deadline):
			return kind, true, TimeoutResult{}, nil
		}

		recordClosed := func() bool {
			if s.nonceClosed(nonce) {
				return true
			}
			s.mu.Lock()
			queued := HasMsgFinish(s.pendingTxs, nonce)
			s.mu.Unlock()
			return queued && s.closedByPendingFinish(ctx, nonce)
		}
		if reasonLabel == "execution" {
			if deadlineNotReached(reasonLabel, deadline) {
				if !sleepUntilDeadlineWithHeartbeat(ctx, deadline, func() {
					logging.Stage(ctx, "timeout_waiting", logFields("reason", "execution", "remaining_ms", time.Until(deadline).Milliseconds())...)
				}, recordClosed) {
					return 0, false, TimeoutResult{Outcome: TimeoutOutcomeSkipped, DetailReason: TimeoutDetailContextCanceled}, ctx.Err()
				}
				continue
			}
			reason = types.TimeoutReason_TIMEOUT_REASON_EXECUTION
		} else {
			if !s.sleepRefusal(ctx, nonce, sendTime, deadline, func() {
				logging.Stage(ctx, "timeout_waiting", logFields("reason", "refused", "remaining_ms", time.Until(deadline).Milliseconds())...)
			}, recordClosed) {
				if ctx.Err() != nil {
					return 0, false, TimeoutResult{Outcome: TimeoutOutcomeSkipped, DetailReason: TimeoutDetailContextCanceled}, ctx.Err()
				}
			}
			reason = types.TimeoutReason_TIMEOUT_REASON_REFUSED
		}

		if s.nonceClosed(nonce) {
			logging.Stage(ctx, "timeout_skipped", logFields("reason", TimeoutDetailNonceClosed)...)
			return 0, false, closed, nil
		}
		if reason == types.TimeoutReason_TIMEOUT_REASON_REFUSED && s.nonceStarted(nonce) {
			continue
		}
		return reason, true, TimeoutResult{}, nil
	}
}

// See devshard/docs/user-timeouts.md, "Waiting and voting".
func (s *Session) VoteTimeout(ctx context.Context, nonce uint64, sendTime time.Time, payload *host.InferencePayload, reason types.TimeoutReason) (result TimeoutResult, needsWait bool, err error) {
	hostID := s.timeoutHostLabel(nonce)
	logFields := func(extra ...any) []any {
		return append([]any{"escrow", s.escrowID, "nonce", nonce, "host", hostID}, extra...)
	}
	if s.nonceClosed(nonce) {
		logging.Stage(ctx, "timeout_skipped", logFields("reason", TimeoutDetailNonceClosed)...)
		return TimeoutResult{Outcome: TimeoutOutcomeSkipped, DetailReason: TimeoutDetailNonceClosed}, false, nil
	}
	if s.nonceCapReached() {
		logging.Stage(ctx, "timeout_skipped", logFields("reason", TimeoutDetailNonceCapReached)...)
		return TimeoutResult{Outcome: TimeoutOutcomeSkipped, DetailReason: TimeoutDetailNonceCapReached}, false, nil
	}
	if reason == types.TimeoutReason_TIMEOUT_REASON_REFUSED && s.nonceStarted(nonce) {
		return TimeoutResult{Outcome: TimeoutOutcomeSkipped, DetailReason: TimeoutDetailDeadlineNotDue, Reason: "execution"}, true, nil
	}
	if reason == types.TimeoutReason_TIMEOUT_REASON_REFUSED && s.inferenceConfirmed(nonce, sendTime) {
		logging.Stage(ctx, "timeout_skipped", logFields("reason", TimeoutDetailConfirmedBeforeVote)...)
		return TimeoutResult{Outcome: TimeoutOutcomeSkipped, DetailReason: TimeoutDetailConfirmedBeforeVote}, false, fmt.Errorf("inference %d: confirmed before the refusal vote", nonce)
	}
	if reasonLabel, deadline := s.TimeoutDeadline(nonce, sendTime); deadlineNotReached(reasonLabel, deadline) {
		logging.Stage(ctx, "timeout_skipped", logFields(
			"reason", TimeoutDetailDeadlineNotDue,
			"timeout_kind", reasonLabel,
			"remaining_ms", time.Until(deadline).Milliseconds(),
		)...)
		return TimeoutResult{Outcome: TimeoutOutcomeSkipped, DetailReason: TimeoutDetailDeadlineNotDue, Reason: reasonLabel}, true, nil
	}

	result = TimeoutResult{Reason: timeoutReasonLogLabel(reason)}

	logging.Stage(ctx, "timeout_started", logFields("reason", result.Reason)...)

	if reason == types.TimeoutReason_TIMEOUT_REASON_EXECUTION {
		s.mu.Lock()
		hasPendingFinish := HasMsgFinish(s.pendingTxs, nonce)
		s.mu.Unlock()
		if hasPendingFinish {
			if err := s.SendPendingDiff(ctx); err != nil {
				if ctx.Err() != nil {
					return result, false, ctx.Err()
				}
				logging.Stage(ctx, "timeout_recovery_send_failed", logFields("reason", result.Reason, "error", err)...)
			}
			if s.recoveryLanded(nonce, reason) {
				logging.Stage(ctx, "timeout_recovery_published", logFields("reason", result.Reason)...)
				return result, false, nil
			}
		}
	}

	verifiers := s.TimeoutVerifiers()

	votes, recovery, _, verifierError, err := s.collectTimeoutVotes(ctx, nonce, reason, payload, verifiers, nil)
	if err != nil {
		result.Outcome = TimeoutOutcomeVoteCollectionFailed
		if ctx.Err() != nil {
			result.DetailReason = TimeoutDetailContextCanceled
		}
		return result, false, fmt.Errorf("collect timeout votes: %w", err)
	}

	result.Votes = len(votes)
	result.Accepted = s.HasSufficientTimeoutVotes(votes)
	if result.Accepted {
		timeout := timeoutInferenceTx(nonce, reason, votes)
		diff, err := s.sendPendingDiff(ctx, []*types.DevshardTx{timeout}, nil)
		result.Applied = HasMsgTimeout(diff.Txs, nonce)
		if !result.Applied {
			if record, found := s.sm.GetInference(nonce); found && record.Status == types.StatusTimedOut {
				result.Applied = true
			}
		}
		if !result.Applied && reason == types.TimeoutReason_TIMEOUT_REASON_REFUSED && ctx.Err() == nil && s.nonceStarted(nonce) {
			logging.Stage(ctx, "timeout_skipped", logFields("reason", "confirmed_before_refusal_applied")...)
			return TimeoutResult{Outcome: TimeoutOutcomeSkipped, DetailReason: TimeoutDetailDeadlineNotDue, Reason: "execution"}, true, nil
		}
		if err == nil && !result.Applied && s.recoveryLanded(nonce, reason) {
			logging.Stage(ctx, "timeout_recovery_published", logFields("reason", result.Reason)...)
			result.Outcome = TimeoutOutcomeSkipped
			result.DetailReason = TimeoutDetailNonceClosed
			return result, false, nil
		}
		if err != nil {
			result.DetailReason = TimeoutDetailDiffDeliveryFailed
			if result.Applied {
				result.Outcome = TimeoutOutcomeApplied
			} else {
				result.Outcome = TimeoutOutcomeDiffSendFailed
			}
			logging.Stage(ctx, "timeout_diff_send_failed", logFields("reason", result.Reason, "error", err)...)
			return result, false, fmt.Errorf("send timeout diff: %w", err)
		}
		if result.Applied {
			result.Outcome = TimeoutOutcomeApplied
		} else {
			result.Outcome = TimeoutOutcomeDiffSendFailed
			result.DetailReason = TimeoutDetailNotApplied
		}
		logging.Stage(ctx, "timeout_completed", logFields("reason", result.Reason)...)
		return result, false, timeoutSettledError(nonce, reason, result.Applied)
	}

	recovery = host.RecoveryTxsFor(recovery, nonce)
	relevant := recoveryTxsForReason(reason, recovery)
	if len(relevant) > 0 {
		s.mu.Lock()
		for _, tx := range relevant {
			s.addPendingFromHostLocked(recoveryHostIdx, nil, tx)
		}
		s.mu.Unlock()
		if err := s.SendPendingDiff(ctx); err != nil {
			if ctx.Err() != nil {
				return result, false, ctx.Err()
			}
			logging.Stage(ctx, "timeout_recovery_send_failed", logFields("reason", result.Reason, "error", err)...)
		}
		if s.recoveryLanded(nonce, reason) {
			logging.Stage(ctx, "timeout_recovery_published", logFields("reason", result.Reason)...)
			if reason == types.TimeoutReason_TIMEOUT_REASON_REFUSED && s.nonceStarted(nonce) {
				return result, true, nil
			}
			return result, false, nil
		}
	}

	if verifierError != "" {
		result.Outcome = TimeoutOutcomeVoteCollectionFailed
		result.DetailReason = verifierError
		if ctx.Err() != nil {
			result.DetailReason = TimeoutDetailContextCanceled
		}
	} else {
		result.Outcome = TimeoutOutcomeInsufficientVotes
		result.DetailReason = TimeoutDetailVoteWeightShort
	}
	logging.Stage(ctx, "timeout_insufficient_votes", logFields("reason", result.Reason)...)
	return result, false, fmt.Errorf("inference %d: %w: insufficient votes", nonce, ErrTimeoutNotApplied)
}

func (s *Session) timeoutHostLabel(nonce uint64) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.group) == 0 {
		return ""
	}
	return s.HostLabel(int(nonce % uint64(len(s.group))))
}

// See devshard/docs/user-timeouts.md, "Recovery transactions".
func recoveryTxsForReason(reason types.TimeoutReason, recovery []*types.DevshardTx) []*types.DevshardTx {
	var out []*types.DevshardTx
	for _, tx := range recovery {
		if tx == nil {
			continue
		}
		switch reason {
		case types.TimeoutReason_TIMEOUT_REASON_EXECUTION:
			if tx.GetFinishInference() != nil {
				out = append(out, tx)
			}
		case types.TimeoutReason_TIMEOUT_REASON_REFUSED:
			out = append(out, tx)
		}
	}
	return out
}

func (s *Session) recoveryLanded(nonce uint64, reason types.TimeoutReason) bool {
	rec, ok := s.sm.GetInference(nonce)
	if !ok {
		return false
	}
	switch reason {
	case types.TimeoutReason_TIMEOUT_REASON_EXECUTION:
		switch rec.Status {
		case types.StatusFinished, types.StatusChallenged, types.StatusValidated, types.StatusInvalidated:
			return true
		default:
			return false
		}
	case types.TimeoutReason_TIMEOUT_REASON_REFUSED:
		return rec.Status != types.StatusPending && rec.Status != types.StatusTimedOut
	default:
		return false
	}
}

func (s *Session) TimeoutDeadline(nonce uint64, sendTime time.Time) (string, time.Time) {
	return s.timeoutDeadline(nonce, sendTime, true)
}

func (s *Session) timeoutDeadline(nonce uint64, sendTime time.Time, observeShadow bool) (string, time.Time) {
	label, deadline, snap := s.timeoutDeadlineLocked(nonce, sendTime)
	if observeShadow {
		s.observeLegacyClockShadow(snap)
	}
	return label, deadline
}

func (s *Session) timeoutDeadlineLocked(nonce uint64, sendTime time.Time) (string, time.Time, legacyShadowSnap) {
	s.mu.Lock()
	defer s.mu.Unlock()
	cfg := s.sm.Config()
	if !cfg.HeightsyncTimeoutClock {
		return s.legacyTimeoutDeadlineLocked(nonce, sendTime, cfg)
	}
	rec, ok := s.sm.GetInference(nonce)
	started := ok && rec.Status == types.StatusStarted
	outcome := s.nonceStates[nonce]
	if started && outcome != nil && outcome.confirmedAt == 0 {
		outcome.confirmedAt = time.Now().Unix()
	}
	label := "refused"
	deadline := s.refusalDeadlineLocked(nonce, sendTime, rec, cfg.RefusalTimeout)
	if started || outcome != nil && outcome.confirmedAt > 0 && s.pendingConfirmLocked(nonce) != nil {
		label = "execution"
		deadline = s.executionDeadlineLocked(nonce, rec, outcome, time.Now())
	}
	return label, deadline, legacyShadowSnap{}
}

// See devshard/docs/user-timeouts.md, "Legacy mode".
func (s *Session) legacyTimeoutDeadlineLocked(nonce uint64, sendTime time.Time, cfg types.SessionConfig) (string, time.Time, legacyShadowSnap) {
	rec, _ := s.sm.GetInference(nonce)
	now := time.Now()
	if outcome := s.nonceStates[nonce]; outcome != nil && outcome.confirmedAt > 0 {
		if rec.Status == types.StatusPending && s.pendingConfirmLocked(nonce) == nil {
			outcome.confirmedAt = 0
		} else {
			return s.legacyDueLocked(nonce, headertime.KindExecution, time.Unix(outcome.confirmedAt, 0), cfg.ExecutionTimeout, rec, now)
		}
	}
	if rec.Status == types.StatusStarted {
		wall := time.Time{}
		if rec.ConfirmedAt > 0 {
			wall = time.Unix(rec.ConfirmedAt, 0)
		}
		return s.legacyDueLocked(nonce, headertime.KindExecution, wall, cfg.ExecutionTimeout, rec, now)
	}
	return s.legacyDueLocked(nonce, headertime.KindRefused, legacyRefusalWall(sendTime, rec.StartedAt), cfg.RefusalTimeout, rec, now)
}

func legacyRefusalWall(sendTime time.Time, startedAt int64) time.Time {
	if !sendTime.IsZero() {
		return sendTime
	}
	if startedAt > 0 {
		return time.Unix(startedAt, 0)
	}
	return time.Time{}
}

func (s *Session) legacyDueLocked(nonce uint64, kind string, wall time.Time, timeoutSeconds int64, rec types.InferenceRecord, now time.Time) (string, time.Time, legacyShadowSnap) {
	deadline, kind, armed := headertime.Due(headertime.ClockDueInput{
		Reason:   kind,
		Now:      now,
		Wall:     wall,
		Interval: timeoutInterval(timeoutSeconds),
		Extra:    TimeoutBuffer,
		Caller:   headertime.CallerGateway,
	})
	if !armed {
		return kind, now.Add(headertime.FeedPoll), legacyShadowSnap{}
	}
	return kind, deadline, s.legacyShadowSnapLocked(nonce, kind, wall, wall.Unix() <= 0, timeoutSeconds, rec)
}

func (s *Session) refusalDeadlineFor(nonce uint64, sendTime time.Time, rec types.InferenceRecord) time.Time {
	if s.sm.Config().HeightsyncTimeoutClock {
		s.mu.Lock()
		defer s.mu.Unlock()
		return s.refusalDeadlineLocked(nonce, sendTime, rec, s.sm.Config().RefusalTimeout)
	}
	now := time.Now()
	deadline, _, armed := headertime.Due(headertime.ClockDueInput{
		Reason:   headertime.KindRefused,
		Now:      now,
		Wall:     legacyRefusalWall(sendTime, rec.StartedAt),
		Interval: timeoutInterval(s.sm.Config().RefusalTimeout),
		Extra:    TimeoutBuffer,
		Caller:   headertime.CallerGateway,
	})
	if !armed {
		return now.Add(headertime.FeedPoll)
	}
	return deadline
}

func (s *Session) OpenVoteDeadline(nonce uint64, kind types.TimeoutReason) (deadline time.Time, open bool) {
	rec, tracked := s.sm.GetInference(nonce)
	if !tracked || rec.Status != types.StatusPending && rec.Status != types.StatusStarted {
		return time.Time{}, false
	}
	if kind == types.TimeoutReason_TIMEOUT_REASON_REFUSED {
		if rec.Status != types.StatusPending {
			return time.Time{}, false
		}
		return s.refusalDeadlineFor(nonce, time.Time{}, rec), true
	}
	_, deadline = s.TimeoutDeadline(nonce, time.Time{})
	return deadline, true
}

type clockMismatchKey struct {
	nonce uint64
	kind  string
}

type legacyShadowSnap struct {
	compare        bool
	nonce          uint64
	kind           string
	anchor         time.Time
	timeoutSeconds int64
	height         uint64
	hash           []byte
	carriedMs      int64
	store          headerAtHeight
}

func (s *Session) legacyShadowSnapLocked(nonce uint64, kind string, anchor time.Time, anchorMissing bool, timeoutSeconds int64, rec types.InferenceRecord) legacyShadowSnap {
	if anchorMissing || s.clockMismatchSeenLocked(nonce, kind) {
		return legacyShadowSnap{}
	}
	snap := legacyShadowSnap{
		compare:        true,
		nonce:          nonce,
		kind:           kind,
		anchor:         anchor,
		timeoutSeconds: timeoutSeconds,
	}
	if kind == "execution" {
		snap.height = rec.ConfirmedAtHeight
		snap.hash = append([]byte(nil), rec.ConfirmedAtBlockHash...)
		snap.carriedMs = rec.ConfirmedAtTimeMs
	} else {
		snap.height = rec.StartedAtHeight
		snap.hash = append([]byte(nil), rec.StartedAtBlockHash...)
	}
	if snap.carriedMs <= 0 {
		snap.store = s.headerStore()
	}
	return snap
}

// See devshard/docs/user-timeouts.md, "Shadow comparison".
func (s *Session) observeLegacyClockShadow(snap legacyShadowSnap) {
	if !snap.compare {
		return
	}
	now := time.Now()
	d := legacyTimeoutDuration(snap.timeoutSeconds)
	wallDeadline := snap.anchor.Add(d)
	if now.Before(wallDeadline) {
		return
	}
	stampMs, missing := legacyShadowStamp(snap)
	shadow := headertime.CompareLegacyShadow(now, snap.anchor, wallDeadline, stampMs, missing)
	s.mu.Lock()
	defer s.mu.Unlock()
	if !shadow.Mismatch {
		if !s.claimClockMismatchLocked(snap.nonce, snap.kind) {
			return
		}
		if shadow.Cause == "stamp_missing" {
			recordTimeoutClockMismatch("gateway", snap.kind, s.escrowID, snap.nonce, headertime.DueEval{
				Active:    headertime.DueSide{Due: true, Wall: true},
				Shadow:    headertime.DueSide{Due: false},
				HasShadow: true,
				Cause:     shadow.Cause,
			}, snap.anchor.Unix(), stampMs, snap.height)
		}
		return
	}
	s.noteTimeoutClockEvalLocked(snap.nonce, snap.kind, snap.anchor.Unix(), stampMs, snap.height, headertime.DueEval{
		Active:    headertime.DueSide{Due: true, Wall: true},
		Shadow:    headertime.DueSide{Due: shadow.StampDue},
		HasShadow: true,
		Mismatch:  true,
		Cause:     shadow.Cause,
	})
}

func legacyShadowStamp(snap legacyShadowSnap) (stampMs int64, missing bool) {
	if snap.carriedMs > 0 {
		return snap.carriedMs, false
	}
	ms, ok := stampHeightTime(snap.store, snap.height, snap.hash)
	return ms, !ok
}

func (s *Session) refusalDeadlineLocked(nonce uint64, sendTime time.Time, rec types.InferenceRecord, refusalTimeoutSeconds int64) time.Time {
	interval := timeoutInterval(refusalTimeoutSeconds)
	now := time.Now()
	wallUnix := int64(0)
	if !sendTime.IsZero() {
		wallUnix = sendTime.Unix()
	} else if rec.StartedAt > 0 {
		wallUnix = rec.StartedAt
	}
	startMs, ok := s.startedHeightTimeLocked(rec)
	deadline, _, _ := headertime.Due(headertime.ClockDueInput{
		HeightsyncTimeoutClock: true,
		Reason:                 headertime.KindRefused,
		Now:                    now,
		WallAnchor:             wallUnix,
		StampTimeMs:            startMs,
		StampMissing:           !ok,
		StampHeight:            rec.StartedAtHeight,
		Interval:               interval,
		Caller:                 headertime.CallerGateway,
	})
	return deadline
}

// See devshard/docs/user-timeouts.md, "Header mode".
func (s *Session) executionDeadlineLocked(nonce uint64, rec types.InferenceRecord, outcome *nonceOutcome, now time.Time) time.Time {
	interval := timeoutInterval(s.sm.Config().ExecutionTimeout)
	confirmedMs, ok := s.confirmedHeightTimeLocked(rec)
	if rec.ConfirmedAtTimeMs > 0 {
		s.warnConfirmTimeAgainstMapLocked(nonce, rec, outcome, confirmedMs, ok)
		confirmedMs = rec.ConfirmedAtTimeMs
		ok = true
	}
	wallUnix := rec.ConfirmedAt
	if wallUnix <= 0 && outcome != nil {
		wallUnix = outcome.confirmedAt
	}
	deadline, _, _ := headertime.Due(headertime.ClockDueInput{
		HeightsyncTimeoutClock: true,
		Reason:                 headertime.KindExecution,
		Now:                    now,
		WallAnchor:             wallUnix,
		StampTimeMs:            confirmedMs,
		StampMissing:           !ok,
		StampHeight:            rec.ConfirmedAtHeight,
		Interval:               interval,
		Caller:                 headertime.CallerGateway,
	})
	if ok {
		return deadline
	}
	confirmedAt := int64(0)
	if outcome != nil {
		confirmedAt = outcome.confirmedAt
	}
	if confirmedAt <= 0 {
		confirmedAt = wallUnix
	}
	if outcome != nil && confirmedWallPast(confirmedAt, interval, now) && !outcome.feedBehindLogged {
		outcome.feedBehindLogged = true
		logging.Stage(context.Background(), "timeout_block_feed_behind",
			"escrow", s.escrowID,
			"nonce", nonce,
			"reason", "execution",
			"detail", "gateway block feed is behind the chain",
		)
	}
	wake := headertime.FeedPoll
	if confirmedAt > 0 && !confirmedWallPast(confirmedAt, interval, now) {
		until := time.Until(time.Unix(confirmedAt, 0).Add(interval))
		if until > wake {
			wake = until
		}
	}
	if wake <= 0 {
		wake = headertime.FeedPoll
	}
	return now.Add(wake)
}

func (s *Session) noteTimeoutClockEvalLocked(nonce uint64, kind string, wallUnix, stampMs int64, height uint64, eval headertime.DueEval) {
	if !eval.HasShadow || !eval.Mismatch {
		return
	}
	if !s.claimClockMismatchLocked(nonce, kind) {
		return
	}
	recordTimeoutClockMismatch("gateway", kind, s.escrowID, nonce, eval, wallUnix, stampMs, height)
}

func (s *Session) clockMismatchSeenLocked(nonce uint64, kind string) bool {
	if s.clockMismatchOnce == nil {
		return false
	}
	_, seen := s.clockMismatchOnce[clockMismatchKey{nonce: nonce, kind: kind}]
	return seen
}

func (s *Session) claimClockMismatchLocked(nonce uint64, kind string) bool {
	if s.clockMismatchOnce == nil {
		s.clockMismatchOnce = make(map[clockMismatchKey]struct{})
	}
	key := clockMismatchKey{nonce: nonce, kind: kind}
	if _, seen := s.clockMismatchOnce[key]; seen {
		return false
	}
	s.clockMismatchOnce[key] = struct{}{}
	return true
}

type headerAtHeight interface {
	StoredAt(height uint64) (headertime.Record, bool)
}

func (s *Session) floorStampCandidateLocked(nonce, height uint64) int64 {
	if s.sm == nil || height == 0 {
		return 0
	}
	p, ok := s.sm.HeightSyncFloorPointAsOf(nonce)
	if !ok || p.Height != height || p.TimeMs <= 0 {
		return 0
	}
	return p.TimeMs
}

func (s *Session) resolveStampTimeLocked(height uint64, hash []byte, candidate int64) (int64, error) {
	var src heightsync.StoredStampTime
	if s.sm != nil {
		src, _ = s.sm.HeaderTimes().(heightsync.StoredStampTime)
	}
	return heightsync.ResolveObservedTimeMs(src, height, hash, candidate)
}

func (s *Session) warnConfirmTimeAgainstMapLocked(nonce uint64, rec types.InferenceRecord, outcome *nonceOutcome, mapMs int64, found bool) {
	if !found || mapMs == rec.ConfirmedAtTimeMs {
		return
	}
	if outcome != nil && outcome.confirmTimeMismatchLogged {
		return
	}
	if outcome != nil {
		outcome.confirmTimeMismatchLogged = true
	}
	logging.Warn("claimed confirm time disagrees with the header map; a later dispute rolls back a timeout decided on this time",
		"subsystem", "user",
		"escrow", s.escrowID,
		"nonce", nonce,
		"height", rec.ConfirmedAtHeight,
		"carried_time_ms", rec.ConfirmedAtTimeMs,
		"map_time_ms", mapMs,
	)
}

func (s *Session) confirmedHeightTimeLocked(rec types.InferenceRecord) (int64, bool) {
	return s.stampHeightTimeLocked(rec.ConfirmedAtHeight, rec.ConfirmedAtBlockHash)
}

func (s *Session) startedHeightTimeLocked(rec types.InferenceRecord) (int64, bool) {
	return s.stampHeightTimeLocked(rec.StartedAtHeight, rec.StartedAtBlockHash)
}

func (s *Session) headerStore() headerAtHeight {
	if s == nil || s.sm == nil {
		return nil
	}
	store, ok := s.sm.HeaderTimes().(headerAtHeight)
	if !ok {
		return nil
	}
	return store
}

func (s *Session) stampHeightTimeLocked(height uint64, hash []byte) (int64, bool) {
	return stampHeightTime(s.headerStore(), height, hash)
}

func stampHeightTime(store headerAtHeight, height uint64, hash []byte) (int64, bool) {
	if height == 0 || store == nil {
		return 0, false
	}
	row, ok := store.StoredAt(height)
	if !ok || row.TimeMs <= 0 {
		return 0, false
	}
	if len(hash) > 0 && len(row.Hash) > 0 && !bytes.Equal(row.Hash, hash) {
		return 0, false
	}
	return row.TimeMs, true
}

func confirmedWallPast(confirmedAt int64, interval time.Duration, now time.Time) bool {
	if confirmedAt <= 0 {
		return false
	}
	return now.After(time.Unix(confirmedAt, 0).Add(interval))
}

func legacyTimeoutDuration(timeoutSeconds int64) time.Duration {
	d := timeoutInterval(timeoutSeconds)
	if TimeoutBuffer > 0 && d <= time.Duration(math.MaxInt64)-TimeoutBuffer {
		d += TimeoutBuffer
	}
	return d
}

func timeoutInterval(seconds int64) time.Duration {
	if seconds <= 0 {
		return 0
	}
	maxSeconds := int64(math.MaxInt64 / int64(time.Second))
	if seconds > maxSeconds {
		return time.Duration(math.MaxInt64)
	}
	return time.Duration(seconds) * time.Second
}

func refusalPast(now, deadline time.Time) bool {
	return now.After(deadline)
}

func deadlineNotReached(_ string, deadline time.Time) bool {
	return time.Now().Before(deadline)
}

// See devshard/docs/user-timeouts.md, "Unarmed timeouts".
func (s *Session) timeoutUnarmed(nonce uint64) bool {
	rec, ok := s.sm.GetInference(nonce)
	if !ok {
		return false
	}
	header := s.sm.Config().HeightsyncTimeoutClock
	switch rec.Status {
	case types.StatusPending:
		if header {
			return rec.StartedAtHeight == 0 && rec.StartedAtTimeMs <= 0
		}
		return rec.StartedAt <= 0
	case types.StatusStarted:
		if header {
			return rec.ConfirmedAtHeight == 0 && rec.ConfirmedAtTimeMs <= 0
		}
		return rec.ConfirmedAt <= 0
	default:
		return false
	}
}

func (s *Session) HandleErrorMiss(ctx context.Context, nonce uint64, finishTx, responsePayload []byte) (TimeoutResult, error) {
	s.pinPendingFinish(nonce)
	defer s.unpinPendingFinish(nonce)

	s.mu.Lock()
	hostIdx := int(nonce % uint64(len(s.group)))
	hostID := s.HostLabel(hostIdx)
	s.mu.Unlock()

	result := TimeoutResult{Reason: "error"}
	logFields := func(extra ...any) []any {
		base := []any{"escrow", s.escrowID, "nonce", nonce, "host", hostID}
		return append(base, extra...)
	}

	if _, rec, ok := s.sm.SnapshotWithInference(nonce); !ok {
		return result, fmt.Errorf("error miss inference %d not found", nonce)
	} else if rec.Status == types.StatusPending {
		if err := s.SendPendingDiff(ctx); err != nil {
			return result, fmt.Errorf("publish receipt before error miss: %w", err)
		}
	}

	logging.Stage(ctx, "timeout_started", logFields("reason", result.Reason)...)

	verifiers := s.TimeoutVerifiers()
	votes, _, rejectCauses, err := s.CollectErrorMissVotes(ctx, nonce, verifiers, nil, host.TimeoutArtifacts{
		FinishTx:        finishTx,
		ResponsePayload: responsePayload,
	})
	if err != nil {
		return result, fmt.Errorf("collect error-miss votes: %w", err)
	}
	result.Votes = len(votes)
	result.VerifyRejects = rejectCauses
	if len(responsePayload) > 0 {
		sum := sha256.Sum256(responsePayload)
		result.ResponseHash = sum[:]
	}

	if !s.HasSufficientErrorMissVotes(votes) {
		logging.Stage(ctx, "timeout_insufficient_votes", logFields("reason", result.Reason)...)
		return result, fmt.Errorf("inference %d timed out but insufficient votes", nonce)
	}

	_, sendErr := s.sendPendingDiff(ctx, []*types.DevshardTx{errorMissTx(nonce, votes)}, []uint64{nonce})
	rec, ok := s.sm.Inference(nonce)
	if !ok || rec.Status != types.StatusTimedOut {
		logging.Stage(ctx, "timeout_not_applied", logFields("reason", result.Reason)...)
		return result, fmt.Errorf("inference %d error timeout not applied", nonce)
	}
	if sendErr != nil {
		logging.Stage(ctx, "timeout_diff_send_failed", logFields("reason", result.Reason, "error", sendErr)...)
		return result, fmt.Errorf("send error-miss diff: %w", sendErr)
	}
	s.mu.Lock()
	if o, ok := s.nonceStates[nonce]; ok {
		o.finished = false
	}
	s.mu.Unlock()
	result.Accepted = true
	logging.Stage(ctx, "timeout_completed", logFields("reason", result.Reason)...)
	return result, fmt.Errorf("inference %d timed out: error: %w", nonce, ErrInferenceMissed)
}

func (s *Session) inferenceConfirmed(nonce uint64, sendTime time.Time) bool {
	reason, _ := s.timeoutDeadline(nonce, sendTime, false)
	return reason != "refused"
}

func (s *Session) sleepRefusal(ctx context.Context, nonce uint64, sendTime time.Time, deadline time.Time, heartbeat func(), done ...func() bool) bool {
	var nextHeartbeat time.Time
	if heartbeat != nil && TimeoutHeartbeatInterval > 0 {
		nextHeartbeat = time.Now().Add(TimeoutHeartbeatInterval)
	}
	var closed func() bool
	if len(done) > 0 {
		closed = done[0]
	}
	for {
		if err := ctx.Err(); err != nil {
			return false
		}
		if closed != nil && closed() {
			return false
		}
		if s.inferenceConfirmed(nonce, sendTime) {
			return false
		}
		now := time.Now()
		if !now.Before(deadline) {
			return !s.inferenceConfirmed(nonce, sendTime)
		}

		s.mu.Lock()
		notify := s.confirmWait
		s.mu.Unlock()
		if s.inferenceConfirmed(nonce, sendTime) {
			return false
		}

		wake := deadline
		if !nextHeartbeat.IsZero() && nextHeartbeat.Before(wake) {
			wake = nextHeartbeat
		}
		if poll := time.Now().Add(timeoutClosePollInterval); closed != nil && timeoutClosePollInterval > 0 && poll.Before(wake) {
			wake = poll
		}
		timer := time.NewTimer(time.Until(wake))
		select {
		case <-ctx.Done():
			timer.Stop()
			return false
		case <-notify:
			timer.Stop()
		case <-timer.C:
			if heartbeat != nil && !nextHeartbeat.IsZero() && !time.Now().Before(nextHeartbeat) {
				heartbeat()
				nextHeartbeat = time.Now().Add(TimeoutHeartbeatInterval)
			}
		}
	}
}

var TimeoutHeartbeatInterval = 10 * time.Minute

var timeoutClosePollInterval = 5 * time.Second

func sleepUntilDeadlineWithHeartbeat(ctx context.Context, deadline time.Time, heartbeat func(), done func() bool) bool {
	d := time.Until(deadline)
	if d <= 0 {
		return true
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	var heartbeatC <-chan time.Time
	if heartbeat != nil && TimeoutHeartbeatInterval > 0 {
		ticker := time.NewTicker(TimeoutHeartbeatInterval)
		defer ticker.Stop()
		heartbeatC = ticker.C
	}
	var doneC <-chan time.Time
	if done != nil && timeoutClosePollInterval > 0 {
		if done() {
			return true
		}
		ticker := time.NewTicker(timeoutClosePollInterval)
		defer ticker.Stop()
		doneC = ticker.C
	}
	for {
		select {
		case <-timer.C:
			return true
		case <-heartbeatC:
			heartbeat()
		case <-doneC:
			if done() {
				return true
			}
		case <-ctx.Done():
			return false
		}
	}
}

func shortAddress(addr string) string {
	if len(addr) <= 8 {
		return addr
	}
	return addr[len(addr)-8:]
}

func (s *Session) Close() error {
	s.floorGateMu.Lock()
	cancel := s.headerWatchCancel
	s.headerWatchCancel = nil
	s.floorGateMu.Unlock()
	if cancel != nil {
		cancel()
	}
	s.StopHeartbeatLoop()
	s.stopHeightSeedLoop()
	s.stopHeightSyncFlush()
	s.stopQuietSettle()
	s.stopLaggingSync()
	s.stopSendCatchUps()
	closeHostClients(s.clients)
	s.mu.Lock()
	s.closeTimeoutLaneLocked()
	writer := s.signatureWriter
	s.mu.Unlock()
	if writer != nil {
		writer.flush()
	}
	if s.store != nil {
		return s.store.Close()
	}
	return nil
}

func closeHostClients(clients []HostClient) {
	for _, c := range clients {
		if closer, ok := c.(interface{ Close() }); ok {
			closer.Close()
		}
	}
}

type TimeoutVerifier interface {
	VerifyTimeout(ctx context.Context, inferenceID uint64, reason types.TimeoutReason, payload *host.InferencePayload, diffs []types.Diff, artifacts host.TimeoutArtifacts) (accept bool, sig []byte, voterSlot uint32, mempool []*types.DevshardTx, rejectCause string, err error)
	VerifyErrorMiss(ctx context.Context, inferenceID uint64, diffs []types.Diff, artifacts host.TimeoutArtifacts) (accept bool, sig []byte, voterSlot uint32, mempool []*types.DevshardTx, rejectCause string, err error)
}

func timeoutReasonLogLabel(reason types.TimeoutReason) string {
	switch reason {
	case types.TimeoutReason_TIMEOUT_REASON_EXECUTION:
		return "execution"
	case types.TimeoutReason_TIMEOUT_REASON_REFUSED:
		return "refused"
	default:
		return "unknown"
	}
}

func isVoteRPCTimeout(err error) bool {
	if err == nil || errors.Is(err, errVerifierQueueExpired) || errors.Is(err, errVoteNotSent) {
		return false
	}
	return errors.Is(err, context.DeadlineExceeded)
}

func logVoteRPC(ctx context.Context, logFields func(string, ...any) []any, verifierAddr string, err error, accept bool, elapsed time.Duration) {
	timedOut := isVoteRPCTimeout(err)
	if timedOut {
		logging.Stage(ctx, "timeout_vote_rpc_timeout",
			logFields(verifierAddr, "elapsed_ms", elapsed.Milliseconds(), "error", err)...,
		)
	}
	if elapsed <= VerifyTimeoutSlowLog {
		return
	}
	outcome := "accept"
	switch {
	case timedOut:
		outcome = "timeout"
	case err != nil:
		outcome = "error"
	case !accept:
		outcome = "reject"
	}
	logging.Stage(ctx, "timeout_vote_slow",
		logFields(verifierAddr, "elapsed_ms", elapsed.Milliseconds(), "outcome", outcome)...,
	)
}

// See devshard/docs/user-timeouts.md, "Collecting votes".
func (s *Session) CollectTimeoutVotes(
	ctx context.Context,
	inferenceID uint64,
	reason types.TimeoutReason,
	payload *host.InferencePayload,
	verifiers map[int]TimeoutVerifier,
	diffs []types.Diff,
	artifacts ...host.TimeoutArtifacts,
) ([]*types.TimeoutVote, []*types.DevshardTx, []string, error) {
	votes, recovery, rejectCauses, _, err := s.collectTimeoutVotes(ctx, inferenceID, reason, payload, verifiers, diffs, artifacts...)
	return votes, recovery, rejectCauses, err
}

func (s *Session) collectTimeoutVotes(
	ctx context.Context,
	inferenceID uint64,
	reason types.TimeoutReason,
	payload *host.InferencePayload,
	verifiers map[int]TimeoutVerifier,
	diffs []types.Diff,
	artifacts ...host.TimeoutArtifacts,
) ([]*types.TimeoutVote, []*types.DevshardTx, []string, string, error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	if reason == types.TimeoutReason_TIMEOUT_REASON_EXECUTION {
		payload = nil
	}

	executorIdx := int(inferenceID % uint64(len(s.group)))
	executorAddr := s.group[executorIdx].ValidatorAddress

	type addrVerifier struct {
		idx          int
		verifier     TimeoutVerifier
		verifierAddr string
	}
	seen := make(map[string]bool)
	seen[executorAddr] = true
	var deduped []addrVerifier
	for idx, v := range verifiers {
		addr := s.group[idx].ValidatorAddress
		if seen[addr] {
			continue
		}
		seen[addr] = true
		deduped = append(deduped, addrVerifier{idx: idx, verifier: v, verifierAddr: addr})
	}

	type voteResult struct {
		vote         *types.TimeoutVote
		err          error
		verifierIdx  int
		verifierAddr string
		mempool      []*types.DevshardTx
		rejectCause  string
	}

	logFields := func(hostAddr string, extra ...any) []any {
		base := []any{
			"escrow", s.escrowID,
			"nonce", inferenceID,
			"reason", timeoutReasonLogLabel(reason),
		}
		if hostAddr != "" {
			base = append(base, "host", shortAddress(hostAddr))
		}
		return append(base, extra...)
	}

	results := make(chan voteResult, len(deduped))
	for _, av := range deduped {
		logging.Stage(ctx, "timeout_vote_requested", logFields(av.verifierAddr)...)
		go func(av addrVerifier) {
			queueStart := time.Now()
			waitCtx, waitCancel := context.WithTimeout(ctx, VerifierQueueWaitTimeout)
			err := s.verifierQueue.acquire(waitCtx, av.verifierAddr)
			waitCancel()
			if err != nil {
				inflight, waiters := s.verifierQueue.snapshot(av.verifierAddr)
				logging.Stage(ctx, "timeout_vote_queue_expired",
					logFields(av.verifierAddr,
						"wait_ms", time.Since(queueStart).Milliseconds(),
						"wait_timeout_ms", VerifierQueueWaitTimeout.Milliseconds(),
						"error", err,
						"inflight", len(inflight),
						"waiters", waiters,
						"inflight_snapshot", formatInflightSnapshot(inflight, time.Now()),
					)...,
				)
				results <- voteResult{err: fmt.Errorf("%w: %w", errVerifierQueueExpired, err), verifierIdx: av.idx, verifierAddr: av.verifierAddr}
				return
			}
			waitMs := time.Since(queueStart).Milliseconds()
			if waitMs > 0 {
				logging.Stage(ctx, "timeout_vote_dequeued",
					logFields(av.verifierAddr, "wait_ms", waitMs)...,
				)
			}
			defer s.verifierQueue.release(av.verifierAddr)

			if err := ctx.Err(); err != nil {
				results <- voteResult{err: fmt.Errorf("%w: %w", errVoteNotSent, err), verifierIdx: av.idx, verifierAddr: av.verifierAddr}
				return
			}

			verifierCatchUp, err := s.catchUpDiffsForVerifier(ctx, av.idx)
			if err != nil {
				results <- voteResult{err: fmt.Errorf("catch up verifier: %w", err), verifierIdx: av.idx, verifierAddr: av.verifierAddr}
				return
			}
			catchUp := mergeTimeoutCatchUpDiffs(verifierCatchUp, diffs)
			arts := firstTimeoutArtifacts(artifacts)

			rec := inflightVerify{
				Escrow: s.escrowID,
				Nonce:  inferenceID,
				Reason: timeoutReasonLogLabel(reason),
				SentAt: time.Now(),
			}
			if id, ok := logging.RequestID(ctx); ok {
				rec.RequestID = id
			}
			s.verifierQueue.beginInflight(av.verifierAddr, rec)
			defer s.verifierQueue.endInflight(av.verifierAddr, rec)

			logging.Stage(ctx, "timeout_vote_sent",
				logFields(av.verifierAddr, "sent_at_ms", rec.SentAt.UnixMilli())...,
			)
			accept, sig, voterSlot, mempool, rejectCause, err := av.verifier.VerifyTimeout(ctx, inferenceID, reason, payload, catchUp, arts)
			if transport.IsTransientWriteError(err) && ctx.Err() == nil {
				logging.Debug("retrying a vote the peer never answered", "subsystem", "session",
					"inference_id", inferenceID, "verifier", av.verifierAddr, "error", err)
				accept, sig, voterSlot, mempool, rejectCause, err = av.verifier.VerifyTimeout(ctx, inferenceID, reason, payload, catchUp, arts)
			}
			logVoteRPC(ctx, logFields, av.verifierAddr, err, accept, time.Since(rec.SentAt))
			if err != nil {
				results <- voteResult{err: err, verifierIdx: av.idx, verifierAddr: av.verifierAddr}
				return
			}
			if !accept {
				results <- voteResult{verifierIdx: av.idx, verifierAddr: av.verifierAddr, mempool: mempool, rejectCause: rejectCause}
				return
			}
			results <- voteResult{vote: &types.TimeoutVote{
				VoterSlot: voterSlot,
				Accept:    true,
				Signature: sig,
			}, verifierIdx: av.idx, verifierAddr: av.verifierAddr}
		}(addrVerifier{
			idx:          av.idx,
			verifier:     av.verifier,
			verifierAddr: av.verifierAddr,
		})
	}

	var votes []*types.TimeoutVote
	var recovery []*types.DevshardTx
	var rejectCauses []string
	seenRecovery := make(map[string]struct{})
	expected := len(deduped)

	voteThreshold := s.sm.VoteThreshold()
	var accWeight uint32
	var errors, rejects, invalid int
	errorClasses := make(map[string]int)
	for i := 0; i < expected; i++ {
		res := <-results
		if res.err != nil {
			errors++
			errorClasses[classifyVoteError(res.err)]++
			logging.Stage(ctx, "timeout_vote_result",
				logFields(
					res.verifierAddr,
					"outcome", "error",
					"running_weight", accWeight,
					"threshold", voteThreshold,
					"error", res.err,
				)...,
			)
			logging.Debug("timeout vote error",
				"subsystem", "session", "inference_id", inferenceID, "error", res.err)
			s.forgetHostState(res.verifierIdx, res.err)
			continue
		}
		if res.vote != nil {
			if vErr := s.verifyTimeoutVote(inferenceID, reason, res.vote, res.verifierAddr); vErr != nil {
				invalid++
				logging.Stage(ctx, "timeout_vote_result",
					logFields(
						res.verifierAddr,
						"outcome", "invalid",
						"voter_slot", res.vote.VoterSlot,
						"running_weight", accWeight,
						"threshold", voteThreshold,
						"error", vErr,
					)...,
				)
				logging.Warn("rejected unverified timeout vote",
					"subsystem", "session", "escrow_id", s.escrowID,
					"inference_id", inferenceID, "responder", res.verifierAddr,
					"voter_slot", res.vote.VoterSlot, "error", vErr)
				continue
			}
			votes = append(votes, res.vote)
			voterAddr := s.sm.SlotAddress(res.vote.VoterSlot)
			weight := s.sm.AddressSlotCount(voterAddr)
			accWeight += weight
			logging.Stage(ctx, "timeout_vote_result",
				logFields(
					res.verifierAddr,
					"outcome", "accept",
					"voter_slot", res.vote.VoterSlot,
					"voter", shortAddress(voterAddr),
					"weight", weight,
					"running_weight", accWeight,
					"threshold", voteThreshold,
				)...,
			)
		} else {
			rejects++
			if res.rejectCause != "" {
				rejectCauses = append(rejectCauses, res.rejectCause)
			}
			for _, tx := range host.RecoveryTxsFor(res.mempool, inferenceID) {
				key := hostRecoveryDedupKey(tx)
				if key == "" {
					continue
				}
				if _, dup := seenRecovery[key]; dup {
					continue
				}
				seenRecovery[key] = struct{}{}
				recovery = append(recovery, tx)
			}
			logging.Stage(ctx, "timeout_vote_result",
				logFields(
					res.verifierAddr,
					"outcome", "reject",
					"reject_cause", res.rejectCause,
					"running_weight", accWeight,
					"threshold", voteThreshold,
				)...,
			)
		}
		if accWeight > voteThreshold {
			break
		}
	}
	tallyFields := []any{
		"accept", len(votes),
		"weight", accWeight,
		"reject", rejects,
		"invalid", invalid,
		"errors", errors,
		"threshold", voteThreshold,
		"verifiers", expected,
		"sufficient", accWeight > voteThreshold,
	}
	if classes := formatErrorClasses(errorClasses); classes != "" {
		tallyFields = append(tallyFields, "error_classes", classes)
	}
	logging.Stage(ctx, "timeout_vote_tally",
		logFields("", tallyFields...)...,
	)
	logging.Debug("timeout vote collection",
		"subsystem", "session", "inference_id", inferenceID,
		"accept", len(votes), "weight", accWeight,
		"reject", rejects, "invalid", invalid, "errors", errors,
		"threshold", voteThreshold, "verifiers", expected)

	return votes, recovery, rejectCauses, dominantVoteError(errorClasses), nil
}

func (s *Session) CollectErrorMissVotes(
	ctx context.Context,
	inferenceID uint64,
	verifiers map[int]TimeoutVerifier,
	diffs []types.Diff,
	artifacts host.TimeoutArtifacts,
) ([]*types.ErrorMissVote, []*types.DevshardTx, []string, error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	executorIdx := int(inferenceID % uint64(len(s.group)))
	executorAddr := s.group[executorIdx].ValidatorAddress

	type addrVerifier struct {
		idx          int
		verifier     TimeoutVerifier
		verifierAddr string
	}
	seen := make(map[string]bool)
	seen[executorAddr] = true
	var deduped []addrVerifier
	for idx, v := range verifiers {
		addr := s.group[idx].ValidatorAddress
		if seen[addr] {
			continue
		}
		seen[addr] = true
		deduped = append(deduped, addrVerifier{idx: idx, verifier: v, verifierAddr: addr})
	}

	type voteResult struct {
		vote         *types.ErrorMissVote
		err          error
		verifierIdx  int
		verifierAddr string
		mempool      []*types.DevshardTx
		rejectCause  string
	}

	logFields := func(hostAddr string, extra ...any) []any {
		base := []any{"escrow", s.escrowID, "nonce", inferenceID, "reason", "error"}
		if hostAddr != "" {
			base = append(base, "host", shortAddress(hostAddr))
		}
		return append(base, extra...)
	}

	results := make(chan voteResult, len(deduped))
	for _, av := range deduped {
		logging.Stage(ctx, "timeout_vote_requested", logFields(av.verifierAddr)...)
		go func(av addrVerifier) {
			queueStart := time.Now()
			waitCtx, waitCancel := context.WithTimeout(ctx, VerifierQueueWaitTimeout)
			err := s.verifierQueue.acquire(waitCtx, av.verifierAddr)
			waitCancel()
			if err != nil {
				results <- voteResult{err: err, verifierIdx: av.idx, verifierAddr: av.verifierAddr}
				return
			}
			waitMs := time.Since(queueStart).Milliseconds()
			if waitMs > 0 {
				logging.Stage(ctx, "timeout_vote_dequeued", logFields(av.verifierAddr, "wait_ms", waitMs)...)
			}
			defer s.verifierQueue.release(av.verifierAddr)
			if err := ctx.Err(); err != nil {
				results <- voteResult{err: err, verifierIdx: av.idx, verifierAddr: av.verifierAddr}
				return
			}
			verifierCatchUp, err := s.catchUpDiffsForVerifier(ctx, av.idx)
			if err != nil {
				results <- voteResult{err: fmt.Errorf("catch up verifier: %w", err), verifierIdx: av.idx, verifierAddr: av.verifierAddr}
				return
			}
			accept, sig, voterSlot, mempool, rejectCause, err := av.verifier.VerifyErrorMiss(ctx, inferenceID, mergeTimeoutCatchUpDiffs(verifierCatchUp, diffs), artifacts)
			if err != nil {
				results <- voteResult{err: err, verifierIdx: av.idx, verifierAddr: av.verifierAddr}
				return
			}
			if !accept {
				results <- voteResult{verifierIdx: av.idx, verifierAddr: av.verifierAddr, mempool: mempool, rejectCause: rejectCause}
				return
			}
			results <- voteResult{vote: &types.ErrorMissVote{
				VoterSlot: voterSlot,
				Accept:    true,
				Signature: sig,
			}, verifierIdx: av.idx, verifierAddr: av.verifierAddr}
		}(av)
	}

	var votes []*types.ErrorMissVote
	var recovery []*types.DevshardTx
	var rejectCauses []string
	seenRecovery := make(map[string]struct{})
	expected := len(deduped)
	voteThreshold := s.sm.VoteThreshold()
	responseHash := s.errorMissResponseHash(inferenceID, artifacts.FinishTx)
	var accWeight uint32
	var errors, rejects, invalid int
	for i := 0; i < expected; i++ {
		res := <-results
		if res.err != nil {
			errors++
			logging.Stage(ctx, "timeout_vote_result", logFields(res.verifierAddr, "accept", false, "error", res.err)...)
			continue
		}
		if res.vote == nil {
			rejects++
			if res.rejectCause != "" {
				rejectCauses = append(rejectCauses, res.rejectCause)
			}
			logging.Stage(ctx, "timeout_vote_result", logFields(res.verifierAddr, "accept", false, "reject_cause", res.rejectCause)...)
			for _, tx := range host.RecoveryTxsFor(res.mempool, inferenceID) {
				key := hostRecoveryDedupKey(tx)
				if key == "" {
					continue
				}
				if _, ok := seenRecovery[key]; ok {
					continue
				}
				seenRecovery[key] = struct{}{}
				recovery = append(recovery, tx)
			}
			continue
		}
		if vErr := s.verifyErrorMissVote(inferenceID, responseHash, res.vote, res.verifierAddr); vErr != nil {
			invalid++
			logging.Warn("rejected unverified error-miss vote",
				"subsystem", "session", "escrow_id", s.escrowID,
				"inference_id", inferenceID, "responder", res.verifierAddr,
				"voter_slot", res.vote.VoterSlot, "error", vErr)
			continue
		}
		votes = append(votes, res.vote)
		addr := s.sm.SlotAddress(res.vote.VoterSlot)
		accWeight += s.sm.AddressSlotCount(addr)
		logging.Stage(ctx, "timeout_vote_result", logFields(res.verifierAddr, "accept", true)...)
		if accWeight > voteThreshold {
			cancel()
		}
	}

	logging.Stage(ctx, "timeout_votes_collected",
		logFields("", "accept", len(votes), "weight", accWeight, "reject", rejects, "invalid", invalid, "errors", errors, "threshold", voteThreshold, "verifiers", expected, "sufficient", accWeight > voteThreshold)...,
	)
	return votes, recovery, rejectCauses, nil
}

func firstTimeoutArtifacts(artifacts []host.TimeoutArtifacts) host.TimeoutArtifacts {
	if len(artifacts) == 0 {
		return host.TimeoutArtifacts{}
	}
	return artifacts[0]
}

func (s *Session) catchUpDiffsForVerifier(ctx context.Context, hostIdx int) ([]types.Diff, error) {
	s.mu.Lock()
	target := s.nonce
	s.mu.Unlock()
	return s.catchUpForSend(ctx, hostIdx, target)
}

func mergeTimeoutCatchUpDiffs(catchUp, extra []types.Diff) []types.Diff {
	if len(extra) == 0 {
		return catchUp
	}
	if len(catchUp) == 0 {
		return extra
	}
	seen := make(map[uint64]struct{}, len(catchUp))
	for _, d := range catchUp {
		seen[d.Nonce] = struct{}{}
	}
	out := catchUp
	for _, d := range extra {
		if _, ok := seen[d.Nonce]; ok {
			continue
		}
		out = append(out, d)
		seen[d.Nonce] = struct{}{}
	}
	return out
}

func (s *Session) HasSufficientTimeoutVotes(votes []*types.TimeoutVote) bool {
	s.mu.Lock()
	defer s.mu.Unlock()

	threshold := s.sm.VoteThreshold()
	counted := make(map[string]bool, len(votes))
	var accWeight uint32
	for _, v := range votes {
		if !v.Accept {
			continue
		}
		addr := s.sm.SlotAddress(v.VoterSlot)
		if counted[addr] {
			continue
		}
		counted[addr] = true
		accWeight += s.sm.AddressSlotCount(addr)
	}
	return accWeight > threshold
}

func (s *Session) HasSufficientErrorMissVotes(votes []*types.ErrorMissVote) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	threshold := s.sm.VoteThreshold()
	var accWeight uint32
	for _, v := range votes {
		if v.Accept {
			addr := s.sm.SlotAddress(v.VoterSlot)
			accWeight += s.sm.AddressSlotCount(addr)
		}
	}
	return accWeight > threshold
}
