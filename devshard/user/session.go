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
	"devshard/bridge"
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

// TimeoutBuffer is added to legacy wall deadlines so verifiers have passed
// their own deadline before the proxy fires. Header-mode deadlines follow
// the stamp and do not add this buffer.
var TimeoutBuffer = 5 * time.Second

// executionFeedPoll is how soon a gateway whose map has no time for the
// confirm stamp looks again. The challenge stays closed across that wait.
const executionFeedPoll = 250 * time.Millisecond

// ErrNilHostResponse is returned when ProcessResponse is given a nil resp.
// A successful Send never yields nil without an error; treating nil as
// success would hide a caller bug on the streaming path.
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

// ErrHostNonceAhead is returned when a host reports a nonce the session has
// not composed. The gateway is the only sequencer, so such a claim is false.
var ErrHostNonceAhead = errors.New("host nonce ahead of session")

// ErrLocalRootUnavailable is returned when the gateway cannot read its own
// post-state root for a nonce. It says nothing about the host's state.
var ErrLocalRootUnavailable = errors.New("local post-state root unavailable")

// MaxConcurrentVerifierRPCs caps how many simultaneous VerifyTimeout RPCs the
// proxy may have open against the same verifier host. CollectTimeoutVotes fans
// out one VerifyTimeout per verifier per timed-out nonce; the cap is
// process-wide via SharedVerifierQueue so K escrows cannot stack unbounded
// POSTs onto one validator.
//
// Execution-timeout verify is a cheap FinishInference probe (local mempool,
// then GET executor mempool). Cap 1 made a timeout wave wait 120s and drop
// votes that never left the gateway while one hung GetMempool held the slot.
// 32 lets concurrent rounds send; it is still a bound, not "one at a time".
// Refused-timeout verify is heavier (ChallengeReceipt) and shares this cap.
// Different verifiers are still hit in parallel.
var MaxConcurrentVerifierRPCs = 32

// VerifierQueueWaitTimeout bounds how long a VerifyTimeout goroutine may wait
// for its verifier-host slot before giving up. When a verifier hangs, its
// in-flight RPC can occupy the slot up to the transport-level VerifyTimeout
// deadline (default 3m). Without a wait cap, every new timeout for that
// verifier would queue indefinitely, leaking goroutines and producing stale
// votes if we ever did dequeue. This deadline:
//   - bounds goroutine count under persistent verifier failure
//     (depth ≤ request_rate × VerifierQueueWaitTimeout),
//   - and guarantees that nothing more than VerifierQueueWaitTimeout old
//     will ever produce a VerifyTimeout RPC.
//
// An expired wait is reported as a verifier error and counted in the
// CollectTimeoutVotes `errors` tally — the same way a transport-level
// failure is reported — so the vote collection continues with the
// remaining verifiers.
var VerifierQueueWaitTimeout = 120 * time.Second

// VerifyTimeoutSlowLog is the elapsed wall time after which a sent
// VerifyTimeout is logged as timeout_vote_slow, whether it accepted,
// rejected, or failed.
var VerifyTimeoutSlowLog = 15 * time.Second

// inflightSnapshotLimit caps how many occupying RPCs are spelled out on timeout_vote_queue_expired; the count
// is still exact. nonceOutcomeRetention is how many nonces an outcome outlives its inference's seal.
// stateRootMismatchSide names this side in a state-root mismatch diagnostic.
const (
	inflightSnapshotLimit = 8
	nonceOutcomeRetention = 1024
	stateRootMismatchSide = "gateway"
)

// nonceOutcome tracks protocol-relevant facts observed for a single inference nonce.
type nonceOutcome struct {
	confirmedAt               int64
	finished                  bool
	feedBehindLogged          bool
	confirmTimeMismatchLogged bool
}

var (
	// ErrNonceFinishedWhileWaiting reports a nonce the host completed during the wait for the chain's
	// deadline. It is not a failure: the work exists, and no timeout is owed.
	ErrNonceFinishedWhileWaiting = errors.New("nonce finished while waiting for the timeout deadline")

	// ErrTimeoutNotApplied reports a timeout the group would not carry. Callers separate a settled vote
	// from an unsettled one by unwrapping, so this has to arrive wrapped or it reads as success.
	ErrTimeoutNotApplied = errors.New("timeout was not applied")

	// ErrPreparedAfterCommit marks a PrepareInferenceFn failure that came after its nonce was committed.
	ErrPreparedAfterCommit = errors.New("nonce committed but its request was not prepared")
)

// TimeoutResult reports what happened during timeout handling.
type TimeoutResult struct {
	Reason        string   // "execution", "refused", "error", or "" if deadline not reached
	Outcome       string   // one of the TimeoutOutcome names
	DetailReason  string   // one of the TimeoutDetail names, when the outcome alone is ambiguous
	Applied       bool     // MsgTimeoutInference reached the escrow state
	Votes         int      // accept votes collected
	Accepted      bool     // true when accept weight exceeded the vote threshold
	ResponseHash  []byte   // sha256 of the error-miss payload the gateway reconstructed; empty otherwise
	VerifyRejects []string // error-miss verifier reject causes
}

// ErrInferenceMissed is returned by HandleErrorMiss when a miss was applied
// on-chain. Callers must treat it as miss-path success, not as a
// vote-collection failure.
var ErrInferenceMissed = errors.New("inference missed")

// HasMsgFinish returns true if mempool contains MsgFinishInference for the given nonce.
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

// MarshalFinishTx returns proto bytes of the DevshardTx wrapping MsgFinishInference
// for inferenceID, or nil if none is present.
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

// SignatureFetcher is optionally implemented by HostClient implementations that
// can retrieve stored signatures without sending diffs. Used by Finalize Phase B
// to avoid redundant diff processing when the host already signed via gossip.
type SignatureFetcher interface {
	GetSignatures(ctx context.Context, nonce uint64) (map[uint32][]byte, error)
}

type InProcessClient struct {
	Host *host.Host
}

// writeInProcessStreamingChunk emits a minimal but valid SSE streaming
// response body — role marker, one delta content chunk, [DONE] — so that a
// proxy's race writer sees a content-bearing `delta.content` event. This is
// the shape a real vLLM backend produces for stream=true; the in-process
// client uses it instead of wrapping the canonical non-streaming body so we
// don't accidentally mirror the exact attack pattern the proxy's content
// detector is designed to reject.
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
	// Honor the HostClient contract: real HTTP clients invoke receiptHandler
	// once the response headers come back. The in-process equivalent is "as
	// soon as HandleRequest returns successfully". Without this, the proxy's
	// race writer never sees a receipt and stall-detection logic cannot tell
	// the in-process path apart from a real-world stall.
	if receiptHandler != nil {
		receiptHandler(resp)
	}
	if resp.ExecutionJob != nil {
		result, execErr := c.Host.RunExecution(ctx, resp.ExecutionJob)
		if execErr != nil {
			logging.Error("deferred execution failed", "subsystem", "in_process_client", "error", execErr)
		} else if stream != nil && result != nil && len(result.ResponseBody) > 0 {
			// Emit a proper streaming SSE chunk so the proxy's race writer
			// counts it as a content-bearing `delta` event, matching what a
			// real vLLM backend emits when stream=true. We deliberately do
			// NOT wrap the canonical non-streaming ResponseBody (which uses
			// the `message` shape and is kept intact for on-chain hashing)
			// — that shape is unrenderable by streaming clients and would
			// be correctly rejected by the proxy's content detector.
			writeInProcessStreamingChunk(stream)
		}
		// Re-fetch mempool after execution.
		resp.Mempool = c.Host.MempoolTxs()
	} else if stream != nil && len(resp.CachedResponseBody) > 0 {
		// Reconnect path: same rationale as above — emit a streaming shape,
		// not the cached non-streaming body.
		writeInProcessStreamingChunk(stream)
	}
	return resp, nil
}

// GetSignatures implements SignatureFetcher for in-process hosts so Finalize
// can pull already-stored signatures without re-sending diffs.
func (c *InProcessClient) GetSignatures(_ context.Context, nonce uint64) (map[uint32][]byte, error) {
	if c == nil || c.Host == nil {
		return nil, fmt.Errorf("in-process client has no host")
	}
	return c.Host.GetSignatures(nonce)
}

// InferenceParams describes a new inference to send.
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
	// ChatFramesEnabled is the process default after the request header.
	// Advance turns it into ChatFrames once the escrow's session is known.
	ChatFramesEnabled bool
	// ChatFrames is the frame schedule the executor is asked for. Nil
	// disables join/sign for this request. The API leaves it nil; Advance fills it.
	ChatFrames *host.ChatFrameSchedule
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

// Session manages the user side of the devshard protocol.
type Session struct {
	mu          sync.Mutex
	warmCheckMu sync.Mutex
	warmChecks  map[warmCheckKey]*warmCheckResult
	// onWarmCheckWait, when set, runs after this caller has committed to
	// waiting on an in-flight warm-key check and before that wait. Tests
	// cancel from it so the cancel cannot win the race ahead of the wait.
	onWarmCheckWait func()
	sm              *state.StateMachine
	signer          signing.Signer
	verifier        signing.Verifier
	escrowID        string
	group           []types.SlotAssignment
	addrToSlots     map[string][]uint32 // validator address -> slot IDs
	// participantKeys[i] is the canonical participant identifier for
	// slot i: always the slot's gonka validator address (bech32). This
	// matches the keying used by chain-side state and by the transport
	// admission controller. Multi-slot validators legitimately repeat
	// the same key here; ParticipantKeys() de-duplicates for views
	// that want a per-host (not per-slot) list.
	participantKeys []string
	clients         []HostClient
	nonce           uint64
	diffs           []types.Diff        // append-only log
	hostSyncNonce   map[int]uint64      // hostIdx -> last nonce sent
	pendingTxs      []*types.DevshardTx // from host mempools, for next diff
	diffTxByteLimit int                 // zero uses maxDiffTxBytes
	// lastDropped is the newest diff the prefix drop removed from a session without a store. Its nonce is
	// the slowest host cursor, which a receipt can move before that host's final response is checked.
	lastDropped types.Diff
	// pendingTxKeys dedups the current pendingTxs slice by tx_type:id. It is
	// rebuilt from what compose retained, so a tx that failed to apply frees
	// its key again -- otherwise the first host to propose a bogus tx would
	// permanently shadow the honest tx sharing that key.
	pendingTxKeys map[string]struct{}
	// appliedTxKeys holds tx_type:id for txs that actually landed in a diff,
	// so another host's mempool copy is not re-queued after the fact. Only
	// this set survives across compose rounds.
	appliedTxKeys map[string]struct{}

	receivedStreams        map[uint64]waitingReceivedStream
	appliedFinishHashes    map[uint64]waitingAppliedFinish
	servedBindingsPrunedAt time.Time
	servedBindingHandler   ServedBindingHandler

	// pinnedFinishIDs holds inference IDs whose pending Finish and ErrorMiss
	// must not be drained by a concurrent composeDiffLocked (heartbeat,
	// PrepareInference, unrelated SendPendingDiff). HandleErrorMiss pins
	// the nonce for the vote round and compose so Finish+ErrorMiss land together.
	pinnedFinishIDs  map[uint64]int
	signatures       map[uint64]map[uint32][]byte // nonce -> slotID -> sig
	signatureSigners map[uint64]map[uint32]cachedSignatureSigner
	signedSlots      map[uint64]types.Bitmap128 // nonce -> slots that signed it, trimmed with signatures
	store            storage.Storage            // optional persistent storage
	nonceStates      map[uint64]*nonceOutcome   // nonce -> protocol outcome
	// clockMismatchOnce records one gateway wall/stamp mismatch per nonce and
	// kind ("refused" or "execution"). Caller holds s.mu.
	clockMismatchOnce map[clockMismatchKey]struct{}
	confirmWait       chan struct{}      // closed when a receipt is queued, so a refusal wait can stop
	verifierQueue     *verifierHostQueue // per-verifier RPC limiter for timeout votes
	diffObserver      func(types.Diff)
	timeoutSink       TimeoutSink
	timeoutLaneOpen   bool
	timeoutFloorMs    int64
	timeoutHanded     map[uint64]struct{}

	signatureWriter *signatureWriter
	stepTimer       atomic.Pointer[StepTimer]
	publishedNonce  atomic.Uint64
	warmKeySource   bridge.WarmKeyGrantSource
	// sigsTrimmedThrough is the highest nonce whose signatures may be missing
	// from s.signatures. signaturesAtLocked reads those nonces from the store.
	sigsTrimmedThrough uint64
	// hostCatchUp holds one lock per host index for chunked catch-up.
	hostCatchUp map[int]catchUpTurn
	// catchingUp counts the chunked catch-ups running per host index. It is
	// read without s.mu (the session picker's chooser runs under s.mu).
	catchingUp []atomic.Int32
	// catchUpRefusals remembers each host's last catch-up refusal while its backoff runs.
	catchUpRefusals map[int]*catchUpRefusal
	// catchUpFaults holds each host's catch-up fault signal. See hostCatchUpFault.
	catchUpFaults map[int]chan struct{}

	chainMaxNonce          atomic.Uint32
	composingFinalizeRound bool

	laggingSyncAt     map[int]uint64
	laggingSyncCtx    context.Context
	laggingSyncCancel context.CancelFunc
	laggingSyncClosed bool
	laggingSyncs      sync.WaitGroup

	// Chunked catch-ups started for a send; they outlive the attempt and
	// stop only at Close. sendCatchUpNext holds, per host, the run queued
	// behind the one in flight; later sends join it.
	sendCatchUpCtx    context.Context
	sendCatchUpCancel context.CancelFunc
	sendCatchUpClosed bool
	sendCatchUps      sync.WaitGroup
	sendCatchUpNext   map[int]*hostCatchUpRun

	// snapshotInFlight is set to true while an async background snapshot
	// save is running, so concurrent composeDiffLocked invocations do not
	// pile up duplicate saves. See maybeSaveSnapshotLocked.
	snapshotInFlight atomic.Bool

	// finalizeInFlight guards against concurrent Finalize calls. A second
	// call while the first is still running returns immediately with an error
	// instead of spawning duplicate catch-up goroutines to the same hosts.
	finalizeInFlight        atomic.Bool
	completionStore         InferenceCompletionStore
	completionDurabilityErr error
	activeInferenceSends    int

	// Retry settings for signature collection (handles transient host failures during finalize).
	signatureCollectMaxRetries  int
	signatureCollectBaseDelay   time.Duration
	signatureCollectHostTimeout time.Duration

	heightSyncK     uint64
	heightSyncSlots uint64

	heartbeatCfg   heightsync.HeartbeatConfig
	heartbeat      *heightsync.Heartbeat
	turnTracker    *heightsync.TurnTracker
	observedHeight func() (height uint64, hash []byte, ok bool)
	// heartbeatFlushLeft is the number of ack-carrying rounds still owed to the
	// open turn. The heartbeat cadence is wall clock, so the producer does not
	// wait for a block tick to collect acks.
	heartbeatFlushLeft int
	// heartbeatSendFailures and heartbeatRetryAt back a host off heartbeat sends while it keeps failing.
	heartbeatSendFailures []int
	heartbeatRetryAt      []time.Time
	// clock drives the heartbeat cadence and is injectable for tests. It is
	// never written into Diff: turn records stay clock-free.
	clock func() time.Time

	// heartbeat loop. StartHeartbeatLoop is idempotent; Close
	// cancels it. heartbeatClosed is set first so a Start that races Close
	// does not spawn a goroutine after shutdown.
	heartbeatLoopOnce sync.Once
	heartbeatClosed   bool
	heartbeatStop     context.CancelFunc
	heartbeatDone     chan struct{}
	// bootstrapOnce runs the unstamped span loop while F is empty. It starts
	// with the seed gate, including when the quiet-session cadence is off,
	// and StopHeartbeatLoop cancels it.
	bootstrapOnce sync.Once
	bootstrapStop context.CancelFunc
	bootstrapDone chan struct{}
	// bootstrapAckFlush limits the flush after the opening span to height
	// acks. A confirm or finish that was already queued stays queued.
	// ackFlushInFlight lets one flush own that flag: the cadence tick and
	// the bootstrap span both call the flush, and the one that finds
	// nothing to send must not clear the flag while the other is still
	// parking confirms.
	bootstrapAckFlush bool
	ackFlushInFlight  atomic.Bool
	// bootstrapSentAt is when the last bootstrap span was composed or resent.
	// The next attempt waits one heartbeat interval after it. Zero after a
	// restart, so a recovered session retries at once.
	bootstrapSentAt time.Time
	// heartbeatPoke is buffered 1. A turnover off the loop sends without
	// blocking; the loop re-arms from lastTurnover and does not tick early.
	heartbeatPoke chan struct{}

	// heightSeedMu serializes seed state. The session loop (gate on) retries
	// forever after catalog admission; missed is not terminal.
	heightSeedMu              sync.Mutex
	heightSeedMissed          atomic.Bool
	heightSeedPhase           atomic.Uint32
	heightSeedCatalogAdmitted atomic.Bool
	heightSeedGateUntil       atomic.Int64
	// floorGateOpened is set once F has a map time and half the participants
	// have acked a block. That roster bar is bootstrap only. The 30s missed cutoff
	// applies only before the latch. Afterwards a fresh floor stays open, and
	// a stale floor stays pending so the first inference can refresh it.
	floorGateOpened atomic.Bool
	// floorGate is the chat-gate inputs published after a commit. Status and
	// WaitFloorChat read it without s.mu. Waiters block on floorGateWaiters,
	// which is closed on commit, catalog admission, and a stored header time.
	floorGate         atomic.Pointer[floorGateSnap]
	floorGateMu       sync.Mutex
	floorGateWaiters  chan struct{}
	floorGateWaiting  atomic.Int32
	headerWatchCancel func()
	// firstInferenceStarted is set when the first MsgStartInference commits.
	// The floor gate applies to that inference only.
	firstInferenceStarted atomic.Bool
	heightSeedOK          map[int]struct{}
	heightSeedLast        map[int]seedSlotRecord
	heightSeedSlotCount   int
	heightSeedWaiters     chan struct{}
	requireHeightSeed     bool
	// disableHeightSyncHeartbeat skips the producer cadence. The gateway
	// leaves this false. Tests set it when one session must not tick.
	disableHeightSyncHeartbeat bool
	lastTimeoutFloorRound      time.Time
	// lastFloorSpanAt is when this session last opened a height span. Chats
	// waiting on a stale floor share that span: another one waits until a
	// cadence interval has passed.
	lastFloorSpanAt    time.Time
	heightSeedLoopOnce sync.Once
	heightSeedClosed   bool
	heightSeedStop     context.CancelFunc
	heightSeedDoneCh   chan struct{}
	heightSeedSweeps   sync.WaitGroup

	lastContact   []time.Time
	lastPeerSeen  map[uint32][]byte
	lastSyncState map[uint32]string
	peerTips      *transport.HeightSyncPeerTips
	overlap       heightsync.ExchangeOverlap
	anchors       *heightsync.AnchorTally

	// heightSyncWired is set when courier height-sync is configured
	// (cadence K/slots or an injected peer-tip cache). Unwired sessions
	// never publish an operator view, so gateway scrapes skip them.
	heightSyncWired atomic.Bool
	// heightSyncView is the last published OperatorView. Collect and
	// GET /v1/debug/heightsync read this only — they must not take s.mu
	// (scrape must not stall behind persistDiffRetryLocked).
	heightSyncView atomic.Pointer[heightSyncPublished]
	// heightSyncPublishMu serializes snapshot+store so an older concurrent
	// publish cannot overwrite a newer one. Never hold s.mu while taking
	// this lock (publish runs after unlock).
	heightSyncPublishMu sync.Mutex
	heightSyncDirty     atomic.Bool
	heightSyncLastPubNs atomic.Int64
	heightSyncPubSeq    atomic.Uint64
	heightSyncPubCount  atomic.Uint64 // tests: successful installs
	// heightSyncFlush is the trailing edge of the publish throttle: one timer,
	// armed by a coalesced call, so the last update of a burst reaches the
	// cache within the throttle interval instead of waiting for the next
	// mutation. Guarded by heightSyncPublishMu.
	heightSyncFlush       *time.Timer
	heightSyncFlushClosed bool
	// heightSyncMinPublishNs is the min gap between publishes. 0 uses
	// heightSyncDefaultMinPublish. Tests may override via TestingOnly*.
	heightSyncMinPublishNs atomic.Int64

	// quietSettle publishes a leftover receipt and Finish once the session
	// has had no PrepareInference for quietSettleDelay. A following chat
	// carries those txs in its Start diff, so this timer must not be the
	// per-inference composer: that would be a second FeePerNonce.
	quietSettleDelay  time.Duration
	quietSettle       *time.Timer
	quietSettleClosed bool
}

// SessionOption configures optional Session behavior.
type SessionOption func(*Session)

// WithStorage sets a persistent storage backend for the session.
// When set, diffs and signatures are persisted on each state transition.
func WithStorage(s storage.Storage) SessionOption {
	return func(sess *Session) { sess.store = s }
}

// WithHeightSyncCadence records K (and optional scheduler slots) for height-sync
// wiring. MsgForceHeightSyncTurn.slots_num always follows the escrow roster;
// applyForceHeightSyncTurn rejects any other value.
func WithHeightSyncCadence(k, slots uint64) SessionOption {
	return func(sess *Session) {
		sess.heightSyncK = k
		sess.heightSyncSlots = slots
	}
}

// SetHeightSyncCadence records K (and optional scheduler slots) after RecoverSession
// or ExtraClientConfig. Force-turn slots_num is always len(group); see
// heightSyncForceSlotsLocked.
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

// heightSyncForceSlotsLocked is the SM invariant: MsgForceHeightSyncTurn.slots_num
// must equal group size. Courier scheduler defaults (env unset → slots=1) must
// not override this or the tx is dropped.
func (s *Session) heightSyncForceSlotsLocked() uint64 {
	return uint64(len(s.group))
}

// WithDisableHeightSyncHeartbeat turns the producer cadence off. The height
// seed loop is unchanged. Zero leaves MaybeHeartbeat available.
func WithDisableHeightSyncHeartbeat(on bool) SessionOption {
	return func(sess *Session) { sess.disableHeightSyncHeartbeat = on }
}

// WithQuietSettleDelay overrides how long a leftover receipt waits for the
// next Start diff before it is composed on its own nonce. Zero keeps
// DefaultQuietSettleDelay (5m). Testenv / citest pass TestQuietSettleDelay (5s).
func WithQuietSettleDelay(d time.Duration) SessionOption {
	return func(sess *Session) { sess.quietSettleDelay = d }
}

// SetQuietSettleDelay updates the quiet-settle wait on a live session (recover
// path). Non-positive values keep DefaultQuietSettleDelay.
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

// WithHeartbeatConfig overrides compiled heartbeat defaults (tests / runtimeparams).
func WithHeartbeatConfig(cfg heightsync.HeartbeatConfig) SessionOption {
	return func(sess *Session) { sess.heartbeatCfg = cfg }
}

// WithHeartbeatClock overrides the wall clock driving the heartbeat cadence (tests).
func WithHeartbeatClock(now func() time.Time) SessionOption {
	return func(sess *Session) {
		if now != nil {
			sess.clock = now
		}
	}
}

// WithObservedHeight injects the height+hash source used by MaybeHeartbeat.
// Production uses ObservedHeightNow on the HTTP clients when this is unset.
func WithObservedHeight(fn func() (height uint64, hash []byte, ok bool)) SessionOption {
	return func(sess *Session) { sess.observedHeight = fn }
}

// SetObservedHeight replaces the height source (e.g. after RecoverSession).
func (s *Session) SetObservedHeight(fn func() (height uint64, hash []byte, ok bool)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.observedHeight = fn
}

// WithCollectRetry overrides signature collection retry parameters.
func WithCollectRetry(maxRetries int, baseDelay, hostTimeout time.Duration) SessionOption {
	return func(sess *Session) {
		sess.signatureCollectMaxRetries = maxRetries
		sess.signatureCollectBaseDelay = baseDelay
		sess.signatureCollectHostTimeout = hostTimeout
	}
}

// WithVerifierQueue overrides the per-verifier RPC limiter. The default is
// SharedVerifierQueue (process-wide). Tests can pass a private queue to
// assert on concurrency without being affected by concurrent runs.
func WithVerifierQueue(q *verifierHostQueue) SessionOption {
	return func(sess *Session) {
		if q != nil {
			sess.verifierQueue = q
		}
	}
}

// NewSession creates a user session. clients must match group length.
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
		sm:               sm,
		signer:           signer,
		verifier:         verifier,
		escrowID:         escrowID,
		group:            group,
		addrToSlots:      addrToSlots,
		warmChecks:       make(map[warmCheckKey]*warmCheckResult),
		participantKeys:  make([]string, len(group)),
		clients:          clients,
		hostSyncNonce:    make(map[int]uint64),
		catchingUp:       make([]atomic.Int32, len(group)),
		pendingTxKeys:    make(map[string]struct{}),
		appliedTxKeys:    make(map[string]struct{}),
		pinnedFinishIDs:  make(map[uint64]int),
		signatures:       make(map[uint64]map[uint32][]byte),
		signatureSigners: make(map[uint64]map[uint32]cachedSignatureSigner),
		signedSlots:      make(map[uint64]types.Bitmap128),
		nonceStates:      make(map[uint64]*nonceOutcome),
		confirmWait:      make(chan struct{}),
		verifierQueue:    SharedVerifierQueue,
		diffObserver:     func(types.Diff) {},
		//TODO: check if we should move it from Session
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

// WithTimeoutSink is the gateway's schedule. Nil, the default, registers nothing.
func WithTimeoutSink(sink TimeoutSink) SessionOption {
	return func(s *Session) { s.timeoutSink = sink }
}

// txPriority returns a sort key for pending tx ordering.
// The state machine requires ConfirmStart before FinishInference before Validation.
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

// MemoryCounts is the size of the maps that retain an escrow in this process.
// Lengths only: nothing is copied and no record is visited.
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

// MemoryCounts reads those lengths. The map lengths are taken under s.mu.
// catchingUp is a fixed slice of counters and is read the same way the session
// picker reads it, without s.mu.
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

// diffsForHost returns the diffs past a host's sync cursor, reading nonces below the retained suffix
// from the store. Caller must hold s.mu.
func (s *Session) diffsForHost(hostIdx int) ([]types.Diff, error) {
	return s.diffRangeLocked(s.hostSyncNonce[hostIdx]+1, s.nonce)
}

// inlineCatchUpForRequestLocked returns the catch-up a request carrying target attaches
// for hostIdx: at most one catchUpChunkSize chunk from the host's cursor,
// always reaching target. ok is false when the host is further behind than
// one chunk; catchUpForSend then teaches it the earlier nonces first, outside
// the lock. A cursor already past target, moved by another request's catch-up,
// gets target's diff alone: the host signs a receipt only for a nonce its
// request carries, and has applied the rest. Caller must hold s.mu.
func (s *Session) inlineCatchUpForRequestLocked(hostIdx int, target uint64, req host.HostRequest) ([]types.Diff, bool, error) {
	from := s.hostSyncNonce[hostIdx] + 1
	if from+catchUpChunkSize <= target {
		return nil, false, nil
	}
	v7 := types.RequiresMainnetHeightProof(s.sm.ProtocolVersion())
	to := min(s.nonce, from+catchUpChunkSize-1)
	if v7 {
		to = min(to, target)
	}
	if s.hostSyncNonce[hostIdx] >= target {
		from, to = target, target
	}
	diffs, err := s.diffRangeLocked(from, to)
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
	if v7 {
		req.Diffs, req.Nonce = diffs, target
		fit, err := transport.ChatDiffPrefix(req, s.escrowID)
		if err != nil || fit != len(diffs) {
			return nil, false, err
		}
	}
	return diffs, true, nil
}

// hostCatchUpLock serializes chunked catch-up to one host.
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

// maxRetainedDiffs caps the diffs a session with a store holds in memory.
// Every composed diff is persisted before it is retained, so older nonces are
// read back from the store.
const maxRetainedDiffs = 256

// firstRetainedNonceLocked is the lowest nonce s.diffs holds, or s.nonce+1
// when it holds none. Caller must hold s.mu.
func (s *Session) firstRetainedNonceLocked() uint64 {
	if len(s.diffs) == 0 {
		return s.nonce + 1
	}
	return s.diffs[0].Nonce
}

// diffRangeLocked returns the diffs in [from, to] in nonce order. Nonces below
// the retained suffix come from the store. A failed store read returns the
// error and no diffs: the in-memory tail starts above from, and sending it
// would be a gap. The caller retries once the store answers. Caller must hold s.mu.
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

// DiffsAbove returns the composed diffs above nonce in order, reading the ones no longer retained from the store.
func (s *Session) DiffsAbove(nonce uint64) ([]types.Diff, error) {
	return s.diffRange(nonce+1, s.PublishedNonce())
}

// diffRange is diffRangeLocked with the store read done after s.mu is
// released. A nonce below the retained suffix was persisted before it was
// retained and is never rewritten, so that read needs no lock. A failed
// store read returns the error and no diffs.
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

// storedDiffs reads [from, to] from the store. A failed read returns the
// error and no diffs: a partial page plus the in-memory tail would be a gap.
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

// appendRetainedLocked appends the in-memory diffs in [from, to] to out.
// Caller must hold s.mu.
func (s *Session) appendRetainedLocked(out []types.Diff, from, to uint64) []types.Diff {
	for _, d := range s.diffs {
		if d.Nonce >= from && d.Nonce <= to {
			out = append(out, d)
		}
	}
	return out
}

// dropDiffPrefixLocked drops diffs at or below every tracked host cursor.
// The suffix stays contiguous and starts at min(hostSyncNonce)+1, which is
// the first nonce a host may still need. A missing host, or any host still
// at 0, keeps the prefix. With a store, the suffix is also capped at
// maxRetainedDiffs. Signatures are trimmed to the same floor. Caller must
// hold s.mu.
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

// dropSealedOutcomesLocked drops the outcomes of inferences sealed at least nonceOutcomeRetention nonces ago,
// so a reader between ProcessResponse and IsNonceFinished still finds a fresh one.
// A mismatch sample for a nonce that never had an outcome, such as a sweep, is
// dropped on the same seal window. Caller must hold s.mu.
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

// dropSealedClockMismatchesLocked drops once-keys whose inference was sealed
// at or before cutoff. The nonce does not have to be in nonceStates.
// Caller must hold s.mu.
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

// dropSignaturesThroughLocked drops signature entries and their signed slots at or below floor.
// The current nonce is never dropped: settlement reads it from
// Signatures(). A nonce that holds some validator's highest signature also
// stays, so signatureStatusLocked, which credits a validator at every nonce
// up to its highest, reports the same quorum. That keeps at most one entry
// per validator below floor. Caller must hold s.mu.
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

// persistSignatureLocked hands a signature already held in memory to the session's writer, which stores it off the
// lock. Caller must hold s.mu.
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

// validateCatchUp warns if the catch-up diffs for a host are non-contiguous
// or miss the target nonce. Either condition means the host will fail to apply
// the diff chain and signReceipt will return nil. This is a diagnostic-only
// check; it never mutates state.
// Caller must hold s.mu.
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

// postStateRootForNonce returns the persisted post-state root for the given
// nonce. Recovery and the live prefix drop keep only a contiguous suffix in
// s.diffs, so a nonce below it is read from the store. Every such nonce was
// persisted before it was retained, so a failed read or a missing record is
// ErrLocalRootUnavailable, never "no root".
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

// processResponse updates session state from a host response.
// inferenceNonce is the nonce assigned during PrepareInference (the logical inference ID).
// resp.Nonce may differ when the host has already advanced past inferenceNonce.
// Caller must hold s.mu.
//
// A response without a state hash proves only that the host took the request,
// which carried diffs through inferenceNonce, so the cursor stops there.
func (s *Session) processResponse(hostIdx int, resp *host.HostResponse, inferenceNonce uint64) error {
	var syncCap uint64
	if resp != nil && len(resp.StateHash) == 0 {
		syncCap = inferenceNonce
	}
	return s.processResponseWithSyncCap(hostIdx, resp, inferenceNonce, syncCap)
}

// processResponseWithSyncCap is processResponse with an optional hostSyncNonce
// ceiling. syncCap 0 means no ceiling. Catch-up passes its chunk's last nonce
// for a response without a state hash: that resp.Nonce is unchecked, so it
// must not mark the host current past diffs the chunk did not send.
// Caller must hold s.mu.
func (s *Session) processResponseWithSyncCap(hostIdx int, resp *host.HostResponse, inferenceNonce uint64, syncCap uint64) error {
	if resp == nil {
		return ErrNilHostResponse
	}
	resp = admissibleHostMempool(resp)
	// A response without a state hash is not checked against a root, so its
	// nonce is the only bound on the host's cursor.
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

	// Verify and store state signature.
	if resp.StateSig != nil {
		expectedAddr := s.group[hostIdx].ValidatorAddress
		signer, err := s.verifiedStateSignatureAddress(resp.Nonce, expected, resp.StateSig, expectedAddr)
		if err != nil {
			return fmt.Errorf("host %d: %w", hostIdx, err)
		}

		// Store for all slots owned by this validator address.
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

	// Update sync nonce -- only advance, never regress. A cursor move can
	// make a prefix useless to every host; drop it before the next copy.
	advanceTo := resp.Nonce
	if syncCap > 0 && advanceTo > syncCap {
		advanceTo = syncCap
	}
	if advanceTo > s.hostSyncNonce[hostIdx] {
		s.hostSyncNonce[hostIdx] = advanceTo
		s.dropDiffPrefixLocked()
	}

	// A ConfirmStart is admitted only when it verifies. The receipt is checked
	// before the mempool so a forged confirm cannot take its dedup slot.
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

	// Gossiped mempool may carry finishes for other nonces. Only a finish that
	// closes its record counts: one apply would reject must not skip the
	// timeout.
	s.markFinishedLocked(s.finishProbesLocked(resp.Mempool))

	s.noteGatewayTipLocked()
	return nil
}

// ProcessResponse updates session state from a host response. Thread-safe.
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

// PreparedInference holds the data prepared under lock for an inference send.
type PreparedInference struct {
	diff       types.Diff
	hostIdx    int
	promptHash []byte
	catchUp    []types.Diff
	// farBehind marks a host more than one catch-up chunk behind. SendOnly
	// builds its catch-up with catchUpForSend instead of using catchUp.
	farBehind bool
	caughtUp  bool
	params    InferenceParams
	isProbe   bool
	// onSend, when set, runs once the catch-up is done, right before the
	// request goes out.
	onSend func()
	// onCatchUpFault, when set, runs at most once, when the chunked catch-up
	// before the send finds the host unreachable.
	onCatchUpFault func()
}

// NeedsCatchUp reports whether SendOnly must first run a chunked catch-up.
func (p *PreparedInference) NeedsCatchUp() bool { return p.farBehind }

// OnSend registers fn to run once SendOnly has finished any catch-up and is
// about to send the request. Set it before SendOnly.
func (p *PreparedInference) OnSend(fn func()) { p.onSend = fn }

// OnCatchUpFault registers fn to run, on the goroutine running
// CatchUpBeforeSend and at most once, when a catch-up chunk that send waits on
// goes unanswered by the host at the transport level. Set it before the send.
func (p *PreparedInference) OnCatchUpFault(fn func()) { p.onCatchUpFault = fn }

// HostBinding describes the host slot that the next nonce will be
// dispatched to. It is supplied to ParamsForHost so the chooser can make
// its decision (probe vs real, allowed vs excluded, etc.) without calling
// back into Session -- the chooser runs under Session.mu, so any Session
// method that takes the same lock would deadlock.
type HostBinding struct {
	HostIdx        int
	Nonce          uint64
	ParticipantKey string
	ValidatorAddr  string
}

// ParamsForHost returns the params (and probe flag) to use for a freshly
// allocated nonce, given the host that will receive the diff. It is
// invoked under Session.mu while the nonce is being assigned, so the
// HostBinding the chooser sees is the same host the resulting
// PreparedInference will dispatch to. This avoids the racy "peek nonce,
// decide, then call PrepareInference" pattern where the host could change
// between peek and commit.
//
// persistCtx, when non-nil, is attached to the durable AppendDiff path so
// storage/retry logs carry request_id/trace_id. Cancel is stripped before
// persist (see persistDiffRetryLocked).
//
// If the chooser returns a non-nil error, PrepareInferenceFn aborts
// without consuming the nonce and propagates the error to the caller.
// This lets policy callers (queue picker, exclude lists) decline a
// binding that is no longer useful (e.g. the queued request was canceled
// in the gap between wakeup and lock acquisition).
type ParamsForHost func(b HostBinding) (params InferenceParams, probe bool, persistCtx context.Context, err error)

// composeDiffLocked builds, persists, commits, and returns a new diff
// (persist-first when a store is configured). extraTxs are appended after
// pending txs. Caller must hold s.mu.
//
// HA assumption: the gateway is the single-instance sequencer for this escrow,
// so this path does not race another writer on the same nonce. With a store,
// PreviewLocalBestEffort leaves the SM unchanged until AppendDiff succeeds,
// so persist failure cannot leave sequencer nonce/diffs ahead of durable state.
func (s *Session) composeDiffLocked(ctx context.Context, extraTxs []*types.DevshardTx) (types.Diff, int, error) {
	return s.composeDiffLockedInclude(ctx, extraTxs, nil, host.HostRequest{}, false)
}

func (s *Session) composeDiffLockedInclude(ctx context.Context, extraTxs []*types.DevshardTx, includePinned []uint64, req host.HostRequest, pendingOnly bool) (types.Diff, int, error) {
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
	sort.SliceStable(pending, func(i, j int) bool {
		return txPriority(pending[i]) < txPriority(pending[j])
	})

	promptBytes := 0
	if req.Payload != nil {
		promptBytes = len(req.Payload.Prompt)
	}
	heightTx, err := s.sm.BuildMainnetHeightTx(ctx)
	if err != nil {
		return types.Diff{}, 0, err
	}
	var prelude []*types.DevshardTx
	if heightTx != nil {
		prelude = []*types.DevshardTx{heightTx}
	}
	changes, unavailable, err := s.warmKeyProposalsAtLocked(nonce, heightTx.GetMainnetHeight())
	if err != nil {
		return types.Diff{}, 0, err
	}
	var deferred error
	if len(unavailable) != 0 {
		for _, tx := range extraTxs {
			if err := s.warmKeyDependency(tx, unavailable); err != nil {
				return types.Diff{}, 0, err
			}
		}
		// Best-effort preview would discard a first receipt as unauthorized
		// if the corresponding bind could not be planned yet.
		pending = slices.DeleteFunc(pending, func(tx *types.DevshardTx) bool {
			if err := s.warmKeyDependency(tx, unavailable); err != nil {
				held = append(held, tx)
				deferred = err
				return true
			}
			return false
		})
	}
	pending, extraTxs, held = deferTimeoutsForHeldEvidence(pending, extraTxs, held)
	if deferred != nil && !pendingOnly && !s.composingFinalizeRound && len(changes)+len(extraTxs)+len(pending) == 0 && s.sm.Phase() == types.PhaseActive {
		return types.Diff{}, 0, deferred
	}
	prelude = append(prelude, changes...)
	budget := s.diffTxByteLimit
	if budget == 0 {
		budget = maxDiffTxBytes
	}
	if pendingOnly {
		pending = slices.DeleteFunc(pending, s.invalidPendingValidation)
	}
	required := requiredDiffTxs(pending, slices.Concat(prelude, extraTxs), includePinned, budget)
	if !pendingOnly {
		for _, tx := range extraTxs {
			required[tx] = struct{}{}
		}
	}
	candidates, wireDeferred, err := fitDiffCandidates(nonce, promptBytes, slices.Concat(prelude, pending, extraTxs), required)
	if err != nil {
		return types.Diff{}, 0, err
	}
	var overflow []*types.DevshardTx
	if !pendingOnly {
		pending = candidates[len(prelude) : len(candidates)-len(extraTxs)]
		pending, overflow, err = s.boundPendingToDiffBudgetLocked(pending, slices.Concat(prelude, extraTxs), includePinned, budget)
		if err != nil {
			return types.Diff{}, 0, err
		}
		held = append(held, overflow...)
		candidates = slices.Concat(prelude, pending, extraTxs)
	}

	if !pendingOnly && !slices.ContainsFunc(candidates, func(tx *types.DevshardTx) bool {
		return tx.GetStartInference() != nil
	}) {
		if err := s.discardNextCompletionOrphanLocked(nonce); err != nil {
			return types.Diff{}, 0, err
		}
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
		if len(vd.Applied) == 0 || (len(vd.Applied) == 1 && vd.Applied[0].GetMainnetHeight() != nil) {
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
	if heightTx != nil {
		req.Diffs, req.Nonce = []types.Diff{diff}, nonce
		fit, err := transport.ChatDiffPrefix(req, s.escrowID)
		if err != nil {
			return types.Diff{}, 0, err
		}
		if fit == 0 {
			return types.Diff{}, 0, fmt.Errorf("escrow %s nonce %d: %w", s.escrowID, nonce, transport.ErrChatRequestTooLarge)
		}
	}
	if !transport.InferenceRequestFits(promptBytes, []types.Diff{diff}) || transport.DiffsExceedWireBytes([]types.Diff{diff}, catchUpChunkWireBytes) {
		return types.Diff{}, 0, fmt.Errorf("nonce %d: %w", nonce, transport.ErrHostRequestTooLarge)
	}
	if s.store != nil {
		if err := s.persistDiffRetryLocked(ctx, types.DiffRecord{
			Diff:      diff,
			StateHash: vd.Root,
		}); err != nil {
			return types.Diff{}, 0, fmt.Errorf("persist diff: %w", err)
		}
		// Install the previewed post-state without a second apply (no re-sign,
		// so a retried compose cannot fork on a new UserSig after a durable
		// write). The gateway is the single sequencer and holds s.mu across
		// persist, so the nonce cannot have advanced concurrently.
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

// MarkFirstInferenceStarted records that a start has committed, so the floor
// chat gate is no longer consulted. A committed start sets this itself.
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

// PinPendingFinish holds a pending MsgFinishInference out of composeDiff so a
// concurrent heartbeat or catch-up cannot apply it as a normal Finish before
// HandleErrorMiss. Safe to call when no Finish is pending.
func (s *Session) PinPendingFinish(inferenceID uint64) {
	s.pinPendingFinish(inferenceID)
}

// UnpinPendingFinish releases a pin taken with PinPendingFinish.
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

// SetChainMaxNonce tells the session the chain's devshard max_nonce: past types.MaxActiveNonce an active session composes only the round that opens finalization, which its hosts keep the remaining nonces for.
func (s *Session) SetChainMaxNonce(maxNonce uint32) {
	s.chainMaxNonce.Store(maxNonce)
}

// NonceCapReached reports that the session can compose no more active work,
// timeout votes included, until finalization.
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

// retainPendingLocked installs the txs compose held back and records the ones
// it actually applied. Candidates that were dropped by best-effort apply are
// deliberately not remembered: freeing their key lets an honest tx with the
// same tx_type:id be queued on a later response.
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

	// Any host-signed stamp in the log is a claim: an ack, which names its own
	// slot, or a stamped confirm / finish, which the executor rule attributes to
	// one. Crediting the log and not only the HTTP reply is what keeps a
	// recovered exchange — response dropped, leg arriving through a peer's
	// mempool — from still owing a heartbeat. Cadence asks whether the roster is
	// answering, not whether it agrees on a height, so sync_state is not
	// consulted; that is the rule TurnTracker uses for Q. A stampless leg is
	// still no round-trip to credit. Double-crediting an exchange that also came
	// back over HTTP is harmless: claimed is a set keyed by slot, cleared on Q.
	//
	// These txs are the applied set, so every signature here has already been
	// verified by the state machine.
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

// executorSlotLocked is the state machine's executor rule, group[id % len(group)],
// which is what applyStartInference records as the record's ExecutorSlot and
// therefore the slot confirm and finish signatures are verified against.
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

// noteResponseClaimLocked credits a host-signed height claim to the host that
// just answered. An executor stamp on its receipt proves the same round-trip a
// heartbeat ack would, which is why a busy session owes no heartbeat.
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

// persistDiffRetryLocked retries AppendDiff with backoff while holding s.mu.
// Unlocking during backoff would let a concurrent compose re-sign the same
// next nonce and risk ErrDiffFork after a durable write. Persist-first means
// sequencer state is not committed until this returns nil.
//
// Cancel is detached via WithoutCancel so a client disconnect cannot abort
// durable persist while s.mu is held; request_id/trace values still propagate
// into storage retry logs.
func (s *Session) persistDiffRetryLocked(ctx context.Context, rec types.DiffRecord) error {
	if ctx == nil {
		ctx = context.Background()
	}
	defer s.timeStep(StepStoreAppendDiff, time.Now())
	return storage.AppendDiffWithRetry(context.WithoutCancel(ctx), s.store, s.escrowID, rec)
}

// maybeSaveSnapshotLocked schedules an asynchronous snapshot save when
// the current nonce is on the snapshot interval. The deep copy of state
// and per-host cursor is taken under the existing s.mu lock so the
// snapshot is consistent; the JSON marshal and storage write run on a
// goroutine without any session locks held.
//
// snapshotInFlight (atomic CAS) ensures that if a previous save hasn't
// finished by the next interval boundary we skip rather than pile up
// concurrent writers. Skipping is safe -- the cursor will simply be
// captured at the next interval (snapshotInterval nonces later).
//
// Caller must hold s.mu.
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

	// Deep-copy state and cursor under the session lock; release before
	// any disk IO. ExportState takes its own SM RLock for the deep copy.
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

// FlushSnapshot synchronously persists a state snapshot at the current nonce.
// It is called when a runtime is retired from memory (deactivate, settle,
// rotation) so the now-frozen escrow can later be rebuilt -- for a read-only
// debug/state request or a reactivation -- without replaying the diff tail
// accumulated since the last periodic (every snapshotInterval) snapshot.
//
// Periodic snapshots are only taken on snapshotInterval boundaries, so a
// retired escrow otherwise carries up to snapshotInterval-1 un-snapshotted
// diffs that every rebuild would replay. This flush captures the final nonce
// once, at the lifecycle transition, making all later rebuilds replay-free.
//
// It serializes against the async periodic writer via snapshotInFlight so a
// slow in-flight periodic save cannot land after (and overwrite) this final
// snapshot with a staler nonce. Safe to call once, at retire; a no-op when
// no diffs have been applied (nonce == 0) or no store is configured.
func (s *Session) FlushSnapshot() error {
	if s.store == nil {
		return nil
	}
	// Acquire the snapshot slot, waiting briefly for any in-flight async
	// save to finish. Bounded so retire never blocks indefinitely; if the
	// async writer is still busy after the wait we proceed anyway (SQLite
	// serializes the writes, and retire runs after drain so this is rare).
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
	// Deep-copy state and cursor under the session lock, mirroring
	// maybeSaveSnapshotLocked, then release before the disk write.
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

// PrepareInference composes a diff, applies it locally, advances nonce,
// and returns everything needed for the HTTP send. Thread-safe.
//
// This is a convenience wrapper around PrepareInferenceFn for callers that
// do not need to vary the request payload based on the actually-allocated
// host. New callers that DO need a host-dependent decision (e.g. PoC probe
// shaping, exclude-list handling) should use PrepareInferenceFn so the
// decision and the nonce increment happen in the same critical section.
func (s *Session) PrepareInference(ctx context.Context, params InferenceParams) (*PreparedInference, error) {
	return s.PrepareInferenceFn(func(HostBinding) (InferenceParams, bool, context.Context, error) {
		return params, false, ctx, nil
	})
}

// PrepareInferenceFn is the atomic form of PrepareInference. The chooser is
// invoked under s.mu after the nonce-to-host mapping is determined, so the
// hostIdx it sees is the host the resulting PreparedInference will dispatch
// to. This eliminates the previous race where prepareInflight peeked the
// next host with Session.Nonce(), decided whether to send a probe, then
// called PrepareInference in a separate critical section -- a concurrent
// inference could grab the peeked nonce in between, leaving the probe
// decision applied to the wrong host.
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
		// Chooser declined this binding (e.g. queue empty after dropping
		// canceled requests). Bail without consuming the nonce so the next
		// caller of PrepareInferenceFn observes the same nonce.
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
	// The next Start diff is the composer for a queued receipt and Finish.
	// Stopping the quiet settle here is what keeps that from becoming its
	// own nonce while another inference is still arriving.
	s.stopQuietSettleLocked()
	chat := (&PreparedInference{params: params, promptHash: prompt.Hash}).chatRequest(s.heightSyncK == 0)
	diff, composedIdx, err := s.composeDiffLockedInclude(persistCtx, txsForDiff, nil, chat, false)
	if err != nil {
		if !probe {
			s.removeUncommittedCompletionLocked(nonce)
		}
		s.armQuietSettleLocked()
		return nil, err
	}
	if composedIdx != hostIdx {
		// composeDiffLocked derives hostIdx from nonce % len(group) the same
		// way we do above; a mismatch would mean the lock didn't actually
		// serialise the increment with our chooser, which would resurrect
		// the very race this method exists to prevent.
		return nil, fmt.Errorf("internal: hostIdx race detected (chooser=%d composed=%d): %w", hostIdx, composedIdx, ErrPreparedAfterCommit)
	}

	s.nonceStates[nonce] = &nonceOutcome{}

	catchUp, inline, err := s.inlineCatchUpForRequestLocked(hostIdx, nonce, chat)
	if err != nil {
		return nil, fmt.Errorf("read catch-up for host %d nonce %d: %w: %w", hostIdx, nonce, ErrPreparedAfterCommit, err)
	}
	if inline {
		// TODO: remove this when we are sure that there is no bug in CatchUp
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

// Nonce returns the nonce assigned to this prepared inference.
func (p *PreparedInference) Nonce() uint64 { return p.diff.Nonce }

// HostIdx returns the host index this inference targets.
func (p *PreparedInference) HostIdx() int { return p.hostIdx }

// IsProbe reports whether the chooser passed to PrepareInferenceFn marked
// this dispatch as a probe (e.g. PoC bypass for non-preserved hosts).
func (p *PreparedInference) IsProbe() bool { return p.isProbe }

// Payload is verified against the nonce's committed PromptHash, so a timeout raised on a nonce we
// never dispatched has to build it exactly as a real dispatch would.
func (p *PreparedInference) Payload() *host.InferencePayload {
	return &host.InferencePayload{
		Prompt:      p.params.Prompt,
		Model:       p.params.Model,
		InputLength: p.params.InputLength,
		MaxTokens:   p.params.MaxTokens,
		StartedAt:   p.params.StartedAt,
	}
}

func (p *PreparedInference) chatRequest(legacyHeightSync bool) host.HostRequest {
	return host.HostRequest{
		Nonce:                        p.diff.Nonce,
		ForceHeightSyncAnchor:        p.params.ForceHeightSyncAnchor && legacyHeightSync,
		Payload:                      p.Payload(),
		LogprobsOptimizationOverride: p.params.LogprobsOptimizationOverride,
		ChatFrames:                   p.params.ChatFrames,
		PromptHash:                   p.promptHash,
	}
}

// CatchUpBeforeSend leaves p carrying at most one chunk of catch-up, teaching
// a far-behind host the earlier nonces first. SendOnly runs it itself; a caller
// that times the host from its send runs it before, since the wait is the
// session's, not the host's. Later calls on the same p send nothing.
func (s *Session) CatchUpBeforeSend(ctx context.Context, p *PreparedInference) error {
	if p.caughtUp {
		return nil
	}
	if p.farBehind {
		catchUp, err := s.catchUpForRequest(ctx, p.hostIdx, p.diff.Nonce, p.chatRequest(s.heightSyncK == 0), p.onCatchUpFault)
		if err != nil {
			return fmt.Errorf("catch up host %d before nonce %d: %w", p.hostIdx, p.diff.Nonce, err)
		}
		p.catchUp = catchUp
	}
	p.catchUp = s.drainOversizedBacklog(ctx, p.hostIdx, p.catchUp, p.diff.Nonce, len(p.params.Prompt), p.onCatchUpFault)
	p.farBehind, p.caughtUp = false, true
	return nil
}

// SendOnly sends a prepared inference to the host and returns the raw response
// without processing it. Use ProcessResponse separately to apply the response
// to session state. This split allows parallel network I/O with ordered processing.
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
	req := p.chatRequest(s.heightSyncK == 0)
	req.Diffs = catchUp
	req.HeightSyncEscrow = s.heightSyncEscrowHints()
	s.setFrameSigners(&req, p.hostIdx)
	resp, err := s.clients[p.hostIdx].Send(ctx, req, stream, func(partial *host.HostResponse) {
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

// confirmStartOnReceipt queues the executor's receipt the moment it arrives rather than when the stream
// ends. A host that holds an empty stream open can outlast every other nonce on the escrow, and the
// receipt is only carried to the chain by the next diff: queued late, it can find no diff left to ride,
// and the nonce stays Pending forever, which is the one state its execution timeout cannot be voted in.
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

// advanceCursorOnReceiptLocked moves a host's catch-up cursor to the nonce its receipt reports, when the
// receipt's state root matches ours there: the host applied that far, so a stream that stays open does not
// leave the next request to it resending diffs it holds. Caller holds s.mu.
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

// acceptConfirmStartLocked queues msg only when it is the assigned executor's receipt.
// The stamp is the host tip or the floor, whichever is higher. The gateway keeps it
// only once its own header-time map has that same pair; until then the host holds
// the signed confirm and a later delivery is accepted. That is what ends a refusal
// wait. An unverified confirm is dropped: the chain would reject it, and the
// refusal is still the vote that can record the miss.
// A duplicate does not move the local receipt time, so the queued signature and the execution wait
// stay with the same message. It reports whether msg is an authentic receipt for the inference,
// queued now, already queued, or already applied. Caller holds s.mu.
func (s *Session) acceptConfirmStartLocked(hostIdx int, resp *host.HostResponse, source string, msg *types.MsgConfirmStart) bool {
	if msg == nil || len(msg.ExecutorSig) == 0 {
		return false
	}
	// Legacy matches pre-v7: a receipt with no confirmed_at is
	// dropped. Header mode still accepts a stamp-only receipt.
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
	// The receipt callback queues a confirm; the final response and the host's
	// mempool carry the same one again. An identical copy is dropped by the
	// queue anyway, so skip its signature recovery under s.mu.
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

// wakeConfirmWaitLocked releases every refusal wait. The receipt may belong to one of them, and a
// wait for a different nonce simply looks again and goes back to sleep. Caller holds s.mu.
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
	// The host may fail on an earlier catch-up diff, and other requests may
	// have advanced the gateway. Inputs from different nonces differ in every
	// field, so compare only when both sides describe the same nonce.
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

// SendInference composes diff, sends to correct host, processes response.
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

// SendFinalizeRound sends one more round of a finalize already in progress, on the nonces the chain cap reserves for it.
func (s *Session) SendFinalizeRound(ctx context.Context) error {
	return s.sendDiffRound(ctx, nil, true)
}

// sendDiffRound composes a diff, sends it to the next host, processes the response.
// Returns non-nil only on compose or processResponse errors or a context cancelled before the compose; dead hosts are silently skipped.
func (s *Session) sendDiffRound(ctx context.Context, extraTxs []*types.DevshardTx, finalizeRound bool) error {
	// A cancelled caller is not a dead host: skipping it would commit rounds no host sees.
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
		return nil // dead host, not fatal
	}

	logging.Info("sendDiffRound sending", "subsystem", "finalize", "escrow", s.escrowID,
		"nonce", diff.Nonce, "host", hostIdx, "catchup_count", len(catchUp))

	resp, err := s.clients[hostIdx].Send(ctx, host.HostRequest{Diffs: catchUp, Nonce: diff.Nonce, HeightSyncEscrow: s.heightSyncEscrowHints()}, nil, nil)
	if err != nil {
		logging.Warn("sendDiffRound host dead", "subsystem", "finalize", "escrow", s.escrowID,
			"nonce", diff.Nonce, "host", hostIdx, "error", err)
		return nil // dead host, not fatal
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

// catchUpChunkSize is the maximum number of diffs sent in a single catch-up
// request. Large sessions can accumulate hundreds of diffs; sending them all
// at once risks timeouts and oversized request bodies. Chunking lets the host
// replay state incrementally and the proxy bail out early if any chunk fails.
const catchUpChunkSize = host.CatchUpChunkSize

const (
	catchUpChunkWireBytes    = transport.MaxHostRequestBytes - types.PeerWireFramingReserve
	inlineCatchUpMeasureFrom = 16
)

// inlineCatchUpMaxBytes caps what one inference request may carry as catch-up. Past it the backlog is
// sent by the chunked path first, so the request that follows carries only its own diff. Well under the
// 10 MB a proxy in front of a host will refuse. See issue #1660.
var inlineCatchUpMaxBytes = 4 << 20

// catchUpChunkTimeout is the per-chunk timeout for sendCatchUp. Each chunk
// of 200 diffs gets its own deadline so large catch-ups (thousands of diffs)
// don't hit a single overall timeout.
const catchUpChunkTimeout = 60 * time.Second

// drainOversizedBacklog sends the backlog ahead of a request when it would not fit in one body, leaving
// the request carrying its own diff. The target diff is held back: the host executes the inference when it
// applies it, so it must arrive with the payload rather than ahead of it.
//
// This costs the request the drain: a host far behind delays its own next inference by however long the
// chunks take, up to catchUpChunkTimeout each. Chosen over sending one body a proxy will refuse.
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
	if drained, ok, err := s.inlineCatchUpForRequestLocked(hostIdx, targetNonce, host.HostRequest{}); err == nil && ok {
		return drained
	}
	return catchUp
}

// sendCatchUp sends existing diffs to a host, admission-free: they are already signed by the group.
func (s *Session) sendCatchUp(ctx context.Context, hostIdx int) error {
	client, release := s.finalizeClient(hostIdx)
	defer release()
	return s.sendCatchUpWith(ctx, hostIdx, client)
}

// sendCatchUpWith sends existing diffs to a host using the provided client.
// Diffs are sent in chunks of catchUpChunkSize with a per-chunk timeout.
// If any chunk fails (host dead or processResponse error), we stop --
// there's no point sending later chunks if the host couldn't apply earlier ones.
// Returns non-nil only on processResponse errors; dead hosts are silently skipped.
func (s *Session) sendCatchUpWith(ctx context.Context, hostIdx int, client HostClient) error {
	return s.sendCatchUpThrough(ctx, hostIdx, client, math.MaxUint64)
}

// sendCatchUpThrough is sendCatchUpWith stopped at min(through, s.nonce).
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

	// Each chunk is read when it is sent, so the catch-up never holds more
	// than one chunk of diffs.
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
		if types.RequiresMainnetHeightProof(s.sm.ProtocolVersion()) {
			fit, err := transport.ChatDiffPrefix(host.HostRequest{Diffs: chunk, Nonce: chunk[len(chunk)-1].Nonce}, s.escrowID)
			if err != nil {
				return err
			}
			if fit == 0 {
				return fmt.Errorf("catch up host %d at nonce %d: %w", hostIdx, from, transport.ErrChatRequestTooLarge)
			}
			chunk = chunk[:fit]
		}
		// If the diff alone exceeds the cap it cannot fit any request envelope.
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

		// Only a hashed response is checked against our root for resp.Nonce.
		// Without one, credit no more than this chunk delivered.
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

		// Skip forward: a host that is verifiably ahead of this chunk (it
		// applied later diffs on another path, e.g. a refused-timeout
		// ChallengeReceipt) does not need them resent.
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

// CatchUpAllHosts gives every unique physical host the diffs it has not seen. A host the gateway never
// dispatched to still ends up holding the escrow, so it can answer a validation or a timeout vote
// instead of reporting the session as unknown. It spends no nonce: it replays diffs that already exist.
func (s *Session) CatchUpAllHosts(ctx context.Context) error {
	if phase := s.sm.Phase(); phase != types.PhaseActive {
		return fmt.Errorf("catch up all hosts: session phase %d, want active", phase)
	}
	hosts := s.uniquePhysicalHosts()
	// Hosts are independent, so the group waits for the slowest one instead of the sum of them.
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

// SyncHosts propagates signed diffs to every unique physical host and drains
// host-proposed mempool txs (validations, finishes) into new diffs. This is
// finalize Phase B-style catch-up without entering PhaseFinalizing — use before
// observability checks when validators on join nodes may be ahead of genesis.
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

// Finalize completes the round in three phases.
//
// Phase A (N iterations): The first diff carries MsgFinalizeRound plus any
// pending txs. Each subsequent diff carries txs returned by the previous
// host's response. Hosts see Finalizing for the first time and produce
// MsgRevealSeed in their mempool.
//
// Phase A+1 (1 iteration): Drains the last host's MsgRevealSeed that
// remained in pendingTxs after Phase A. This is the final nonce that
// carries any txs. After this, state is frozen.
//
// Phase B (N iterations): Pure propagation + signature collection. No new
// diffs created. Sends catch-up diffs so every host reaches the final
// nonce and signs the same state.
//
// A finalize cut short, by a cancelled context or a restart, resumes from its finalize nonce after refreshing the hosts' pending txs; one already settled only collects signatures.
func (s *Session) Finalize(ctx context.Context) error {
	if !s.finalizeInFlight.CompareAndSwap(false, true) {
		return fmt.Errorf("finalize already in progress")
	}
	defer s.finalizeInFlight.Store(false)

	phase := s.sm.Phase()
	threshold := s.sm.QuorumThreshold()
	// Guard: if already settled, try to collect missing signatures instead
	// of running the full finalize protocol again.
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

	// Phase B: collect signatures with retries.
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

// signDiff builds and signs a diff with the given nonce, txs, and post_state_root.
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

// devshardTxKey returns a dedup key for host-proposed txs.
// Returns "" when tx is nil, the inner message is nil, or the type is not
// deduped (user/sequencer types and unknown txs). Dedup identity only; whether
// a host may enqueue a type is hostMayProposeTx.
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

// hostMayProposeTx is the response-boundary allowlist. It is independent of
// devshardTxKey: adding a dedup key for Start must not start enqueueing Starts.
// Nil inner messages are rejected so a oneof with a nil payload cannot panic
// later or sneak past the allowlist.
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

// hostRecoveryDedupKey is the CollectTimeoutVotes / CollectErrorMissVotes
// identity for mempool copies. User-proposed types never become recovery.
func hostRecoveryDedupKey(tx *types.DevshardTx) string {
	if !hostMayProposeTx(tx) {
		return ""
	}
	return devshardTxKey(tx)
}

// addPendingTx appends tx to pendingTxs unless its key is already queued or
// already landed in a diff.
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

// hostTxInferenceID returns the inference a host-proposed tx acts on. HeightAck
// and RevealSeed are slot-scoped rather than inference-scoped.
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

// rejectUnverifiedHostTx returns a non-nil error when local state can already
// prove tx cannot apply. Two checks, both map lookups on the hot path:
//
// The inference must be live. applyConfirmStart, applyValidation and
// applyValidationVote all reject an id that is absent or sealed, so admitting
// one only buys an expensive signature recovery at compose time. Rejecting
// here also stops a host from parking unbounded made-up ids in pending, which
// matters now that a tx failing to apply releases its dedup key.
//
// A Finish must additionally come from the assigned executor. Confirm and
// validation still authenticate on apply; Finish is checked here so an
// unsigned or wrong-slot one cannot sit in pending and ride into a later Diff.
// That signature check is deliberately resolver-free: a Finish signed by a warm
// key for a slot with no cached binding is undecidable without a bridge round
// trip, so it is allowed through and authenticated on apply. Blocking a host
// response on a chain query would stall every inference on the session.
func (s *Session) rejectUnverifiedHostTx(tx *types.DevshardTx) error {
	inferenceID, scoped := hostTxInferenceID(tx)
	if !scoped {
		return nil
	}
	if s.sm == nil {
		// Nothing to authenticate against, so admit nothing: an inference-scoped
		// tx is only admissible when a live record backs it.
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

// finishProbe is one mempool Finish whose nonce the gateway tracks. closed is
// set when the record is already past the timeout states. Otherwise rec and
// confirm are the inputs CheckEvidence shares with verifiers.
type finishProbe struct {
	id          uint64
	rec         *types.InferenceRecord
	confirm, tx *types.DevshardTx
	closed      bool
}

// finishProbesLocked snapshots the finishes in mempool that can close a tracked
// nonce. Caller must hold s.mu.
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

// markFinishedLocked sets the nonce finished when the record is already closed
// or the finish would apply. Caller must hold s.mu. The decision is
// CheckEvidenceCached: the same checks a verifier runs, without the warm-key
// resolver, so a host response never waits on a chain query.
func (s *Session) markFinishedLocked(probes []finishProbe) {
	for _, p := range probes {
		outcome, tracked := s.nonceStates[p.id]
		if !tracked || outcome.finished {
			continue
		}
		outcome.finished = p.closed || s.evidenceApplies(p.rec, p.confirm, p.tx)
	}
}

// evidenceApplies reports whether tx would apply to rec. confirm is the
// ConfirmStart sequenced ahead of a finish when rec is still pending. The
// sequence and the checks are the ones verifiers use. The resolver stays off:
// an unbound warm key does not close the nonce, and the timeout vote asks the
// resolver instead.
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

// pendingConfirmForLocked is the queued ConfirmStart a pending finish is
// checked behind. Caller must hold s.mu.
func (s *Session) pendingConfirmForLocked(rec *types.InferenceRecord, tx *types.DevshardTx) *types.DevshardTx {
	fi := tx.GetFinishInference()
	if fi == nil || rec == nil || rec.Status != types.StatusPending {
		return nil
	}
	return s.pendingConfirmLocked(fi.InferenceId)
}

// pendingConfirmLocked returns the queued ConfirmStart for inferenceID, if any.
// Caller must hold s.mu.
func (s *Session) pendingConfirmLocked(inferenceID uint64) *types.DevshardTx {
	for _, tx := range s.pendingTxs {
		if cs := tx.GetConfirmStart(); cs != nil && cs.InferenceId == inferenceID {
			return tx
		}
	}
	return nil
}

// nonceClosed reports whether the live record for nonce has left the states a
// timeout acts on: it finished or already timed out.
func (s *Session) nonceClosed(nonce uint64) bool {
	rec, ok := s.sm.GetInference(nonce)
	return ok && rec.Status != types.StatusPending && rec.Status != types.StatusStarted
}

func (s *Session) nonceStarted(nonce uint64) bool {
	rec, ok := s.sm.GetInference(nonce)
	return ok && rec.Status == types.StatusStarted
}

// closedByPendingFinish publishes a queued Finish for nonce and reports whether
// the record is closed afterwards. A failed send leaves the finish queued for
// the check after the deadline.
func (s *Session) closedByPendingFinish(ctx context.Context, nonce uint64) bool {
	s.mu.Lock()
	queued := HasMsgFinish(s.pendingTxs, nonce)
	s.mu.Unlock()
	if !queued || s.SendPendingDiff(ctx) != nil {
		return false
	}
	return s.nonceClosed(nonce)
}

// recoveryHostIdx marks a tx recovered from a timeout vote rather than read off
// one host's response, so there is no response envelope or owning slot set.
const recoveryHostIdx = -1

// addPendingFromHostLocked queues a mempool/receipt tx from one host response
// or timeout-recovery copy. User/sequencer types are dropped. Finish must be
// signed by the assigned executor of a live inference. A host-signed raise
// that does not match this hop's response-leg envelope is dropped (spec §14
// rule 2). In-process, recovery, and omit-section hops leave HasEnvelope unset
// and skip the envelope check.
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
	// A hash that disagrees with the polled row, or with an ack already
	// accepted at that height, is ignored. It is not queued, so a host that
	// keeps offering it does not spend a nonce on every flush. A missing row
	// is not a disagreement.
	if ack := tx.GetHeightAck(); ack != nil && s.sm.HeightAckHashDisagrees(ack) != nil {
		return
	}
	// Settle dedup before verifying: every host gossips the same Finish, and
	// signature recovery is far more expensive than the map lookup that would
	// discard the result anyway. The envelope filter below can swap tx for a
	// stamped copy, but never changes its dedup key.
	key := devshardTxKey(tx)
	replace := -1
	if key != "" && s.txKeyQueuedOrApplied(key) {
		if replace = s.replaceableQueuedLocked(key, tx); replace < 0 {
			return
		}
	}
	if err := s.rejectUnverifiedHostTx(tx); err != nil {
		// A tx for an inference the sequencer no longer tracks is ordinary
		// late gossip after auto-seal, not evidence of a misbehaving host.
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

// replaceableQueuedLocked returns the index of the queued tx with key when tx
// should take its place, or -1. The first copy of a ConfirmStart or Finish
// holds its key until compose, so a copy apply would reject must not shadow
// one apply would accept: the rejected copy is dropped at compose and the
// accepted one is gone. Byte-equal copies, the common case, cost no signature
// check. Caller must hold s.mu.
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

// clearPendingTxs drops the pending tx slice and the keys that were reserving
// a slot in it. Keys of txs already applied in earlier diffs are preserved, so
// another host's mempool copy is still not re-added. The applied set is
// bulk-cleared only when it exceeds the cap.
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

// SignaturesAt copies the signatures held for nonce under the session lock, checked or not.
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

// Signatures returns the in-memory signature map. Nonces at or below every
// host cursor are trimmed; the current nonce is always held.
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

// PublishedNonce is the latest nonce read without the session lock, for a reader that routes or reports rather than composes.
func (s *Session) PublishedNonce() uint64 { return s.publishedNonce.Load() }

func (s *Session) setNonceLocked(nonce uint64) {
	s.nonce = nonce
	s.publishedNonce.Store(nonce)
}

// Balance reads the escrow balance without the deep copy SnapshotState makes.
func (s *Session) Balance() uint64 {
	return s.sm.Balance()
}

// TokenPrice reads the escrow's own price, which is what one request's reserve is measured in.
func (s *Session) TokenPrice() uint64 {
	return s.sm.Config().TokenPrice
}

// FeePerNonce reads the fee the escrow pays for every nonce it advances while active.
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

// StateSizes returns size-only diagnostics for the gateway-side protocol
// collections. It intentionally does not expose transaction contents.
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

// FinishTxFor marshals the pending MsgFinishInference for inferenceID under
// the session lock so callers never iterate pendingTxs while composeDiffLocked
// sorts it in place.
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

// hasQuorum returns true if signatures at the given nonce meet the threshold.
// Thread-safe.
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

// forgetHostState rewinds a host that reports it does not hold the escrow. Catch-up sends only what
// follows the host's cursor, so a host that lost its storage is never taught again while the cursor
// still claims it is current: the rewind is the only way back.
func (s *Session) forgetHostState(hostIdx int, err error) {
	if !transport.IsSessionNotFound(err) {
		return
	}
	s.RewindHostCatchUp(hostIdx, "host lost the escrow")
}

// RewindHostCatchUp rewinds a host to the start of the history we can still send, so the next request
// carries the whole chain instead of the tail its cursor claims it needs. Reports whether it moved.
// A stored session rewinds to 0, and closeStoredGap sends the store's part by pages and chunks.
func (s *Session) RewindHostCatchUp(hostIdx int, cause string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	cursor, tracked := s.hostSyncNonce[hostIdx]
	if hostIdx < 0 || hostIdx >= len(s.group) || !tracked || cursor == 0 {
		return false
	}
	// Only as far back as the diffs actually held: rewinding past them would hand the host a chain
	// missing its own beginning. A store holds the whole journal, so with one the rewind reaches 0.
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

// getFinalizeClients mirrors s.clients with admission control stripped, for the protocol paths that must
// reach a host the participant budget would refuse. Rebuilt per call: s.clients is small, both callers
// are network-bound, and a cache would have to be invalidated by anything that swaps a client.
// Each stripped copy holds its escrow's door on the shared peer connection, so the caller runs release
// once it is done with them; a copy left open keeps a closed escrow on that connection for good.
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

// finalizeClient is getFinalizeClients for one host.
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

// fetchSignature tries to retrieve an already-stored signature from the host
// via the SignatureFetcher interface (GET /signatures?nonce=N). This avoids
// sending diffs when the host already signed the state via gossip.
// Returns true if a signature was successfully fetched and stored.
// verifyStateSignature recovers the signer of signature over the canonical
// StateSignatureContent{postRoot, escrowID, nonce} preimage and returns an error
// unless it recovers to expectedAddr (with warm-key fallback). Shared by
// processResponse (inbound host responses) and fetchSignature (pulled signatures)
// so a host cannot get bytes that don't verify against its slot into the pool.
func (s *Session) verifyStateSignature(nonce uint64, postRoot, signature []byte, expectedAddr string) error {
	_, err := s.verifiedStateSignatureAddress(nonce, postRoot, signature, expectedAddr)
	return err
}

func (s *Session) verifiedStateSignatureAddress(nonce uint64, postRoot, signature []byte, expectedAddr string) (string, error) {
	recovered, err := s.recoverStateSignatureAddress(nonce, postRoot, signature)
	if err != nil {
		return "", err
	}
	if recovered != expectedAddr && !s.warmKeyAuthorizedAt(nonce, recovered, expectedAddr) {
		return "", fmt.Errorf("%w: expected %s, got %s", types.ErrInvalidStateSig, expectedAddr, recovered)
	}
	return recovered, nil
}

// A v7 state signature needs a binding at the signed nonce and a grant
// covering that nonce's authenticated checkpoint.
func (s *Session) warmKeyAuthorizedAt(nonce uint64, warm, cold string) bool {
	return s.sm.HostSignerAllowedAddrAt(cold, warm, nonce)
}

func (s *Session) setFrameSigners(req *host.HostRequest, hostIdx int) {
	if !types.RequiresMainnetHeightProof(s.sm.ProtocolVersion()) {
		req.FrameSignerAllowed = s.frameSignerAllowed(hostIdx)
		req.FrameSignerAllowedAny = s.frameSignerAllowedAny(hostIdx)
		return
	}

	// A cached legacy verdict can outlive a rotation. Pin authorization to this request.
	slot, nonce := s.group[hostIdx], req.Nonce
	actors := sync.OnceValue(func() signing.SlotActors { return s.sm.HostSlotActorsAt(nonce) })
	allowed := func(address string) bool {
		return address == slot.ValidatorAddress || actors().Allows(slot.SlotID, address)
	}
	req.FrameSignerAllowed = allowed
	req.FrameSignerAllowedAny = func(ctx context.Context, addresses []string) bool {
		if slices.Contains(addresses, slot.ValidatorAddress) {
			return true
		}
		return ctx.Err() == nil && slices.ContainsFunc(addresses, allowed)
	}
}

const (
	warmCheckNegativeTTL  = 30 * time.Second
	maxWarmCheckNegatives = 256
)

// frameSignerAllowed reports whether an address may sign the Chat frames
// that hostIdx sends: its cold key or a warm key bound to it, the same rule
// the gateway applies to that host's state signatures.
func (s *Session) frameSignerAllowed(hostIdx int) func(string) bool {
	if hostIdx < 0 || hostIdx >= len(s.group) {
		return nil
	}
	expected := s.group[hostIdx].ValidatorAddress
	return func(recovered string) bool {
		return recovered == expected || s.warmKeyAuthorized(recovered, expected)
	}
}

// frameSignerAllowedAny reports whether any candidate address may sign the Chat
// frames that hostIdx sends. Checking every candidate locally first avoids
// spurious CheckWarmKey RPCs for the non-signing recovery-id candidate on
// single-signature streams, and Pass 2 skips remote lookups on a cancelled ctx.
func (s *Session) frameSignerAllowedAny(hostIdx int) func(context.Context, []string) bool {
	if hostIdx < 0 || hostIdx >= len(s.group) {
		return nil
	}
	expected := s.group[hostIdx].ValidatorAddress
	return func(ctx context.Context, addrs []string) bool {
		if len(addrs) == 0 {
			return false
		}
		// Pass 1 (local-only, zero network/allocation): cold key, bound warm
		// key in SM state, or an already-cached positive warmCheck.
		for _, addr := range addrs {
			if addr == expected || (s.sm != nil && s.sm.HostSignerBoundAddr(expected, addr)) {
				return true
			}
		}
		if s.warmCheckCachedValidAny(addrs, expected) {
			return true
		}
		// Pass 2 (remote fallback): never start a blocking CheckWarmKey on an
		// already-cancelled attempt; skip negatively cached candidates.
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

		// A caller that cannot be cancelled runs the lookup itself; otherwise
		// the lookup outlives the caller so its answer is still cached.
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

// finishWarmCheck runs the chain lookup for an in-flight warmCheck and
// publishes its answer. A lookup error is not a denial, so it is not cached.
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

// pruneWarmCheckNegativesLocked bounds completed negative entries in
// s.warmChecks to maxWarmCheckNegatives. Expired entries are swept first; if
// still over cap, the oldest negative entries (excluding keep) are evicted.
// Positive (valid == true) and in-flight (done != nil) entries are never evicted.
// Caller must hold s.warmCheckMu.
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

// errorMissResponseHash is the hash applyErrorMiss binds the votes to: the
// applied Finish if there is one, else the Finish this miss is submitted with.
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

// verifyErrorMissVote is verifyTimeoutVote for MsgErrorMiss: applyErrorMiss
// rejects the whole message on the first bad vote.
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

// retryCurrentSignature asks an already caught-up v7 host to rerun its normal
// signing policy. A transient oracle failure may have withheld its signature
// on the original Send; reading stored signatures cannot retry that decision.
// No diff is created, and historical nonces are never re-signed this way.
func (s *Session) retryCurrentSignature(ctx context.Context, hostIdx int, client HostClient, nonce uint64) error {
	s.mu.Lock()
	current := nonce == s.nonce && s.hostSyncNonce[hostIdx] >= nonce &&
		types.RequiresMainnetHeightProof(s.sm.ProtocolVersion())
	s.mu.Unlock()
	if !current {
		return nil
	}
	requestCtx, cancel := context.WithTimeout(ctx, s.signatureCollectHostTimeout)
	defer cancel()
	resp, err := client.Send(requestCtx, host.HostRequest{Nonce: nonce, HeightSyncEscrow: s.heightSyncEscrowHints()}, nil, nil)
	if err != nil {
		s.forgetHostState(hostIdx, err)
		return err
	}
	if resp == nil {
		return ErrNilHostResponse
	}
	if resp.Nonce != nonce {
		return nil
	}
	s.mu.Lock()
	err = s.processResponse(hostIdx, resp, nonce)
	s.mu.Unlock()
	s.publishHeightSyncView()
	return err
}

// CollectSignatures actively polls all hosts to collect signatures for the
// given nonce. For each host: tries the cheap GET /signatures first, then
// falls back to catch-up diffs and a current-state signing retry for v7.
// Retries failed hosts with backoff.
// Uses per-host timeouts independent of the parent context.
// Returns the signature status at that nonce after collection. Thread-safe.
func (s *Session) CollectSignatures(ctx context.Context, nonce uint64) (weight, threshold, total uint32) {
	total = s.sm.TotalSlots()
	threshold = s.sm.QuorumThreshold()
	n := len(s.group)

	logging.Info("collecting signatures", "subsystem", "finalize", "escrow", s.escrowID,
		"nonce", nonce, "hosts", n, "threshold", threshold)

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

	// Fan out catch-up to all missing hosts in parallel. Each goroutine
	// tries GET /signatures first, then falls back to chunked sendCatchUp.
	// A shared context is cancelled as soon as quorum is reached so
	// in-progress catch-ups stop between chunks.
	collectCtx, collectCancel := context.WithCancel(ctx)
	defer collectCancel()

	// Filter to hosts that don't already have a signature at the final nonce.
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

			for attempt := 0; attempt <= s.signatureCollectMaxRetries; attempt++ {
				if s.hasQuorum(nonce, threshold) {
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

				// Already got it on a previous retry?
				if s.hostSigned(nonce, h.addr) {
					return
				}

				fetchCtx, fetchCancel := context.WithTimeout(collectCtx, s.signatureCollectHostTimeout)
				if s.fetchSignature(fetchCtx, h.idx, nonce, finClients[h.idx]) {
					fetchCancel()
					if s.hasQuorum(nonce, threshold) {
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
				if !s.hostSigned(nonce, h.addr) && collectCtx.Err() == nil {
					if err := s.retryCurrentSignature(collectCtx, h.idx, finClients[h.idx], nonce); err != nil {
						logging.Warn("collect signatures: retry signing error", "subsystem", "finalize", "escrow", s.escrowID,
							"nonce", nonce, "host", h.idx, "attempt", attempt, "error", err)
					}
				}

				if s.hasQuorum(nonce, threshold) {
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

	// Log which hosts are still missing signatures.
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

// SignatureStatusEntry describes signature accumulation for a single nonce.
type SignatureStatusEntry struct {
	Nonce     uint64 `json:"nonce"`
	SigWeight uint32 `json:"sig_weight"`
	Total     uint32 `json:"total_slots"`
	HasQuorum bool   `json:"has_quorum"`
}

// SignatureStatus returns per-nonce effective signature weight and the highest
// nonce that has reached 2/3+1 quorum. Thread-safe.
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

// logSignatureProgress logs signature weight at the given nonce.
// Caller must hold s.mu.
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

// AddPendingTimeoutTx adds a MsgTimeoutInference to the pending tx queue.
func (s *Session) AddPendingTimeoutTx(inferenceID uint64, reason types.TimeoutReason, votes []*types.TimeoutVote) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.addPendingTx(timeoutInferenceTx(inferenceID, reason, votes))
}

// SendPendingDiff creates a diff from pending txs (no new MsgStartInference),
// applies it locally, and submits the signed diff to a reachable host. Used for
// timeout submission and draining host-proposed transactions.
func (s *Session) SendPendingDiff(ctx context.Context) error {
	_, err := s.sendPendingDiff(ctx, nil, nil)
	return err
}

func (s *Session) sendPendingDiff(ctx context.Context, extraTxs []*types.DevshardTx, includePinned []uint64) (types.Diff, error) {
	s.mu.Lock()
	diff, hostIdx, err := s.composeDiffLockedInclude(ctx, extraTxs, includePinned, host.HostRequest{}, true)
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

		// Admission-free, like signature collection: this diff carries a vote the verifiers already cast, so
		// the participant budget refusing it throws that work away and costs the host nothing.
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

// DefaultQuietSettleDelay is how long a leftover receipt waits for the next
// Start diff in production. Sparse traffic should absorb leftovers into a
// later Start rather than burn FeePerNonce every few seconds.
//
// Testenv sets DEVSHARD_QUIET_SETTLE_DELAY=5s (TestQuietSettleDelay) so
// WaitGatewaySessionSettled (90s) still sees the hold release.
const DefaultQuietSettleDelay = 5 * time.Minute

// TestQuietSettleDelay is the citest / unit-harness quiet-settle wait.
const TestQuietSettleDelay = 5 * time.Second

// ArmQuietSettle schedules one compose of unpinned pending txs when no
// PrepareInference follows. The next Start diff is the per-inference
// composer and cancels this timer, so a chat does not pay a second
// FeePerNonce for its receipt and Finish. Heartbeat on and off share this
// path: the cadence drains only when a span is actually due.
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

// fireQuietSettle takes the timer by address: it may fire before AfterFunc returns, and only under s.mu is the assignment visible.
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

// DrainUnpinnedPending commits queued host txs that are not pinned for an
// error-miss, then sends each diff to a reachable host. The height-sync
// heartbeat calls it before a span, and the quiet settle calls it when no
// later Start diff arrived to carry the receipt. A completed request does
// not: that nonce would be a second FeePerNonce for the same inference.
//
// The commit happens before the send. A host that does not answer leaves the
// gateway ledger updated; the next catch-up carries the diff. Pinned finishes
// stay queued. An empty queue does not advance the nonce.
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

// sendDrainedDiff delivers one already-committed diff. It walks hosts the same
// way SendPendingDiff does, and it does not consult heartbeat backoff: a host
// skipped for a quiet-session span must still accept this settlement.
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

// TimeoutVerifiers returns a map of host index -> TimeoutVerifier for all
// hosts whose underlying client implements TimeoutVerifier. This gives the
// proxy access to verifier instances for timeout vote collection.
func (s *Session) TimeoutVerifiers() map[int]TimeoutVerifier {
	result := make(map[int]TimeoutVerifier, len(s.clients))
	for i, c := range s.clients {
		if tv, ok := c.(TimeoutVerifier); ok {
			result[i] = tv
		}
	}
	return result
}

// Clients returns the underlying host clients. Useful for constructing
// timeout verifiers or other operations that need direct host access.
func (s *Session) Clients() []HostClient { return s.clients }

// HostLabel returns the short validator address for the given host index.
func (s *Session) HostLabel(hostIdx int) string {
	if hostIdx < 0 || hostIdx >= len(s.group) {
		return fmt.Sprintf("%d", hostIdx)
	}
	return shortAddress(s.group[hostIdx].ValidatorAddress)
}

// SetParticipantKeys overrides the per-slot participant identifiers
// used by admission control, the picker's PoC/throttle checks, and
// chain-state lookups. The canonical contract is that each entry is
// the slot's gonka validator address (matching the chain's
// participant Index). NewSession already initializes the slice this
// way; callers should only override when the underlying group changes
// (e.g. recovery or test wiring), and must keep the same gonka-address
// scheme so keys align across subsystems.
func (s *Session) SetParticipantKeys(keys []string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(keys) != len(s.group) {
		return
	}
	s.participantKeys = append([]string(nil), keys...)
}

// ParticipantKeys returns the unique participant identifiers (gonka
// validator addresses) for this session, deduplicating multi-slot
// validators so the result is one entry per physical participant.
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

// HostParticipantKey returns the canonical participant identifier
// (gonka validator address) for one host slot. Multiple slots backed
// by the same validator return the same key.
func (s *Session) HostParticipantKey(hostIdx int) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.hostParticipantKeyLocked(hostIdx)
}

// HostParticipantKeyList returns one participant identifier per slot
// (length == group size), preserving duplicates so callers can compute
// per-slot statistics like how many slots a single host occupies in
// this session. Empty entries are filled in with the slot's validator
// address as a fallback to mirror HostParticipantKey semantics.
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

// hostParticipantKeyLocked is the lock-free body of HostParticipantKey.
// Caller must hold s.mu. Used by PrepareInferenceFn so it can build a
// HostBinding while still holding the nonce lock without re-entering it.
func (s *Session) hostParticipantKeyLocked(hostIdx int) string {
	if hostIdx < 0 || hostIdx >= len(s.group) {
		return ""
	}
	if hostIdx < len(s.participantKeys) && strings.TrimSpace(s.participantKeys[hostIdx]) != "" {
		return strings.TrimSpace(s.participantKeys[hostIdx])
	}
	return strings.TrimSpace(s.group[hostIdx].ValidatorAddress)
}

// IsNonceFinished reports the canonical inference status. A raw host mempool
// advertisement, even a signed Finish, is not proof that it was sequenced.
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

// IsNonceCanonicalFinished is the timeout gate. A pending Finish still needs
// a signed diff and therefore must be published by HandleTimeout.
func (s *Session) IsNonceCanonicalFinished(nonce uint64) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.sm == nil {
		return false
	}
	rec, ok := s.sm.Inference(nonce)
	return ok && finishAppliedStatus(rec.Status)
}

// pendingFinishReadyLocked reports whether a queued Finish for nonce would
// apply, behind the queued ConfirmStart when the record is still Pending. It
// is the check evidenceApplies runs, with the resolver off. Caller holds s.mu.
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

// HandleTimeout waits for the protocol deadline, then votes. Gateway race
// cleanup should prefer WaitTimeoutDeadline off the drain barrier and
// VoteTimeout under a brief barrier hold so finalize is never blocked on sleep.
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

// TimeoutCheck is one pass over a nonce, with no sleep. Ready means the record
// is open for a vote; TimeoutDeadline says whether it is due. Handoff means a refusal's queued confirm started the
// record, so the refusal is not voted. Otherwise Skipped says why, and Err is
// set when the pass itself failed.
type TimeoutCheck struct {
	Ready   bool
	Handoff bool
	Skipped TimeoutResult
	Err     error
}

// TimeoutReady reports whether nonce is still open for a timeout of kind. It
// does not sleep and it does not push the floor. A refusal with a queued
// confirm publishes that confirm; once the record is Started the refusal is a
// hand-off, not a vote.
func (s *Session) TimeoutReady(ctx context.Context, nonce uint64, kind types.TimeoutReason) TimeoutCheck {
	return s.timeoutReady(ctx, nonce, kind, true)
}

// timeoutReady is TimeoutReady. publishConfirm is false for the sleeping wait:
// publishing a queued confirm from there would turn today's
// confirmed_before_vote into a send that can block on the confirm barrier.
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

// WaitTimeoutDeadline waits until the protocol timeout deadline for nonce, or
// until the nonce closes / ctx cancels. On success ready is true and reason is
// the timeout kind to vote. It may loop internally when a refusal wait ends
// because a receipt started the inference (execution deadline applies next).
func (s *Session) WaitTimeoutDeadline(ctx context.Context, nonce uint64, sendTime time.Time) (reason types.TimeoutReason, ready bool, skipped TimeoutResult, err error) {
	for {
		reasonLabel, deadline := s.TimeoutDeadline(nonce, sendTime)
		hostID := s.timeoutHostLabel(nonce)
		logFields := func(extra ...any) []any {
			return append([]any{"escrow", s.escrowID, "nonce", nonce, "host", hostID}, extra...)
		}
		closed := TimeoutResult{Outcome: TimeoutOutcomeSkipped, DetailReason: TimeoutDetailNonceClosed}

		if reasonLabel == "execution" {
			// A receipt moves the inference to Started. Publish its pending
			// ConfirmStart before asking peers to verify an execution timeout so
			// they evaluate the same receipt-backed state.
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
					// A dropped receipt cannot support an execution timeout. The
					// refusal path can recover it or refund the still-pending record.
					// Recompute from Due so a zero sendTime uses StartedAt, not the epoch.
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
		// The sleeping wait does not publish a queued confirm. VoteTimeout still
		// reports confirmed_before_vote for one, which is what callers see today.
		check := s.timeoutReady(ctx, nonce, kind, false)
		switch {
		case check.Handoff:
			continue
		case check.Err != nil || !check.Ready:
			return 0, false, check.Skipped, check.Err
		case check.Ready && !deadlineNotReached(reasonLabel, deadline):
			return kind, true, TimeoutResult{}, nil
		}

		// A finish can land while the deadline is still ahead. The wait rechecks
		// the record and publishes a queued finish so the record can close before
		// the deadline; the caller then skips the vote.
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
			// Sleep only while the wall clock is not yet past time(ConfirmedAtHeight)
			// by ExecutionTimeout, or while the map has no time for that height.
			// Waking up is another pass: the challenge opens once Decide says due.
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
			// Applied receipt: the executor now owes a finish. Keep waiting here
			// for the execution deadline so barrier holders never see this sleep.
			continue
		}
		// A queued confirm (not yet Started) ends the refusal wait; VoteTimeout
		// reports confirmed_before_vote. Do not treat that as an execution wait.
		return reason, true, TimeoutResult{}, nil
	}
}

// VoteTimeout collects timeout votes and submits MsgTimeoutInference for an
// already-due deadline. It must not sleep for a future protocol deadline.
// needsWait is true when a recovery receipt started the inference and the
// caller must WaitTimeoutDeadline again before an execution vote.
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
		// Applied receipt between Wait and Vote; caller must wait for execution.
		return TimeoutResult{Outcome: TimeoutOutcomeSkipped, DetailReason: TimeoutDetailDeadlineNotDue, Reason: "execution"}, true, nil
	}
	// Queued confirm stamp (not yet Started): refusal must not be voted, and we
	// must not sleep for execution here — same outcome as before the split.
	if reason == types.TimeoutReason_TIMEOUT_REASON_REFUSED && s.inferenceConfirmed(nonce, sendTime) {
		logging.Stage(ctx, "timeout_skipped", logFields("reason", TimeoutDetailConfirmedBeforeVote)...)
		return TimeoutResult{Outcome: TimeoutOutcomeSkipped, DetailReason: TimeoutDetailConfirmedBeforeVote}, false, fmt.Errorf("inference %d: confirmed before the refusal vote", nonce)
	}
	if reasonLabel, deadline := s.TimeoutDeadline(nonce, sendTime); deadlineNotReached(reasonLabel, deadline) {
		// Refuse to sleep under a caller that expected a due vote (e.g. drain
		// barrier). Gateway schedule loops wait off-barrier and retry.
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
			// The pending finish did not apply. It is not evidence the work
			// completed, so the vote still runs.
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
			// The send succeeded but the transaction did not land. Report it
			// rather than counting an applied timeout; the caller's control flow
			// is unchanged.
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
				// A recovered receipt starts the record; caller waits for the
				// execution deadline off any drain barrier.
				return result, true, nil
			}
			return result, false, nil
		}
		// The txs were returned but did not apply. They are not evidence the
		// work completed, so the vote stands.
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

// recoveryTxsForReason keeps the transactions a rejected vote can still
// sequence. A refusal carries the receipt (and a finish, when one verified).
// An execution timeout carries only a finish: a ConfirmStart cannot move a
// record that is already Started.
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

// recoveryLanded reports whether the published recovery changed the inference
// the way that reason requires. A finish that was copied but rejected by
// apply leaves the record Started, which is not recovery.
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

// timeoutDeadline is TimeoutDeadline. observeShadow is false for label checks
// such as inferenceConfirmed, which must not read the header map or record a
// mismatch on every receipt wake.
func (s *Session) timeoutDeadline(nonce uint64, sendTime time.Time, observeShadow bool) (string, time.Time) {
	label, deadline, snap := s.timeoutDeadlineLocked(nonce, sendTime)
	// The stamp row is compared after s.mu is released. StoredAt takes the
	// header map lock, and that lock must not nest under the session lock.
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

// legacyTimeoutDeadlineLocked is the devshard-0.2.x-v6 wall deadline.
// outcome.confirmedAt wins while that confirm is still queued or the record
// has started, then a started record's ConfirmedAt, otherwise sendTime.
// A zero sendTime uses StartedAt. A missing wall anchor stays ahead and is
// not the Unix epoch.
// A Pending record whose confirm was dropped is not a confirmation: the
// stored time is cleared and the deadline is the refusal arm. Both arms add
// TimeoutBuffer. It does not invent time.Now() and it does not read the
// header map for the deadline. The returned snap is the shadow comparison,
// resolved after the caller drops s.mu.
// Caller holds s.mu.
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

// legacyRefusalWall is the wall instant for a legacy refusal. A live attempt
// passes sendTime, including the Unix epoch, which is already past. A restart
// passes the zero Time and uses the record's StartedAt. The zero Time with
// no StartedAt is unarmed, not the epoch.
func legacyRefusalWall(sendTime time.Time, startedAt int64) time.Time {
	if !sendTime.IsZero() {
		return sendTime
	}
	if startedAt > 0 {
		return time.Unix(startedAt, 0)
	}
	return time.Time{}
}

// legacyDueLocked calls headertime.Due for the active legacy deadline.
// Extra is TimeoutBuffer. A missing anchor does not open. Caller holds s.mu.
// The Unix epoch is a real anchor and is already past. The zero Time is not.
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
	// The epoch is due, and it is not a stamp comparison point.
	return kind, deadline, s.legacyShadowSnapLocked(nonce, kind, wall, wall.Unix() <= 0, timeoutSeconds, rec)
}

// refusalDeadlineFor is the refusal deadline after a dropped receipt, using
// the same Due rules as TimeoutDeadline. Caller does not hold s.mu.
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

// OpenVoteDeadline is when a timeout of kind may first be voted for nonce, read
// from that vote's own clock: a queued confirm does not move a refusal to the
// execution deadline. It publishes nothing. open is false when the record no
// longer takes that vote.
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

// clockMismatchKey is one gateway mismatch sample: a nonce and a timeout kind.
type clockMismatchKey struct {
	nonce uint64
	kind  string
}

// legacyShadowSnap is the wall anchor and the stamp coordinates copied under
// s.mu. compare is false when there is no wall instant, or this nonce and
// kind were already recorded: those calls do not touch the header map.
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

// legacyShadowSnapLocked copies the shadow inputs. It does not call StoredAt.
// A carried ConfirmedAtTimeMs is the execution stamp, so the map is not needed.
// Caller holds s.mu.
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

// observeLegacyClockShadow compares the wall deadline with the stamp deadline.
// It reads the header map only once the wall arm is due, which is the decision
// the vote acts on. Polls while the wall arm is still ahead, and label checks
// such as inferenceConfirmed, do not get here. A missing stamp is remembered
// and is not a mismatch: legacy does not need the feed to open. Caller does
// not hold s.mu.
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
		// Remember the sample so a later poll does not read the map again.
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

// legacyShadowStamp resolves the stamp outside s.mu. Execution prefers a
// carried ConfirmedAtTimeMs over the map row.
func legacyShadowStamp(snap legacyShadowSnap) (stampMs int64, missing bool) {
	if snap.carriedMs > 0 {
		return snap.carriedMs, false
	}
	ms, ok := stampHeightTime(snap.store, snap.height, snap.hash)
	return ms, !ok
}

// refusalDeadlineLocked is the header-mode gateway refusal trigger.
// Active is stamp Decide from time(StartedAtHeight). A live sendTime does
// not open the challenge. TimeoutDeadline calls this only when
// HeightsyncTimeoutClock is set. Caller holds s.mu.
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

// executionDeadlineLocked is the header-mode gateway execution trigger.
// Active is stamp Decide. A carried ConfirmedAtTimeMs wins over the map.
// A stamp miss wakes on the feed poll; confirmed_at is only the feed-behind
// log, not Active due. TimeoutDeadline calls this only when
// HeightsyncTimeoutClock is set. Caller holds s.mu.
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
	// Stamp miss: Due wakes on FeedPoll. Stretch that wake while the local
	// confirm wall has not yet passed, and log feed-behind once it has.
	// The wall instant does not open the challenge.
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

// noteTimeoutClockEvalLocked records a legacy wall/stamp due mismatch once per
// nonce and kind. A refusal sample does not suppress a later execution sample.
// Caller holds s.mu.
func (s *Session) noteTimeoutClockEvalLocked(nonce uint64, kind string, wallUnix, stampMs int64, height uint64, eval headertime.DueEval) {
	if !eval.HasShadow || !eval.Mismatch {
		return
	}
	if !s.claimClockMismatchLocked(nonce, kind) {
		return
	}
	recordTimeoutClockMismatch("gateway", kind, s.escrowID, nonce, eval, wallUnix, stampMs, height)
}

// clockMismatchSeenLocked reports that this nonce and kind were already recorded.
// Caller holds s.mu.
func (s *Session) clockMismatchSeenLocked(nonce uint64, kind string) bool {
	if s.clockMismatchOnce == nil {
		return false
	}
	_, seen := s.clockMismatchOnce[clockMismatchKey{nonce: nonce, kind: kind}]
	return seen
}

// claimClockMismatchLocked marks this nonce and kind on the first call.
// Caller holds s.mu.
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

// headerAtHeight is the height-keyed map read. *headertime.Source implements
// it. A miss stays a miss: StoredAt does not ask the filler.
type headerAtHeight interface {
	StoredAt(height uint64) (headertime.Record, bool)
}

// floorStampCandidateLocked returns F(m).TimeMs when stamp height is exactly
// that floor height. Used as the optimistic ResolveObservedTimeMs candidate on
// map miss so compose carries the floor time instead of zero. Caller holds s.mu.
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

// resolveStampTimeLocked applies the optimistic map rule for a stamp the
// gateway is about to sign. candidate is an event/floor time when the map
// misses; 0 is allowed. Caller holds s.mu.
func (s *Session) resolveStampTimeLocked(height uint64, hash []byte, candidate int64) (int64, error) {
	var src heightsync.StoredStampTime
	if s.sm != nil {
		src, _ = s.sm.HeaderTimes().(heightsync.StoredStampTime)
	}
	return heightsync.ResolveObservedTimeMs(src, height, hash, candidate)
}

// warnConfirmTimeAgainstMapLocked logs when the header map has the confirm
// height and a different time. The deadline keeps ConfirmedAtTimeMs.
// Caller holds s.mu.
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

// confirmedHeightTimeLocked reads time(ConfirmedAtHeight) from the map.
// The caller holds s.mu. A confirm can sit below the running floor maximum
// and still have a row, so the floor index is not consulted. When the record
// carries ConfirmedAtBlockHash, a map row with a different hash is a miss
// (same rule as the verifier challenge stamp). It does not call
// AwaitHeaderTimeMs; executionDeadlineLocked already waits and retries.
func (s *Session) confirmedHeightTimeLocked(rec types.InferenceRecord) (int64, bool) {
	return s.stampHeightTimeLocked(rec.ConfirmedAtHeight, rec.ConfirmedAtBlockHash)
}

// startedHeightTimeLocked reads time(StartedAtHeight) from the map for the
// refusal restart path. Same StoredAt + hash rules as confirmedHeightTimeLocked.
// Caller holds s.mu.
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

// stampHeightTime reads one stored header. It does not take the session lock.
// A miss stays a miss: StoredAt does not ask the filler.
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

// legacyTimeoutDuration is the timeout plus TimeoutBuffer. A value that does
// not fit in a Duration saturates instead of wrapping into the past.
func legacyTimeoutDuration(timeoutSeconds int64) time.Duration {
	d := timeoutInterval(timeoutSeconds)
	if TimeoutBuffer > 0 && d <= time.Duration(math.MaxInt64)-TimeoutBuffer {
		d += TimeoutBuffer
	}
	return d
}

// timeoutInterval converts a protocol timeout in seconds. A value that does
// not fit in a Duration saturates instead of wrapping into the past.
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

// refusalPast reports the refusal inequality: wall clock is strictly past
// started_at + RefusalTimeout. A clock exactly on the deadline is not past it.
func refusalPast(now, deadline time.Time) bool {
	return now.After(deadline)
}

// deadlineNotReached is the vote gate. The deadline instant is due, matching
// the v6 wall check (now is not strictly before the deadline). Header mode
// places a not-yet result in the future and a due result in the past.
func deadlineNotReached(_ string, deadline time.Time) bool {
	return time.Now().Before(deadline)
}

// timeoutUnarmed reports that this inference can never grow a timeout.
// Legacy: the wall anchor for the record's status is missing. A missing
// height does not drop it. Header: no stamp height and no carried time.
// A missing header-map row stays armed and the completion retries.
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

	// ConfirmStart is queued from the receipt but often not composed yet.
	// VerifyErrorMiss rejects Pending as no_finish_tx (Started/Finished only),
	// and pairwise AB can leave a second nonce in flight so no heartbeat
	// drains the receipt first. Publish catch-up while the Finish stays pinned.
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

// inferenceConfirmed reports that a receipt with a confirmation stamp is known for nonce, either on
// the record or queued for the next diff. That is the moment the inference leaves the refusal path.
func (s *Session) inferenceConfirmed(nonce uint64, sendTime time.Time) bool {
	reason, _ := s.timeoutDeadline(nonce, sendTime, false)
	return reason != "refused"
}

// sleepRefusal waits until the refusal deadline. A receipt for this inference ends the wait early, and
// so does canceling ctx. It returns false in both of those cases; the caller tells them apart from ctx.
// done, when set, is the v6 close check: a queued finish can end the wait before the deadline.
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
		// The snapshot has to precede the check. A receipt in between closes the channel this
		// select is about to watch; one that landed earlier is visible to inferenceConfirmed.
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

// TimeoutHeartbeatInterval controls how often timeout_waiting logs are emitted.
var TimeoutHeartbeatInterval = 10 * time.Minute

// timeoutClosePollInterval is how often a deadline wait rechecks whether the
// record has already closed. Zero disables the recheck.
var timeoutClosePollInterval = 5 * time.Second

// sleepUntilDeadlineWithHeartbeat waits until deadline and returns true. It
// returns false when ctx ends first. done, when set, is polled; once it
// reports, the wait also returns true and the caller rechecks the record.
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

// Close stops the heartbeat loop (if started), releases host clients
// (PeerConn Attach/Watch), and closes the underlying storage, if any.
// Safe to call multiple times.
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

// closeHostClients Releases each unique RPCClient. HTTPClient and in-process
// stubs have no Close. RPCClient.Close is idempotent, so a shared pointer
// in several slots is safe to Close more than once.
func closeHostClients(clients []HostClient) {
	for _, c := range clients {
		if closer, ok := c.(interface{ Close() }); ok {
			closer.Close()
		}
	}
}

// TimeoutVerifier contacts a host for timeout verification votes.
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

// CollectTimeoutVotes contacts non-executor hosts to collect signed votes.
// Returns accept votes for MsgTimeoutInference and recovery txs copied from
// reject responses (typically the executor's MsgConfirmStart).
// Deduplicates verifiers by validator address to avoid duplicate votes
// when the same validator occupies multiple slots.
//
// Each verifier is sent only the diffs it is missing (diffsForHost). diffs is
// an optional overlay of extra diffs not yet in session history (tests); pass
// nil from HandleTimeout.
func (s *Session) CollectTimeoutVotes(
	ctx context.Context,
	inferenceID uint64,
	reason types.TimeoutReason,
	payload *host.InferencePayload,
	verifiers map[int]TimeoutVerifier, // hostIdx -> verifier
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
	// Cancel all in-flight verifier RPCs (and unblock any goroutines still
	// waiting in the per-verifier queue) once we return — typically because
	// the vote-weight threshold was met early. Without this, leftover
	// goroutines would keep occupying verifier-host queue slots and consume
	// outbound connections we no longer need.
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	// An execution vote never reads the prompt. Drop it before any verifier,
	// including an in-process one, so the body cannot leave this process.
	if reason == types.TimeoutReason_TIMEOUT_REASON_EXECUTION {
		payload = nil
	}

	// Determine executor slot and resolve its validator address.
	executorIdx := int(inferenceID % uint64(len(s.group)))
	executorAddr := s.group[executorIdx].ValidatorAddress

	// Dedup verifiers by address to avoid duplicate votes from multi-slot validators.
	// Pre-seed the executor's address so ALL slots owned by that validator are excluded,
	// not just the single executor index. This prevents a multi-slot executor from
	// voting on its own timeout through a different slot.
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
			// Serialize VerifyTimeout per verifier host so a single bad
			// executor producing many simultaneous timeouts cannot open
			// MaxConcurrentVerifierRPCs+ connections to any one verifier.
			// Cap the wait with VerifierQueueWaitTimeout so goroutines
			// don't accumulate indefinitely when a verifier is hung,
			// and so a vote that's already stale by the time it could
			// dequeue is suppressed instead of producing a stale RPC.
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

			// Defense-in-depth: the parent ctx may have been cancelled
			// (e.g. CollectTimeoutVotes early-exit on vote-weight
			// threshold met) during the final moments of the queue wait.
			// Skip the RPC so we neither waste the verifier's time nor
			// the slot we just acquired.
			if err := ctx.Err(); err != nil {
				results <- voteResult{err: fmt.Errorf("%w: %w", errVoteNotSent, err), verifierIdx: av.idx, verifierAddr: av.verifierAddr}
				return
			}

			arts := firstTimeoutArtifacts(artifacts)
			catchUp, err := s.catchUpForVote(ctx, av.idx, diffs, func(catchUp []types.Diff) (bool, error) {
				return transport.VerifyTimeoutFits(s.escrowID, inferenceID, reason, payload, catchUp)
			})
			if err != nil {
				results <- voteResult{err: fmt.Errorf("catch up verifier: %w", err), verifierIdx: av.idx, verifierAddr: av.verifierAddr}
				return
			}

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
			// The slot is held and a vote is idempotent, so an unanswered request is asked once more.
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
				results <- voteResult{verifierIdx: av.idx, verifierAddr: av.verifierAddr, mempool: mempool, rejectCause: rejectCause} // nil vote, no error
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
			continue // skip failed hosts
		}
		if res.vote != nil {
			// Verify before counting. An unverified vote must never contribute
			// weight, reach the quorum decision, or trigger the early exit
			// below: applyTimeout rejects the whole MsgTimeoutInference on the
			// first bad vote, so a single spoofed slot would otherwise discard
			// an honest quorum that was still in flight.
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
			catchUp, err := s.catchUpForVote(ctx, av.idx, diffs, func(catchUp []types.Diff) (bool, error) {
				return transport.VerifyErrorMissFits(s.escrowID, inferenceID, artifacts, catchUp)
			})
			if err != nil {
				results <- voteResult{err: fmt.Errorf("catch up verifier: %w", err), verifierIdx: av.idx, verifierAddr: av.verifierAddr}
				return
			}
			accept, sig, voterSlot, mempool, rejectCause, err := av.verifier.VerifyErrorMiss(ctx, inferenceID, catchUp, artifacts)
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

// catchUpDiffsForVerifier returns diffs this host has not yet been sent, at
// most one chunk. A verifier further behind is caught up in chunks first.
func (s *Session) catchUpDiffsForVerifier(ctx context.Context, hostIdx int) ([]types.Diff, error) {
	s.mu.Lock()
	target := s.nonce
	s.mu.Unlock()
	return s.catchUpForSend(ctx, hostIdx, target)
}

// catchUpForVote separates the signed diff tail from an otherwise oversized
// v7 verification request using the existing chat catch-up path.
func (s *Session) catchUpForVote(ctx context.Context, hostIdx int, extra []types.Diff, fits func([]types.Diff) (bool, error)) ([]types.Diff, error) {
	tail, err := s.catchUpDiffsForVerifier(ctx, hostIdx)
	if err != nil {
		return nil, err
	}
	diffs := mergeTimeoutCatchUpDiffs(tail, extra)
	if !types.RequiresMainnetHeightProof(s.sm.ProtocolVersion()) {
		return diffs, nil
	}
	ok, err := fits(diffs)
	if ok || err != nil {
		return diffs, err
	}
	ok, err = fits(extra)
	if err != nil {
		return nil, err
	}
	if !ok || len(tail) == 0 {
		return nil, transport.ErrVerifyRequestTooLarge
	}
	run := s.startHostCatchUp(hostIdx, tail[len(tail)-1].Nonce)
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-run.done:
		return extra, run.err
	}
}

// mergeTimeoutCatchUpDiffs prefers the per-verifier catch-up set and appends
// any extra diffs (tests injecting unpublished diffs) whose nonce is not already
// present. Production HandleTimeout passes extra=nil so a long-lived session
// does not put the full history on the verify-timeout body beside the error payload.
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

// HasSufficientTimeoutVotes returns true if the accept votes exceed the vote
// threshold. Votes must already have been verified against their responder --
// CollectTimeoutVotes only returns verified votes -- since this counts the
// weight of whatever slot each vote claims.
//
// Weight is deduplicated by validator address, matching applyTimeout: one
// address cannot contribute its slot count more than once regardless of how
// many of its slots appear in the vote list.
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
