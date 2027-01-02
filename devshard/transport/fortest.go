//go:build devshard_test

package transport

import (
	"context"
	"crypto/x509"
	"errors"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"

	"golang.org/x/net/http2"

	"devshard/transport/rpcpb/rpcpbconnect"
)

// See devshard/docs/transport.md, "Test and testenv hooks".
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

func (c *h2MissCache) remember(key string) {
	if gen, ok := c.begin(key); ok {
		c.finish(key, gen, errors.New("http2: unexpected ALPN protocol"))
	}
}

func skipRPCH2(inferenceURL string) bool {
	return rpch2Miss.skip(inferenceHostKey(inferenceURL))
}

func rememberRPCH2Miss(inferenceURL string) {
	rpch2Miss.remember(inferenceHostKey(inferenceURL))
}

func resetUnwiredRPCWarnForTest() {
	unwiredRPCWarnOnce = sync.Once{}
}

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

func ResetRPCH2MissCacheForTest() {
	rpch2Miss = newH2MissCache(DefaultRPCH2MissTTL, nil)
	rpch2MissLog = newH2MissLog(DefaultRPCH2MissTTL, nil)
}

func InstallRPCH2MissCacheForTest(ttl time.Duration, now func() time.Time) {
	c := newH2MissCache(ttl, now)
	c.jitter = func(d time.Duration) time.Duration { return d }
	rpch2Miss = c
	rpch2MissLog = newH2MissLog(ttl, now)
}

func RPCH2MissCachedForTest(inferenceURL string) bool {
	rpch2Miss.mu.Lock()
	defer rpch2Miss.mu.Unlock()
	return rpch2Miss.now().Before(rpch2Miss.entries[inferenceHostKey(inferenceURL)].until)
}

func MarkOutboundPeersReleasedForTest() {
	signalPeerRelease()
}

func AcquirePeerConnForTest(cfg PeerConnConfig) *PeerConn {
	return acquirePeerConn(cfg)
}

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

// closeAfterWatch keeps Watch off keep-alive: from go1.27 a kept connection drains a closed body while its reader holds the body mutex, a wait synctest cannot see, so the fake clock never ends it.
func closeAfterWatch(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, rpcpbconnect.PeerAuthServiceWatchProcedure) {
			w.Header().Set("Connection", "close")
		}
		next.ServeHTTP(w, r)
	})
}

func (c *PeerConnConfig) ServeInMemoryForTest(handler http.Handler) (stop func()) {
	listener := newMemoryListener()
	server := &http.Server{Handler: closeAfterWatch(handler)}
	go func() { _ = server.Serve(listener) }()
	roundTripper := &http.Transport{DialContext: listener.dial}
	c.http1RoundTripper = roundTripper
	return func() {
		_ = server.Close()
		roundTripper.CloseIdleConnections()
	}
}
