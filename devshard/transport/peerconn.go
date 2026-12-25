package transport

import (
	"context"
	crand "crypto/rand"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"connectrpc.com/connect"

	devshardpkg "devshard"
	"devshard/logging"
	"devshard/observability"
	"devshard/signing"
	"devshard/transport/rpcpb"
	"devshard/transport/rpcpb/rpcpbconnect"

	"common/httpguard"
)

const (
	defaultAttachBackoffMin = 50 * time.Millisecond
	defaultAttachBackoffMax = 5 * time.Second
	defaultWatchStale       = 90 * time.Second // 3 × 30s heartbeat
	attachNonceBytes        = 16
	tokenRefreshFraction    = 0.75
	reattachReasonWatch     = "watch"
	reattachReasonTTL       = "ttl"
	defaultAttachTTL        = 5 * time.Minute
	maxAttachTTL            = time.Hour
	minAttachTTL            = 30 * time.Second
)

// DefaultAttachTimeout bounds one Attach (first handshake or TTL refresh).
// Same hang cap as DefaultHeightSeedTimeout; a distinct name so a hung
// refresh is not confused with a hung seed. A failed refresh keeps Watch
// and the live token while this timeout fires.
const DefaultAttachTimeout = 5 * time.Second

// ErrPeerNotReady is returned when an RPC is issued before Attach has
// published a token. Callers must fail fast — do not wait on Attach.
var ErrPeerNotReady = errors.New("peer rpc session not ready")

// ErrPeerPayloadUnanswered wraps ErrPeerNotReady when a payload RPC's own
// handshake wait expired, or the live token was gone when that RPC was
// built. A connection this process already closed stays a plain
// ErrPeerNotReady.
var ErrPeerPayloadUnanswered = fmt.Errorf("%w: payload session unanswered", ErrPeerNotReady)

var (
	errWatchStale   = errors.New("watch heartbeat stale")
	errAttachTTL    = errors.New("attach expires_at is out of range")
	errNoAttachDoor = errors.New("peer rpc has no attach door")
	// errWatchStreamCap is a local max_streams refusal. The token is still
	// good; Watch waits for a free slot instead of Attaching again.
	errWatchStreamCap = errors.New("too many concurrent streams")
)

var (
	peerConnMu         sync.Mutex
	peerConnRegistry   = map[string]*PeerConn{}
	peerConnSuperseded = map[*PeerConn]struct{}{}
)

// PeerConnConfig is one Attach/Watch session to a (host, version, URL, signer) child.
type PeerConnConfig struct {
	BaseURL      string
	RoutePrefix  string
	DoorEscrowID string
	HostAddress  string
	Signer       signing.Signer
	MaxConns     int
	// DirectMux skips /sessions/{id}/rpc on the Connect base. Tests that
	// point at rpcserver.NewMux set this.
	DirectMux bool
	Adoption  *PeerRPCAdoption
	// WatchStale is how long to wait between Watch beats before reconnecting.
	// Zero means 90s.
	WatchStale time.Duration
	BackoffMin time.Duration
	BackoffMax time.Duration
	Now        func() time.Time
	Sleep      func(context.Context, time.Duration) error
	Jitter     func(time.Duration) time.Duration
	// ReadMaxBytes overrides DefaultRPCReadMaxBytes for handshake and
	// ordinary unary Connect clients. Zero uses 16 KiB.
	// GetDiffs and GetMempool responses use DefaultRPCQueryReadMaxBytes (10 MiB).
	// VerifyTimeout / VerifyErrorMiss / ChallengeReceipt use
	// DefaultRPCLargeReadMaxBytes (10 MiB). GetPayload client reads use
	// GetPayload client reads use the smallest rpcPayloadReadBuckets
	// entry >= PayloadReadLimit (32 / 64 / 256 / 512 MiB). Chat stays
	// DefaultMaxBodySize.
	ReadMaxBytes int
	// MinTTL is the floor for AttachResponse.expires_at remaining time.
	// Zero uses minAttachTTL (30s). Tests that must use a SessionTTL
	// below that floor (unix-second TTL refresh) set this explicitly.
	MinTTL time.Duration
	// DialSet is the optional h2 origin. Empty H2URL means HTTP/1.1 on
	// BaseURL only. Production fills H2URL with InferenceUrl's own origin
	// (PeerRPCDialSetFromEnv); tests may point it elsewhere. TLS SNI and
	// verify use InferenceURL's hostname.
	DialSet PeerRPCDialSet
	// H2ProbeTimeout bounds dial and TLS for the h2 origin. The Attach
	// RPC uses DefaultAttachTimeout. Zero uses DefaultRPCH2ProbeTimeout (3s).
	H2ProbeTimeout time.Duration
	// H2ReadIdleTimeout PINGs a quiet h2 mux. Zero uses
	// DefaultRPCH2ReadIdleTimeout (15s).
	H2ReadIdleTimeout time.Duration
	// H2PingTimeout bounds that PING. Zero uses DefaultRPCH2PingTimeout (5s).
	H2PingTimeout time.Duration
	// GRPC uses connect.WithGRPC while the live origin is HTTP/2. The
	// HTTP/1.1 fallback stays Connect. Ignored when H2URL is empty.
	GRPC                 bool
	ChatCompressMinBytes int
}

func (c PeerConnConfig) version() string {
	if c.DirectMux {
		return "direct"
	}
	v, err := devshardpkg.VersionForRoutePrefix(c.RoutePrefix)
	if err != nil || v == "" {
		return c.RoutePrefix
	}
	return v
}

func (c PeerConnConfig) childID() string {
	return c.HostAddress + "@" + c.version()
}

// PeerChildID is the adoption / Prometheus identity for a host child
// (addr@version). BindEscrowHosts and SetPeerConnReady must use the same
// string.
func PeerChildID(hostAddress, routePrefix string) string {
	hostAddress = strings.TrimSpace(hostAddress)
	if hostAddress == "" {
		return ""
	}
	return PeerConnConfig{HostAddress: hostAddress, RoutePrefix: routePrefix}.childID()
}

func (c PeerConnConfig) signerAddress() string {
	if c.Signer == nil {
		return ""
	}
	return c.Signer.Address()
}

// registryKey is the PeerConn map identity: host child + signer.
// The registry holds the conn for the newest URL. Conns to earlier URLs stay
// in peerConnSuperseded until their last Release, so one child and signer can
// have one Watch per live URL. Different signers never share a conn.
// Prometheus still uses childID.
func (c PeerConnConfig) registryKey() string {
	return c.childID() + "|" + c.signerAddress()
}

func (c PeerConnConfig) endpointKey() string {
	base := strings.TrimRight(strings.TrimSpace(c.BaseURL), "/")
	h2 := strings.TrimRight(strings.TrimSpace(c.DialSet.H2URL), "/")
	return base + "|" + h2
}

func (c PeerConnConfig) connectBase(escrowID string) string {
	base := strings.TrimRight(strings.TrimSpace(c.BaseURL), "/")
	if c.DirectMux {
		return base
	}
	prefix := strings.TrimRight(c.RoutePrefix, "/")
	if prefix == "" {
		prefix = strings.TrimRight(devshardpkg.DefaultRoutePrefix(), "/")
	}
	return base + prefix + "/sessions/" + escrowID + "/rpc"
}

func (c PeerConnConfig) now() time.Time {
	if c.Now != nil {
		return c.Now()
	}
	return time.Now()
}

func (c PeerConnConfig) sleep(ctx context.Context, d time.Duration) error {
	if c.Sleep != nil {
		return c.Sleep(ctx, d)
	}
	return sleepContext(ctx, d)
}

func (c PeerConnConfig) jitter(d time.Duration) time.Duration {
	if d <= 0 {
		return 0
	}
	if c.Jitter != nil {
		return c.Jitter(d)
	}
	// Full jitter in [d/2, d].
	half := d / 2
	span := d - half
	if span <= 0 {
		return d
	}
	return half + time.Duration(rand.Int64N(int64(span)+1))
}

// PeerConn is one Attach → Watch session per (host, version, URL, signer).
type PeerConn struct {
	cfg    PeerConnConfig
	http   *http.Client
	origin *originSwitchTransport
	// authDoor is first Attach (URL escrow is the AllowsSender door).
	authDoor rpcpbconnect.PeerAuthServiceClient
	// authHost is Watch and live renewals: /sessions/_/rpc, no door.
	authHost rpcpbconnect.PeerAuthServiceClient
	// authHostProbe Attaches on the h2 origin only (refreshLive). Nil when
	// H2URL is empty.
	authHostProbe rpcpbconnect.PeerAuthServiceClient
	// httpH2 is pinned to the h2 origin; native gRPC clients use it.
	httpH2 *http.Client
	// authDoorGRPC / authHostGRPC are native gRPC (connect.WithGRPC). Used
	// only while usingH2(); HTTP/1.1 fallback keeps authDoor / authHost.
	authDoorGRPC rpcpbconnect.PeerAuthServiceClient
	authHostGRPC rpcpbconnect.PeerAuthServiceClient
	key          string
	refs         atomic.Int32
	state        atomic.Int32 // 0 unauthenticated, 1 attaching, 2 ready

	token   atomic.Pointer[[]byte]
	expires atomic.Int64 // unix seconds

	ctx       context.Context
	cancel    context.CancelFunc
	done      chan struct{}
	startOnce sync.Once
	stopOnce  sync.Once

	// waitMu / waitCh wake WaitReady. close-and-replace is the broadcast:
	// publishToken, setState(ready), last door gone, Close.
	waitMu sync.Mutex
	waitCh chan struct{}

	// doorWaitMu / doorCh wake the attach loop when a door appears.
	// Separate from waitCh so WaitReady and the no-door wait do not
	// consume each other's broadcast.
	doorWaitMu sync.Mutex
	doorCh     chan struct{}
	noDoorLog  atomic.Int64 // unix nano of the last "no attach door" log

	// budget is the advertised peer-weight bucket (messages_per_min /
	// messages_burst × RPCProcedureWeight). Shared by every RPCClient on
	// this connection. IP Attach is not paced: success refunds.
	budget  peerRPCBudget
	streams peerStreamBudget
	firstOK atomic.Bool

	// doors are escrow IDs of live RPCClient refs. First Attach (and
	// re-Attach after a full session loss) must use one of these, not
	// HostRPCEscrowID: checkAllow needs a real roster. deadDoors are
	// settled / not-found ids that must not be retried.
	doorMu     sync.Mutex
	doors      map[string]int
	deadDoors  map[string]struct{}
	refusals   map[string]uint64 // dead-door answers per id; reviveDoor keeps them
	hadDoor    bool              // set by the first real addDoor; empty doors then mean none
	attachDoor string
	// authByDoor caches PeerAuth clients per escrow. The creator door is
	// seeded from authDoor; other doors are built once and dropped with the door.
	authByDoor       map[string]rpcpbconnect.PeerAuthServiceClient
	authByDoorGRPC   map[string]rpcpbconnect.PeerAuthServiceClient
	doorClientsBuilt int
}

const (
	stateUnauthenticated int32 = 0
	stateAttaching       int32 = 1
	stateReady           int32 = 2
)

func stateName(s int32) string {
	switch s {
	case stateAttaching:
		return observability.PeerSessionAttaching
	case stateReady:
		return observability.PeerSessionReady
	default:
		return observability.PeerSessionUnauthenticated
	}
}

func NewPeerConn(cfg PeerConnConfig) *PeerConn {
	if cfg.MaxConns <= 0 {
		cfg.MaxConns = DefaultRPCMaxConnsPerPeer
	}
	if cfg.BackoffMin <= 0 {
		cfg.BackoffMin = defaultAttachBackoffMin
	}
	if cfg.BackoffMax <= 0 {
		cfg.BackoffMax = defaultAttachBackoffMax
	}
	if cfg.WatchStale <= 0 {
		cfg.WatchStale = defaultWatchStale
	}
	maxConns := cfg.MaxConns
	origin, rt := newPeerConnTransports(cfg, maxConns)
	httpClient := &http.Client{
		Transport:     rt,
		CheckRedirect: noFollowRedirects,
	}
	opts := connectClientOptions(cfg.ReadMaxBytes)
	grpcOpts := maybeGRPC(opts, cfg.GRPC)
	doorBase := cfg.connectBase(cfg.DoorEscrowID)
	hostBase := cfg.connectBase(HostRPCEscrowID)
	authDoor := rpcpbconnect.NewPeerAuthServiceClient(httpClient, doorBase, opts...)
	authHost := authDoor
	if hostBase != doorBase {
		authHost = rpcpbconnect.NewPeerAuthServiceClient(httpClient, hostBase, opts...)
	}
	// Native gRPC needs HTTP/2 framing end to end, so its clients are pinned
	// to the h2 origin and never follow the switch onto HTTP/1.1. A gRPC
	// request selected just before the switch flips off still fails on the
	// dead mux rather than reaching nginx with gRPC framing.
	var httpH2 *http.Client
	if h2 := origin.h2Only(); h2 != nil {
		httpH2 = &http.Client{Transport: peerRPCInstrumentation(h2, cfg, maxConns, &origin.inflight), CheckRedirect: noFollowRedirects}
	}
	// The live-session HTTP/2 probe Attaches on a client pinned to the h2
	// origin, so the shared switch flips only after that probe succeeded.
	var authHostProbe rpcpbconnect.PeerAuthServiceClient
	if httpH2 != nil {
		authHostProbe = rpcpbconnect.NewPeerAuthServiceClient(httpH2, hostBase, opts...)
	}
	var authDoorGRPC, authHostGRPC rpcpbconnect.PeerAuthServiceClient
	if cfg.GRPC && httpH2 != nil {
		authDoorGRPC = rpcpbconnect.NewPeerAuthServiceClient(httpH2, doorBase, grpcOpts...)
		authHostGRPC = authDoorGRPC
		if hostBase != doorBase {
			authHostGRPC = rpcpbconnect.NewPeerAuthServiceClient(httpH2, hostBase, grpcOpts...)
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	p := &PeerConn{
		cfg:            cfg,
		http:           httpClient,
		httpH2:         httpH2,
		origin:         origin,
		authDoor:       authDoor,
		authHost:       authHost,
		authHostProbe:  authHostProbe,
		authDoorGRPC:   authDoorGRPC,
		authHostGRPC:   authHostGRPC,
		key:            cfg.registryKey(),
		ctx:            ctx,
		cancel:         cancel,
		done:           make(chan struct{}),
		waitCh:         make(chan struct{}),
		doorCh:         make(chan struct{}),
		doors:          make(map[string]int),
		deadDoors:      make(map[string]struct{}),
		refusals:       make(map[string]uint64),
		attachDoor:     cfg.DoorEscrowID,
		authByDoor:     make(map[string]rpcpbconnect.PeerAuthServiceClient),
		authByDoorGRPC: make(map[string]rpcpbconnect.PeerAuthServiceClient),
	}
	if validAttachDoorID(cfg.DoorEscrowID) {
		if authDoor != nil {
			p.authByDoor[cfg.DoorEscrowID] = authDoor
		}
		if authDoorGRPC != nil {
			p.authByDoorGRPC[cfg.DoorEscrowID] = authDoorGRPC
		}
	}
	// Zero state is already unauthenticated, so setState would no-op and the
	// gauge would stay unpublished until the first real transition.
	p.publishChildState(stateUnauthenticated)
	return p
}

func newPeerConnTransports(cfg PeerConnConfig, maxConns int) (*originSwitchTransport, http.RoundTripper) {
	dialer := httpguard.NewDialer()
	h1 := &http.Transport{
		MaxIdleConnsPerHost: min(maxConns, DefaultRPCMaxIdleConnsPerPeer),
		MaxConnsPerHost:     maxConns,
		IdleConnTimeout:     120 * time.Second,
		TLSHandshakeTimeout: 10 * time.Second,
		DialContext:         DefaultHostConnectionTracker().TrackDialContext(dialer.DialContext, transportAddress(cfg.BaseURL)),
	}
	h2URL := parseH2Origin(cfg.DialSet.H2URL)
	var h2 http.RoundTripper
	if h2URL != nil {
		h2Dial := DefaultHostConnectionTracker().TrackDialContext(dialer.DialContext, transportAddress(cfg.DialSet.H2URL))
		serverName := rpcH2ServerName(cfg.DialSet.InferenceURL)
		if serverName == "" {
			serverName = rpcH2ServerName(cfg.BaseURL)
		}
		h2 = rpch2Clients.get(h2URL, serverName, h2Dial, cfg.H2ReadIdleTimeout, cfg.H2PingTimeout, h2ProbeTimeout(cfg))
	}
	origin := newOriginSwitchTransport(h1, h2, h2URL)
	rt := peerRPCInstrumentation(origin, cfg, maxConns, &origin.inflight)
	return origin, rt
}

func peerRPCInstrumentation(base http.RoundTripper, cfg PeerConnConfig, maxConns int, inflight *atomic.Int32) http.RoundTripper {
	return DefaultHostConnectionTracker().WrapRoundTripper(&poolWatchRoundTripper{base: base, peer: cfg.childID(), max: maxConns, shared: inflight})
}

// outboundPeerReleased is process-wide. The retiring child sets it so a
// later RPC cannot open a new PeerConn. Live tokens are not revoked; this
// process stops using them.
var outboundPeerReleased atomic.Bool

var (
	peerReleaseMu sync.Mutex
	peerReleaseCh = make(chan struct{})
)

func peerReleaseNotify() <-chan struct{} {
	peerReleaseMu.Lock()
	defer peerReleaseMu.Unlock()
	return peerReleaseCh
}

func signalPeerRelease() {
	outboundPeerReleased.Store(true)
	peerReleaseMu.Lock()
	defer peerReleaseMu.Unlock()
	select {
	case <-peerReleaseCh:
	default:
		close(peerReleaseCh)
	}
}

var errPeerRetired = errors.New("peer generation retired")

// payloadFetchGate cancels payload RPCs that are still on the peer when
// this generation is released. Replacing the context lets a test clear the
// gate; callers snapshot ctx under the mutex and re-check the flag.
var payloadFetchGate struct {
	mu     sync.Mutex
	ctx    context.Context
	cancel context.CancelFunc
}

func ensurePayloadFetchGateLocked() {
	if payloadFetchGate.ctx == nil {
		payloadFetchGate.ctx, payloadFetchGate.cancel = context.WithCancel(context.Background())
	}
}

func cancelInflightPayloadFetches() {
	payloadFetchGate.mu.Lock()
	ensurePayloadFetchGateLocked()
	cancel := payloadFetchGate.cancel
	payloadFetchGate.ctx, payloadFetchGate.cancel = context.WithCancel(context.Background())
	payloadFetchGate.mu.Unlock()
	cancel()
}

// OutboundPeersReleased reports that this process has dropped its outbound
// peer sessions. Payload fetches that fail after this are this process's
// closed connection, not an executor fault.
func OutboundPeersReleased() bool {
	return outboundPeerReleased.Load()
}

// WithPayloadFetchCancel returns a child of parent that is also cancelled
// when outbound peers are released. The parent stays live so a validation
// that already has the payload can finish.
func WithPayloadFetchCancel(parent context.Context) (context.Context, context.CancelFunc) {
	if parent == nil {
		parent = context.Background()
	}
	ctx, cancel := context.WithCancel(parent)
	if outboundPeerReleased.Load() {
		cancel()
		return ctx, func() {}
	}
	payloadFetchGate.mu.Lock()
	ensurePayloadFetchGateLocked()
	src := payloadFetchGate.ctx
	released := outboundPeerReleased.Load()
	payloadFetchGate.mu.Unlock()
	if released || src.Err() != nil {
		cancel()
		return ctx, func() {}
	}
	stop := context.AfterFunc(src, cancel)
	if outboundPeerReleased.Load() {
		stop()
		cancel()
		return ctx, func() {}
	}
	return ctx, func() {
		stop()
		cancel()
	}
}

// MarkOutboundPeersReleasedForTest sets the retiring-generation flag
// without closing conns already in the registry. Tests defer
// ResetOutboundPeerReleaseForTest.
func MarkOutboundPeersReleasedForTest() {
	signalPeerRelease()
}

// AcquirePeerConnForTest inserts cfg into the process registry the same
// way SelectTransport does.
func AcquirePeerConnForTest(cfg PeerConnConfig) *PeerConn {
	return acquirePeerConn(cfg)
}

// ResetOutboundPeerReleaseForTest clears the retiring-generation gate.
// Tests that release outbound peers must defer it.
func ResetOutboundPeerReleaseForTest() {
	peerReleaseMu.Lock()
	outboundPeerReleased.Store(false)
	peerReleaseCh = make(chan struct{})
	peerReleaseMu.Unlock()
	payloadFetchGate.mu.Lock()
	old := payloadFetchGate.cancel
	payloadFetchGate.ctx, payloadFetchGate.cancel = context.WithCancel(context.Background())
	payloadFetchGate.mu.Unlock()
	if old != nil {
		old()
	}
}

// ReleaseOutboundPeerConns stops every outbound Attach/Watch in this process
// and refuses new ones. It also cancels payload fetches still waiting on
// those peers. The admin listener calls it when versiond retires this
// generation, after validation enqueue has been stopped. Safe to call more
// than once.
func ReleaseOutboundPeerConns() {
	signalPeerRelease()
	cancelInflightPayloadFetches()
	peerConnMu.Lock()
	conns := make([]*PeerConn, 0, len(peerConnRegistry)+len(peerConnSuperseded))
	for key, pc := range peerConnRegistry {
		delete(peerConnRegistry, key)
		conns = append(conns, pc)
	}
	for pc := range peerConnSuperseded {
		delete(peerConnSuperseded, pc)
		conns = append(conns, pc)
	}
	peerConnMu.Unlock()
	var wg sync.WaitGroup
	for _, pc := range conns {
		wg.Add(1)
		go func(pc *PeerConn) {
			defer wg.Done()
			pc.Close()
		}(pc)
	}
	wg.Wait()
}

// testPeerConnBeforeInsert runs after NewPeerConn and before the registry
// insert. Tests set the release flag in that gap.
var testPeerConnBeforeInsert func()

// testWatchRecvExit runs when a Watch receive goroutine has handed off the
// stream end and is about to exit.
var testWatchRecvExit func(*PeerConn)

func livePeerConnLocked(key, endpoint string) *PeerConn {
	if pc := peerConnRegistry[key]; pc != nil && pc.cfg.endpointKey() == endpoint {
		return pc
	}
	for pc := range peerConnSuperseded {
		if pc.key == key && pc.cfg.endpointKey() == endpoint {
			return pc
		}
	}
	return nil
}

func acquirePeerConn(cfg PeerConnConfig) *PeerConn {
	if outboundPeerReleased.Load() {
		pc := NewPeerConn(cfg)
		pc.Close()
		return pc
	}
	key := cfg.registryKey()
	endpoint := cfg.endpointKey()
	peerConnMu.Lock()
	if pc := livePeerConnLocked(key, endpoint); pc != nil {
		pc.refs.Add(1)
		peerConnMu.Unlock()
		return pc
	}
	peerConnMu.Unlock()

	fresh := NewPeerConn(cfg)
	if hook := testPeerConnBeforeInsert; hook != nil {
		hook()
	}
	peerConnMu.Lock()
	// ReleaseOutboundPeerConns may have drained the registry while this
	// conn was built outside the lock. Inserting it would Start an Attach
	// on the retiring generation.
	if outboundPeerReleased.Load() {
		peerConnMu.Unlock()
		fresh.Close()
		return fresh
	}
	if pc := livePeerConnLocked(key, endpoint); pc != nil {
		pc.refs.Add(1)
		peerConnMu.Unlock()
		// Never Start'ed. Close cancels the unused context.
		fresh.Close()
		return pc
	}
	if pc := peerConnRegistry[key]; pc != nil {
		peerConnSuperseded[pc] = struct{}{}
		logging.Info("peer rpc endpoint changed; new clients use a new connection",
			"subsystem", "transport",
			"peer", cfg.childID(),
			"old_url", pc.cfg.BaseURL,
			"new_url", cfg.BaseURL,
		)
	}
	fresh.refs.Store(1)
	peerConnRegistry[key] = fresh
	peerConnMu.Unlock()
	return fresh
}

// Start runs the Attach/Watch loop. Idempotent. Tests that construct via
// NewPeerConn must call Start. Registry-backed conns start from the first
// NewRPCClient so addDoor runs before the first Attach.
func (p *PeerConn) Start() {
	if p == nil {
		return
	}
	p.startOnce.Do(func() { go p.loop() })
}

func (p *PeerConn) loop() {
	defer close(p.done)
	backoff := time.Duration(0)
	for {
		if !p.liveSession() && !p.hasAttachDoor() {
			p.clearToken()
			p.noteNoAttachDoor()
			if !p.waitForAttachDoor() {
				return
			}
			backoff = 0
			continue
		}
		if outboundPeerReleased.Load() {
			p.dropRetired()
			return
		}
		if err := p.cfg.sleep(p.ctx, p.cfg.jitter(backoff)); err != nil {
			return
		}
		if outboundPeerReleased.Load() {
			p.dropRetired()
			return
		}
		p.setState(stateAttaching)
		tok, exp, err := p.attach()
		if errors.Is(err, errNoAttachDoor) {
			p.setState(stateUnauthenticated)
			p.clearToken()
			p.noteNoAttachDoor()
			if !p.waitForAttachDoor() {
				return
			}
			backoff = 0
			continue
		}
		p.incAttach(err)
		if err != nil {
			logging.Warn("peer rpc attach failed",
				"subsystem", "transport",
				"host", p.cfg.HostAddress,
				"error", err,
			)
			p.setState(stateUnauthenticated)
			p.clearToken()
			backoff = p.attachBackoff(backoff)
			continue
		}
		p.publishToken(tok, exp)
		p.setState(stateReady)
		if p.firstOK.CompareAndSwap(false, true) {
			RecordPeerReconnect(p.metricPeer(), ReconnectFirstAttach)
		}
		sawBeat, err := p.serveWatch(tok, exp)
		if err != nil {
			if p.ctx.Err() != nil {
				return
			}
			if errors.Is(err, errPeerRetired) || outboundPeerReleased.Load() {
				logging.Warn("peer rpc release: this generation is retiring",
					"subsystem", "transport",
					"host", p.cfg.HostAddress,
					"peer", p.metricPeer(),
				)
				p.dropRetired()
				return
			}
			// A Watch that delivered a beat was healthy. The next failure
			// starts again at BackoffMin. Fast failures (no beat) keep
			// growing, including across a successful Attach.
			if sawBeat {
				backoff = 0
			}
			p.setState(stateUnauthenticated)
			p.clearToken()
			backoff = p.attachBackoff(backoff)
		}
	}
}

func (p *PeerConn) waitForAttachDoor() bool {
	if p.hasAttachDoor() {
		return true
	}
	wait := p.doorWaiter()
	if p.hasAttachDoor() {
		return true
	}
	ceiling := p.cfg.BackoffMax
	if ceiling <= 0 {
		ceiling = defaultAttachBackoffMax
	}
	timer := time.NewTimer(ceiling)
	defer timer.Stop()
	select {
	case <-p.ctx.Done():
		return false
	case <-wait:
		return p.ctx.Err() == nil
	case <-timer.C:
		return p.ctx.Err() == nil
	}
}

func (p *PeerConn) noteNoAttachDoor() {
	if p == nil {
		return
	}
	now := p.cfg.now().UnixNano()
	interval := int64(p.cfg.BackoffMax)
	if interval <= 0 {
		interval = int64(defaultAttachBackoffMax)
	}
	prev := p.noDoorLog.Load()
	if prev != 0 && now-prev < interval {
		return
	}
	if !p.noDoorLog.CompareAndSwap(prev, now) {
		return
	}
	logging.Warn("peer rpc has no attach door",
		"subsystem", "transport",
		"host", p.cfg.HostAddress,
	)
}

func (p *PeerConn) wakeDoors() {
	if p == nil {
		return
	}
	p.doorWaitMu.Lock()
	old := p.doorCh
	p.doorCh = make(chan struct{})
	p.doorWaitMu.Unlock()
	if old != nil {
		close(old)
	}
}

func (p *PeerConn) doorWaiter() <-chan struct{} {
	p.doorWaitMu.Lock()
	defer p.doorWaitMu.Unlock()
	if p.doorCh == nil {
		p.doorCh = make(chan struct{})
	}
	return p.doorCh
}

func (p *PeerConn) serveWatch(tok []byte, exp time.Time) (bool, error) {
	// Refresh is scheduled on its own deadline so it still fires while Watch
	// is down. Shutting down, EOF, and a local stream-cap refusal reopen
	// Watch with the same token, on the same exponential backoff as Attach.
	// session expired and any other Unauthenticated end the loop so the
	// caller clears the token and Attaches again.
	refreshBackoff := time.Duration(0)
	var reopenBackoff atomic.Int64
	var sawBeat atomic.Bool
	var watchNotBefore time.Time
	refreshDue := time.Now().Add(p.nextRefreshWait(exp, 0))
	noteBeat := func() {
		sawBeat.Store(true)
		reopenBackoff.Store(0)
	}
	var (
		cancelWatch context.CancelFunc
		watchErr    chan error
	)
	stopWatch := func() {
		if cancelWatch == nil {
			return
		}
		cancelWatch()
		<-watchErr
		cancelWatch = nil
		watchErr = nil
	}
	startWatch := func(token []byte) {
		stopWatch()
		watchCtx, cancel := context.WithCancel(p.ctx)
		cancelWatch = cancel
		watchErr = make(chan error, 1)
		go func(token []byte) {
			watchErr <- p.watch(watchCtx, token, noteBeat)
		}(append([]byte(nil), token...))
	}
	startWatch(tok)
	defer stopWatch()

	for {
		var watchC <-chan error
		if watchErr != nil {
			watchC = watchErr
		}
		var reopenTimer *time.Timer
		var reopenC <-chan time.Time
		if cancelWatch == nil {
			wait := p.reopenWait(time.Duration(reopenBackoff.Load()))
			if d := time.Until(watchNotBefore); d > wait {
				wait = d
			}
			reopenTimer = time.NewTimer(wait)
			reopenC = reopenTimer.C
		}
		refreshWait := time.Until(refreshDue)
		if refreshWait < 0 {
			refreshWait = 0
		}
		refreshTimer := time.NewTimer(refreshWait)
		select {
		case <-peerReleaseNotify():
			stopTimer(refreshTimer)
			stopTimer(reopenTimer)
			stopWatch()
			return sawBeat.Load(), errPeerRetired
		case <-p.ctx.Done():
			stopTimer(refreshTimer)
			stopTimer(reopenTimer)
			stopWatch()
			return sawBeat.Load(), p.ctx.Err()
		case err := <-watchC:
			stopTimer(refreshTimer)
			stopTimer(reopenTimer)
			if cancelWatch != nil {
				cancelWatch()
			}
			cancelWatch = nil
			watchErr = nil
			if p.ctx.Err() != nil {
				return sawBeat.Load(), p.ctx.Err()
			}
			if err == nil {
				err = io.EOF
			}
			// A dead HTTP/2 origin leaves this loop. The next Attach probes
			// h2 again and drops to HTTP/1.1 if the origin still does not
			// answer it. Shutting down, a clean EOF, and a local
			// stream-cap refusal stay here and reopen Watch with the same
			// token.
			if errors.Is(err, errWatchStreamCap) || (!isRPCH2TransportMiss(err) && watchReopen(err)) {
				reopenBackoff.Store(int64(p.attachBackoff(time.Duration(reopenBackoff.Load()))))
				continue
			}
			if isServerWatchCap(err) {
				reopenBackoff.Store(int64(p.attachBackoff(time.Duration(reopenBackoff.Load()))))
				if wait := connectRetryAfter(err); wait > 0 {
					watchNotBefore = time.Now().Add(wait)
				}
				continue
			}
			p.incReattach(reattachReasonWatch)
			return sawBeat.Load(), err
		case <-reopenC:
			stopTimer(refreshTimer)
			startWatch(tok)
		case <-refreshTimer.C:
			stopTimer(reopenTimer)
			newTok, newExp, err := p.attach()
			p.incAttach(err)
			if err != nil {
				// Renewal failure alone does not invalidate a working Watch/token.
				if hostRenewalLost(err) {
					// The host no longer admits this token, and `_` cannot
					// open a session. Retrying refresh never succeeds, so
					// the caller clears the token and Attaches on a door.
					stopWatch()
					p.incReattach(reattachReasonTTL)
					return sawBeat.Load(), err
				}
				// Watch and token stay. Retry refresh; do not drop to
				// unauthenticated.
				refreshBackoff = nextAttachBackoff(refreshBackoff, p.cfg.BackoffMin, p.cfg.BackoffMax)
				refreshDue = time.Now().Add(p.nextRefreshWait(exp, refreshBackoff))
				continue
			}
			if cancelWatch != nil {
				select {
				case err := <-watchErr:
					cancelWatch()
					cancelWatch, watchErr = nil, nil
					if isServerWatchCap(err) {
						if wait := connectRetryAfter(err); wait > 0 {
							watchNotBefore = time.Now().Add(wait)
						}
					}
				default:
				}
			}
			p.incReattach(reattachReasonTTL)
			p.publishToken(newTok, newExp)
			tok, exp = newTok, newExp
			refreshBackoff = 0
			refreshDue = time.Now().Add(p.nextRefreshWait(exp, 0))
			if cancelWatch != nil || !time.Now().Before(watchNotBefore) {
				startWatch(tok)
			}
		}
	}
}

func (p *PeerConn) reopenWait(backoff time.Duration) time.Duration {
	if backoff <= 0 {
		backoff = p.cfg.BackoffMin
		if backoff <= 0 {
			backoff = defaultAttachBackoffMin
		}
	}
	return p.cfg.jitter(backoff)
}

func (p *PeerConn) attachBackoff(prev time.Duration) time.Duration {
	min := p.cfg.BackoffMin
	if min <= 0 {
		min = defaultAttachBackoffMin
	}
	max := p.cfg.BackoffMax
	if max <= 0 {
		max = defaultAttachBackoffMax
	}
	return nextAttachBackoff(prev, min, max)
}

func stopTimer(t *time.Timer) {
	if t == nil {
		return
	}
	if !t.Stop() {
		select {
		case <-t.C:
		default:
		}
	}
}

func (p *PeerConn) nextRefreshWait(exp time.Time, refreshBackoff time.Duration) time.Duration {
	min := p.cfg.BackoffMin
	if min <= 0 {
		min = defaultAttachBackoffMin
	}
	if refreshBackoff > 0 {
		// The first failed-refresh step is BackoffMin. Do not jitter it
		// to BackoffMin/2. Larger backoffs still jitter so a shared
		// timeout does not resynchronize a reconnect storm.
		if refreshBackoff <= min {
			return refreshBackoff
		}
		return p.cfg.jitter(refreshBackoff)
	}
	d := p.refreshDelay(exp)
	// refreshDelay floors expired / sub-min TTL to BackoffMin so Attach
	// cannot tight-loop on the host's renewal bucket. Do not jitter that
	// floor down to BackoffMin/2.
	if d <= min {
		return d
	}
	return p.cfg.jitter(d)
}

func (p *PeerConn) refreshDelay(exp time.Time) time.Duration {
	now := p.cfg.now()
	ttl := exp.Sub(now)
	min := p.cfg.BackoffMin
	if min <= 0 {
		min = defaultAttachBackoffMin
	}
	// AttachResponse.expires_at is unix seconds, so remaining can collapse
	// to 0 in the same second. Floor to BackoffMin so we do not tight-loop
	// Attach.
	if ttl <= 0 {
		return min
	}
	d := time.Duration(float64(ttl) * tokenRefreshFraction)
	if d < min {
		return min
	}
	return d
}

func (p *PeerConn) attach() ([]byte, time.Time, error) {
	if p.cfg.Signer == nil {
		return nil, time.Time{}, fmt.Errorf("peer conn: signer is required")
	}
	// One DefaultAttachTimeout for the Attach RPC, including a cold door
	// lookup. Dial and TLS use h2ProbeTimeout inside the h2 transport.
	// InferenceUrl is not a second attempt.
	overall, cancel := context.WithTimeout(p.ctx, DefaultAttachTimeout)
	defer cancel()
	if p.liveSession() {
		return p.refreshLive(overall)
	}
	h2Tried := false
	var lastErr error
	for {
		if err := overall.Err(); err != nil {
			if lastErr != nil {
				return nil, time.Time{}, lastErr
			}
			return nil, time.Time{}, err
		}
		door := p.pickDoor()
		if door == "" {
			if lastErr != nil {
				return nil, time.Time{}, lastErr
			}
			return nil, time.Time{}, errNoAttachDoor
		}
		msg, err := p.newAttachRequest()
		if err != nil {
			return nil, time.Time{}, err
		}
		generation, probe := uint64(0), false
		if !h2Tried && p.cfg.DialSet.H2URL != "" {
			// Another PeerConn may already hold this origin's probe lease.
			// Waiting out the whole Attach deadline there never reached
			// HTTP/1.1. The lease wait gets half; the rest stays for the
			// HTTP/1.1 attempt. A wait that expires is not a probe, so it
			// does not cache a miss.
			leaseCtx, cancelLease := context.WithTimeout(overall, halfRemaining(overall))
			generation, probe = rpch2Miss.acquire(leaseCtx, inferenceHostKey(p.cfg.BaseURL))
			cancelLease()
		}
		if probe {
			p.origin.setH2(true)
			tok, exp, err := p.attachOnce(overall, p.doorAuthClient(door), msg)
			rpch2Miss.finish(inferenceHostKey(p.cfg.BaseURL), generation, err)
			h2Tried = true
			if err == nil {
				return tok, exp, nil
			}
			lastErr = err
			if p.ctx.Err() != nil {
				return nil, time.Time{}, err
			}
			if isDeadDoorError(err) {
				h2Tried = false
				p.killDoor(door)
				continue
			}
			if !isRPCH2Miss(err) {
				return nil, time.Time{}, err
			}
			// The origin did not speak HTTP/2 (older wrapping, closed or
			// held listen, no ALPN). Pin this host to HTTP/1.1 for the
			// miss TTL and Attach on the same door over Connect/HTTP/1.1.
			// Concurrent RPCs follow the switch; none of them was on a
			// mux that never came up. Warn once per host per TTL.
			p.noteH2Miss(err)
			msg, err = p.newAttachRequest()
			if err != nil {
				return nil, time.Time{}, err
			}
		} else if !h2Tried {
			p.origin.setH2(false)
		}
		tok, exp, err := p.attachOnce(overall, p.doorAuthClient(door), msg)
		if err == nil {
			return tok, exp, nil
		}
		lastErr = err
		if isDeadDoorError(err) {
			p.killDoor(door)
			continue
		}
		return nil, time.Time{}, err
	}
}

// refreshLive renews a live session token on the host client. A PeerConn
// that fell back to HTTP/1.1 probes HTTP/2 again here once the miss TTL
// has passed, on a client pinned to the h2 origin: concurrent RPCs stay on
// HTTP/1.1 until the probe has succeeded, and only then does the shared
// switch flip. The token is the peer's identity on either transport, so
// the successful HTTP/2 refresh moves Watch and later RPCs onto the mux. A
// miss pins HTTP/1.1 for another TTL and the refresh completes there.
func (p *PeerConn) refreshLive(ctx context.Context) ([]byte, time.Time, error) {
	msg, err := p.newAttachRequest()
	if err != nil {
		return nil, time.Time{}, err
	}
	// Lease waiting and the probe together use at most half the renewal budget.
	probeCtx, cancelProbe := context.WithTimeout(ctx, halfRemaining(ctx))
	defer cancelProbe()
	generation, probe := uint64(0), false
	if p.authHostProbe != nil && !p.origin.usingH2() {
		generation, probe = rpch2Miss.acquire(probeCtx, inferenceHostKey(p.cfg.BaseURL))
	}
	if probe {
		// The probe gets half of the refresh budget. An origin that takes
		// the whole deadline to answer the probe must still leave time for
		// the HTTP/1.1 renewal below; a probe timeout is not a miss.
		tok, exp, err := p.attachOnce(probeCtx, p.authHostProbe, msg)
		cancelProbe()
		rpch2Miss.finish(inferenceHostKey(p.cfg.BaseURL), generation, err)
		if err == nil {
			p.origin.setH2(true)
			return tok, exp, nil
		}
		if p.ctx.Err() != nil || ctx.Err() != nil {
			return nil, time.Time{}, err
		}
		if isRPCH2Miss(err) {
			noteRPCH2Miss(inferenceHostKey(p.cfg.BaseURL), p.cfg.DialSet.H2URL, err)
		} else if !isContextDone(err) {
			// A response from H2 (including 429/503) is authoritative. Retrying on
			// H1 could bypass admission or repeat work. A probe deadline may still
			// use the remaining budget to preserve the existing H1 session.
			return nil, time.Time{}, err
		}

		msg, err = p.newAttachRequest()
		if err != nil {
			return nil, time.Time{}, err
		}
	}
	return p.attachOnce(ctx, p.peerAuthClient(true), msg)
}

// halfRemaining is half of ctx's remaining time, or DefaultAttachTimeout/2
// when ctx has no deadline.
func halfRemaining(ctx context.Context) time.Duration {
	d, ok := ctx.Deadline()
	if !ok {
		return DefaultAttachTimeout / 2
	}
	rem := time.Until(d) / 2
	if rem <= 0 {
		return time.Millisecond
	}
	return rem
}

// noteH2Miss records that this InferenceUrl host does not speak HTTP/2
// and switches this PeerConn to Connect over HTTP/1.1 on InferenceUrl.
func (p *PeerConn) noteH2Miss(err error) {
	noteRPCH2Miss(inferenceHostKey(p.cfg.BaseURL), p.cfg.DialSet.H2URL, err)
	p.origin.setH2(false)
}

func (p *PeerConn) newAttachRequest() (*rpcpb.AttachRequest, error) {
	nonce := make([]byte, attachNonceBytes)
	if _, err := crand.Read(nonce); err != nil {
		return nil, fmt.Errorf("attach nonce: %w", err)
	}
	ts := p.cfg.now().Unix()
	peer := p.cfg.Signer.Address()
	sig, err := SignAttach(p.cfg.Signer, p.cfg.HostAddress, ts, peer, nonce, AttachProtocolVersion, nil)
	if err != nil {
		return nil, err
	}
	return &rpcpb.AttachRequest{
		PeerAddress:     peer,
		AttachNonce:     nonce,
		ProtocolVersion: AttachProtocolVersion,
		HostAddress:     p.cfg.HostAddress,
		Timestamp:       ts,
		Signature:       sig,
	}, nil
}

func (p *PeerConn) attachOnce(ctx context.Context, client rpcpbconnect.PeerAuthServiceClient, msg *rpcpb.AttachRequest) ([]byte, time.Time, error) {
	req := connect.NewRequest(msg)
	// A refresh already holds a session token. The child skips the anonymous
	// Attach bucket only when LookupToken accepts this header.
	if tok := p.LiveToken(); len(tok) > 0 {
		SetSessionHeader(req.Header(), tok)
	}
	resp, err := client.Attach(ctx, req)
	if err != nil {
		// Timeout/cancel of this Attach must win over a racing RST /
		// INTERNAL_ERROR so a slow live refresh is not an h2 miss.
		if ctxErr := ctx.Err(); isContextDone(ctxErr) {
			return nil, time.Time{}, ctxErr
		}
		return nil, time.Time{}, err
	}
	expires, err := p.attachExpiry(resp.Msg.GetExpiresAt())
	if err != nil {
		return nil, time.Time{}, err
	}
	p.budget.apply(resp.Msg.GetLimits(), p.cfg.now())
	p.streams.applyPool(resp.Msg.GetLimits(), p.cfg.MaxConns)
	return resp.Msg.GetSessionToken(), expires, nil
}

// httpFor is the HTTP client for a Connect client: the h2-pinned one for
// native gRPC, the switching one otherwise.
func (p *PeerConn) httpFor(grpc bool) *http.Client {
	if grpc && p.httpH2 != nil {
		return p.httpH2
	}
	return p.http
}

func (p *PeerConn) useGRPC() bool {
	return p != nil && p.cfg.GRPC && p.origin.usingH2()
}

// peerAuthClient is the door (first Attach) or host (Watch / live renew)
// client. Native gRPC is only selected while the live origin is h2.
func (p *PeerConn) peerAuthClient(host bool) rpcpbconnect.PeerAuthServiceClient {
	if host {
		if p.useGRPC() && p.authHostGRPC != nil {
			return p.authHostGRPC
		}
		return p.authHost
	}
	door := p.pickDoor()
	if door == "" {
		door = p.cfg.DoorEscrowID
	}
	return p.doorAuthClient(door)
}

func h2ProbeTimeout(cfg PeerConnConfig) time.Duration {
	if cfg.H2ProbeTimeout > 0 {
		return cfg.H2ProbeTimeout
	}
	return DefaultRPCH2ProbeTimeout
}

// UsingH2 is whether this PeerConn speaks prior-knowledge HTTP/2 on the
// public origin, not Connect over HTTP/1.1.
func (p *PeerConn) UsingH2() bool {
	return p != nil && p.origin.usingH2()
}

// UsingGRPC is whether live RPCs use connect.WithGRPC. False on HTTP/1.1.
func (p *PeerConn) UsingGRPC() bool {
	return p.useGRPC()
}

func (p *PeerConn) takePeerBudget(ctx context.Context, procedure string) error {
	if p == nil {
		return nil
	}
	return p.budget.take(ctx, procedure, p.cfg.now, p.cfg.sleep)
}

func (p *PeerConn) refundPeerBudget(procedure string) {
	if p == nil {
		return
	}
	p.budget.refund(p.cfg.now(), procedure)
}

func (p *PeerConn) acquireStream() bool {
	if p == nil {
		return true
	}
	return p.streams.acquire()
}

func (p *PeerConn) acquireChatStream() bool {
	if p == nil {
		return true
	}
	return p.streams.acquireChat()
}

func (p *PeerConn) releaseStream() {
	if p == nil {
		return
	}
	p.streams.release()
}

func (p *PeerConn) releaseChatStream() {
	if p == nil {
		return
	}
	p.streams.releaseChat()
}

func (p *PeerConn) minTTL() time.Duration {
	if p.cfg.MinTTL > 0 {
		return p.cfg.MinTTL
	}
	return minAttachTTL
}

// attachExpiry accepts expires_at remaining in [minTTL, maxAttachTTL].
// Zero means the server omitted it and we use defaultAttachTTL. Anything
// else is a protocol error so a host cannot drive Attach in a tight loop.
func (p *PeerConn) attachExpiry(expiresAt int64) (time.Time, error) {
	now := p.cfg.now()
	if expiresAt == 0 {
		return now.Add(defaultAttachTTL), nil
	}
	exp := time.Unix(expiresAt, 0)
	ttl := exp.Sub(now)
	if ttl < p.minTTL() || ttl > maxAttachTTL {
		return time.Time{}, errAttachTTL
	}
	return exp, nil
}

func (p *PeerConn) watch(ctx context.Context, token []byte, onBeat func()) error {
	if !p.acquireStream() {
		return errWatchStreamCap
	}
	defer p.releaseStream()
	req := connect.NewRequest(&rpcpb.WatchRequest{SessionToken: token})
	SetSessionHeader(req.Header(), token)
	// Watch's HTTP request must not use ctx. PeerConn.Close cancels ctx
	// first; x/net Body.Close then returns on cs.ctx.Done without waiting
	// for forgetStreamID, so CloseIdleConnections leaves the mux up until
	// IdleConnTimeout. An independent reqCtx keeps Close blocking until
	// the stream is gone.
	reqCtx, reqCancel := context.WithCancel(context.Background())
	defer reqCancel()
	stream, err := p.peerAuthClient(true).Watch(reqCtx, req)
	if err != nil {
		return err
	}

	// The stream end has its own slot. A beat still queued in beats must
	// not push session expired off the channel: the reader would then
	// wait for WatchStale on a token the host no longer serves.
	beats := make(chan struct{}, 1)
	ended := make(chan error, 1)
	recvDone := make(chan struct{})
	shutdown := make(chan struct{})
	go func() {
		defer close(recvDone)
		for stream.Receive() {
			select {
			case beats <- struct{}{}:
			case <-ctx.Done():
			case <-shutdown:
				return
			}
		}
		ended <- stream.Err()
		if hook := testWatchRecvExit; hook != nil {
			hook(p)
		}
	}()
	defer func() {
		_ = stream.Close()
		close(shutdown)
		<-recvDone
	}()

	timer := time.NewTimer(p.cfg.WatchStale)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-timer.C:
			return errWatchStale
		case err := <-ended:
			// A beat received before the end still counts toward sawBeat.
			select {
			case <-beats:
				if onBeat != nil {
					onBeat()
				}
			default:
			}
			if err == nil {
				return io.EOF
			}
			return err
		case <-beats:
			if onBeat != nil {
				onBeat()
			}
			if !timer.Stop() {
				select {
				case <-timer.C:
				default:
				}
			}
			timer.Reset(p.cfg.WatchStale)
		}
	}
}

func (p *PeerConn) publishToken(tok []byte, exp time.Time) {
	cp := append([]byte(nil), tok...)
	p.token.Store(&cp)
	p.expires.Store(exp.Unix())
	p.wakeWaiters()
}

func (p *PeerConn) clearToken() {
	p.token.Store(nil)
	p.expires.Store(0)
}

func (p *PeerConn) wakeWaiters() {
	if p == nil {
		return
	}
	p.waitMu.Lock()
	old := p.waitCh
	p.waitCh = make(chan struct{})
	p.waitMu.Unlock()
	if old != nil {
		close(old)
	}
}

func (p *PeerConn) waiter() <-chan struct{} {
	p.waitMu.Lock()
	defer p.waitMu.Unlock()
	if p.waitCh == nil {
		p.waitCh = make(chan struct{})
	}
	return p.waitCh
}

// LiveToken is the current session id, or nil if unauthenticated. Fail-fast:
// never waits for Attach.
func (p *PeerConn) LiveToken() []byte {
	if p == nil {
		return nil
	}
	got := p.token.Load()
	if got == nil || len(*got) == 0 {
		return nil
	}
	return append([]byte(nil), *got...)
}

func (p *PeerConn) State() string {
	if p == nil {
		return observability.PeerSessionUnauthenticated
	}
	return stateName(p.state.Load())
}

func (p *PeerConn) tokenPresent() bool {
	if p == nil {
		return false
	}
	got := p.token.Load()
	return got != nil && len(*got) > 0
}

func (p *PeerConn) tokenUnexpired() bool {
	if p == nil {
		return false
	}
	exp := p.expires.Load()
	if exp <= 0 {
		return false
	}
	return !p.cfg.now().After(time.Unix(exp, 0))
}

// liveSession is a published token in state ready, ignoring local expiry.
// Attach renewals use this so a clock-expired token still refreshes on the
// host path.
func (p *PeerConn) liveSession() bool {
	return p != nil && p.state.Load() == stateReady && p.tokenPresent()
}

func (p *PeerConn) Ready() bool {
	return p.liveSession() && p.tokenUnexpired()
}

// metricPeer is the Prometheus / adoption identity: addr@version.
// Distinct from registryKey, which also includes the signer.
func (p *PeerConn) metricPeer() string {
	if p == nil {
		return ""
	}
	return p.cfg.childID()
}

func (p *PeerConn) connID() string {
	// Instance identity, not registryKey: acquire's unused NewPeerConn
	// shares the registry key with the winner and Close must not drop
	// the winner's series.
	return fmt.Sprintf("%p", p)
}

func (p *PeerConn) setState(s int32) {
	prev := p.state.Swap(s)
	if prev == s {
		return
	}
	p.publishChildState(s)
	if s == stateReady && prev != stateReady {
		p.wakeWaiters()
	}
	if p.cfg.Adoption == nil {
		return
	}
	wasReady := prev == stateReady
	nowReady := s == stateReady
	if wasReady == nowReady {
		return
	}
	p.cfg.Adoption.setConnReady(p.metricPeer(), p.connID(), nowReady)
}

var (
	childMetricMu     sync.Mutex
	childMetricStates = map[string]map[string]int32{} // childID -> connID -> state
)

func bestChildState(conns map[string]int32) int32 {
	best := stateUnauthenticated
	for _, s := range conns {
		if s == stateReady {
			return stateReady
		}
		if s == stateAttaching {
			best = stateAttaching
		}
	}
	return best
}

func (p *PeerConn) publishChildState(s int32) {
	peer := p.metricPeer()
	if peer == "" {
		return
	}
	id := p.connID()
	childMetricMu.Lock()
	defer childMetricMu.Unlock()
	conns := childMetricStates[peer]
	if conns == nil {
		conns = map[string]int32{}
		childMetricStates[peer] = conns
	}
	conns[id] = s
	observability.SetPeerSessionState(peer, stateName(bestChildState(conns)))
}

func (p *PeerConn) dropChildState() {
	peer := p.metricPeer()
	id := p.connID()
	childMetricMu.Lock()
	defer childMetricMu.Unlock()
	conns := childMetricStates[peer]
	if conns == nil {
		observability.ClearPeerSessionState(peer)
		return
	}
	delete(conns, id)
	if len(conns) == 0 {
		delete(childMetricStates, peer)
		observability.ClearPeerSessionState(peer)
		return
	}
	observability.SetPeerSessionState(peer, stateName(bestChildState(conns)))
}

func (p *PeerConn) incAttach(err error) {
	result := "ok"
	if err != nil {
		if code := connect.CodeOf(err); code != connect.CodeUnknown {
			result = code.String()
		} else {
			result = "error"
		}
	}
	observability.IncPeerAttach(p.metricPeer(), result)
}

func (p *PeerConn) incReattach(reason string) {
	observability.IncPeerReattach(p.metricPeer(), reason)
	RecordPeerReconnect(p.metricPeer(), reason)
}

// Close stops the attach loop. Tests that called NewPeerConn+Start must
// Close. Registry-backed conns use Release.
func (p *PeerConn) Close() {
	if p == nil {
		return
	}
	p.stopOnce.Do(func() {
		p.cancel()
		p.startOnce.Do(func() { close(p.done) })
		<-p.done
		// watch() has already Close'd the Watch stream (or never started).
		// Close idle HTTP/1.1 conns this PeerConn owns. Do not CloseIdle
		// the pooled h2 transport: overlay muxes every peer onto one TCP.
		if p.http != nil {
			p.http.CloseIdleConnections()
		}
		p.setState(stateUnauthenticated)
		p.clearToken()
		p.wakeWaiters()
		p.dropChildState()
	})
}

// PeerConnRegistered is whether any registry-backed PeerConn is still live
// for this host+version (any signer).
func PeerConnRegistered(hostAddress, version string) bool {
	if hostAddress == "" {
		return false
	}
	if version == "" {
		version = "direct"
	}
	prefix := hostAddress + "@" + version + "|"
	peerConnMu.Lock()
	defer peerConnMu.Unlock()
	for key := range peerConnRegistry {
		if strings.HasPrefix(key, prefix) {
			return true
		}
	}
	for pc := range peerConnSuperseded {
		if strings.HasPrefix(pc.key, prefix) {
			return true
		}
	}
	return false
}

// dropRetired removes this conn from the registry and cancels it once this
// generation is released. The loop then returns. WaitReady observes the
// cancelled context. The next SelectTransport does not receive this object.
func (p *PeerConn) dropRetired() {
	p.setState(stateUnauthenticated)
	p.clearToken()
	peerConnMu.Lock()
	if p.key != "" && peerConnRegistry[p.key] == p {
		delete(peerConnRegistry, p.key)
	}
	peerConnMu.Unlock()
	p.cancel()
	p.wakeWaiters()
}

// Release drops a registry reference and Closes when the last user leaves.
// Map delete and the last ref drop run under peerConnMu so acquire cannot
// bump a dying conn.
func (p *PeerConn) Release() {
	if p == nil {
		return
	}
	peerConnMu.Lock()
	if p.refs.Add(-1) > 0 {
		peerConnMu.Unlock()
		return
	}
	if p.key != "" && peerConnRegistry[p.key] == p {
		delete(peerConnRegistry, p.key)
	}
	delete(peerConnSuperseded, p)
	peerConnMu.Unlock()
	p.Close()
}

// watchReopen is a Watch that ended because this child is going away or the
// stream closed cleanly. The token is still good on the other children, so
// the client opens Watch again and does not Attach.
func watchReopen(err error) bool {
	if err == nil || errors.Is(err, io.EOF) {
		return true
	}
	if connect.CodeOf(err) != connect.CodeFailedPrecondition {
		return false
	}
	return strings.Contains(err.Error(), "host shutting down")
}

func isServerWatchCap(err error) bool {
	return connect.CodeOf(err) == connect.CodeResourceExhausted &&
		strings.Contains(err.Error(), "too many concurrent watches")
}

// hostRenewalLost is a refresh on `_` refused because the host does not
// hold a live session for this token. A child with the fix answers
// Unauthenticated "session expired" or "handshake required". An older child
// ran the roster check on `_` and answered "escrow is not open". Other
// errors (shutting down, rate limits, Unavailable, signature) keep the token.
func hostRenewalLost(err error) bool {
	if err == nil {
		return false
	}
	if connect.CodeOf(err) == connect.CodeUnauthenticated {
		msg := err.Error()
		return strings.Contains(msg, "session expired") || strings.Contains(msg, "handshake required")
	}
	return isDeadDoorError(err)
}

func nextAttachBackoff(prev, min, max time.Duration) time.Duration {
	if prev <= 0 {
		return min
	}
	next := prev * 2
	if next > max {
		return max
	}
	return next
}

type poolWatchRoundTripper struct {
	base     http.RoundTripper
	peer     string
	max      int
	inflight atomic.Int32
	shared   *atomic.Int32
}

func (t *poolWatchRoundTripper) CloseIdleConnections() {
	if t == nil {
		return
	}
	closeIdleConnections(t.base)
}

func (t *poolWatchRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	inflight := &t.inflight
	if t.shared != nil {
		inflight = t.shared
	}
	n := inflight.Add(1)
	if t.max > 0 && int(n) > t.max {
		observability.IncPeerPoolExhausted(t.peer)
	}
	resp, err := t.base.RoundTrip(req)
	if err != nil || resp == nil {
		inflight.Add(-1)
		return resp, err
	}
	// Connect server-streams typically return after headers. Count Watch
	// (and any other body) until Close, not RoundTrip return.
	if resp.Body == nil || resp.Body == http.NoBody {
		inflight.Add(-1)
		return resp, nil
	}
	resp.Body = &countedBody{ReadCloser: resp.Body, inflight: inflight}
	return resp, nil
}

type countedBody struct {
	io.ReadCloser
	inflight *atomic.Int32
	closed   atomic.Bool
}

func (b *countedBody) Close() error {
	if b.closed.CompareAndSwap(false, true) {
		b.inflight.Add(-1)
	}
	if b.ReadCloser == nil {
		return nil
	}
	return b.ReadCloser.Close()
}
