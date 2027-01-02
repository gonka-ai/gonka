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

// See devshard/docs/devshardd-sessions.md#lookups-of-unknown-escrows.
type HostManager struct {
	sessionsMutex      sync.RWMutex
	sessions           map[string]*transport.Server
	resolutionFailures map[string]resolutionFailure
	escrowLookupMu     sync.Mutex
	escrowLookups      map[string]escrowLookupEntry
	escrowLookupPeer   map[string][]time.Time
	escrowLookupFloor  []time.Time
	knownCreators      map[string]time.Time
	rosterEscrows      map[string]*rosterEscrow
	rosterPeerSF       singleflight.Group
	sf                 singleflight.Group

	store              storage.Storage
	signer             *signing.Secp256k1Signer
	verifier           signing.Verifier
	engine             devshardpkg.InferenceEngine
	validator          devshardpkg.ValidationEngine
	validationRecorder devshardpkg.ValidationCompletionRecorder
	boundVersion       string
	bridge             bridge.MainnetBridge
	payloadStore       PayloadStore
	recorder           PayloadAuthClient
	availability       devshardpkg.AvailabilityProvider
	maxNonce           devshardpkg.MaxNonceProvider
	params             runtimeparams.Provider
	maxBodySize        int64

	recoveryGate   recoveryGate
	backlogDrained atomic.Bool
	recoveryCounts recoveryCounters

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

	payloadFaultStatus int
	payloadFaultAddr   string

	chainOracle      blocks.BlockOracle
	headerTimes      *headertime.Source
	hostEvents       *hostevents.Poller
	heightSync       *heightsync.AnchorScheduler
	heightSyncCloser func()
	heightSyncTip    interface{ Observe(h *blocks.Header) }
	cometLiveness    func(bool)

	rpcAuth       atomic.Pointer[rpcserver.PeerAuthHandler]
	rpcAuthOnce   sync.Once
	rpcAuthClosed atomic.Bool
}

// See devshard/docs/devshardd-sessions.md#failure-cache.
const (
	recoverSessionsConcurrency = 8
	resolutionFailureTTL       = 30 * time.Second
	notFoundResolutionTTL      = 5 * time.Second
	permanentFailureTTL        = 10 * time.Minute
	maxResolutionFailures      = 1024
	resolutionFailureLowWater  = maxResolutionFailures * 3 / 4

	// See devshard/docs/devshardd-sessions.md#settled-check-before-replay.
	recoveryEscrowCheckTimeout = 5 * time.Second
	recoveryEscrowCheckBudget  = 30 * time.Second
)

type resolutionFailure struct {
	err       error
	expiresAt time.Time
}

type recoveryCounters struct {
	total          atomic.Int64
	recovered      atomic.Int64
	failed         atomic.Int64
	versionSkipped atomic.Int64
	cancelled      atomic.Int64
	repairs        atomic.Int64
}

type RecoveryProgress struct {
	Complete       bool  `json:"recovery_complete"`
	Total          int64 `json:"sessions_total"`
	Recovered      int64 `json:"sessions_recovered"`
	Failed         int64 `json:"sessions_failed"`
	VersionSkipped int64 `json:"sessions_version_skipped"`
	Pending        int64 `json:"sessions_pending"`
}

// See devshard/docs/devshardd-sessions.md#demand-priority.
type recoveryGate struct {
	mu        sync.Mutex
	cond      *sync.Cond
	inFlight  int
	requested map[string]struct{}
	order     []string
	stopped   bool
}

const maxRequestedRecoveryEscrows = 4096

func (g *recoveryGate) condLocked() *sync.Cond {
	if g.cond == nil {
		g.cond = sync.NewCond(&g.mu)
	}
	return g.cond
}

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

func (g *recoveryGate) isRequested(escrowID string) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	_, ok := g.requested[escrowID]
	return ok
}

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

// See devshard/docs/devshardd-sessions.md#demand-priority.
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

func (g *recoveryGate) stop() {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.stopped = true
	g.condLocked().Broadcast()
}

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
	if !m.attachDoorOpen(escrow.EpochID) {
		return false, nil
	}
	return true, nil
}

func escrowNotOpen(escrowID string, err error) (*transport.Server, error) {
	return nil, fmt.Errorf("escrow %s is not open on this host: %w", escrowID, err)
}

func (m *HostManager) StorageReady() bool {
	if r, ok := m.store.(interface{ Ready() bool }); ok {
		return r.Ready()
	}
	return true
}

func (m *HostManager) StorageFatalErrors() <-chan error {
	if reporter, ok := m.store.(interface{ FatalErrors() <-chan error }); ok {
		return reporter.FatalErrors()
	}
	return nil
}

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

func (m *HostManager) SetMaxNonceProvider(p devshardpkg.MaxNonceProvider) {
	m.maxNonce = p
}

func (m *HostManager) SetParamsProvider(p runtimeparams.Provider) {
	m.params = p
}

func (m *HostManager) SetBinaryVersion(v string) {
	m.binaryVersion = strings.TrimSpace(v)
}

// See devshard/docs/devshardd-sessions.md#closing-and-eviction.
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

func (m *HostManager) Close() error {
	m.ClosePeerRPC()
	m.CloseHosts()
	m.CloseHeightSync()
	return m.store.Close()
}

func (m *HostManager) SessionServer(escrowID string) (*transport.Server, error) {
	return m.getOrCreate(escrowID, nil)
}

// See devshard/docs/devshardd-sessions.md#binding.
func (m *HostManager) SessionServerExisting(escrowID string) (*transport.Server, error) {
	if srv, ok := m.existingServer(escrowID); ok {
		return srv, nil
	}
	now := time.Now()
	if err := m.cachedResolutionFailure(escrowID, now); err != nil {
		return nil, err
	}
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

// See devshard/docs/devshardd-sessions.md#failure-cache.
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

// See devshard/docs/devshardd-sessions.md#lookups-of-unknown-escrows.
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

// See devshard/docs/devshardd-sessions.md#binding.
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

	srv, err = m.getOrCreate(escrowID, escrow)
	if err != nil {
		return nil, err
	}
	if !srv.IsOwner(addr) {
		return nil, nil
	}
	return srv, nil
}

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

// See devshard/docs/devshardd-sessions.md#binding.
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

func (m *HostManager) HandleSettlementFinalized(escrowID string) error {
	m.sessionsMutex.Lock()
	srv, hadSession := m.sessions[escrowID]
	delete(m.sessions, escrowID)
	m.sessionsMutex.Unlock()
	if hadSession {
		closeTransportServer(srv)
		observability.DeleteEscrowMetrics(escrowID)
	}

	m.rememberResolutionFailure(escrowID, bridge.ErrEscrowSettled, time.Now())

	if err := m.store.MarkSettled(escrowID); err != nil {
		if errors.Is(err, storage.ErrSessionNotFound) && !hadSession {
			return nil
		}
		return err
	}
	return nil
}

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

// See devshard/docs/devshardd-sessions.md#failure-cache.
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

// See devshard/docs/devshardd-sessions.md#failure-cache.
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

// See devshard/docs/devshardd-sessions.md#settlement-racing-creation.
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

func (m *HostManager) pruneCutoff() uint64 {
	if h, ok := m.store.(interface{ PruneCutoff() uint64 }); ok {
		return h.PruneCutoff()
	}
	return 0
}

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
		m.sessionSMOpts(state.WithWarmKeyResolver(bridge.ApplyWarmKeyCheck(m.bridge)), state.WithVersion(m.boundVersion))...,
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

func (m *HostManager) RecoverSessions() error {
	return m.RecoverSessionsContext(context.Background())
}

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

func (m *HostManager) RecoveryComplete() bool {
	return m.backlogDrained.Load() && m.recoveryCounts.repairs.Load() == 0
}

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

func (m *HostManager) publishRecoveryProgress() {
	p := m.RecoveryProgressSnapshot()
	observability.SetSessionRecovery(p.Total, p.Recovered, p.Failed, p.VersionSkipped, p.Pending, p.Complete)
}

// See devshard/docs/devshardd-sessions.md#settled-check-before-replay.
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
		if cutoff := m.pruneCutoff(); cutoff > 0 && sess.EpochID < cutoff {
			logging.Info("skipping recovery of prune-bound session", inferenceTypes.System,
				"escrow_id", sess.EscrowID, "epoch_id", sess.EpochID, "cutoff", cutoff)
			continue
		}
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

// See devshard/docs/devshardd-sessions.md#snapshot-restore.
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
			m.sessionSMOpts(state.WithWarmKeyResolver(bridge.ApplyWarmKeyCheck(m.bridge)), state.WithVersion(recoveredVersion))...,
		)
	}
	sm, err := newStateMachine()
	if err != nil {
		return nil, nil, fmt.Errorf("create state machine: %w", err)
	}

	replayFrom := uint64(1)
	if meta.LatestNonce > 0 {
		snapNonce, snapData, snapErr := m.store.LoadSnapshot(escrowID)
		if snapErr == nil && snapNonce > 0 && snapNonce <= meta.LatestNonce {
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
					sm.InjectWarmKeys(rec.WarmKeyDelta)
					root, applyErr := sm.ApplyLocalPersistedRecord(rec)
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

		// See devshard/docs/devshardd-sessions.md#validation-observability-and-sealed-index.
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

// See devshard/docs/devshardd-sessions.md#route-order.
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
	}
	devshardserver.RegisterLazySessionRoutes(g, m, m, m, opts...)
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
		sessionKey, err := m.signer.DerivePeerSessionKey(hostAddr, version, rpcserver.SessionKeyID)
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

func (m *HostManager) ClosePeerRPC() {
	m.rpcAuthClosed.Store(true)
	m.rpcAuthOnce.Do(func() {})
	if h := m.rpcAuth.Load(); h != nil {
		h.Close()
	}
	observability.SetPeerRPCEnabled(false)
}

type PayloadAuthInput struct {
	InferenceID      string
	ValidatorAddress string
	Timestamp        int64
	EpochID          uint64
	Signature        string
}

// See devshard/docs/devshardd-sessions.md#serving-payloads.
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

func (m *HostManager) ServeGetPayload(ctx context.Context, srv *transport.Server, in PayloadAuthInput) (*validationpkg.PayloadResponse, error) {
	return m.serveGetPayload(ctx, srv.Host().EscrowID(), srv.Host().Group(), in)
}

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
		Signature:        string(req.GetSignature()),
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

func (m *HostManager) findGranterInGroup(validatorAddress string, group []types.SlotAssignment) (string, error) {
	for _, slot := range group {
		if slot.ValidatorAddress == validatorAddress {
			return validatorAddress, nil
		}
	}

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

func (m *HostManager) getValidatorPubKeys(ctx context.Context, validatorAddress, granterAddress string) ([]string, error) {
	var pubkeys []string
	queryClient := m.recorder.NewInferenceQueryClient()

	participant, err := queryClient.AccountByAddress(ctx, &inferenceTypes.QueryAccountByAddressRequest{
		Address: granterAddress,
	})
	if err == nil && participant.Pubkey != "" {
		pubkeys = append(pubkeys, participant.Pubkey)
	}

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

// See devshard/docs/devshardd-sessions.md#closing-and-eviction.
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

func (m *HostManager) ActiveEscrowIDs() []string {
	m.sessionsMutex.RLock()
	defer m.sessionsMutex.RUnlock()
	ids := make([]string, 0, len(m.sessions))
	for id := range m.sessions {
		ids = append(ids, id)
	}
	return ids
}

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

// See devshard/docs/devshardd-sessions.md#snapshot-restore.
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

type obsRepairJob struct {
	from, to uint64
	sealed   []uint64
	sm       *state.StateMachine
}

// See devshard/docs/devshardd-sessions.md#validation-observability-and-sealed-index.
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

// See devshard/docs/devshardd-sessions.md#peer-clients.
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
