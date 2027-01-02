//go:build devshard_test

package transport

import (
	"context"
	"crypto/x509"
	"errors"
	"net"
	"net/http"
	"sync"
	"time"

	"golang.org/x/net/http2"
)

// ResetRPCH2ClientPoolForTest drops pooled h2 clients. Tests that pin
// transport identity or timeouts must call this first.
func ResetRPCH2ClientPoolForTest() {
	rpch2Clients.reset()
}

func (p *rpch2ClientPool) reset() {
	if p == nil {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, tr := range p.m {
		tr.CloseIdleConnections()
	}
	p.m = make(map[string]*http2.Transport)
}

// remember models a sibling's confirmed protocol miss.
func (c *h2MissCache) remember(key string) {
	if gen, ok := c.begin(key); ok {
		c.finish(key, gen, errors.New("http2: unexpected ALPN protocol"))
	}
}

// skipRPCH2 is whether this InferenceUrl host missed HTTP/2 inside the miss TTL.
func skipRPCH2(inferenceURL string) bool {
	return rpch2Miss.skip(inferenceHostKey(inferenceURL))
}

// rememberRPCH2Miss pins this InferenceUrl host to HTTP/1.1 for the miss TTL.
func rememberRPCH2Miss(inferenceURL string) {
	rpch2Miss.remember(inferenceHostKey(inferenceURL))
}

func resetUnwiredRPCWarnForTest() {
	unwiredRPCWarnOnce = sync.Once{}
}

// SetH2TLSRootCAsForTest installs RootCAs on the h2 TLS client so tests can
// handshake a httptest TLS origin. Production uses the system pool.
func (p *PeerConn) SetH2TLSRootCAsForTest(pool *x509.CertPool) {
	if p == nil || p.origin == nil || p.origin.h2 == nil {
		return
	}
	h2, ok := p.origin.h2.(*http2.Transport)
	if !ok || h2.TLSClientConfig == nil {
		return
	}
	h2.TLSClientConfig.RootCAs = pool
}

// ResetRPCH2MissCacheForTest clears the process-wide h2-miss map and restores
// the 30-minute TTL and wall clock.
func ResetRPCH2MissCacheForTest() {
	rpch2Miss = newH2MissCache(DefaultRPCH2MissTTL, nil)
	rpch2MissLog = newH2MissLog(DefaultRPCH2MissTTL, nil)
}

// InstallRPCH2MissCacheForTest replaces the process cache clock and TTL.
// Jitter is off so tests can expire at exactly ttl.
func InstallRPCH2MissCacheForTest(ttl time.Duration, now func() time.Time) {
	c := newH2MissCache(ttl, now)
	c.jitter = func(d time.Duration) time.Duration { return d }
	rpch2Miss = c
	rpch2MissLog = newH2MissLog(ttl, now)
}

// RPCH2MissCachedForTest is whether this InferenceUrl host is skipping h2.
func RPCH2MissCachedForTest(inferenceURL string) bool {
	rpch2Miss.mu.Lock()
	defer rpch2Miss.mu.Unlock()
	return rpch2Miss.now().Before(rpch2Miss.entries[inferenceHostKey(inferenceURL)].until)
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

// ResetPeerReconnectsForTest clears outbound reconnect buckets.
func ResetPeerReconnectsForTest() {
	processReconnects = newReconnectStore()
}

type memoryListener struct {
	conns chan net.Conn
	done  chan struct{}
	once  sync.Once
}

func newMemoryListener() *memoryListener {
	return &memoryListener{conns: make(chan net.Conn), done: make(chan struct{})}
}

func (l *memoryListener) Accept() (net.Conn, error) {
	select {
	case conn := <-l.conns:
		return conn, nil
	case <-l.done:
		return nil, net.ErrClosed
	}
}

func (l *memoryListener) Close() error {
	l.once.Do(func() { close(l.done) })
	return nil
}

func (l *memoryListener) Addr() net.Addr { return &net.UnixAddr{Name: "memory", Net: "memory"} }

func (l *memoryListener) dial(ctx context.Context, _, _ string) (net.Conn, error) {
	client, server := net.Pipe()
	select {
	case l.conns <- server:
		return client, nil
	case <-l.done:
		return nil, net.ErrClosed
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (c *PeerConnConfig) ServeInMemoryForTest(handler http.Handler) (stop func()) {
	listener := newMemoryListener()
	server := &http.Server{Handler: handler}
	go func() { _ = server.Serve(listener) }()
	roundTripper := &http.Transport{DialContext: listener.dial}
	c.http1RoundTripper = roundTripper
	return func() {
		_ = server.Close()
		roundTripper.CloseIdleConnections()
	}
}
