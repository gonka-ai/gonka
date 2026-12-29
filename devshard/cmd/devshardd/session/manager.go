package session

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/sync/singleflight"

	"connectrpc.com/connect"
	"github.com/labstack/echo/v4"

	"common/logging"
	"common/storage/payloads"
	"common/utils"
	validationpkg "common/validation"

	"github.com/productscience/inference/devshardversion"
	"github.com/productscience/inference/x/inference/calculations"
	inferenceTypes "github.com/productscience/inference/x/inference/types"

	"common/chainoracle/blocks"
	devshardpkg "devshard"
	"devshard/bridge"
	"devshard/chainoracle/blocks/headertime"
	"devshard/heightsync"
	"devshard/host"
	"devshard/hostevents"
	"devshard/observability"
	"devshard/runtimeparams"
	devshardserver "devshard/server"
	"devshard/signing"
	"devshard/state"
	"devshard/storage"
	"devshard/transport"
	"devshard/transport/rpcpb"
	"devshard/transport/rpcserver"
	"devshard/types"
)

// HostManager manages per-escrow devshard sessions with lazy creation.
type HostManager struct {
	sessionsMutex      sync.RWMutex
	sessions           map[string]*transport.Server
	resolutionFailures map[string]resolutionFailure
	escrowLookupMu     sync.Mutex
	escrowLookups      map[string]escrowLookupEntry
	escrowLookupPeer   map[string][]time.Time
	escrowLookupFloor  []time.Time
	// knownCreators are signers that own a session here or proved creatorship
	// on a lookup. Their lookups skip escrowLookupFloor.
	knownCreators map[string]time.Time
	// rosterEscrows keeps chain escrows inside retention (current epoch and
	// the two before it). Unknown ids stay in escrowLookups.
	rosterEscrows map[string]*rosterEscrow
	sf            singleflight.Group

	store              storage.Storage
	signer             *signing.Secp256k1Signer
	verifier           signing.Verifier
	engine             devshardpkg.InferenceEngine
	validator          devshardpkg.ValidationEngine
	validationRecorder devshardpkg.ValidationCompletionRecorder
	boundVersion       string
	bridge             bridge.MainnetBridge
	// warmKeys is the host's grant source: every MsgWarmKeyBind a session
	// applies is confirmed against it, and the bindings of a restored
	// snapshot are confirmed the same way. Nil skips the confirmation
	// (tests without a chain).
	warmKeys     bridge.WarmKeyGrantSource
	payloadStore PayloadStore
	recorder     PayloadAuthClient
	availability devshardpkg.AvailabilityProvider
	maxNonce     devshardpkg.MaxNonceProvider
	params       runtimeparams.Provider
	maxBodySize  int64

	recoveryGate   recoveryGate
	backlogDrained atomic.Bool
	recoveryCounts recoveryCounters

	// obsGate is the same value as store, kept typed so obs rebuilds can run
	// against the wrapped store while the live writes queue.
	obsGate     *storage.ObsRepairGate
	obsRepairWG sync.WaitGroup

	statsMu              sync.Mutex
	statsShardsCache     *statsShardsResponse
	statsShardsCached    time.Time
	statsDetailsCache    map[string]statsShardDetailCache
	statsNegativeCache   map[string]statsNegativeCacheEntry
	statsRPCCache        []byte
	statsRPCCached       time.Time
	statsRPCCachedMinute int64

	binaryVersion string

	// Testenv-only payload withholding (DEVSHARD_TESTENV_PAYLOAD_*). Zero status is off.
	payloadFaultStatus int
	payloadFaultAddr   string

	// Height-sync scheduler (NodeManager GetBlockHeader or chain client). Nil when neither is available.
	chainOracle      blocks.BlockOracle
	headerTimes      *headertime.Source
	hostEvents       *hostevents.Poller
	heightSync       *heightsync.AnchorScheduler
	heightSyncCloser func()
	heightSyncTip    interface{ Observe(h *blocks.Header) }
	// cometLiveness is captured at wiring so CloseHeightSync can drop the
	// scheduler without racing the chain-events goroutine.
	cometLiveness func(bool)

	rpcAuth       atomic.Pointer[rpcserver.PeerAuthHandler]
	rpcAuthOnce   sync.Once
	rpcAuthClosed atomic.Bool
}

const (
	recoverSessionsConcurrency = 8
	resolutionFailureTTL       = 30 * time.Second
	// notFoundResolutionTTL bounds a miss that another replica may have
	// filled in. Five seconds still collapses a retry onto one GetSessionMeta.
	// Other failures stay on resolutionFailureTTL; settled and conflicts stay
	// on permanentFailureTTL.
	notFoundResolutionTTL = 5 * time.Second
	permanentFailureTTL   = 10 * time.Minute
	maxResolutionFailures = 1024
	// resolutionFailureLowWater is the size the tombstone map is trimmed to
	// once it exceeds maxResolutionFailures. Trimming below the cap amortises
	// the eviction sort over many inserts; trimming exactly to the cap would
	// re-sort on every insert while the map sits at the bound, and that sort
	// runs under the sessionsMutex write lock that all lookups contend on.
	resolutionFailureLowWater = maxResolutionFailures * 3 / 4

	// recoveryEscrowCheckTimeout bounds the per-session chain query that
	// RecoverSessions makes before replaying a locally-active row.
	recoveryEscrowCheckTimeout = 5 * time.Second
	// recoveryEscrowCheckBudget bounds those queries in aggregate. Recovery is
	// synchronous in host startup and a host can hold many sessions, so a
	// per-call timeout alone would still let an unresponsive chain add
	// sessions*timeout to boot. Past the budget the remaining escrows skip the
	// check and recover, same as any other query failure.
	recoveryEscrowCheckBudget = 30 * time.Second
)

type resolutionFailure struct {
	err       error
	expiresAt time.Time
}

// recoveryCounters is the recovery progress /ready reports. They were log-only
// on the completion line, which made "drained with three corrupt sessions"
// indistinguishable from a clean boot to anything watching a rolling update.
//
// repairs counts in-flight validation-obs / sealed-index rebuilds. A
// full-replay escrow is published long before that work finishes, and a
// cutover that treated that as warm would route traffic at a host mid-wipe.
type recoveryCounters struct {
	total          atomic.Int64
	recovered      atomic.Int64
	failed         atomic.Int64
	versionSkipped atomic.Int64
	cancelled      atomic.Int64
	repairs        atomic.Int64
}

// RecoveryProgress is the /ready body's view of session recovery. Complete is
// what a version cutover polls; the counters say why it is not true yet.
type RecoveryProgress struct {
	Complete       bool  `json:"recovery_complete"`
	Total          int64 `json:"sessions_total"`
	Recovered      int64 `json:"sessions_recovered"`
	Failed         int64 `json:"sessions_failed"`
	VersionSkipped int64 `json:"sessions_version_skipped"`
	Pending        int64 `json:"sessions_pending"`
}

// recoveryGate lets sessions a live caller asked for jump ahead of the cold
// recovery backlog. Every escrow that reaches getOrCreate is remembered for the
// rest of the recovery window, which does two things: the queue hands those
// escrows out first, and a worker already recovering one of them keeps running
// instead of parking, since that work is exactly what the caller is waiting on.
// Only workers about to pick up a cold session park while a request is
// in flight, so a request waits at most for the cold sessions already running.
type recoveryGate struct {
	mu        sync.Mutex
	cond      *sync.Cond
	inFlight  int
	requested map[string]struct{}
	order     []string
	stopped   bool
}

// maxRequestedRecoveryEscrows bounds the demand set. Past the cap the oldest
// demand is dropped so a later genuine request still enters.
const maxRequestedRecoveryEscrows = 4096

// condLocked lazily builds the cond so a zero-value HostManager still works.
func (g *recoveryGate) condLocked() *sync.Cond {
	if g.cond == nil {
		g.cond = sync.NewCond(&g.mu)
	}
	return g.cond
}

// begin marks an escrow as demanded and records an in-flight on-demand load.
// The broadcast lets a worker parked on this escrow notice it is now
// prioritized and resume instead of waiting for the request to finish.
func (g *recoveryGate) begin(escrowID string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.requested == nil {
		g.requested = make(map[string]struct{})
	}
	if _, exists := g.requested[escrowID]; !exists {
		for len(g.requested) >= maxRequestedRecoveryEscrows && len(g.order) > 0 {
			old := g.order[0]
			g.order = g.order[1:]
			delete(g.requested, old)
		}
		g.requested[escrowID] = struct{}{}
		g.order = append(g.order, escrowID)
	}
	g.inFlight++
	g.condLocked().Broadcast()
}

// end releases one on-demand load. The escrow stays in the demand set so a
// later backlog pass still treats it as warm.
func (g *recoveryGate) end() {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.inFlight > 0 {
		g.inFlight--
	}
	if g.inFlight == 0 {
		g.condLocked().Broadcast()
	}
}

// isRequested reports whether a live caller has asked for this escrow.
func (g *recoveryGate) isRequested(escrowID string) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	_, ok := g.requested[escrowID]
	return ok
}

// firstRemainingRequested is the demand lookup for recoveryQueue: O(demand),
// not O(backlog). Which demanded escrow is chosen is unspecified; any remaining
// demanded ID beats cold list order.
func (g *recoveryGate) firstRemainingRequested(remaining map[string]storage.ActiveSession) (string, bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	for id := range g.requested {
		if _, ok := remaining[id]; ok {
			return id, true
		}
	}
	return "", false
}

// waitTurn parks a background worker that is about to recover a cold session
// while on-demand loads are in flight. Workers assigned an already-demanded
// escrow are never parked: pausing them would only delay the caller.
func (g *recoveryGate) waitTurn(escrowID string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	for !g.stopped {
		if _, prioritized := g.requested[escrowID]; prioritized {
			return
		}
		if g.inFlight == 0 {
			return
		}
		g.condLocked().Wait()
	}
}

// stop releases parked workers so shutdown cannot block behind the gate.
func (g *recoveryGate) stop() {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.stopped = true
	g.condLocked().Broadcast()
}

// recoveryQueue hands backlog sessions to the recovery workers, preferring
// escrows a live caller has already asked for. Requests that arrive mid
// recovery reorder whatever is left, so demand keeps overtaking cold sessions
// instead of being fixed at startup.
//
// Remaining sessions are indexed by ID once at construction. next() walks the
// (bounded) demand set and looks those IDs up, rather than scanning the
// backlog to ask whether each row is demanded.
type recoveryQueue struct {
	mu       sync.Mutex
	byID     map[string]storage.ActiveSession
	order    []string
	cold     int
	demanded func(remaining map[string]storage.ActiveSession) (string, bool)
}

func newRecoveryQueue(sessions []storage.ActiveSession, demanded func(map[string]storage.ActiveSession) (string, bool)) *recoveryQueue {
	byID := make(map[string]storage.ActiveSession, len(sessions))
	order := make([]string, len(sessions))
	for i, s := range sessions {
		byID[s.EscrowID] = s
		order[i] = s.EscrowID
	}
	return &recoveryQueue{byID: byID, order: order, demanded: demanded}
}

func (q *recoveryQueue) takeLocked(id string) (storage.ActiveSession, bool) {
	sess, ok := q.byID[id]
	if !ok {
		return storage.ActiveSession{}, false
	}
	delete(q.byID, id)
	return sess, true
}

// next returns the highest-priority remaining session, or false when drained.
func (q *recoveryQueue) next() (storage.ActiveSession, bool) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if len(q.byID) == 0 {
		return storage.ActiveSession{}, false
	}
	if q.demanded != nil {
		if id, ok := q.demanded(q.byID); ok {
			if sess, taken := q.takeLocked(id); taken {
				return sess, true
			}
		}
	}
	for q.cold < len(q.order) {
		id := q.order[q.cold]
		q.cold++
		if sess, ok := q.takeLocked(id); ok {
			return sess, true
		}
	}
	return storage.ActiveSession{}, false
}

func (q *recoveryQueue) remaining() int {
	q.mu.Lock()
	defer q.mu.Unlock()
	return len(q.byID)
}

func NewHostManager(
	store storage.Storage,
	signer *signing.Secp256k1Signer,
	engine devshardpkg.InferenceEngine,
	validator devshardpkg.ValidationEngine,
	validationRecorder devshardpkg.ValidationCompletionRecorder,
	boundVersion string,
	br bridge.MainnetBridge,
	ps PayloadStore,
	recorder PayloadAuthClient,
) *HostManager {
	faultStatus, faultAddr := payloadFaultFromEnv()
	if faultStatus > 0 {
		slog.Warn("devshardd: payload fault injection active; testenv build only",
			"http_status", faultStatus, "only_validator", faultAddr)
	}
	// Everything downstream (hosts, state machines, transport) writes through
	// the gate, which is a pass-through until a rebuild claims an escrow.
	gate := storage.NewObsRepairGate(store)
	return &HostManager{
		sessions:           make(map[string]*transport.Server),
		resolutionFailures: make(map[string]resolutionFailure),
		escrowLookups:      make(map[string]escrowLookupEntry),
		escrowLookupPeer:   make(map[string][]time.Time),
		knownCreators:      make(map[string]time.Time),
		rosterEscrows:      make(map[string]*rosterEscrow),
		store:              gate,
		obsGate:            gate,
		signer:             signer,
		verifier:           signing.NewSecp256k1Verifier(),
		engine:             engine,
		validator:          validator,
		validationRecorder: validationRecorder,
		boundVersion:       boundVersion,
		bridge:             br,
		payloadStore:       ps,
		recorder:           recorder,
		statsDetailsCache:  make(map[string]statsShardDetailCache),
		statsNegativeCache: make(map[string]statsNegativeCacheEntry),
		payloadFaultStatus: faultStatus,
		payloadFaultAddr:   faultAddr,
		maxBodySize:        transport.DefaultMaxBodySize,
	}
}

// SetAvailabilityProvider gates completion requests on devshard_requests_enabled.
// SetWarmKeyGrantSource installs the chain's warm-key log view that binds
// are confirmed against. Call before sessions are created or recovered.
func (m *HostManager) SetWarmKeyGrantSource(src bridge.WarmKeyGrantSource) {
	m.warmKeys = src
}

// warmKeySMOpts are the state-machine options every session gets for warm
// keys: the grant source for local admission and, when the manager has one,
// the chain-log confirmation of binds.
func (m *HostManager) warmKeySMOpts() []state.SMOption {
	opts := []state.SMOption{state.WithWarmKeyResolver(m.bridge.VerifyWarmKey)}
	if m.warmKeys != nil {
		src := m.warmKeys
		opts = append(opts, state.WithWarmKeyHeightSource(func(cold, warm string, id uint64, height int64, t time.Time) (bool, error) {
			return bridge.CheckWarmKeyAtHeight(src, cold, warm, id, height, t)
		}, func(cold string) uint64 { return bridge.WarmKeyRevision(src, cold) }))
		opts = append(opts, state.WithWarmKeyConfirmer(func(cold, warm string, id uint64) error {
			return bridge.ConfirmWarmKeyBind(src, cold, warm, id)
		}))
	}
	return opts
}

func (m *HostManager) SetAvailabilityProvider(p devshardpkg.AvailabilityProvider) {
	m.availability = p
}

func (m *HostManager) hostRPCAddress() string {
	if m.recorder != nil {
		if addr := strings.TrimSpace(m.recorder.GetAccountAddress()); addr != "" {
			return addr
		}
	}
	if m.signer != nil {
		return m.signer.Address()
	}
	return ""
}

func (m *HostManager) allowRPCPeer(ctx context.Context, addr string) (bool, error) {
	escrowID := rpcserver.EscrowIDFromContext(ctx)
	srv, err := m.SessionServerExisting(escrowID)
	if err == nil {
		if srv == nil {
			return false, storage.ErrSessionNotFound
		}
		return srv.AllowsSender(addr), nil
	}
	if !errors.Is(err, storage.ErrSessionNotFound) {
		return false, err
	}
	if m.bridge == nil {
		return false, err
	}
	escrow, _, gerr := m.loadRosterEscrow(escrowID, addr)
	if gerr != nil {
		if errors.Is(gerr, storage.ErrEpochPruned) {
			return false, nil
		}
		return false, fmt.Errorf("get escrow: %w", gerr)
	}
	if escrow == nil {
		return false, err
	}
	if escrow.Settled {
		m.rememberResolutionFailure(escrowID, bridge.ErrEscrowSettled, time.Now())
		return false, fmt.Errorf("%w: escrow %s", bridge.ErrEscrowSettled, escrowID)
	}
	if !escrowLookupEligible(escrow, nil, addr) {
		return false, nil
	}
	// Current and current-1 admit Attach so GetPayload on that same escrow
	// can run. current-2 stays cached and does not admit. An unknown clock
	// keeps the door open.
	if !m.attachDoorOpen(escrow.EpochID) {
		return false, nil
	}
	return true, nil
}

func escrowNotOpen(escrowID string, err error) (*transport.Server, error) {
	return nil, fmt.Errorf("escrow %s is not open on this host: %w", escrowID, err)
}

// StorageReady reports whether the backing storage is ready to serve. When the
// store does not expose readiness (e.g. pure SQLite), it is considered ready.
func (m *HostManager) StorageReady() bool {
	if r, ok := m.store.(interface{ Ready() bool }); ok {
		return r.Ready()
	}
	return true
}

// StorageFatalErrors reports storage failures that require replacing this
// devshardd process rather than waiting for readiness recovery.
func (m *HostManager) StorageFatalErrors() <-chan error {
	if reporter, ok := m.store.(interface{ FatalErrors() <-chan error }); ok {
		return reporter.FatalErrors()
	}
	return nil
}

// StorageProof uses the same storage object as inference and session traffic.
// Deployment checks therefore cannot accidentally validate a separate pool.
func (m *HostManager) StorageProof(
	ctx context.Context,
	operation storage.ProofOperation,
	nonce string,
) (storage.StorageProof, error) {
	provider, ok := m.store.(storage.ProofProvider)
	if !ok {
		return storage.StorageProof{}, errors.New("postgres storage proof is unavailable")
	}
	return provider.StorageProof(ctx, operation, nonce)
}

// SetMaxNonceProvider enforces chain max_nonce on every host.
func (m *HostManager) SetMaxNonceProvider(p devshardpkg.MaxNonceProvider) {
	m.maxNonce = p
}

// SetParamsProvider overlays runtime height-sync scheduling knobs on new and
// recovered sessions. Evaluation knobs stay compiled inside HeartbeatConfigFromSnapshot.
func (m *HostManager) SetParamsProvider(p runtimeparams.Provider) {
	m.params = p
}

// SetBinaryVersion sets the link-time / log build id exposed on stats endpoints
// (same value as --print-binary-version / DEVSHARD_BINARY_LOG_VERSION).
func (m *HostManager) SetBinaryVersion(v string) {
	m.binaryVersion = strings.TrimSpace(v)
}

// CloseHosts cancels in-flight Validate and waits for workers to Release
// pending leases, without closing storage. Shutdown must do this before
// closing the ML client or store so the DELETE still has a live pool.
func (m *HostManager) CloseHosts() {
	m.sessionsMutex.Lock()
	sessions := make(map[string]*transport.Server, len(m.sessions))
	for escrowID, srv := range m.sessions {
		sessions[escrowID] = srv
	}
	m.sessions = make(map[string]*transport.Server)
	m.sessionsMutex.Unlock()

	for escrowID, srv := range sessions {
		if srv == nil {
			continue
		}
		closeTransportServer(srv)
		observability.DeleteEscrowMetrics(escrowID)
	}
}

// Close stops all live session hosts and releases storage resources.
func (m *HostManager) Close() error {
	m.ClosePeerRPC()
	m.CloseHosts()
	m.CloseHeightSync()
	return m.store.Close()
}

// SessionServer resolves or creates the per-escrow transport server.
// Prefer BindOwnerChat for HTTP chat; this remains for tests and explicit bind.
func (m *HostManager) SessionServer(escrowID string) (*transport.Server, error) {
	return m.getOrCreate(escrowID, nil)
}

// SessionServerExisting returns a live or recovered session server.
// It never CreateSession / binds a protocol version. Missing sessions return
// storage.ErrSessionNotFound.
func (m *HostManager) SessionServerExisting(escrowID string) (*transport.Server, error) {
	if srv, ok := m.existingServer(escrowID); ok {
		return srv, nil
	}
	now := time.Now()
	if err := m.cachedResolutionFailure(escrowID, now); err != nil {
		return nil, err
	}
	// Peek the store before occupying the recovery gate. A miss must not
	// fill the demand set or park cold recovery.
	if err := devshardpkg.ValidateEscrowID(escrowID); err != nil {
		return nil, err
	}
	if _, err := m.store.GetSessionMeta(escrowID); err != nil {
		err = fmt.Errorf("get session meta: %w", err)
		m.rememberResolutionFailure(escrowID, err, now)
		return nil, err
	}
	m.recoveryGate.begin(escrowID)
	defer m.recoveryGate.end()
	srv, err := m.recoverAndStoreSession(escrowID)
	if err != nil {
		m.rememberResolutionFailure(escrowID, err, now)
		return nil, err
	}
	return srv, nil
}

// ReloadStaleSession drops a live session whose in-memory nonce fell behind
// the shared store (the overlap-warm case) and recovers it again. A client
// that keeps sending a nonce that is simply wrong hits RememberStaleNonce
// after the retry still fails, so this cannot spin on every request.
func (m *HostManager) ReloadStaleSession(escrowID string, stale *transport.Server) (*transport.Server, error) {
	now := time.Now()
	if err := m.cachedResolutionFailure(escrowID, now); err != nil {
		return nil, err
	}
	m.evictSession(escrowID, stale)
	m.recoveryGate.begin(escrowID)
	defer m.recoveryGate.end()
	srv, err := m.recoverAndStoreSession(escrowID)
	if err != nil {
		m.rememberResolutionFailure(escrowID, err, now)
		return nil, err
	}
	logging.Info("recovered stale in-memory session", inferenceTypes.System, "escrow_id", escrowID)
	return srv, nil
}

// RememberStaleNonce negative-caches a nonce mismatch that survived a reload,
// so a bogus client cannot evict-and-recover on every request. Short TTL: a
// genuine catch-up during overlap is not a permanent failure.
func (m *HostManager) RememberStaleNonce(escrowID string) {
	m.rememberResolutionFailure(escrowID, types.ErrInvalidNonce, time.Now())
}

func (m *HostManager) evictSession(escrowID string, stale *transport.Server) {
	m.sessionsMutex.Lock()
	current, ok := m.sessions[escrowID]
	if !ok || (stale != nil && current != stale) {
		m.sessionsMutex.Unlock()
		return
	}
	delete(m.sessions, escrowID)
	m.sessionsMutex.Unlock()
	closeTransportServer(current)
	observability.DeleteEscrowMetrics(escrowID)
}

// ownerEscrow is the chain record for an owner bind with no local session.
// A fresh escrow_cache row decides the lane before any charge: a row naming
// another creator refuses without a query, and a row naming addr takes the
// uncharged fetchOwnerEscrow. Only an id with no row goes through the
// unknown-id budget.
func (m *HostManager) ownerEscrow(escrowID, addr string) (*bridge.EscrowInfo, error) {
	warmed := m.warmedEscrow(escrowID)
	switch {
	case warmed == nil || warmed.CreatorAddress == "":
		return m.fetchEscrowForBind(escrowID, addr)
	case warmed.CreatorAddress != addr:
		return nil, nil
	default:
		return m.fetchOwnerEscrow(escrowID, addr)
	}
}

// sessionForOwner is BindOwnerChat without POST auth: Existing + IsOwner,
// or CreateSession only when addr is the escrow creator. Slot members
// get (nil, nil). Chat and height-sync seed use this.
// ChallengeReceipt, VerifyTimeout, and VerifyErrorMiss use sessionForStartProof
// so a peer cannot pick the version: a cold host binds only from the
// creator-signed MsgStartInference in the diffs.
func (m *HostManager) sessionForOwner(escrowID, addr string) (*transport.Server, error) {
	srv, err := m.SessionServerExisting(escrowID)
	if err == nil {
		if !srv.IsOwner(addr) {
			return nil, nil
		}
		return srv, nil
	}
	if !errors.Is(err, storage.ErrSessionNotFound) {
		return nil, err
	}

	escrow, err := m.ownerEscrow(escrowID, addr)
	if errors.Is(err, bridge.ErrEscrowLookupLimited) {
		logging.Warn("owner escrow lookup limited", inferenceTypes.System,
			"escrow_id", escrowID, "owner", addr)
	}
	if err != nil {
		return nil, fmt.Errorf("get escrow: %w", err)
	}
	if escrow == nil || escrow.CreatorAddress == "" || addr != escrow.CreatorAddress {
		return nil, nil
	}
	if escrow.Settled {
		m.rememberResolutionFailure(escrowID, bridge.ErrEscrowSettled, time.Now())
		return nil, fmt.Errorf("%w: escrow %s", bridge.ErrEscrowSettled, escrowID)
	}

	// Pass the already-fetched escrow so create() does not GetEscrow again.
	srv, err = m.getOrCreate(escrowID, escrow)
	if err != nil {
		return nil, err
	}
	if !srv.IsOwner(addr) {
		return nil, nil
	}
	return srv, nil
}

// BindOwnerChat verifies the request as the escrow owner (gateway), then
// returns an existing session or binds a new one with this process's
// boundVersion. Auth context (sender + body) is injected for HandleInference.
func (m *HostManager) BindOwnerChat(c echo.Context) (*transport.Server, error) {
	escrowID := c.Param("id")
	if err := devshardpkg.ValidateEscrowID(escrowID); err != nil {
		return nil, echo.NewHTTPError(http.StatusBadRequest, err.Error())
	}
	addr, body, err := transport.VerifyPOSTAuth(c, m.verifier, escrowID, m.maxBodySize)
	if err != nil {
		return nil, err
	}

	srv, err := m.sessionForOwner(escrowID, addr)
	if err != nil {
		return nil, err
	}
	if srv == nil {
		return nil, echo.NewHTTPError(http.StatusForbidden, "restricted to escrow owner")
	}
	transport.InjectAuthContext(c, addr, body)
	return srv, nil
}

// BindGroupPeer authenticates a creator or slot member. Gossip / repair use an
// existing session only. Challenge / verify may CreateSession when the body
// carries a gateway-signed MsgStartInference whose protocol_version matches
// this child's boundVersion.
func (m *HostManager) BindGroupPeer(c echo.Context) (*transport.Server, error) {
	escrowID := c.Param("id")
	if err := devshardpkg.ValidateEscrowID(escrowID); err != nil {
		return nil, echo.NewHTTPError(http.StatusBadRequest, err.Error())
	}
	addr, body, err := transport.VerifyPOSTAuth(c, m.verifier, escrowID, m.maxBodySize)
	if err != nil {
		return nil, err
	}
	srv, err := m.bindGroupPeerFromBody(escrowID, addr, body)
	if err != nil {
		return nil, err
	}
	if srv == nil {
		return nil, echo.NewHTTPError(http.StatusForbidden, "sender not in group")
	}
	transport.InjectAuthContext(c, addr, body)
	return srv, nil
}

// HandleSettlementFinalized marks the session inactive and drops the live
// transport server so RecoverSessions will not resurrect settled escrows.
func (m *HostManager) HandleSettlementFinalized(escrowID string) error {
	m.sessionsMutex.Lock()
	srv, hadSession := m.sessions[escrowID]
	delete(m.sessions, escrowID)
	m.sessionsMutex.Unlock()
	if hadSession {
		closeTransportServer(srv)
		observability.DeleteEscrowMetrics(escrowID)
	}

	// Negative-cache so a concurrent/next bind does not recoverStoredSession
	// the just-settled row (getOrCreate also rejects non-active meta).
	m.rememberResolutionFailure(escrowID, bridge.ErrEscrowSettled, time.Now())

	if err := m.store.MarkSettled(escrowID); err != nil {
		if errors.Is(err, storage.ErrSessionNotFound) && !hadSession {
			return nil
		}
		return err
	}
	return nil
}

// getOrCreate returns a live session, recovering from store or creating.
// When escrow is non-nil (BindOwnerChat / start-proof bind),
// create reuses it and skips a second bridge.GetEscrow.
func (m *HostManager) getOrCreate(escrowID string, escrow *bridge.EscrowInfo) (*transport.Server, error) {
	if srv, ok := m.existingServer(escrowID); ok {
		return srv, nil
	}
	if err := m.cachedCreateBlockingFailure(escrowID, time.Now()); err != nil {
		return nil, err
	}

	v, err, _ := m.sf.Do(escrowID, func() (interface{}, error) {
		if srv, ok := m.existingServer(escrowID); ok {
			return srv, nil
		}
		if err := m.cachedCreateBlockingFailure(escrowID, time.Now()); err != nil {
			return nil, err
		}

		// Prefer recovering an already-bound session over CreateSession.
		srv, obsRepair, err := func() (*transport.Server, *obsRepairJob, error) {
			m.recoveryGate.begin(escrowID)
			defer m.recoveryGate.end()
			return m.recoverStoredSession(escrowID)
		}()
		if err == nil {
			installed, storeErr := m.storeSessionIfAbsent(escrowID, srv)
			if storeErr != nil {
				return nil, storeErr
			}
			m.startObsRepair(escrowID, obsRepair)
			return installed, nil
		}
		if !errors.Is(err, storage.ErrSessionNotFound) {
			return nil, err
		}

		srv, err = m.create(escrowID, escrow)
		if err != nil {
			return nil, err
		}

		installed, storeErr := m.storeSessionIfAbsent(escrowID, srv)
		if storeErr != nil {
			return nil, storeErr
		}
		return installed, nil
	})

	if err != nil {
		m.rememberResolutionFailure(escrowID, err, time.Now())
		return nil, err
	}
	return v.(*transport.Server), nil
}

func (m *HostManager) cachedResolutionFailure(escrowID string, now time.Time) error {
	m.sessionsMutex.Lock()
	defer m.sessionsMutex.Unlock()
	cached, ok := m.resolutionFailures[escrowID]
	if !ok {
		return nil
	}
	if !now.Before(cached.expiresAt) {
		delete(m.resolutionFailures, escrowID)
		return nil
	}
	return cached.err
}

// cachedCreateBlockingFailure is the tombstone getOrCreate honors.
// SessionServerExisting caches a miss so GET /signatures does not recover
// on every request. BindOwnerChat and ChallengeReceipt start-proof bind
// call Existing first, then getOrCreate; that miss must not block CreateSession.
func (m *HostManager) cachedCreateBlockingFailure(escrowID string, now time.Time) error {
	err := m.cachedResolutionFailure(escrowID, now)
	if errors.Is(err, storage.ErrSessionNotFound) {
		return nil
	}
	return err
}

func (m *HostManager) rememberResolutionFailure(escrowID string, err error, now time.Time) {
	if err == nil {
		return
	}
	ttl := resolutionFailureTTL
	switch {
	case isPermanentResolutionFailure(err):
		ttl = permanentFailureTTL
	case errors.Is(err, storage.ErrSessionNotFound):
		ttl = notFoundResolutionTTL
	}
	m.sessionsMutex.Lock()
	m.resolutionFailures[escrowID] = resolutionFailure{err: err, expiresAt: now.Add(ttl)}
	if len(m.resolutionFailures) > maxResolutionFailures {
		m.sweepExpiredResolutionFailuresLocked(now)
		// Sweeping only drops expired entries, so it cannot hold the bound on
		// its own: settlement events arrive for every escrow this host holds a
		// slot in, each parking a live 10-minute tombstone. Evict the entries
		// closest to expiry so a burst cannot grow the map without limit.
		m.evictOldestResolutionFailuresLocked(resolutionFailureLowWater)
	}
	m.sessionsMutex.Unlock()
}

func (m *HostManager) sweepExpiredResolutionFailuresLocked(now time.Time) {
	for escrowID, cached := range m.resolutionFailures {
		if !now.Before(cached.expiresAt) {
			delete(m.resolutionFailures, escrowID)
		}
	}
}

// evictOldestResolutionFailuresLocked trims the map down to limit, dropping the
// entries nearest expiry first. Dropping a live tombstone only costs a repeated
// resolution attempt, which then re-caches the failure.
func (m *HostManager) evictOldestResolutionFailuresLocked(limit int) {
	if limit <= 0 || len(m.resolutionFailures) <= limit {
		return
	}
	type entry struct {
		escrowID  string
		expiresAt time.Time
	}
	entries := make([]entry, 0, len(m.resolutionFailures))
	for escrowID, cached := range m.resolutionFailures {
		entries = append(entries, entry{escrowID: escrowID, expiresAt: cached.expiresAt})
	}
	sort.Slice(entries, func(i, j int) bool {
		return entries[i].expiresAt.Before(entries[j].expiresAt)
	})
	for _, e := range entries[:len(entries)-limit] {
		delete(m.resolutionFailures, e.escrowID)
	}
}

func isPermanentResolutionFailure(err error) bool {
	return errors.Is(err, storage.ErrSessionVersionConflict) ||
		errors.Is(err, storage.ErrSessionEpochConflict) ||
		errors.Is(err, storage.ErrEpochPruned) ||
		errors.Is(err, storage.ErrSessionNotActive) ||
		errors.Is(err, bridge.ErrEscrowSettled)
}

// storeSessionIfAbsent installs srv unless the escrow was settled while the
// caller was building it. The settled tombstone is re-checked under
// sessionsMutex so a settlement racing create/recover cannot be erased by the
// unconditional resolutionFailures delete below.
func (m *HostManager) storeSessionIfAbsent(escrowID string, srv *transport.Server) (*transport.Server, error) {
	installed, settled := m.installSession(escrowID, srv, time.Now())
	if settled {
		closeTransportServer(srv)
		if err := m.store.MarkSettled(escrowID); err != nil && !errors.Is(err, storage.ErrSessionNotFound) {
			logging.Error("failed to mark racing session settled", inferenceTypes.System,
				"escrow_id", escrowID, "error", err)
		}
		return nil, fmt.Errorf("%w: escrow %s", bridge.ErrEscrowSettled, escrowID)
	}
	if installed != srv {
		closeTransportServer(srv)
	}
	m.noteKnownCreator(installed.OwnerAddress(), time.Now())
	return installed, nil
}

func (m *HostManager) installSession(escrowID string, srv *transport.Server, now time.Time) (*transport.Server, bool) {
	m.sessionsMutex.Lock()
	defer m.sessionsMutex.Unlock()
	if existing, ok := m.sessions[escrowID]; ok {
		return existing, false
	}
	if cached, ok := m.resolutionFailures[escrowID]; ok &&
		now.Before(cached.expiresAt) && errors.Is(cached.err, bridge.ErrEscrowSettled) {
		return nil, true
	}
	delete(m.resolutionFailures, escrowID)
	m.sessions[escrowID] = srv
	srv.Host().Start()
	return srv, false
}

// pruneCutoff is the exclusive epoch lower bound from ManagedStorage, or 0
// when the store does not expose a retention horizon (tests, raw SQLite).
func (m *HostManager) pruneCutoff() uint64 {
	if h, ok := m.store.(interface{ PruneCutoff() uint64 }); ok {
		return h.PruneCutoff()
	}
	return 0
}

// EvictBefore drops in-memory sessions whose epoch is below cutoffEpoch and
// closes their hosts. Returns the number of evicted sessions. Boot prunes
// the store first and then recovers, so this is for live epoch changes, not
// for kicking sessions that recovery just rebuilt.
func (m *HostManager) EvictBefore(cutoffEpoch uint64) int {
	if cutoffEpoch == 0 {
		return 0
	}
	m.dropRosterBefore(cutoffEpoch)
	m.sessionsMutex.Lock()
	evicted := make(map[string]*transport.Server)
	for escrowID, srv := range m.sessions {
		if srv.Host().EpochID() >= cutoffEpoch {
			continue
		}
		evicted[escrowID] = srv
		delete(m.sessions, escrowID)
		delete(m.resolutionFailures, escrowID)
	}
	m.sessionsMutex.Unlock()

	for escrowID, srv := range evicted {
		closeTransportServer(srv)
		observability.DeleteEscrowMetrics(escrowID)
	}
	return len(evicted)
}

func (m *HostManager) create(escrowID string, escrow *bridge.EscrowInfo) (*transport.Server, error) {
	if err := devshardpkg.ValidateEscrowID(escrowID); err != nil {
		return nil, err
	}
	if escrow == nil {
		var err error
		escrow, err = m.bridge.GetEscrow(escrowID)
		if err != nil {
			return nil, fmt.Errorf("get escrow: %w", err)
		}
	}
	if escrow.Settled {
		return nil, fmt.Errorf("%w: escrow %s", bridge.ErrEscrowSettled, escrowID)
	}

	group, err := bridge.BuildGroupFromEscrow(escrow)
	if err != nil {
		return nil, fmt.Errorf("build group: %w", err)
	}

	creatorAddr := escrow.CreatorAddress

	config := bridge.SessionConfigAtBind(len(group), escrow)

	sm, err := state.NewStateMachine(escrowID, config, group, escrow.Amount, creatorAddr, m.verifier, m.store,
		m.sessionSMOpts(append(m.warmKeySMOpts(), state.WithVersion(m.boundVersion))...)...,
	)
	if err != nil {
		return nil, fmt.Errorf("create state machine: %w", err)
	}

	hostOpts := m.hostOpts(escrow.EpochID)

	h, err := host.NewHost(sm, m.signer, m.engine, escrowID, group, nil, hostOpts...)
	if err != nil {
		return nil, fmt.Errorf("create host: %w", err)
	}

	if err := m.store.CreateSession(storage.CreateSessionParams{
		EscrowID:       escrowID,
		EpochID:        escrow.EpochID,
		Version:        m.boundVersion,
		CreatorAddr:    creatorAddr,
		Config:         config,
		Group:          group,
		InitialBalance: escrow.Amount,
	}); err != nil {
		h.Close()
		return nil, fmt.Errorf("init storage session: %w", err)
	}

	srv, err := transport.NewServer(h, m.store, m.verifier, creatorAddr, m.transportServerOpts()...)
	if err != nil {
		h.Close()
		return nil, fmt.Errorf("create server: %w", err)
	}
	m.wireHostToHost(srv, escrowID, group)

	return srv, nil
}

// RecoverSessions rebuilds in-memory sessions from the shared store.
// For each locally-active session it asks the chain whether the escrow is
// already settled and, if so, finalizes instead of replaying. Transient
// GetEscrow failures fail-open so a chain blip at boot does not drop work
// this host already bound. Remaining sessions restore a host snapshot when
// one exists, then replay only the post-snapshot diffs through a fresh
// StateMachine. Recovery runs up to recoverSessionsConcurrency workers in
// parallel. Call this on startup after constructing the HostManager.
func (m *HostManager) RecoverSessions() error {
	return m.RecoverSessionsContext(context.Background())
}

// StartRecovery runs recovery in the background so the HTTP listener can bind
// immediately instead of waiting out the backlog; sessions that are requested
// before their turn are recovered on demand by getOrCreate. The returned func
// waits for the backlog to drain and is safe to call after ctx is cancelled.
//
// /ready reports 200 throughout: recovery gates the warm signal in the body,
// not the status code.
func (m *HostManager) StartRecovery(ctx context.Context) func() {
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer func() {
			m.backlogDrained.Store(true)
			m.publishRecoveryProgress()
		}()
		if err := m.RecoverSessionsContext(ctx); err != nil {
			logging.Error("devshard session recovery failed", inferenceTypes.System, "error", err)
		}
	}()
	return func() {
		m.recoveryGate.stop()
		<-done
	}
}

// RecoveryComplete reports whether this process is warm: the backlog has
// drained (including when recovery was cancelled or failed) and no background
// obs / sealed-index rebuild is still running. A cutover that ignored the
// second half would publish a host whose sealed-inference index is mid-rebuild.
func (m *HostManager) RecoveryComplete() bool {
	return m.backlogDrained.Load() && m.recoveryCounts.repairs.Load() == 0
}

// RecoveryProgressSnapshot is the /ready body's recovery view. Pending counts
// the sessions still queued plus the repairs still running; the counters are
// read without a lock, so a snapshot taken mid-increment can lag by one.
func (m *HostManager) RecoveryProgressSnapshot() RecoveryProgress {
	c := &m.recoveryCounts
	total := c.total.Load()
	recovered := c.recovered.Load()
	failed := c.failed.Load()
	versionSkipped := c.versionSkipped.Load()
	queued := int64(0)
	if !m.backlogDrained.Load() {
		queued = max(total-recovered-failed-versionSkipped-c.cancelled.Load(), 0)
	}
	return RecoveryProgress{
		Complete:       m.RecoveryComplete(),
		Total:          total,
		Recovered:      recovered,
		Failed:         failed,
		VersionSkipped: versionSkipped,
		Pending:        queued + c.repairs.Load(),
	}
}

// publishRecoveryProgress mirrors the snapshot onto Prometheus so a rolling
// update can be watched without polling probe bodies.
func (m *HostManager) publishRecoveryProgress() {
	p := m.RecoveryProgressSnapshot()
	observability.SetSessionRecovery(p.Total, p.Recovered, p.Failed, p.VersionSkipped, p.Pending, p.Complete)
}

// RecoverSessionsContext is RecoverSessions with cancellation: a cancelled ctx
// stops the workers between sessions and leaves the rest to lazy recovery.
func (m *HostManager) RecoverSessionsContext(ctx context.Context) error {
	startedAt := time.Now()
	active, err := m.store.ListActiveSessions()
	if err != nil {
		return fmt.Errorf("list active sessions: %w", err)
	}
	checkDeadline := time.Now().Add(recoveryEscrowCheckBudget)
	filtered := active[:0]
	for _, sess := range active {
		if err := devshardpkg.ValidateEscrowID(sess.EscrowID); err != nil {
			logging.Error("retiring devshard session with non-canonical escrow id", inferenceTypes.System,
				"escrow_id", sess.EscrowID, "error", err)
			if markErr := m.store.MarkSettled(sess.EscrowID); markErr != nil {
				logging.Error("failed to retire non-canonical devshard session", inferenceTypes.System,
					"escrow_id", sess.EscrowID, "error", markErr)
			}
			continue
		}
		// Retention already dropped these rows when prune ran first. Skip
		// leftover rows if prune failed or the cutoff moved before PruneOnce
		// finished, so recovery does not rebuild a host EvictBefore would
		// immediately close.
		if cutoff := m.pruneCutoff(); cutoff > 0 && sess.EpochID < cutoff {
			logging.Info("skipping recovery of prune-bound session", inferenceTypes.System,
				"escrow_id", sess.EscrowID, "epoch_id", sess.EpochID, "cutoff", cutoff)
			continue
		}
		// Local status is "active" only. A missed ESCROW_SETTLED (or a
		// settlement that aged out of the dapi ring) leaves that row in place,
		// and recoverStoredSession never asks the chain. One GetEscrow here
		// prevents serving work that VerifyDevshardSettlement will refuse to
		// pay for. Transient query failures fail-open: recover the row.
		//
		// HandleSettlementFinalized persists MarkSettled, so a chain node that
		// wrongly reports Settled retires the session for good. That is
		// deliberate: its in-memory tombstone expires after permanentFailureTTL,
		// after which the still-active row would be recovered by the next bind
		// and serve unpayable work until the following restart. Durable state is
		// the only way to make the decision stick, and a node that lies about
		// Settled is already outside the trust model create() relies on.
		if m.chainReportsSettled(sess.EscrowID, checkDeadline) {
			if err := m.HandleSettlementFinalized(sess.EscrowID); err != nil {
				logging.Error("failed to finalize chain-settled escrow during recovery", inferenceTypes.System,
					"escrow_id", sess.EscrowID, "error", err)
			} else {
				logging.Info("skipping recovery of chain-settled escrow", inferenceTypes.System,
					"escrow_id", sess.EscrowID)
			}
			continue
		}
		filtered = append(filtered, sess)
	}
	active = filtered
	counts := &m.recoveryCounts
	counts.total.Store(int64(len(active)))
	counts.recovered.Store(0)
	counts.failed.Store(0)
	counts.versionSkipped.Store(0)
	counts.cancelled.Store(0)
	m.publishRecoveryProgress()

	if len(active) == 0 {
		logging.Info("completed devshard session recovery", inferenceTypes.System,
			"session_count", 0, "worker_count", 0, "recovered_count", 0, "failed_count", 0,
			"version_skipped_count", 0, "cancelled_count", 0, "duration", time.Since(startedAt))
		return nil
	}

	workers := recoverSessionsConcurrency
	if len(active) < workers {
		workers = len(active)
	}
	logging.Info("starting devshard session recovery", inferenceTypes.System,
		"session_count", len(active), "worker_count", workers)

	queue := newRecoveryQueue(active, m.recoveryGate.firstRemainingRequested)
	var wg sync.WaitGroup
	var prioritizedCount atomic.Int64
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				sess, ok := queue.next()
				if !ok {
					return
				}
				if ctx.Err() != nil {
					counts.cancelled.Add(1)
					m.publishRecoveryProgress()
					continue
				}
				// A session a caller already asked for runs immediately; a
				// cold one yields until no request is in flight.
				if m.recoveryGate.isRequested(sess.EscrowID) {
					prioritizedCount.Add(1)
				} else {
					m.recoveryGate.waitTurn(sess.EscrowID)
				}
				sessionStartedAt := time.Now()
				if _, err := m.recoverAndStoreSession(sess.EscrowID); err != nil {
					if errors.Is(err, storage.ErrSessionVersionConflict) {
						counts.versionSkipped.Add(1)
						m.publishRecoveryProgress()
						logging.Info("skipping devshard session with foreign version", inferenceTypes.System,
							"escrow_id", sess.EscrowID, "epoch_id", sess.EpochID,
							"host_version", m.boundVersion,
							"duration", time.Since(sessionStartedAt), "error", err)
						continue
					}
					counts.failed.Add(1)
					m.publishRecoveryProgress()
					logging.Error("skipping corrupt session", inferenceTypes.System,
						"escrow_id", sess.EscrowID, "epoch_id", sess.EpochID,
						"duration", time.Since(sessionStartedAt), "error", err)
					continue
				}
				counts.recovered.Add(1)
				m.publishRecoveryProgress()
				logging.Info("recovered devshard session", inferenceTypes.System,
					"escrow_id", sess.EscrowID, "epoch_id", sess.EpochID,
					"duration", time.Since(sessionStartedAt))
			}
		}()
	}
	wg.Wait()

	logging.Info("completed devshard session recovery", inferenceTypes.System,
		"session_count", len(active), "worker_count", workers,
		"recovered_count", counts.recovered.Load(),
		"failed_count", counts.failed.Load(),
		"version_skipped_count", counts.versionSkipped.Load(),
		"cancelled_count", counts.cancelled.Load(),
		"prioritized_count", prioritizedCount.Load(),
		"duration", time.Since(startedAt))
	return nil
}

// chainReportsSettled is true only when the live query says the escrow is
// settled. A missing bridge, a nil info, or any query error (including chain
// unavailable) returns false so RecoverSessions still brings the local row up.
//
// Each query is bounded by recoveryEscrowCheckTimeout and all of them together
// by deadline, because recovery is synchronous in host startup.
func (m *HostManager) chainReportsSettled(escrowID string, deadline time.Time) bool {
	budget := time.Until(deadline)
	if budget > recoveryEscrowCheckTimeout {
		budget = recoveryEscrowCheckTimeout
	}
	settled, err := bridge.SettledWithin(m.bridge, escrowID, budget)
	if err != nil {
		logging.Warn("chain settled-check failed during recovery; recovering local row",
			inferenceTypes.System, "escrow_id", escrowID, "error", err)
		return false
	}
	return settled
}

func (m *HostManager) recoverAndStoreSession(escrowID string) (*transport.Server, error) {
	if srv, ok := m.existingServer(escrowID); ok {
		return srv, nil
	}
	v, err, _ := m.sf.Do(escrowID, func() (interface{}, error) {
		if srv, ok := m.existingServer(escrowID); ok {
			return srv, nil
		}
		srv, obsRepair, err := m.recoverStoredSession(escrowID)
		if err != nil {
			return nil, err
		}
		installed, storeErr := m.storeSessionIfAbsent(escrowID, srv)
		if storeErr != nil {
			return nil, storeErr
		}
		m.startObsRepair(escrowID, obsRepair)
		return installed, nil
	})
	if err != nil {
		return nil, err
	}
	return v.(*transport.Server), nil
}

// recoverStoredSession rebuilds a single session from storage. A host snapshot
// at nonce N skips replaying diffs 1..N; only N+1..latest are applied. Decode
// or load failures fall back to a full journal replay (v3 HostManager behavior).
// A non-nil obsRepairJob means the caller should hand it to startObsRepair once
// the session is published.
func (m *HostManager) recoverStoredSession(escrowID string) (_ *transport.Server, obsRepair *obsRepairJob, err error) {
	if err := devshardpkg.ValidateEscrowID(escrowID); err != nil {
		return nil, nil, err
	}
	meta, err := m.store.GetSessionMeta(escrowID)
	if err != nil {
		return nil, nil, fmt.Errorf("get session meta: %w", err)
	}
	if cutoff := m.pruneCutoff(); cutoff > 0 && meta.EpochID < cutoff {
		return nil, nil, fmt.Errorf("%w: epoch %d below prune cutoff %d", storage.ErrEpochPruned, meta.EpochID, cutoff)
	}
	if meta.Status != "active" {
		return nil, nil, fmt.Errorf("%w: escrow %s status %q", storage.ErrSessionNotActive, escrowID, meta.Status)
	}
	if meta.Version != "" && meta.Version != m.boundVersion {
		return nil, nil, fmt.Errorf("%w: stored %s, host %s", storage.ErrSessionVersionConflict, meta.Version, m.boundVersion)
	}
	recoveredVersion := meta.Version
	if recoveredVersion == "" {
		recoveredVersion = m.boundVersion
	}
	newStateMachine := func() (*state.StateMachine, error) {
		return state.NewStateMachine(
			escrowID, meta.Config, meta.Group, meta.InitialBalance,
			meta.CreatorAddr, m.verifier, m.store,
			m.sessionSMOpts(append(m.warmKeySMOpts(), state.WithVersion(recoveredVersion))...)...,
		)
	}
	sm, err := newStateMachine()
	if err != nil {
		return nil, nil, fmt.Errorf("create state machine: %w", err)
	}

	replayFrom := uint64(1)
	if meta.LatestNonce > 0 {
		snapNonce, snapData, snapErr := m.store.LoadSnapshot(escrowID)
		if snapErr == nil && snapNonce > 0 && snapNonce <= meta.LatestNonce &&
			(!types.RequiresMainnetHeightProof(sm.ProtocolVersion()) || snapNonce <= meta.HostAdmissionNonce) {
			snapState, committedEntries, sealedNonces, floorProto, decodeErr := host.UnmarshalStateSnapshotWithCommitted(snapData)
			if decodeErr != nil {
				logging.Error("failed to decode devshard snapshot, replaying full history", inferenceTypes.System,
					"escrow_id", escrowID, "snapshot_nonce", snapNonce, "error", decodeErr)
			} else {
				floor, floorErr := heightsync.FloorIndexFromProto(
					heightsync.FloorConfig{}, floorProto)
				if floorErr != nil {
					logging.Error("devshard snapshot floor blob rejected, rebuilding from diffs", inferenceTypes.System,
						"escrow_id", escrowID, "snapshot_nonce", snapNonce, "error", floorErr)
					floor = nil
				}
				if restoreErr := sm.RestoreStateWithFloor(snapState, floor); restoreErr != nil {
					logging.Error("failed to restore snapshot state, replaying full history", inferenceTypes.System,
						"escrow_id", escrowID, "snapshot_nonce", snapNonce, "error", restoreErr)
					if sm, err = newStateMachine(); err != nil {
						return nil, nil, fmt.Errorf("recreate state machine after snapshot restore failure: %w", err)
					}
				} else if commitErr := sm.RestoreCommittedEntries(committedEntries); commitErr != nil {
					logging.Error("devshard snapshot committed entries failed audit, replaying full history", inferenceTypes.System,
						"escrow_id", escrowID, "snapshot_nonce", snapNonce, "error", commitErr)
					if sm, err = newStateMachine(); err != nil {
						return nil, nil, fmt.Errorf("recreate state machine after committed-entry audit: %w", err)
					}
				} else {
					sm.RestoreSealedNonces(sealedNonces)
					if verifyErr := verifySnapshotRoot(m.store, sm, escrowID, snapNonce); verifyErr != nil {
						// Restore already mutated sm, so the rejected state has to
						// be thrown away rather than replayed on top of.
						logging.Error("devshard snapshot failed root check, replaying full history", inferenceTypes.System,
							"escrow_id", escrowID, "snapshot_nonce", snapNonce, "error", verifyErr)
						if sm, err = newStateMachine(); err != nil {
							return nil, nil, fmt.Errorf("recreate state machine after snapshot reject: %w", err)
						}
					} else {
						replayFrom = snapNonce + 1
						logging.Info("restored devshard snapshot", inferenceTypes.System,
							"escrow_id", escrowID, "snapshot_nonce", snapNonce, "latest_nonce", meta.LatestNonce)
					}
				}
			}
		} else if snapErr != nil && !errors.Is(snapErr, storage.ErrSnapshotNotFound) {
			logging.Error("failed to load devshard snapshot, replaying full history", inferenceTypes.System,
				"escrow_id", escrowID, "error", snapErr)
		}

		var replayed int
		if replayFrom <= meta.LatestNonce {
			err = storage.ReadDiffPages(m.store, escrowID, replayFrom, meta.LatestNonce, func(page []types.DiffRecord) error {
				for _, rec := range page {
					root, applyErr := host.ReplayStoredDiff(context.Background(), sm, m.store, escrowID, rec)
					if applyErr != nil {
						return fmt.Errorf("replay nonce %d: %w", rec.Nonce, applyErr)
					}
					if len(rec.StateHash) > 0 && len(root) > 0 {
						if !bytes.Equal(root, rec.StateHash) {
							return fmt.Errorf("state root mismatch at nonce %d", rec.Nonce)
						}
					}
				}
				replayed += len(page)
				return nil
			})
			if err != nil {
				return nil, nil, err
			}
		}

		// Validation obs is written by the live apply path and is durable, so a
		// restart already has the rows for every nonce a snapshot covers.
		// Only a full journal replay needs a rebuild, because ApplyLocal
		// records no obs and the clear-then-replay is the self-heal for
		// batches the live path dropped under backpressure. Re-recording a
		// partial range is not an option: the drain removes the live row that
		// RecordValidationsAppliedOnce dedups against, so a tail replayed
		// twice would double count.
		//
		// Hand it to the gate instead of running it here: it is the expensive
		// half of recovery (a write transaction per historical seal) and it
		// would otherwise keep the caller of a cold bind waiting. The replay
		// loop does not keep the journal. The job pages it from the store
		// after the session is published; seals landing later reach the
		// rebuild through the gate queue.
		if replayFrom == 1 {
			obsRepair = &obsRepairJob{
				from:   1,
				to:     meta.LatestNonce,
				sealed: storage.SealedInferenceIDsSorted(sm.ExportSealedNonces()),
				sm:     sm,
			}
		} else {
			fillStarted := time.Now()
			inserted, fillErr := sm.FillSealedInferenceIndexGaps()
			if fillErr != nil {
				return nil, nil, fmt.Errorf("fill sealed inference index: %w", fillErr)
			}
			logging.Info("filled sealed inference index gaps", inferenceTypes.System,
				"escrow_id", escrowID, "inserted", inserted,
				"sealed_ids", sm.SealedNonceCount(),
				"duration", time.Since(fillStarted))
			// The rows a snapshot covers are on disk unless an earlier
			// rebuild cleared them and never finished, which the mark records.
			pending, pendingErr := m.store.ValidationObsRebuildPending(escrowID)
			if pendingErr != nil {
				logging.Warn("failed to read validation obs rebuild mark", inferenceTypes.System,
					"escrow_id", escrowID, "error", pendingErr)
			} else if pending {
				logging.Info("validation obs rebuild did not finish before restart; repeating it", inferenceTypes.System,
					"escrow_id", escrowID, "latest_nonce", meta.LatestNonce)
				obsRepair = &obsRepairJob{
					from:   1,
					to:     meta.LatestNonce,
					sealed: storage.SealedInferenceIDsSorted(sm.ExportSealedNonces()),
					sm:     sm,
				}
			}
		}

		if replayFrom == 1 || uint64(replayed) >= host.SnapshotInterval {
			if saveErr := saveHostSnapshot(m.store, sm, escrowID, meta.LatestNonce); saveErr != nil {
				logging.Error("failed to save devshard recovery snapshot", inferenceTypes.System,
					"escrow_id", escrowID, "nonce", meta.LatestNonce, "error", saveErr)
			}
		}
	}

	// Replay does not wait on the header map. Catch up from the lowest
	// unfinished start height so later timeout checks can read those rows
	// without blocking restart.
	sm.WarmUnfinishedHeaders()

	h, err := host.NewHost(sm, m.signer, m.engine, escrowID, meta.Group, nil, m.hostOpts(meta.EpochID)...)
	if err != nil {
		return nil, nil, fmt.Errorf("create host: %w", err)
	}

	srv, err := transport.NewServer(h, m.store, m.verifier, meta.CreatorAddr, m.transportServerOpts()...)
	if err != nil {
		h.Close()
		return nil, nil, fmt.Errorf("create server: %w", err)
	}
	m.wireHostToHost(srv, escrowID, meta.Group)

	return srv, obsRepair, nil
}

// hostRPCLookup is the Connect session resolver. Observability GETs and
// gossip/repair use Existing (no CreateSession). ChallengeReceipt,
// VerifyTimeout, and VerifyErrorMiss bind via SessionForStartProof
// (creator-signed start + version). Chat and seed use SessionForOwner
// (creator only).
type hostRPCLookup struct{ m *HostManager }

func (l hostRPCLookup) SessionServerExisting(id string) (rpcserver.SessionCore, error) {
	srv, err := l.m.SessionServerExisting(id)
	if err != nil {
		return nil, err
	}
	if srv == nil {
		return nil, nil
	}
	return srv, nil
}

func (l hostRPCLookup) SessionForParticipant(id, addr string) (rpcserver.SessionCore, error) {
	srv, err := l.m.sessionForParticipant(id, addr)
	if err != nil {
		return nil, err
	}
	if srv == nil {
		return nil, nil
	}
	return srv, nil
}

func (l hostRPCLookup) SessionForOwner(id, addr string) (rpcserver.SessionCore, error) {
	srv, err := l.m.sessionForOwner(id, addr)
	if err != nil {
		return nil, err
	}
	if srv == nil {
		return nil, nil
	}
	return srv, nil
}

func (l hostRPCLookup) SessionForStartProof(id, addr string, decode func() ([]types.Diff, error), claimedVersion string) (rpcserver.SessionCore, error) {
	srv, err := l.m.sessionForStartProof(id, addr, decode, claimedVersion)
	if err != nil {
		return nil, err
	}
	if srv == nil {
		return nil, nil
	}
	return srv, nil
}

// Register mounts devshard session routes on the given echo group.
// Stats routes are registered before lazy session routes so they are not
// wrapped by the session EchoMiddleware applied inside RegisterLazySessionRoutes.
func (m *HostManager) Register(g *echo.Group) {
	g.GET("/stats/shards", m.handleStatsShards)
	g.GET("/stats/shards/:escrow_id", m.handleStatsShard)
	g.GET("/stats/rpc", m.handleStatsRPC)
	if m.hostRPCAddress() == "" {
		panic("devshard: peer RPC requires a host address (signer or recorder)")
	}
	var opts []devshardserver.RouteOption
	if auth := m.peerAuthHandler(); auth != nil {
		lookup := hostRPCLookup{m: m}
		payloads := rpcserver.NewPayloadHandler(lookup, m.ServeRPCGetPayload)
		payloads.SetUnboundGetPayload(m.ServeUnboundGetPayload)
		opts = append(opts, devshardserver.WithPeerRPC(
			auth,
			rpcserver.NewSessionHandler(lookup),
			rpcserver.WithGossipService(rpcserver.NewGossipHandler(lookup)),
			rpcserver.WithPayloadService(payloads),
		))
	} else if usesSharedPeerKey(m.boundVersion) {
		// A v7 child must restart after its shared key becomes available rather
		// than advertise readiness forever without any mounted peer RPC routes.
		panic("devshard: v7 peer RPC authentication unavailable; refusing startup")
	}
	devshardserver.RegisterLazySessionRoutes(g, m, m, m, opts...)
}

// Local and E2E builds exercise the same peer authentication as v7.
// This exception does not change the consensus rules for named versions.
func usesSharedPeerKey(version string) bool {
	version = strings.TrimSpace(version)
	return version == "dev" || version == "testapp" || devshardversion.IsV7OrLater(version)
}

func (m *HostManager) peerAuthHandler() *rpcserver.PeerAuthHandler {
	m.rpcAuthOnce.Do(func() {
		if m.rpcAuthClosed.Load() {
			return
		}
		hostAddr := m.hostRPCAddress()
		if hostAddr == "" {
			slog.Error("devshardd: peer RPC host address is empty; refusing to construct handler")
			return
		}
		if m.signer == nil {
			slog.Error("devshardd: host signer is required to derive the peer session key; refusing peer RPC")
			return
		}
		version := strings.TrimSpace(m.boundVersion)
		var sessionKey []byte
		var err error
		shared := false
		if usesSharedPeerKey(version) {
			sessionKey, shared, err = storage.SharedPeerSessionKey(m.store, hostAddr, version, rpcserver.SessionKeyID)
		}
		if err == nil && !shared {
			// Legacy protocols and non-HA stores retain their existing key.
			sessionKey, err = m.signer.DerivePeerSessionKey(hostAddr, version, rpcserver.SessionKeyID)
		}
		if err != nil {
			slog.Error("devshardd: peer session key", "err", err)
			return
		}
		limits := transport.LoadChannelLimitConfig()
		h := rpcserver.NewPeerAuthHandler(m.verifier, hostAddr, rpcserver.PeerAuthConfig{
			Allow: m.allowRPCPeer,
			LiveSession: func(id string) bool {
				_, ok := m.existingServer(id)
				return ok
			},
			Limits:     &limits,
			SessionKey: sessionKey,
			Version:    version,
			KeyID:      rpcserver.SessionKeyID,
		})
		m.rpcAuth.Store(h)
	})
	return m.rpcAuth.Load()
}

// ClosePeerRPC closes the peer auth handler and ends open Watches.
// Safe if RPC was never mounted.
func (m *HostManager) ClosePeerRPC() {
	m.rpcAuthClosed.Store(true)
	m.rpcAuthOnce.Do(func() {})
	if h := m.rpcAuth.Load(); h != nil {
		h.Close()
	}
	observability.SetPeerRPCEnabled(false)
}

// PayloadAuthInput is the validator-auth material from HTTP headers or GetPayloadRequest.
type PayloadAuthInput struct {
	InferenceID      string
	ValidatorAddress string
	Timestamp        int64
	EpochID          uint64
	Signature        string
}

// HandlePayloads serves payloads to validators for devshard validation.
// Authenticates that the requester is a member of the session group (or a warm key
// for a group member), then returns signed payloads.
func (m *HostManager) HandlePayloads(c echo.Context, srv *transport.Server) error {
	escrowID := srv.Host().EscrowID()
	ctx := c.Request().Context()
	in, parseErr := payloadAuthFromEcho(c)
	emit := func(level observability.Level, msg string, status observability.MetricStatus, reason observability.Reason, err error, fields ...any) {
		base := []any{"inference_id", c.QueryParam("inference_id"), "validator_address", c.Request().Header.Get(utils.XValidatorAddressHeader)}
		observability.LogPayloadRequest(ctx, level, escrowID, status, reason, msg, err, append(base, fields...)...)
	}
	if parseErr != nil {
		reason := payloadParseReason(parseErr)
		if reason == observability.ReasonMissingInferenceID {
			emit(observability.LevelWarn, "payload request failed", observability.MetricStatusError, reason, nil)
		} else {
			emit(observability.LevelWarn, "payload request auth failed", observability.MetricStatusError, reason, parseErr)
		}
		return parseErr
	}
	resp, err := m.ServeGetPayload(ctx, srv, in)
	if err != nil {
		return err
	}
	if err := c.JSON(http.StatusOK, resp); err != nil {
		observability.LogPayloadRequest(ctx, observability.LevelWarn, escrowID, observability.MetricStatusError, observability.ReasonPayloadWriteErr, "payload request failed", err,
			"inference_id", in.InferenceID, "validator_address", in.ValidatorAddress)
		return err
	}
	return nil
}

// ServeGetPayload is the transport-neutral core behind GET .../payloads and
// PayloadService.GetPayload.
func (m *HostManager) ServeGetPayload(ctx context.Context, srv *transport.Server, in PayloadAuthInput) (*validationpkg.PayloadResponse, error) {
	return m.serveGetPayload(ctx, srv.Host().EscrowID(), srv.Host().Group(), in)
}

// ServeUnboundGetPayload serves a payload when this host has no session row.
// The chain roster is the group gate. Current and current-1 are served.
// It does not CreateSession. A chain load uses the same budget as Attach.
func (m *HostManager) ServeUnboundGetPayload(ctx context.Context, peer string, req *rpcpb.GetPayloadRequest) (*rpcpb.GetPayloadResponse, error) {
	if req == nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("nil request"))
	}
	escrowID := rpcserver.EscrowIDFromContext(ctx)
	info, err := m.payloadRoster(escrowID, peer)
	if err != nil {
		if errors.Is(err, errPayloadPeerDenied) {
			return nil, connect.NewError(connect.CodePermissionDenied, errors.New("peer is not a known participant"))
		}
		if errors.Is(err, errPayloadEpochClosed) {
			return nil, connect.NewError(connect.CodeFailedPrecondition, errors.New("escrow epoch is not open for payload"))
		}
		return nil, rpcserver.MapSessionError(err)
	}
	group, err := bridge.BuildGroupFromEscrow(info)
	if err != nil {
		return nil, connect.NewError(connect.CodeFailedPrecondition, errors.New("escrow group is not available"))
	}
	resp, err := m.serveGetPayload(ctx, escrowID, group, PayloadAuthInput{
		InferenceID:      req.GetInferenceId(),
		ValidatorAddress: req.GetValidatorAddress(),
		Timestamp:        req.GetTimestamp(),
		EpochID:          req.GetEpochId(),
		Signature:        string(req.GetSignature()),
	})
	if err != nil {
		return nil, connectFromEcho(err)
	}
	return payloadRPCResponse(resp), nil
}

func payloadRPCResponse(resp *validationpkg.PayloadResponse) *rpcpb.GetPayloadResponse {
	if resp == nil {
		return &rpcpb.GetPayloadResponse{}
	}
	return &rpcpb.GetPayloadResponse{
		InferenceId:       resp.InferenceId,
		PromptPayload:     resp.PromptPayload,
		ResponsePayload:   resp.ResponsePayload,
		ExecutorSignature: resp.ExecutorSignature,
	}
}

func (m *HostManager) serveGetPayload(ctx context.Context, escrowID string, group []types.SlotAssignment, in PayloadAuthInput) (*validationpkg.PayloadResponse, error) {
	emit := func(level observability.Level, msg string, status observability.MetricStatus, reason observability.Reason, err error, fields ...any) {
		base := []any{"inference_id", in.InferenceID, "validator_address", in.ValidatorAddress}
		observability.LogPayloadRequest(ctx, level, escrowID, status, reason, msg, err, append(base, fields...)...)
	}

	if in.InferenceID == "" {
		emit(observability.LevelWarn, "payload request failed", observability.MetricStatusError, observability.ReasonMissingInferenceID, nil)
		return nil, echo.NewHTTPError(http.StatusBadRequest, "inference_id required")
	}
	if !validPayloadInferenceID(in.InferenceID) {
		emit(observability.LevelWarn, "payload request failed", observability.MetricStatusError, observability.ReasonInvalidInferenceID, nil)
		return nil, echo.NewHTTPError(http.StatusBadRequest, "invalid inference_id")
	}

	if payloadFaultMatches(m.payloadFaultStatus, m.payloadFaultAddr, in.ValidatorAddress) {
		emit(observability.LevelWarn, "testenv payload fault", observability.MetricStatusError, observability.ReasonPayloadRetrieveErr, nil,
			"http_status", m.payloadFaultStatus)
		return nil, echo.NewHTTPError(m.payloadFaultStatus, "testenv payload fault")
	}

	epochID, authReason, authErr := m.authenticatePayloadAuth(ctx, group, in)
	if authErr != nil {
		emit(observability.LevelWarn, "payload request auth failed", observability.MetricStatusError, authReason, authErr)
		return nil, authErr
	}

	promptPayload, responsePayload, servedEpoch, err := m.retrievePayloadsWithAdjacentEpochs(ctx, escrowID, in.InferenceID, epochID)
	if err != nil {
		if errors.Is(err, payloads.ErrNotFound) {
			emit(observability.LevelWarn, "payload request failed", observability.MetricStatusError, observability.ReasonPayloadNotFound, nil, "requested_epoch", epochID)
			return nil, echo.NewHTTPError(http.StatusNotFound, "payload not found")
		}
		emit(observability.LevelWarn, "payload request failed", observability.MetricStatusError, observability.ReasonPayloadRetrieveErr, err, "requested_epoch", epochID)
		return nil, echo.NewHTTPError(http.StatusInternalServerError, err.Error())
	}

	executorSignature, err := m.signPayloadResponse(in.InferenceID, promptPayload, responsePayload)
	if err != nil {
		emit(observability.LevelWarn, "payload request failed", observability.MetricStatusError, observability.ReasonPayloadResponseSignErr, err,
			"requested_epoch", epochID,
			"served_epoch", servedEpoch)
		return nil, echo.NewHTTPError(http.StatusInternalServerError, "failed to sign response")
	}

	emit(observability.LevelInfo, "payload served", observability.MetricStatusOK, observability.ReasonOK, nil,
		"requested_epoch", epochID,
		"served_epoch", servedEpoch)
	return &validationpkg.PayloadResponse{
		InferenceId:       in.InferenceID,
		PromptPayload:     promptPayload,
		ResponsePayload:   responsePayload,
		ExecutorSignature: executorSignature,
	}, nil
}

// ServeRPCGetPayload is the Connect adapter for PayloadService.GetPayload.
// PayloadHandler already resolved srv and checked group membership.
func (m *HostManager) ServeRPCGetPayload(ctx context.Context, core rpcserver.SessionCore, _ string, req *rpcpb.GetPayloadRequest) (*rpcpb.GetPayloadResponse, error) {
	srv, ok := core.(*transport.Server)
	if !ok {
		return nil, connect.NewError(connect.CodeUnimplemented, errors.New("method is not implemented"))
	}
	in := PayloadAuthInput{
		InferenceID:      req.GetInferenceId(),
		ValidatorAddress: req.GetValidatorAddress(),
		Timestamp:        req.GetTimestamp(),
		EpochID:          req.GetEpochId(),
		Signature:        string(req.GetSignature()), // HTTP Authorization text (base64), not raw ECDSA
	}
	resp, err := m.ServeGetPayload(ctx, srv, in)
	if err != nil {
		return nil, connectFromEcho(err)
	}
	return payloadRPCResponse(resp), nil
}

func connectFromEcho(err error) error {
	if err == nil {
		return nil
	}
	var ce *connect.Error
	if errors.As(err, &ce) {
		return ce
	}
	var he *echo.HTTPError
	if errors.As(err, &he) {
		msg := fmt.Sprint(he.Message)
		switch he.Code {
		case http.StatusBadRequest:
			return connect.NewError(connect.CodeInvalidArgument, errors.New(msg))
		case http.StatusUnauthorized:
			return connect.NewError(connect.CodeUnauthenticated, errors.New(msg))
		case http.StatusForbidden:
			return connect.NewError(connect.CodePermissionDenied, errors.New(msg))
		case http.StatusNotFound:
			return connect.NewError(connect.CodeNotFound, errors.New(msg))
		case http.StatusTooManyRequests:
			return connect.NewError(connect.CodeResourceExhausted, errors.New(msg))
		case http.StatusServiceUnavailable:
			return connect.NewError(connect.CodeUnavailable, errors.New(msg))
		default:
			if he.Code >= 500 {
				return connect.NewError(connect.CodeInternal, errors.New(msg))
			}
			return connect.NewError(connect.CodeInvalidArgument, errors.New(msg))
		}
	}
	return connect.NewError(connect.CodeInternal, err)
}

func payloadAuthFromEcho(c echo.Context) (PayloadAuthInput, error) {
	inferenceID := c.QueryParam("inference_id")
	if inferenceID == "" {
		return PayloadAuthInput{}, echo.NewHTTPError(http.StatusBadRequest, "inference_id required")
	}
	validatorAddress := c.Request().Header.Get(utils.XValidatorAddressHeader)
	timestampStr := c.Request().Header.Get(utils.XTimestampHeader)
	epochIDStr := c.Request().Header.Get(utils.XEpochIdHeader)
	signature := c.Request().Header.Get(utils.AuthorizationHeader)
	if validatorAddress == "" {
		return PayloadAuthInput{}, echo.NewHTTPError(http.StatusBadRequest, "X-Validator-Address header required")
	}
	if timestampStr == "" {
		return PayloadAuthInput{}, echo.NewHTTPError(http.StatusBadRequest, "X-Timestamp header required")
	}
	if epochIDStr == "" {
		return PayloadAuthInput{}, echo.NewHTTPError(http.StatusBadRequest, "X-Epoch-Id header required")
	}
	if signature == "" {
		return PayloadAuthInput{}, echo.NewHTTPError(http.StatusUnauthorized, "Authorization header required")
	}
	timestamp, err := strconv.ParseInt(timestampStr, 10, 64)
	if err != nil {
		return PayloadAuthInput{}, echo.NewHTTPError(http.StatusBadRequest, "invalid timestamp format")
	}
	epochID, err := strconv.ParseUint(epochIDStr, 10, 64)
	if err != nil {
		return PayloadAuthInput{}, echo.NewHTTPError(http.StatusBadRequest, "invalid epoch_id format")
	}
	return PayloadAuthInput{
		InferenceID:      inferenceID,
		ValidatorAddress: validatorAddress,
		Timestamp:        timestamp,
		EpochID:          epochID,
		Signature:        signature,
	}, nil
}

// authenticatePayloadRequest validates headers, timestamp, group membership,
// and signature for a payload retrieval request. Returns the parsed epochID,
// the observability reason for the failure (or ReasonOK), and the *echo.HTTPError
// suitable to return directly to the client.
func (m *HostManager) authenticatePayloadRequest(c echo.Context, group []types.SlotAssignment) (uint64, observability.Reason, error) {
	in, err := payloadAuthFromEcho(c)
	if err != nil {
		return 0, payloadParseReason(err), err
	}
	return m.authenticatePayloadAuth(c.Request().Context(), group, in)
}

func payloadParseReason(err error) observability.Reason {
	var he *echo.HTTPError
	if !errors.As(err, &he) {
		return observability.ReasonInvalidSignature
	}
	msg := fmt.Sprint(he.Message)
	switch {
	case msg == "inference_id required":
		return observability.ReasonMissingInferenceID
	case msg == "X-Validator-Address header required":
		return observability.ReasonMissingValidatorHeader
	case msg == "X-Timestamp header required":
		return observability.ReasonMissingTimestampHeader
	case msg == "X-Epoch-Id header required":
		return observability.ReasonMissingEpochHeader
	case msg == "Authorization header required":
		return observability.ReasonMissingSignatureHeader
	case msg == "invalid timestamp format":
		return observability.ReasonInvalidTimestamp
	case msg == "invalid epoch_id format":
		return observability.ReasonInvalidEpoch
	default:
		return observability.ReasonInvalidSignature
	}
}

func (m *HostManager) authenticatePayloadAuth(ctx context.Context, group []types.SlotAssignment, in PayloadAuthInput) (uint64, observability.Reason, error) {
	now := time.Now().UnixNano()
	maxAge := int64(60 * time.Second)
	maxFuture := int64(10 * time.Second)
	requestAge := now - in.Timestamp
	if requestAge > maxAge {
		return 0, observability.ReasonTimestampTooOld, echo.NewHTTPError(http.StatusBadRequest, "request timestamp too old")
	}
	if requestAge < -maxFuture {
		return 0, observability.ReasonTimestampInFuture, echo.NewHTTPError(http.StatusBadRequest, "request timestamp in the future")
	}

	if !validPayloadAddress(in.ValidatorAddress) {
		return 0, observability.ReasonNotGroupMember, echo.NewHTTPError(http.StatusUnauthorized, "not a group member")
	}
	if !validPayloadSignature(in.Signature) {
		return 0, observability.ReasonInvalidSignature, echo.NewHTTPError(http.StatusUnauthorized, "invalid signature")
	}

	granterAddress, err := m.findGranterInGroup(in.ValidatorAddress, group)
	if err != nil {
		return 0, observability.ReasonNotGroupMember, echo.NewHTTPError(http.StatusUnauthorized, "not a group member")
	}

	pubkeys, err := m.getValidatorPubKeys(ctx, in.ValidatorAddress, granterAddress)
	if err != nil {
		return 0, observability.ReasonPubkeyResolutionErr, echo.NewHTTPError(http.StatusUnauthorized, "failed to resolve validator pubkeys")
	}

	components := calculations.SignatureComponents{
		Payload:         in.InferenceID,
		EpochId:         in.EpochID,
		Timestamp:       in.Timestamp,
		TransferAddress: in.ValidatorAddress,
		ExecutorAddress: "",
	}
	if err := calculations.ValidateSignatureWithGrantees(components, calculations.Developer, pubkeys, in.Signature); err != nil {
		return 0, observability.ReasonInvalidSignature, echo.NewHTTPError(http.StatusUnauthorized, "invalid signature")
	}

	return in.EpochID, observability.ReasonOK, nil
}

// findGranterInGroup returns the group member address that the validator
// represents. If validatorAddress is a direct group member, returns it.
// Otherwise checks if validatorAddress is a warm key for any group member.
func (m *HostManager) findGranterInGroup(validatorAddress string, group []types.SlotAssignment) (string, error) {
	// Direct membership check
	for _, slot := range group {
		if slot.ValidatorAddress == validatorAddress {
			return validatorAddress, nil
		}
	}

	// Warm key check: see if validatorAddress is authorized by any group member
	for _, slot := range group {
		isWarm, err := m.bridge.VerifyWarmKey(validatorAddress, slot.ValidatorAddress)
		if err != nil {
			continue
		}
		if isWarm {
			return slot.ValidatorAddress, nil
		}
	}

	return "", fmt.Errorf("address %s is not a group member or warm key", validatorAddress)
}

// getValidatorPubKeys collects all pubkeys (cold + warm) that can sign on
// behalf of the validator. granterAddress is the group member address that
// the validator represents (may be the same as validatorAddress for direct members).
func (m *HostManager) getValidatorPubKeys(ctx context.Context, validatorAddress, granterAddress string) ([]string, error) {
	var pubkeys []string
	queryClient := m.recorder.NewInferenceQueryClient()

	// Account pubkey (secp256k1) -- the key used for signing payload requests
	participant, err := queryClient.AccountByAddress(ctx, &inferenceTypes.QueryAccountByAddressRequest{
		Address: granterAddress,
	})
	if err == nil && participant.Pubkey != "" {
		pubkeys = append(pubkeys, participant.Pubkey)
	}

	// Warm keys via grantees query
	grantees, err := queryClient.GranteesByMessageType(ctx, &inferenceTypes.QueryGranteesByMessageTypeRequest{
		GranterAddress: granterAddress,
		MessageTypeUrl: "/inference.inference.MsgStartInference",
	})
	if err == nil {
		for _, g := range grantees.Grantees {
			pubkeys = append(pubkeys, g.PubKey)
		}
	}

	if len(pubkeys) == 0 {
		return nil, fmt.Errorf("no pubkeys found for %s (granter %s)", validatorAddress, granterAddress)
	}

	return pubkeys, nil
}

// retrievePayloadsWithAdjacentEpochs tries to retrieve payloads from storage,
// checking adjacent epochs if not found under the primary epochId.
func (m *HostManager) retrievePayloadsWithAdjacentEpochs(ctx context.Context, escrowID string, inferenceID string, epochID uint64) ([]byte, []byte, uint64, error) {
	parsedID, err := strconv.ParseUint(inferenceID, 10, 64)
	if err != nil {
		return nil, nil, 0, fmt.Errorf("invalid inference_id %q: %w", inferenceID, err)
	}
	prompt, response, err := m.payloadStore.Retrieve(ctx, escrowID, parsedID, epochID)
	if err == nil {
		return prompt, response, epochID, nil
	}
	if !errors.Is(err, payloads.ErrNotFound) {
		return nil, nil, 0, err
	}

	// Try adjacent epochs (epoch boundary race condition)
	adjacentEpochs := []uint64{}
	if epochID > 0 {
		adjacentEpochs = append(adjacentEpochs, epochID-1)
	}
	adjacentEpochs = append(adjacentEpochs, epochID+1)

	for _, adjEpoch := range adjacentEpochs {
		prompt, response, err := m.payloadStore.Retrieve(ctx, escrowID, parsedID, adjEpoch)
		if err == nil {
			return prompt, response, adjEpoch, nil
		}
		if !errors.Is(err, payloads.ErrNotFound) {
			return nil, nil, 0, err
		}
	}

	return nil, nil, 0, payloads.ErrNotFound
}

// signPayloadResponse signs the payload response using the same scheme as the public endpoint.
func (m *HostManager) signPayloadResponse(inferenceID string, promptPayload, responsePayload []byte) (string, error) {
	promptHash := utils.GenerateSHA256HashBytes(promptPayload)
	responseHash := utils.GenerateSHA256HashBytes(responsePayload)
	p := inferenceID + promptHash + responseHash

	components := calculations.SignatureComponents{
		Payload:         p,
		Timestamp:       0,
		TransferAddress: m.recorder.GetAccountAddress(),
		ExecutorAddress: "",
	}

	return calculations.Sign(m.recorder, components, calculations.Developer)
}

// SessionMemory is the retained-map sizes across loaded sessions.
type SessionMemory struct {
	Sessions    int
	Live        int
	Sealed      int
	Mempool     int
	Executing   int
	Validating  int
	Fattest     string
	FattestLive int
}

// SessionMemoryCounts sums map lengths across loaded sessions. It copies the
// server list under the session lock, then reads each host after releasing it,
// so a large live map is never walked and the session lock is not held across
// host locks.
func (m *HostManager) SessionMemoryCounts() SessionMemory {
	if m == nil {
		return SessionMemory{}
	}
	m.sessionsMutex.RLock()
	servers := make([]*transport.Server, 0, len(m.sessions))
	for _, srv := range m.sessions {
		servers = append(servers, srv)
	}
	m.sessionsMutex.RUnlock()

	var out SessionMemory
	out.Sessions = len(servers)
	for _, srv := range servers {
		if srv == nil || srv.Host() == nil {
			continue
		}
		c := srv.Host().MemoryCounts()
		out.Live += c.Live
		out.Sealed += c.Sealed
		out.Mempool += c.Mempool
		out.Executing += c.Executing
		out.Validating += c.Validating
		if c.Live > out.FattestLive {
			out.FattestLive = c.Live
			out.Fattest = c.EscrowID
		}
	}
	return out
}

// ActiveEscrowIDs returns the escrow IDs of all currently loaded sessions.
// The returned slice is a snapshot; the set may change after this call.
func (m *HostManager) ActiveEscrowIDs() []string {
	m.sessionsMutex.RLock()
	defer m.sessionsMutex.RUnlock()
	ids := make([]string, 0, len(m.sessions))
	for id := range m.sessions {
		ids = append(ids, id)
	}
	return ids
}

// TryLoadFromStorage recovers a session from the local SQLite store if it
// exists and is not already in memory. Returns nil if the session is not in
// this instance's store (i.e. it belongs to another instance).
func (m *HostManager) TryLoadFromStorage(escrowID string) error {
	if _, loaded := m.existingServer(escrowID); loaded {
		return nil
	}
	_, err := m.recoverAndStoreSession(escrowID)
	if err != nil {
		if errors.Is(err, storage.ErrSessionNotFound) {
			return nil
		}
		return err
	}
	return nil
}

// existingServer returns the transport server for an already-loaded session.
// Returns (nil, false) if the session is not currently in memory.
func (m *HostManager) existingServer(escrowID string) (*transport.Server, bool) {
	m.sessionsMutex.RLock()
	defer m.sessionsMutex.RUnlock()
	srv, ok := m.sessions[escrowID]
	return srv, ok
}

func (m *HostManager) hostSnapshot(escrowID string) (hostSnap, bool) {
	srv, ok := m.existingServer(escrowID)
	if !ok {
		return nil, false
	}
	return srv.Host(), true
}

// verifySnapshotRoot checks a restored snapshot against the state root the
// journal recorded at the snapshot nonce. Diff replay verifies every nonce this
// way; without it the snapshot path would trust the blob outright, which
// matters because the store can be shared between hosts and a snapshot is not
// self-authenticating. Journals pruned past the snapshot, and records written
// before state_hash existed, carry no root and cannot be checked.
func verifySnapshotRoot(store storage.Storage, sm *state.StateMachine, escrowID string, snapNonce uint64) error {
	records, err := store.GetDiffs(escrowID, snapNonce, snapNonce)
	if err != nil {
		return fmt.Errorf("load diff at snapshot nonce: %w", err)
	}
	if len(records) == 0 || len(records[0].StateHash) == 0 {
		return nil
	}
	want := records[0].StateHash
	got, err := sm.ComputeStateRoot()
	if err != nil {
		return fmt.Errorf("compute restored state root: %w", err)
	}
	if !bytes.Equal(got, want) {
		return fmt.Errorf("restored root %x does not match journal root %x at nonce %d", got, want, snapNonce)
	}
	return nil
}

// obsRepairJob carries the inputs for a deferred validation-obs rebuild: the
// nonce range of the journal, and the seal set as of that journal's last
// nonce. The replay loop does not retain the diffs. startObsRepair pages the
// range after the session is published. Anything the live path writes while
// the rebuild runs is queued by the gate and applied after it, so the two
// never overlap.
type obsRepairJob struct {
	from, to uint64
	sealed   []uint64
	sm       *state.StateMachine
}

// startObsRepair rebuilds validation obs and the sealed-inference index for a
// freshly published full-replay session in the background. The gate queues the
// session's obs writes for the duration, so the rebuild gets exclusive access
// without holding up the apply path. Failures leave the counters stale, which
// is why nothing outside the stats API may depend on them.
func (m *HostManager) startObsRepair(escrowID string, job *obsRepairJob) {
	if job == nil || m.obsGate == nil {
		return
	}
	diffs := 0
	if job.to >= job.from {
		diffs = int(job.to - job.from + 1)
	}
	m.obsRepairWG.Add(1)
	m.recoveryCounts.repairs.Add(1)
	m.publishRecoveryProgress()
	go func() {
		defer m.obsRepairWG.Done()
		defer func() {
			m.recoveryCounts.repairs.Add(-1)
			m.publishRecoveryProgress()
		}()
		startedAt := time.Now()
		// The mark is cleared only after the queued live writes are flushed,
		// so a restart at any point before that repeats the whole repair.
		err := storage.RunValidationObsRebuild(m.store, escrowID, func() error {
			return m.obsGate.RepairValidationObs(escrowID, func(inner storage.Storage) error {
				if err := storage.RebuildValidationObsFromJournal(inner, escrowID, job.from, job.to, job.sealed, nil); err != nil {
					return err
				}
				if job.sm == nil {
					return nil
				}
				return job.sm.RebuildSealedInferenceIndexFromRange(inner, job.from, job.to)
			})
		})
		if errors.Is(err, storage.ErrValidationObsRebuildBusy) {
			logging.Info("validation obs rebuild skipped; another instance is running it", inferenceTypes.System,
				"escrow_id", escrowID)
			return
		}
		if err != nil {
			logging.Warn("background validation obs rebuild failed", inferenceTypes.System,
				"escrow_id", escrowID, "duration", time.Since(startedAt), "error", err)
			return
		}
		logging.Info("rebuilt validation obs", inferenceTypes.System,
			"escrow_id", escrowID, "diffs", diffs,
			"sealed_inferences", len(job.sealed), "duration", time.Since(startedAt))
	}()
}

// WaitRecoveryRepairs blocks until background recovery rebuilds finish
// (validation obs and the sealed-inference index). Shutdown should call it: a
// rebuild interrupted after its clear leaves those rows empty until the next
// recovery repeats it from the pending mark.
func (m *HostManager) WaitRecoveryRepairs() {
	m.obsRepairWG.Wait()
}

func saveHostSnapshot(store storage.Storage, sm *state.StateMachine, escrowID string, nonce uint64) error {
	data, err := host.MarshalStateSnapshotWithCommitted(sm.ExportState(), sm.ExportCommittedEntries(), sm.ExportSealedNonces(), sm.ExportHeightSyncFloor())
	if err != nil {
		return fmt.Errorf("marshal snapshot: %w", err)
	}
	if err := store.SaveSnapshot(escrowID, nonce, data); err != nil {
		return fmt.Errorf("save snapshot: %w", err)
	}
	return nil
}

func (m *HostManager) hostOpts(epochID uint64) []host.HostOption {
	opts := []host.HostOption{
		host.WithValidator(m.validator),
		host.WithValidationCompletionRecorder(m.validationRecorder),
		host.WithStorage(m.store),
		host.WithEpochID(epochID),
		host.WithAvailabilityProvider(m.availability),
	}
	if m.maxNonce != nil {
		opts = append(opts, host.WithMaxNonceProvider(m.maxNonce))
	}
	if m.params != nil {
		sp := m.params.SessionParams()
		opts = append(opts, host.WithHeartbeatConfig(sp.Heartbeat), host.WithRepairConfig(sp.Repair))
	}
	if m.payloadStore != nil {
		ps := m.payloadStore
		// One epoch per call. The host probes the neighboring epochs itself,
		// matching the boundary between the escrow epoch and the phase epoch
		// used when the payload was stored.
		opts = append(opts, host.WithStoredResponse(func(ctx context.Context, escrowID string, inferenceID, epochID uint64) ([]byte, error) {
			_, response, err := ps.Retrieve(ctx, escrowID, inferenceID, epochID)
			if err != nil {
				if errors.Is(err, payloads.ErrNotFound) {
					return nil, nil
				}
				return nil, err
			}
			return response, nil
		}))
	}
	return m.appendChainOracleOpt(opts)
}

func (m *HostManager) sessionSMOpts(extra ...state.SMOption) []state.SMOption {
	if m.params != nil {
		extra = append(extra, state.WithHeartbeatConfig(m.params.SessionParams().Heartbeat))
	}
	if m.headerTimes != nil {
		extra = append(extra, state.WithHeaderTimes(m.headerTimes))
	}
	extra = append(extra, state.WithStampWallClock(time.Now))
	return extra
}

func closeTransportServer(srv *transport.Server) {
	if srv == nil {
		return
	}
	srv.CloseOutbound()
	if h := srv.Host(); h != nil {
		h.Close()
	}
}

// wireHostToHost stores host-signed SelectTransport clients so repair probes
// and timeout verify exist on a production child. A refused timeout reads the
// executor tip with GetState and ChallengeReceipt sends the missing diffs.
// Both go through the peer RPC client. Attach identity is m.signer. Gossip stays
// unwired: s.gossip is nil, so inbound gossip nonces and txs are dropped and
// nothing is broadcast.
//
// Chat never uses these clients, so binding does not wait for them: every
// slot is resolved in the background, and a slot whose URL lookup fails is
// retried on its next use instead of failing the session.
func (m *HostManager) wireHostToHost(srv *transport.Server, escrowID string, group []types.SlotAssignment) {
	if srv == nil || m.signer == nil || m.bridge == nil {
		return
	}
	if srv.Host() == nil {
		return
	}
	srv.SetPeerClients(map[int]transport.HostPeerClient{})
	srv.SetPeerResolver(m.peerResolver(escrowID, group))
	slots := make([]int, 0, len(group))
	for _, slot := range group {
		slots = append(slots, int(slot.SlotID))
	}
	srv.StartPeerLookups(slots...)
}

// peerResolver builds the host-signed client for one slot from the chain URL, falling back to escrow_cache when the query fails or returns none. With no URL from either it returns the query error, or transport.ErrPeerURLMissing if the query succeeded.
// Failures are logged here because the lookup runs off the bind path.
func (m *HostManager) peerResolver(escrowID string, group []types.SlotAssignment) transport.PeerResolver {
	routePrefix := devshardpkg.DefaultRoutePrefix()
	if v := strings.TrimSpace(m.boundVersion); v != "" {
		routePrefix = devshardpkg.VersionedRoutePrefix(v)
	}
	cfg := transport.DefaultClientConfig()
	cfg.RoutePrefix = routePrefix
	endpoints := transport.RPCEndpointsFromEnv()
	addrs := make(map[int]string, len(group))
	for _, slot := range group {
		addrs[int(slot.SlotID)] = slot.ValidatorAddress
	}
	resolve := func(slotID int, addr string) (transport.HostPeerClient, error) {
		url := ""
		info, err := m.bridge.GetHostInfo(addr)
		if err == nil && info != nil {
			url = strings.TrimSpace(info.URL)
		}
		if url == "" {
			url = m.cachedSlotURL(escrowID, addr)
			if url != "" && err != nil {
				logging.Info("devshard peer url served from escrow_cache (live fetch failed)", inferenceTypes.System,
					"escrow_id", escrowID, "slot", slotID, "participant", addr, "live_err", err)
			}
		}
		if url == "" {
			if err != nil {
				return nil, fmt.Errorf("get host info for slot %d %s: %w", slotID, addr, err)
			}
			return nil, fmt.Errorf("slot %d %s: %w", slotID, addr, transport.ErrPeerURLMissing)
		}
		hostHTTP := transport.NewHTTPClient(url, escrowID, m.signer, cfg)
		selected := transport.SelectTransport(hostHTTP, addr, endpoints, nil)
		pc, ok := selected.(transport.HostPeerClient)
		if !ok {
			return nil, fmt.Errorf("peer slot %d: SelectTransport returned %T", slotID, selected)
		}
		return pc, nil
	}
	return func(slotID int) (transport.HostPeerClient, error) {
		addr, ok := addrs[slotID]
		if !ok {
			return nil, fmt.Errorf("peer slot %d: not in group", slotID)
		}
		pc, err := resolve(slotID, addr)
		if err != nil {
			logging.Warn("devshard peer client unresolved; retried on next use", inferenceTypes.System,
				"escrow_id", escrowID, "slot", slotID, "participant", addr, "error", err)
		}
		return pc, err
	}
}
