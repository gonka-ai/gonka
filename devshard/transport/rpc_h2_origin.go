package transport

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/net/http2"
)

// See devshard/docs/peer-connections.md, "HTTP/2 upgrade".
type originSwitchTransport struct {
	h1       http.RoundTripper
	h2       http.RoundTripper
	h2URL    *url.URL
	h2On     atomic.Bool
	inflight atomic.Int32
}

func newOriginSwitchTransport(h1, h2 http.RoundTripper, h2URL *url.URL) *originSwitchTransport {
	return &originSwitchTransport{h1: h1, h2: h2, h2URL: h2URL}
}

func (t *originSwitchTransport) setH2(on bool) {
	if t == nil || t.h2 == nil || t.h2URL == nil {
		return
	}
	t.h2On.Store(on)
}

func (t *originSwitchTransport) usingH2() bool {
	return t != nil && t.h2On.Load()
}

func (t *originSwitchTransport) h2Only() http.RoundTripper {
	if t == nil || t.h2 == nil || t.h2URL == nil {
		return nil
	}
	return h2OnlyTransport{t: t}
}

type h2OnlyTransport struct{ t *originSwitchTransport }

func (h h2OnlyTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	return h.t.h2.RoundTrip(rewriteOrigin(req, h.t.h2URL))
}

func (t *originSwitchTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if t.h2On.Load() && t.h2 != nil && t.h2URL != nil {
		return t.h2.RoundTrip(rewriteOrigin(req, t.h2URL))
	}
	return t.h1.RoundTrip(req)
}

func (t *originSwitchTransport) CloseIdleConnections() {
	if t == nil {
		return
	}
	closeIdleConnections(t.h1)
}

func rewriteOrigin(req *http.Request, origin *url.URL) *http.Request {
	out := req.Clone(req.Context())
	u := *req.URL
	u.Scheme = origin.Scheme
	u.Host = origin.Host
	out.URL = &u
	out.Host = origin.Host
	return out
}

type rpch2ClientPool struct {
	mu sync.Mutex
	m  map[string]*http2.Transport
}

func newRPCH2ClientPool() *rpch2ClientPool {
	return &rpch2ClientPool{m: make(map[string]*http2.Transport)}
}

func rpch2ClientKey(h2URL *url.URL, serverName string) string {
	if h2URL == nil {
		return ""
	}
	scheme := strings.ToLower(h2URL.Scheme)
	host := strings.ToLower(h2URL.Host)
	if h2cOrigin(h2URL) {
		return scheme + "://" + host
	}
	return scheme + "://" + host + "\x00" + strings.ToLower(serverName)
}

func (p *rpch2ClientPool) get(h2URL *url.URL, serverName string, dial func(context.Context, string, string) (net.Conn, error), readIdle, ping, probe time.Duration) *http2.Transport {
	if p == nil || h2URL == nil {
		return nil
	}
	key := rpch2ClientKey(h2URL, serverName)
	p.mu.Lock()
	defer p.mu.Unlock()
	if tr := p.m[key]; tr != nil {
		return tr
	}
	tr := newRPCH2Transport(dial, h2cOrigin(h2URL), serverName, readIdle, ping, probe)
	p.m[key] = tr
	return tr
}

var rpch2Clients = newRPCH2ClientPool()

func newRPCH2Transport(dial func(context.Context, string, string) (net.Conn, error), h2c bool, serverName string, readIdle, ping, probe time.Duration) *http2.Transport {
	if dial == nil {
		var d net.Dialer
		dial = d.DialContext
	}
	if readIdle <= 0 {
		readIdle = DefaultRPCH2ReadIdleTimeout
	}
	if ping <= 0 {
		ping = DefaultRPCH2PingTimeout
	}
	if probe <= 0 {
		probe = DefaultRPCH2ProbeTimeout
	}
	tlsCfg := &tls.Config{}
	if serverName != "" {
		tlsCfg.ServerName = serverName
	}
	return &http2.Transport{
		AllowHTTP:       h2c,
		TLSClientConfig: tlsCfg,
		IdleConnTimeout: DefaultRPCH2IdleConnTimeout,
		ReadIdleTimeout: readIdle,
		PingTimeout:     ping,
		DialTLSContext: func(ctx context.Context, network, addr string, cfg *tls.Config) (net.Conn, error) {
			dialCtx, cancel := context.WithTimeout(ctx, probe)
			defer cancel()
			conn, err := dial(dialCtx, network, addr)
			if err != nil {
				return nil, rpch2ProbeTimeoutError(err)
			}
			if h2c {
				return conn, nil
			}
			cfg = rpch2TLSConfig(cfg, serverName)
			tlsConn := tls.Client(conn, cfg)
			if err := tlsConn.HandshakeContext(dialCtx); err != nil {
				_ = conn.Close()
				return nil, rpch2ProbeTimeoutError(err)
			}
			if err := rpch2RequireALPN(tlsConn.ConnectionState()); err != nil {
				_ = tlsConn.Close()
				return nil, err
			}
			return tlsConn, nil
		},
	}
}

func rpch2ProbeTimeoutError(err error) error {
	if err == nil || !errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	return fmt.Errorf("h2 probe: %w", err)
}

func rpch2TLSConfig(cfg *tls.Config, serverName string) *tls.Config {
	if cfg != nil {
		cfg = cfg.Clone()
	} else {
		cfg = &tls.Config{}
	}
	if serverName != "" {
		cfg.ServerName = serverName
	}
	cfg.NextProtos = []string{PeerRPCALPN}
	return cfg
}

func rpch2RequireALPN(state tls.ConnectionState) error {
	if p := state.NegotiatedProtocol; p != PeerRPCALPN {
		return fmt.Errorf("http2: unexpected ALPN protocol %q; want %q", p, PeerRPCALPN)
	}
	return nil
}

func parseH2Origin(raw string) *url.URL {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil
	}
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return nil
	}
	return u
}

func h2cOrigin(u *url.URL) bool {
	return u != nil && strings.EqualFold(u.Scheme, "http")
}
