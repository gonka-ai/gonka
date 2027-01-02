package transport

import (
	"cmp"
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
	defaultWatchStale       = 90 * time.Second
	attachNonceBytes        = 16
	tokenRefreshFraction    = 0.75
	reattachReasonWatch     = "watch"
	reattachReasonTTL       = "ttl"
	defaultAttachTTL        = 5 * time.Minute
	maxAttachTTL            = time.Hour
	minAttachTTL            = 30 * time.Second
)

const DefaultAttachTimeout = 5 * time.Second

// See devshard/docs/peer-connections.md, "Calls before a token exists".
var ErrPeerNotReady = errors.New("peer rpc session not ready")

var ErrPeerPayloadUnanswered = fmt.Errorf("%w: payload session unanswered", ErrPeerNotReady)

var (
	errWatchStale     = errors.New("watch heartbeat stale")
	errAttachTTL      = errors.New("attach expires_at is out of range")
	errNoAttachDoor   = errors.New("peer rpc has no attach door")
	errWatchStreamCap = errors.New("too many concurrent streams")
)

var (
	peerConnMu       sync.Mutex
	peerConnRegistry = map[string]*PeerConn{}
)

type PeerConnConfig struct {
	BaseURL              string
	RoutePrefix          string
	DoorEscrowID         string
	HostAddress          string
	Signer               signing.Signer
	MaxConns             int
	DirectMux            bool
	Adoption             *PeerRPCAdoption
	WatchStale           time.Duration
	BackoffMin           time.Duration
	BackoffMax           time.Duration
	Now                  func() time.Time
	Sleep                func(context.Context, time.Duration) error
	Jitter               func(time.Duration) time.Duration
	ReadMaxBytes         int
	MinTTL               time.Duration
	DialSet              PeerRPCDialSet
	H2ProbeTimeout       time.Duration
	H2ReadIdleTimeout    time.Duration
	H2PingTimeout        time.Duration
	GRPC                 bool
	ChatCompressMinBytes int
	http1RoundTripper    http.RoundTripper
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

// See devshard/docs/peer-connections.md, "Identity and sharing".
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

// See devshard/docs/peer-connections.md, "Identity and sharing".
func (c PeerConnConfig) registryKey() string {
	return c.childID() + "|" + c.signerAddress()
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
	half := d / 2
	span := d - half
	if span <= 0 {
		return d
	}
	return half + time.Duration(rand.Int64N(int64(span)+1))
}

// See devshard/docs/peer-connections.md, "Identity and sharing".
// See devshard/docs/peer-connections.md, "Starting and doors".
type PeerConn struct {
	cfg           PeerConnConfig
	http          *http.Client
	origin        *originSwitchTransport
	authDoor      rpcpbconnect.PeerAuthServiceClient
	authHost      rpcpbconnect.PeerAuthServiceClient
	authHostProbe rpcpbconnect.PeerAuthServiceClient
	httpH2        *http.Client
	authDoorGRPC  rpcpbconnect.PeerAuthServiceClient
	authHostGRPC  rpcpbconnect.PeerAuthServiceClient
	key           string
	refs          atomic.Int32
	state         atomic.Int32

	token   atomic.Pointer[[]byte]
	expires atomic.Int64

	ctx       context.Context
	cancel    context.CancelFunc
	done      chan struct{}
	startOnce sync.Once
	stopOnce  sync.Once

	waitMu sync.Mutex
	waitCh chan struct{}

	doorWaitMu sync.Mutex
	doorCh     chan struct{}
	noDoorLog  atomic.Int64

	rateLimitedUntil atomic.Int64

	budget  peerRPCBudget
	streams peerStreamBudget
	firstOK atomic.Bool

	doorMu           sync.Mutex
	doors            map[string]int
	deadDoors        map[string]bool
	refusals         map[string]uint64
	hadDoor          bool
	attachDoor       string
	reopenFrom       time.Time
	reopenInterval   time.Duration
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

// See devshard/docs/peer-connections.md, "Identity and sharing".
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
	var httpH2 *http.Client
	if h2 := origin.h2Only(); h2 != nil {
		httpH2 = &http.Client{Transport: peerRPCInstrumentation(h2, cfg, maxConns, &origin.inflight), CheckRedirect: noFollowRedirects}
	}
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
		deadDoors:      make(map[string]bool),
		refusals:       make(map[string]uint64),
		reopenInterval: doorReopenInterval,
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
	p.publishChildState(stateUnauthenticated)
	return p
}

func newPeerConnTransports(cfg PeerConnConfig, maxConns int) (*originSwitchTransport, http.RoundTripper) {
	dialer := httpguard.NewDialer()
	var h1 http.RoundTripper = &http.Transport{
		MaxIdleConnsPerHost: min(maxConns, DefaultRPCMaxIdleConnsPerPeer),
		MaxConnsPerHost:     maxConns,
		IdleConnTimeout:     120 * time.Second,
		TLSHandshakeTimeout: 10 * time.Second,
		DialContext:         DefaultHostConnectionTracker().TrackDialContext(dialer.DialContext, transportAddress(cfg.BaseURL)),
	}
	if cfg.http1RoundTripper != nil {
		h1 = cfg.http1RoundTripper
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

func OutboundPeersReleased() bool {
	return outboundPeerReleased.Load()
}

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

// See devshard/docs/peer-connections.md, "Close, release and retirement".
func ReleaseOutboundPeerConns() {
	signalPeerRelease()
	cancelInflightPayloadFetches()
	peerConnMu.Lock()
	conns := make([]*PeerConn, 0, len(peerConnRegistry))
	for key, pc := range peerConnRegistry {
		delete(peerConnRegistry, key)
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

var testPeerConnBeforeInsert func()

var testWatchRecvExit func(*PeerConn)

// See devshard/docs/peer-connections.md, "Close, release and retirement".
func acquirePeerConn(cfg PeerConnConfig) *PeerConn {
	if outboundPeerReleased.Load() {
		pc := NewPeerConn(cfg)
		pc.Close()
		return pc
	}
	key := cfg.registryKey()
	peerConnMu.Lock()
	if pc := peerConnRegistry[key]; pc != nil {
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
	if outboundPeerReleased.Load() {
		peerConnMu.Unlock()
		fresh.Close()
		return fresh
	}
	if pc := peerConnRegistry[key]; pc != nil {
		pc.refs.Add(1)
		peerConnMu.Unlock()
		fresh.Close()
		return pc
	}
	fresh.refs.Store(1)
	peerConnRegistry[key] = fresh
	peerConnMu.Unlock()
	return fresh
}

// See devshard/docs/peer-connections.md, "Starting and doors".
func (p *PeerConn) Start() {
	if p == nil {
		return
	}
	p.startOnce.Do(func() { go p.loop() })
}

// See devshard/docs/peer-connections.md, "The attach loop and its waits".
func (p *PeerConn) loop() {
	defer close(p.done)
	backoff := time.Duration(0)
	var failLog attachFailureLog
	for {
		if !p.liveSession() && !p.hasAttachDoor() && !p.reopenRefusedDoor() {
			p.clearToken()
			p.noteNoAttachDoor()
			if !p.waitForAttachDoor() {
				return
			}
			backoff = min(backoff, p.attachBackoff(0))
			continue
		}
		if outboundPeerReleased.Load() {
			p.dropRetired()
			return
		}
		wait := max(p.cfg.jitter(backoff), time.Duration(p.rateLimitedUntil.Load()-p.cfg.now().UnixNano()))
		if err := p.cfg.sleep(p.ctx, wait); err != nil {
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
			backoff = min(backoff, p.attachBackoff(0))
			continue
		}
		p.incAttach(err)
		if err != nil {
			if shouldLog, failures := failLog.failed(p.cfg.now()); shouldLog {
				logging.Warn("peer rpc attach failed",
					"subsystem", "transport",
					"host", p.cfg.HostAddress,
					"failures", failures,
					"error", err,
				)
			}
			until := notRateLimited
			if isAttachRateLimited(err) {
				until = p.cfg.now().Add(p.cfg.attachRateLimitWait(err)).UnixNano()
			}
			p.rateLimitedUntil.Store(until)
			p.setState(stateUnauthenticated)
			p.clearToken()
			backoff = p.attachBackoff(backoff)
			continue
		}
		p.rateLimitedUntil.Store(notRateLimited)
		if failures, down, ok := failLog.recovered(p.cfg.now()); ok {
			logging.Info("peer rpc attach recovered",
				"subsystem", "transport",
				"host", p.cfg.HostAddress,
				"total_failures", failures,
				"down", down,
			)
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

// See devshard/docs/peer-connections.md, "Token refresh".
// See devshard/docs/peer-connections.md, "Watch".
func (p *PeerConn) serveWatch(tok []byte, exp time.Time) (bool, error) {
	refreshBackoff := time.Duration(0)
	var reopenBackoff atomic.Int64
	var sawBeat atomic.Bool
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
			reopenTimer = time.NewTimer(p.reopenWait(time.Duration(reopenBackoff.Load())))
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
			if errors.Is(err, errWatchStreamCap) || (!isRPCH2TransportMiss(err) && watchReopen(err)) {
				reopenBackoff.Store(int64(p.attachBackoff(time.Duration(reopenBackoff.Load()))))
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
				if hostRenewalLost(err) {
					stopWatch()
					p.incReattach(reattachReasonTTL)
					return sawBeat.Load(), err
				}
				refreshBackoff = nextAttachBackoff(refreshBackoff, p.cfg.BackoffMin, p.cfg.BackoffMax)
				refreshDue = time.Now().Add(p.nextRefreshWait(exp, refreshBackoff))
				continue
			}
			p.incReattach(reattachReasonTTL)
			p.publishToken(newTok, newExp)
			tok, exp = newTok, newExp
			refreshBackoff = 0
			refreshDue = time.Now().Add(p.nextRefreshWait(exp, 0))
			startWatch(tok)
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
		if refreshBackoff <= min {
			return refreshBackoff
		}
		return p.cfg.jitter(refreshBackoff)
	}
	d := p.refreshDelay(exp)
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
	overall, cancel := context.WithTimeout(p.ctx, DefaultAttachTimeout)
	defer cancel()
	if p.liveSession() {
		return p.refreshLive(overall)
	}
	h2Tried := false
	var lastErr error
	skipped := map[string]bool{}
	var limitedErr error
	skip := func(door string, err error) {
		skipped[door] = true
		if isAttachRateLimited(err) {
			limitedErr = err
		}
	}
	for {
		if err := overall.Err(); err != nil {
			if lastErr != nil {
				return nil, time.Time{}, cmp.Or(limitedErr, lastErr)
			}
			return nil, time.Time{}, err
		}
		door := p.pickDoorExcept(skipped)
		if door == "" {
			if lastErr != nil {
				return nil, time.Time{}, cmp.Or(limitedErr, lastErr)
			}
			return nil, time.Time{}, errNoAttachDoor
		}
		msg, err := p.newAttachRequest()
		if err != nil {
			return nil, time.Time{}, err
		}
		generation, probe := uint64(0), false
		if !h2Tried && p.cfg.DialSet.H2URL != "" {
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
				p.killDoor(door, isSettledDoorError(err))
				continue
			}
			if isOneDoorError(err) {
				h2Tried = false
				skip(door, err)
				continue
			}
			if !isRPCH2Miss(err) {
				return nil, time.Time{}, cmp.Or(limitedErr, err)
			}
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
			p.killDoor(door, isSettledDoorError(err))
			continue
		}
		if isOneDoorError(err) {
			skip(door, err)
			continue
		}
		return nil, time.Time{}, cmp.Or(limitedErr, err)
	}
}

// See devshard/docs/peer-connections.md, "Probe lease and budgets".
func (p *PeerConn) refreshLive(ctx context.Context) ([]byte, time.Time, error) {
	msg, err := p.newAttachRequest()
	if err != nil {
		return nil, time.Time{}, err
	}
	probeCtx, cancelProbe := context.WithTimeout(ctx, halfRemaining(ctx))
	defer cancelProbe()
	generation, probe := uint64(0), false
	if p.authHostProbe != nil && !p.origin.usingH2() {
		generation, probe = rpch2Miss.acquire(probeCtx, inferenceHostKey(p.cfg.BaseURL))
	}
	if probe {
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
			return nil, time.Time{}, err
		}

		msg, err = p.newAttachRequest()
		if err != nil {
			return nil, time.Time{}, err
		}
	}
	return p.attachOnce(ctx, p.peerAuthClient(true), msg)
}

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
	if tok := p.LiveToken(); len(tok) > 0 {
		SetSessionHeader(req.Header(), tok)
	}
	resp, err := client.Attach(ctx, req)
	if err != nil {
		if ctxErr := ctx.Err(); isContextDone(ctxErr) {
			return nil, time.Time{}, ctxErr
		}
		return nil, time.Time{}, err
	}
	expires, err := p.attachExpiry(resp.Msg.GetExpiresAt())
	if err != nil {
		return nil, time.Time{}, err
	}
	p.resetDoorReopenInterval()
	p.budget.apply(resp.Msg.GetLimits(), p.cfg.now())
	p.streams.applyPool(resp.Msg.GetLimits(), p.cfg.MaxConns)
	return resp.Msg.GetSessionToken(), expires, nil
}

func (p *PeerConn) httpFor(grpc bool) *http.Client {
	if grpc && p.httpH2 != nil {
		return p.httpH2
	}
	return p.http
}

func (p *PeerConn) useGRPC() bool {
	return p != nil && p.cfg.GRPC && p.origin.usingH2()
}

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

func (p *PeerConn) UsingH2() bool {
	return p != nil && p.origin.usingH2()
}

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

// See devshard/docs/peer-connections.md, "Token refresh".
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

// See devshard/docs/peer-connections.md, "Watch".
func (p *PeerConn) watch(ctx context.Context, token []byte, onBeat func()) error {
	if !p.acquireStream() {
		return errWatchStreamCap
	}
	defer p.releaseStream()
	req := connect.NewRequest(&rpcpb.WatchRequest{SessionToken: token})
	SetSessionHeader(req.Header(), token)
	reqCtx, reqCancel := context.WithCancel(context.Background())
	defer reqCancel()
	stream, err := p.peerAuthClient(true).Watch(reqCtx, req)
	if err != nil {
		return err
	}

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

// See devshard/docs/peer-connections.md, "Token refresh".
func (p *PeerConn) liveSession() bool {
	return p != nil && p.state.Load() == stateReady && p.tokenPresent()
}

func (p *PeerConn) Ready() bool {
	return p.liveSession() && p.tokenUnexpired()
}

func (p *PeerConn) metricPeer() string {
	if p == nil {
		return ""
	}
	return p.cfg.childID()
}

// See devshard/docs/peer-connections.md, "Identity and sharing".
func (p *PeerConn) connID() string {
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
	childMetricStates = map[string]map[string]int32{}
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

// See devshard/docs/peer-connections.md, "Close, release and retirement".
func (p *PeerConn) Close() {
	if p == nil {
		return
	}
	p.stopOnce.Do(func() {
		p.cancel()
		p.startOnce.Do(func() { close(p.done) })
		<-p.done
		if p.http != nil {
			p.http.CloseIdleConnections()
		}
		p.setState(stateUnauthenticated)
		p.clearToken()
		p.wakeWaiters()
		p.dropChildState()
	})
}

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
	return false
}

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

// See devshard/docs/peer-connections.md, "Identity and sharing".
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
	peerConnMu.Unlock()
	p.Close()
}

func watchReopen(err error) bool {
	if err == nil || errors.Is(err, io.EOF) {
		return true
	}
	return isHostShuttingDown(err)
}

// See devshard/docs/peer-connections.md, "Token refresh".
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
	if resp.Body == nil || resp.Body == http.NoBody {
		inflight.Add(-1)
		return resp, nil
	}
	resp.Body = &countedBody{ReadCloser: resp.Body, inflight: inflight}
	return resp, nil
}

// See devshard/docs/peer-connections.md, "Watch".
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
