//go:build devshard_test

package transport

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"errors"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"golang.org/x/net/http2"
	"golang.org/x/net/http2/h2c"

	"common/httpguard"
)

func TestNewPeerConnTransportsH2ServerName(t *testing.T) {
	ResetRPCH2ClientPoolForTest()
	t.Cleanup(ResetRPCH2ClientPoolForTest)
	origin, _ := newPeerConnTransports(PeerConnConfig{
		BaseURL: "https://join.example.com:443",
		DialSet: PeerRPCDialSet{
			InferenceURL: "https://join.example.com:443",
			H2URL:        "https://127.0.0.1:8443",
		},
	}, 4)
	require.Equal(t, "127.0.0.1:8443", origin.h2URL.Host)
	h2, ok := origin.h2.(*http2.Transport)
	require.True(t, ok)
	require.NotNil(t, h2.TLSClientConfig)
	require.Equal(t, "join.example.com", h2.TLSClientConfig.ServerName)
	require.Equal(t, DefaultRPCH2ReadIdleTimeout, h2.ReadIdleTimeout)
	require.Equal(t, DefaultRPCH2PingTimeout, h2.PingTimeout)
	require.Equal(t, DefaultRPCH2IdleConnTimeout, h2.IdleConnTimeout)

	again, _ := newPeerConnTransports(PeerConnConfig{
		BaseURL: "https://join.example.com:443",
		DialSet: PeerRPCDialSet{
			InferenceURL: "https://join.example.com:443",
			H2URL:        "https://127.0.0.1:8443",
		},
	}, 4)
	require.Same(t, origin.h2, again.h2, "same H2URL+SNI must reuse the process pool")
}

func TestPeerConnTransportsShareH2ByH2URL(t *testing.T) {
	ResetRPCH2ClientPoolForTest()
	t.Cleanup(ResetRPCH2ClientPoolForTest)

	overlayA, _ := newPeerConnTransports(PeerConnConfig{
		BaseURL: "http://peer-a.example:8080",
		DialSet: PeerRPCDialSet{
			InferenceURL: "http://peer-a.example:8080",
			H2URL:        "http://proxy:8443",
		},
	}, 4)
	overlayB, _ := newPeerConnTransports(PeerConnConfig{
		BaseURL: "http://peer-b.example:8080",
		DialSet: PeerRPCDialSet{
			InferenceURL: "http://peer-b.example:8080",
			H2URL:        "http://proxy:8443",
		},
	}, 4)
	require.Same(t, overlayA.h2, overlayB.h2, "h2c overlay: distinct InferenceUrl hosts share one client to proxy")

	joinB, _ := newPeerConnTransports(PeerConnConfig{
		BaseURL: "http://host-b.example:8080",
		DialSet: PeerRPCDialSet{
			InferenceURL: "http://host-b.example:8080",
			H2URL:        "http://host-b.example:8443",
		},
	}, 4)
	require.NotSame(t, overlayA.h2, joinB.h2, "distinct H2URL remotes must not share a client")

	tlsA, _ := newPeerConnTransports(PeerConnConfig{
		BaseURL: "https://a.example.com",
		DialSet: PeerRPCDialSet{
			InferenceURL: "https://a.example.com",
			H2URL:        "https://proxy:8443",
		},
	}, 4)
	tlsB, _ := newPeerConnTransports(PeerConnConfig{
		BaseURL: "https://b.example.com",
		DialSet: PeerRPCDialSet{
			InferenceURL: "https://b.example.com",
			H2URL:        "https://proxy:8443",
		},
	}, 4)
	require.NotSame(t, tlsA.h2, tlsB.h2, "HTTPS distinct SNI must not share a TLS client")
}

func TestOriginSwitch_SetH2FalseDoesNotCloseIdleH2(t *testing.T) {
	h2URL, err := url.Parse("http://proxy:8443")
	require.NoError(t, err)
	h2 := &closeIdleRT{}
	origin := newOriginSwitchTransport(&closeIdleRT{}, h2, h2URL)
	origin.setH2(true)
	require.True(t, origin.usingH2())
	origin.setH2(false)
	require.False(t, origin.usingH2())
	require.Equal(t, int32(0), h2.n.Load(), "setH2(false) must not CloseIdle the pooled h2 client")
}

func TestOriginSwitch_CloseIdleConnectionsSkipsPooledH2(t *testing.T) {
	h2URL, err := url.Parse("http://proxy:8443")
	require.NoError(t, err)
	h1 := &closeIdleRT{}
	h2 := &closeIdleRT{}
	origin := newOriginSwitchTransport(h1, h2, h2URL)
	origin.CloseIdleConnections()
	require.Equal(t, int32(1), h1.n.Load(), "CloseIdle must still drain this PeerConn's HTTP/1.1 pool")
	require.Equal(t, int32(0), h2.n.Load(), "CloseIdle must not drain the process h2 mux")
}

func TestPeerConn_CloseDoesNotClosePooledH2(t *testing.T) {
	ResetRPCH2ClientPoolForTest()
	t.Cleanup(ResetRPCH2ClientPoolForTest)
	pc := NewPeerConn(PeerConnConfig{
		BaseURL: "http://127.0.0.1:1",
		DialSet: PeerRPCDialSet{
			InferenceURL: "http://127.0.0.1:1",
			H2URL:        "http://proxy:8443",
		},
		DoorEscrowID: "1",
	})
	require.NotNil(t, pc.origin.h2)
	spy := &closeIdleRT{}
	pc.origin.h2 = spy
	pc.Close()
	require.Equal(t, int32(0), spy.n.Load(), "PeerConn.Close must not CloseIdle the pooled h2 client")
}

type h2AcceptCounter struct {
	net.Listener
	n *atomic.Int32
}

func (l *h2AcceptCounter) Accept() (net.Conn, error) {
	c, err := l.Listener.Accept()
	if err != nil {
		return nil, err
	}
	l.n.Add(1)
	return c, nil
}

func startCountingH2CServer(t *testing.T) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	httpguard.SetAllowPrivate(true)
	accepts := new(atomic.Int32)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	})
	srv := httptest.NewUnstartedServer(h2c.NewHandler(h, &http2.Server{}))
	srv.Listener = &h2AcceptCounter{Listener: ln, n: accepts}
	srv.Start()
	t.Cleanup(srv.Close)
	return srv, accepts
}

func h2OriginRoundTrip(t *testing.T, origin *originSwitchTransport, rawURL string) {
	t.Helper()
	req, err := http.NewRequest(http.MethodGet, rawURL+"/", nil)
	require.NoError(t, err)
	resp, err := origin.RoundTrip(req)
	require.NoError(t, err)
	_, _ = io.Copy(io.Discard, resp.Body)
	require.NoError(t, resp.Body.Close())
}

func TestSharedH2IdleMuxSurvivesSetH2FalseAndCloseIdle(t *testing.T) {
	ResetRPCH2ClientPoolForTest()
	t.Cleanup(ResetRPCH2ClientPoolForTest)
	srv, accepts := startCountingH2CServer(t)
	cfg := PeerConnConfig{
		BaseURL: srv.URL,
		DialSet: PeerRPCDialSet{InferenceURL: srv.URL, H2URL: srv.URL},
	}
	a, _ := newPeerConnTransports(cfg, 4)
	b, _ := newPeerConnTransports(cfg, 4)
	require.Same(t, a.h2, b.h2)

	a.setH2(true)
	h2OriginRoundTrip(t, a, srv.URL)
	require.Equal(t, int32(1), accepts.Load())

	b.setH2(true)
	b.setH2(false)
	require.False(t, b.usingH2())
	require.True(t, a.usingH2())
	h2OriginRoundTrip(t, a, srv.URL)
	require.Equal(t, int32(1), accepts.Load(), "setH2(false) must not CloseIdle the shared mux")

	a.CloseIdleConnections()
	h2OriginRoundTrip(t, a, srv.URL)
	require.Equal(t, int32(1), accepts.Load(), "owned HTTP/1.1 CloseIdle must not drain pooled h2")
}

func TestPeerConn_CloseDoesNotRedialSharedH2(t *testing.T) {
	ResetRPCH2ClientPoolForTest()
	t.Cleanup(ResetRPCH2ClientPoolForTest)
	srv, accepts := startCountingH2CServer(t)
	cfg := PeerConnConfig{
		BaseURL:      srv.URL,
		DoorEscrowID: "1",
		DialSet:      PeerRPCDialSet{InferenceURL: srv.URL, H2URL: srv.URL},
	}
	keep := NewPeerConn(cfg)
	drop := NewPeerConn(cfg)
	t.Cleanup(keep.Close)

	keep.origin.setH2(true)
	req, err := http.NewRequest(http.MethodGet, srv.URL+"/", nil)
	require.NoError(t, err)
	resp, err := keep.http.Do(req)
	require.NoError(t, err)
	_, _ = io.Copy(io.Discard, resp.Body)
	require.NoError(t, resp.Body.Close())
	require.Equal(t, int32(1), accepts.Load())

	drop.Close()
	req, err = http.NewRequest(http.MethodGet, srv.URL+"/", nil)
	require.NoError(t, err)
	resp, err = keep.http.Do(req)
	require.NoError(t, err)
	_, _ = io.Copy(io.Discard, resp.Body)
	require.NoError(t, resp.Body.Close())
	require.Equal(t, int32(1), accepts.Load(), "PeerConn.Close must not CloseIdle a sibling's h2 mux")
}

func TestAcquirePeerConn_LoserCloseDoesNotRedialSharedH2(t *testing.T) {
	ResetRPCH2ClientPoolForTest()
	t.Cleanup(ResetRPCH2ClientPoolForTest)
	srv, accepts := startCountingH2CServer(t)
	cfg := PeerConnConfig{
		BaseURL:      srv.URL,
		HostAddress:  "gonka1h2loser",
		DirectMux:    true,
		DoorEscrowID: "1",
		DialSet:      PeerRPCDialSet{InferenceURL: srv.URL, H2URL: srv.URL},
	}
	keep := acquirePeerConn(cfg)
	t.Cleanup(keep.Release)

	keep.origin.setH2(true)
	req, err := http.NewRequest(http.MethodGet, srv.URL+"/", nil)
	require.NoError(t, err)
	resp, err := keep.http.Do(req)
	require.NoError(t, err)
	_, _ = io.Copy(io.Discard, resp.Body)
	require.NoError(t, resp.Body.Close())
	require.Equal(t, int32(1), accepts.Load())

	// Same as acquirePeerConn's discarded NewPeerConn: Close without Start.
	fresh := NewPeerConn(cfg)
	fresh.Close()

	req, err = http.NewRequest(http.MethodGet, srv.URL+"/", nil)
	require.NoError(t, err)
	resp, err = keep.http.Do(req)
	require.NoError(t, err)
	_, _ = io.Copy(io.Discard, resp.Body)
	require.NoError(t, resp.Body.Close())
	require.Equal(t, int32(1), accepts.Load(), "discarded acquire Close must not drain the winner's h2 mux")
}

func TestRPCH2DialTLSServerNameUsesInferenceHost(t *testing.T) {
	const want = "join.example.com"
	leaf, parsed := testHostnameCert(t, want)
	pool := x509.NewCertPool()
	pool.AddCert(parsed)

	var gotSNI atomic.Value
	ln, err := tls.Listen("tcp", "127.0.0.1:0", &tls.Config{
		GetConfigForClient: func(hello *tls.ClientHelloInfo) (*tls.Config, error) {
			gotSNI.Store(hello.ServerName)
			return &tls.Config{
				Certificates: []tls.Certificate{leaf},
				NextProtos:   []string{PeerRPCALPN},
			}, nil
		},
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				_ = c.(*tls.Conn).Handshake()
			}(c)
		}
	}()

	tr := newRPCH2Transport(nil, false, want, 0, 0, 0)
	tr.TLSClientConfig.RootCAs = pool
	// x/net would pass the dial address and its own h2 ALPN here.
	cfg := &tls.Config{
		ServerName: "127.0.0.1",
		RootCAs:    pool,
		NextProtos: []string{http2.NextProtoTLS},
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	conn, err := tr.DialTLSContext(ctx, "tcp", ln.Addr().String(), cfg)
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	require.Equal(t, want, gotSNI.Load())
	tlsConn, ok := conn.(*tls.Conn)
	require.True(t, ok)
	require.Equal(t, want, tlsConn.ConnectionState().ServerName)
	require.Equal(t, PeerRPCALPN, tlsConn.ConnectionState().NegotiatedProtocol)
}

func TestRPCH2DialTLSOffersOnlyPeerRPCALPN(t *testing.T) {
	var offered atomic.Value
	err := dialRPCH2TLSObserved(t, []string{PeerRPCALPN, http2.NextProtoTLS, "http/1.1"}, []string{http2.NextProtoTLS, "http/1.1"}, &offered)
	require.NoError(t, err)
	require.Equal(t, []string{PeerRPCALPN}, offered.Load(), "the client must not offer h2 or http/1.1: the proxy sends those to nginx")
}

func TestRPCH2DialTLSRejectsH2ALPN(t *testing.T) {
	// A listener that negotiates plain h2 is nginx's TLS, not the peer-RPC
	// listener. The client must not send an HTTP/2 preface there.
	err := dialRPCH2TLS(t, []string{http2.NextProtoTLS, "http/1.1"}, []string{http2.NextProtoTLS, "http/1.1"})
	require.Error(t, err)
	require.True(t, isRPCH2Miss(err), "h2 from the JSON listener must be an h2 miss, so Connect goes HTTP/1.1")
}

func TestRPCH2DialTLSRejectsEmptyALPN(t *testing.T) {
	err := dialRPCH2TLS(t, nil, []string{http2.NextProtoTLS})
	require.Error(t, err)
	require.True(t, isRPCH2Miss(err), "cert-only TLS (no ALPN) must be an h2 miss")
	require.Contains(t, err.Error(), `unexpected ALPN protocol ""`)
}

func dialRPCH2TLS(t *testing.T, serverProtos, clientProtos []string) error {
	t.Helper()
	return dialRPCH2TLSObserved(t, serverProtos, clientProtos, nil)
}

// dialRPCH2TLSObserved handshakes a TLS listener that offers serverProtos.
// A Go TLS server with a NextProtos list refuses a client whose list has
// no overlap, which is one of the miss shapes; a server list that is
// a superset records what the client offered in offered.
func dialRPCH2TLSObserved(t *testing.T, serverProtos, clientProtos []string, offered *atomic.Value) error {
	t.Helper()
	const name = "join.example.com"
	leaf, parsed := testHostnameCert(t, name)
	pool := x509.NewCertPool()
	pool.AddCert(parsed)
	ln, err := tls.Listen("tcp", "127.0.0.1:0", &tls.Config{
		Certificates: []tls.Certificate{leaf},
		NextProtos:   serverProtos,
		GetConfigForClient: func(hello *tls.ClientHelloInfo) (*tls.Config, error) {
			if offered != nil {
				offered.Store(append([]string(nil), hello.SupportedProtos...))
			}
			return nil, nil
		},
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				_ = c.(*tls.Conn).Handshake()
			}(c)
		}
	}()

	tr := newRPCH2Transport(nil, false, name, 0, 0, 0)
	tr.TLSClientConfig.RootCAs = pool
	cfg := &tls.Config{
		ServerName: name,
		RootCAs:    pool,
		NextProtos: clientProtos,
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	conn, err := tr.DialTLSContext(ctx, "tcp", ln.Addr().String(), cfg)
	if conn != nil {
		t.Cleanup(func() { _ = conn.Close() })
	}
	return err
}

func TestRPCH2ProbeBoundsDialAndTLS(t *testing.T) {
	const probe = 200 * time.Millisecond

	parent, stop := context.WithTimeout(context.Background(), 5*time.Second)
	defer stop()
	blocked := func(ctx context.Context, _, _ string) (net.Conn, error) {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	tr := newRPCH2Transport(blocked, true, "", 0, 0, probe)
	start := time.Now()
	_, err := tr.DialTLSContext(parent, "tcp", "192.0.2.1:443", nil)
	elapsed := time.Since(start)
	require.Error(t, err)
	require.True(t, errors.Is(err, context.DeadlineExceeded))
	require.False(t, isRPCH2Miss(err), "a dial timeout does not imply protocol incompatibility")
	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.NoError(t, parent.Err())
	require.Less(t, elapsed, time.Second, "dial must stop at the probe timeout, not DefaultAttachTimeout")

	tlsLn, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	held := make(chan struct{})
	t.Cleanup(func() {
		close(held)
		_ = tlsLn.Close()
	})
	go func() {
		for {
			c, accErr := tlsLn.Accept()
			if accErr != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				select {
				case <-held:
				case <-time.After(time.Minute):
				}
			}(c)
		}
	}()
	tlsTr := newRPCH2Transport(nil, false, "probe.example", 0, 0, probe)
	start = time.Now()
	_, err = tlsTr.DialTLSContext(parent, "tcp", tlsLn.Addr().String(), &tls.Config{InsecureSkipVerify: true})
	elapsed = time.Since(start)
	require.Error(t, err)
	require.True(t, errors.Is(err, context.DeadlineExceeded))
	require.False(t, isRPCH2Miss(err), "a TLS timeout does not imply protocol incompatibility")
	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.NoError(t, parent.Err())
	require.Less(t, elapsed, time.Second, "TLS must stop at the probe timeout, not DefaultAttachTimeout")
}

func testHostnameCert(t *testing.T, dnsName string) (tls.Certificate, *x509.Certificate) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: dnsName},
		DNSNames:     []string{dnsName},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	require.NoError(t, err)
	parsed, err := x509.ParseCertificate(der)
	require.NoError(t, err)
	return tls.Certificate{
		Certificate: [][]byte{der},
		PrivateKey:  key,
		Leaf:        parsed,
	}, parsed
}

func TestPeerConnGRPCClientStaysOnH2AfterDowngrade(t *testing.T) {
	ResetRPCH2ClientPoolForTest()
	t.Cleanup(ResetRPCH2ClientPoolForTest)
	h2, accepts := startCountingH2CServer(t)
	var h1Hits atomic.Int32
	h1 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h1Hits.Add(1)
		w.WriteHeader(http.StatusTeapot)
	}))
	t.Cleanup(h1.Close)
	p := NewPeerConn(PeerConnConfig{
		BaseURL:      h1.URL,
		DoorEscrowID: "1",
		GRPC:         true,
		DialSet:      PeerRPCDialSet{InferenceURL: h1.URL, H2URL: h2.URL},
	})
	t.Cleanup(p.Close)
	require.NotNil(t, p.httpH2)
	require.Same(t, p.httpH2, p.httpFor(true))
	require.Same(t, p.http, p.httpFor(false))

	// The switch has gone back to HTTP/1.1 (a miss on the h2 origin). A
	// native gRPC client selected before that must still send HTTP/2 to
	// the h2 origin, never gRPC framing onto the HTTP/1.1 path.
	p.origin.setH2(false)
	req, err := http.NewRequest(http.MethodGet, h1.URL+"/", nil)
	require.NoError(t, err)
	resp, err := p.httpFor(true).Do(req)
	require.NoError(t, err)
	_, _ = io.Copy(io.Discard, resp.Body)
	require.NoError(t, resp.Body.Close())
	require.Equal(t, 2, resp.ProtoMajor)
	require.Equal(t, int32(1), accepts.Load())
	require.Zero(t, h1Hits.Load())

	resp, err = p.httpFor(false).Do(req.Clone(req.Context()))
	require.NoError(t, err)
	_, _ = io.Copy(io.Discard, resp.Body)
	require.NoError(t, resp.Body.Close())
	require.Equal(t, int32(1), h1Hits.Load(), "Connect clients follow the switch onto HTTP/1.1")
}
