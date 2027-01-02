//go:build devshard_test

package transport

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/stretchr/testify/require"

	"common/httpguard"
	devtest "devshard/internal/testutil"
	"devshard/logging"
	"devshard/observability"
	"devshard/transport/rpcpb"
)

func TestPeerConnConfig_WatchUsesHostEscrow(t *testing.T) {
	cfg := PeerConnConfig{
		BaseURL:      "http://peer.example",
		RoutePrefix:  "/devshard/dev",
		DoorEscrowID: "9801",
	}
	require.Contains(t, cfg.connectBase(cfg.DoorEscrowID), "/sessions/9801/rpc")
	require.Contains(t, cfg.connectBase(HostRPCEscrowID), "/sessions/_/rpc")
	require.NotEqual(t, cfg.connectBase(cfg.DoorEscrowID), cfg.connectBase(HostRPCEscrowID))
}

func TestPeerConn_RefreshDelay(t *testing.T) {
	now := time.Unix(1_000, 0)
	pc := NewPeerConn(PeerConnConfig{
		BaseURL:     "http://127.0.0.1:1",
		HostAddress: "gonka1delay",
		DirectMux:   true,
		BackoffMin:  50 * time.Millisecond,
		Now:         func() time.Time { return now },
	})
	t.Cleanup(pc.Close)
	require.Equal(t, 50*time.Millisecond, pc.refreshDelay(now), "expired token must not tight-loop")
	require.Equal(t, 50*time.Millisecond, pc.refreshDelay(now.Add(-time.Second)))
	require.Equal(t, 3*time.Second, pc.refreshDelay(now.Add(4*time.Second)))
	require.Equal(t, 50*time.Millisecond, pc.refreshDelay(now.Add(40*time.Millisecond)))
}

func TestPeerConn_NextRefreshWaitJitters(t *testing.T) {
	now := time.Unix(1_000, 0)
	pc := NewPeerConn(PeerConnConfig{
		BaseURL:     "http://127.0.0.1:1",
		HostAddress: "gonka1jitter",
		DirectMux:   true,
		BackoffMin:  50 * time.Millisecond,
		Now:         func() time.Time { return now },
		Jitter:      func(d time.Duration) time.Duration { return d / 2 },
	})
	t.Cleanup(pc.Close)
	base := pc.refreshDelay(now.Add(4 * time.Second))
	require.Equal(t, 3*time.Second, base)
	require.Equal(t, base/2, pc.nextRefreshWait(now.Add(4*time.Second), 0))
	require.Equal(t, 50*time.Millisecond, pc.nextRefreshWait(now.Add(4*time.Second), 50*time.Millisecond),
		"failed-refresh floor must not jitter")
	require.Equal(t, 50*time.Millisecond, pc.nextRefreshWait(now.Add(4*time.Second), 100*time.Millisecond),
		"above-floor failed-refresh still jitters")
	require.Equal(t, 50*time.Millisecond, pc.nextRefreshWait(now, 0), "expired-token floor must not jitter")
	require.Equal(t, 50*time.Millisecond, pc.nextRefreshWait(now.Add(40*time.Millisecond), 0))

	pc.cfg.Jitter = nil
	var lo, hi time.Duration = time.Hour, 0
	for i := 0; i < 64; i++ {
		w := pc.nextRefreshWait(now.Add(4*time.Second), 0)
		require.GreaterOrEqual(t, w, base/2)
		require.LessOrEqual(t, w, base)
		if w < lo {
			lo = w
		}
		if w > hi {
			hi = w
		}
	}
	require.Less(t, lo, hi, "refresh waits must spread in [d/2, d]")
	for i := 0; i < 32; i++ {
		require.Equal(t, 50*time.Millisecond, pc.nextRefreshWait(now, 0), "default jitter must not cut the floor")
	}
}

func TestPeerConn_MetricsAreVersioned(t *testing.T) {
	host := "gonka1metricver"
	v5 := NewPeerConn(PeerConnConfig{
		BaseURL:     "http://127.0.0.1:1",
		HostAddress: host,
		RoutePrefix: "/devshard/v5",
	})
	t.Cleanup(v5.Close)
	v6 := NewPeerConn(PeerConnConfig{
		BaseURL:     "http://127.0.0.1:1",
		HostAddress: host,
		RoutePrefix: "/devshard/v6",
	})
	t.Cleanup(v6.Close)

	require.Equal(t, 1.0, testutil.ToFloat64(observability.PeerSessionStateGauge(host+"@v5", observability.PeerSessionUnauthenticated)))
	require.Equal(t, 1.0, testutil.ToFloat64(observability.PeerSessionStateGauge(host+"@v6", observability.PeerSessionUnauthenticated)))
	require.Equal(t, 0.0, testutil.ToFloat64(observability.PeerSessionStateGauge(host, observability.PeerSessionUnauthenticated)),
		"bare address must not share a series with children")

	v5.Close()
	require.Equal(t, 1.0, testutil.ToFloat64(observability.PeerSessionStateGauge(host+"@v6", observability.PeerSessionUnauthenticated)),
		"closing one child must not ClearPeerSessionState the other")
}

func TestPeerConn_TwoSignersSameChildKeepReadyMetric(t *testing.T) {
	host := "gonka1metricshare"
	a := NewPeerConn(PeerConnConfig{
		BaseURL:     "http://127.0.0.1:1",
		HostAddress: host,
		Signer:      devtest.MustGenerateKey(t),
		DirectMux:   true,
	})
	b := NewPeerConn(PeerConnConfig{
		BaseURL:     "http://127.0.0.1:1",
		HostAddress: host,
		Signer:      devtest.MustGenerateKey(t),
		DirectMux:   true,
	})
	t.Cleanup(a.Close)
	t.Cleanup(b.Close)

	child := host + "@direct"
	a.setState(stateReady)
	b.setState(stateReady)
	require.Equal(t, 1.0, testutil.ToFloat64(observability.PeerSessionStateGauge(child, observability.PeerSessionReady)))

	a.setState(stateAttaching)
	require.Equal(t, 1.0, testutil.ToFloat64(observability.PeerSessionStateGauge(child, observability.PeerSessionReady)),
		"sibling ready conn must keep the child gauge ready")
	require.Equal(t, 0.0, testutil.ToFloat64(observability.PeerSessionStateGauge(child, observability.PeerSessionAttaching)))

	a.Close()
	require.Equal(t, 1.0, testutil.ToFloat64(observability.PeerSessionStateGauge(child, observability.PeerSessionReady)),
		"closing one signer must not ClearPeerSessionState the other")
}

func TestPeerConn_TwoSignersAdoptionStaysH2(t *testing.T) {
	sink := newAdoptionSink()
	adoption := NewPeerRPCAdoption(sink)
	host := "gonka1adoptsiblings"
	child := host + "@direct"
	a := NewPeerConn(PeerConnConfig{
		BaseURL:     "http://127.0.0.1:1",
		HostAddress: host,
		Signer:      devtest.MustGenerateKey(t),
		DirectMux:   true,
		Adoption:    adoption,
	})
	b := NewPeerConn(PeerConnConfig{
		BaseURL:     "http://127.0.0.1:1",
		HostAddress: host,
		Signer:      devtest.MustGenerateKey(t),
		DirectMux:   true,
		Adoption:    adoption,
	})
	t.Cleanup(a.Close)
	t.Cleanup(b.Close)

	a.setState(stateReady)
	b.setState(stateReady)
	require.True(t, sink.host[child][PeerRPCPathH2])

	a.Close()
	require.True(t, sink.host[child][PeerRPCPathH2],
		"closing one signer must not drop the sibling h2 bit")
	require.False(t, sink.host[child][PeerRPCPathJSON])
}

func TestPeerChildID(t *testing.T) {
	require.Equal(t, "gonka1host@v5", PeerChildID("gonka1host", "/devshard/v5"))
	require.Equal(t, "gonka1host@dev", PeerChildID(" gonka1host ", "/devshard/dev"))
	require.Empty(t, PeerChildID("", "/devshard/v5"))
	require.Equal(t, "gonka1host@"+PeerConnConfig{HostAddress: "gonka1host"}.version(), PeerChildID("gonka1host", ""))
}

func TestPeerConn_FailFast(t *testing.T) {
	pc := NewPeerConn(PeerConnConfig{
		BaseURL:     "http://127.0.0.1:1",
		HostAddress: "gonka1nobody",
		DirectMux:   true,
	})
	t.Cleanup(pc.Close)
	httpClient := NewHTTPClient("http://127.0.0.1:1", "escrow-1", devtest.MustGenerateKey(t))
	rpc := NewRPCClient(httpClient, pc, ParseRPCEndpoints(EndpointSignatures))
	start := time.Now()
	_, err := rpc.GetSignatures(context.Background(), 1)
	elapsed := time.Since(start)
	require.Error(t, err)
	require.ErrorIs(t, err, ErrPeerNotReady)
	require.Less(t, elapsed, 200*time.Millisecond, "unauthenticated RPC must not wait on Attach")
}

func TestPeerConn_ReadyGatesOnExpiry(t *testing.T) {
	var now atomic.Int64
	now.Store(time.Unix(1_000, 0).Unix())
	pc := NewPeerConn(PeerConnConfig{
		BaseURL:     "http://127.0.0.1:1",
		HostAddress: "gonka1expired",
		DirectMux:   true,
		Now:         func() time.Time { return time.Unix(now.Load(), 0) },
	})
	t.Cleanup(pc.Close)
	pc.setState(stateReady)
	pc.publishToken([]byte("tok-a"), time.Unix(1_001, 0))
	require.True(t, pc.Ready())
	require.True(t, pc.liveSession())

	now.Store(1_002)
	require.False(t, pc.Ready(), "expired token must not look ready")
	require.True(t, pc.liveSession(), "Watch / refresh must still see the session")

	httpClient := NewHTTPClient("http://127.0.0.1:1", "escrow-1", devtest.MustGenerateKey(t))
	rpc := NewRPCClient(httpClient, pc, ParseRPCEndpoints(EndpointSignatures))
	_, err := tokenRequest(context.Background(), rpc, &rpcpb.GetSignaturesRequest{Nonce: 1})
	require.ErrorIs(t, err, ErrPeerNotReady)
}

func TestPeerConn_AttachExpiry(t *testing.T) {
	now := time.Unix(1_000, 0)
	pc := NewPeerConn(PeerConnConfig{
		BaseURL:     "http://127.0.0.1:1",
		HostAddress: "gonka1ttl",
		DirectMux:   true,
		Now:         func() time.Time { return now },
	})
	t.Cleanup(pc.Close)

	got, err := pc.attachExpiry(0)
	require.NoError(t, err)
	require.Equal(t, now.Add(defaultAttachTTL), got)

	_, err = pc.attachExpiry(now.Unix())
	require.ErrorIs(t, err, errAttachTTL, "expires_at == now is not in [now+min, now+max]")
	_, err = pc.attachExpiry(now.Unix() - 1)
	require.ErrorIs(t, err, errAttachTTL)
	_, err = pc.attachExpiry(now.Unix() + 1)
	require.ErrorIs(t, err, errAttachTTL, "TTL below MinTTL")
	_, err = pc.attachExpiry(now.Add(maxAttachTTL + time.Second).Unix())
	require.ErrorIs(t, err, errAttachTTL)

	got, err = pc.attachExpiry(now.Add(minAttachTTL).Unix())
	require.NoError(t, err)
	require.Equal(t, now.Add(minAttachTTL), got)
	got, err = pc.attachExpiry(now.Add(maxAttachTTL).Unix())
	require.NoError(t, err)
	require.Equal(t, now.Add(maxAttachTTL), got)

	short := NewPeerConn(PeerConnConfig{
		BaseURL:     "http://127.0.0.1:1",
		HostAddress: "gonka1ttlshort",
		DirectMux:   true,
		Now:         func() time.Time { return now },
		MinTTL:      time.Second,
	})
	t.Cleanup(short.Close)
	got, err = short.attachExpiry(now.Unix() + 1)
	require.NoError(t, err)
	require.Equal(t, time.Unix(now.Unix()+1, 0), got)
}

func TestPeerConn_BackoffShape(t *testing.T) {
	peer := devtest.MustGenerateKey(t)
	var sleeps []time.Duration
	var mu sync.Mutex
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	var n atomic.Int32
	pc := NewPeerConn(PeerConnConfig{
		BaseURL:      "http://127.0.0.1:1",
		HostAddress:  "gonka1backoff",
		DoorEscrowID: "42",
		Signer:       peer,
		DirectMux:    true,
		BackoffMin:   50 * time.Millisecond,
		BackoffMax:   5 * time.Second,
		Jitter:       func(d time.Duration) time.Duration { return d },
		Sleep: func(_ context.Context, d time.Duration) error {
			if d == 0 {
				return ctx.Err()
			}
			mu.Lock()
			sleeps = append(sleeps, d)
			mu.Unlock()
			if n.Add(1) >= 6 {
				cancel()
				return context.Canceled
			}
			return ctx.Err()
		},
	})
	t.Cleanup(pc.Close)
	pc.Start()
	require.Eventually(t, func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(sleeps) >= 4
	}, 3*time.Second, 5*time.Millisecond)
	mu.Lock()
	defer mu.Unlock()
	require.Equal(t, 50*time.Millisecond, sleeps[0])
	require.Equal(t, 100*time.Millisecond, sleeps[1])
	require.Equal(t, 200*time.Millisecond, sleeps[2])
	require.Equal(t, 400*time.Millisecond, sleeps[3])
	for _, d := range sleeps {
		require.LessOrEqual(t, d, 5*time.Second)
	}
}

func TestPeerConn_SSRF(t *testing.T) {
	httpguard.SetAllowPrivate(false)
	t.Cleanup(func() { httpguard.SetAllowPrivate(true) })

	peer := devtest.MustGenerateKey(t)
	pc := NewPeerConn(PeerConnConfig{
		BaseURL:      "http://127.0.0.1:1",
		HostAddress:  "gonka1ssrf",
		DoorEscrowID: "42",
		Signer:       peer,
		DirectMux:    true,
		BackoffMax:   50 * time.Millisecond,
		BackoffMin:   10 * time.Millisecond,
	})
	t.Cleanup(pc.Close)
	pc.Start()
	require.Never(t, pc.Ready, 200*time.Millisecond, 20*time.Millisecond)
}

func TestSelectTransport_EmptyIsHTTPClient(t *testing.T) {
	httpClient := NewHTTPClient("http://127.0.0.1:1", "escrow-1", devtest.MustGenerateKey(t))
	got := SelectTransport(httpClient, "gonka1host", EndpointSet{}, nil)
	require.Equal(t, httpClient, got)
}

func TestSelectTransport_UnwiredKeepsHTTPClient(t *testing.T) {
	httpClient := NewHTTPClient("http://127.0.0.1:1", "escrow-1", devtest.MustGenerateKey(t))
	for _, raw := range []string{"typo", "unknown"} {
		t.Run(raw, func(t *testing.T) {
			got := SelectTransport(httpClient, "gonka1unwired", ParseRPCEndpoints(raw), nil)
			require.Equal(t, httpClient, got, "unwired names must not start Attach")
			require.False(t, PeerConnRegistered("gonka1unwired", peerConnConfigFromClient(httpClient, "gonka1unwired", nil).version()))
		})
	}
}

func TestSelectTransport_NamedEndpointUsesRPCClient(t *testing.T) {
	httpClient := NewHTTPClient("http://127.0.0.1:1", "escrow-1", devtest.MustGenerateKey(t))
	got := SelectTransport(httpClient, "gonka1host", ParseRPCEndpoints(EndpointSignatures), nil)
	rpc, ok := got.(*RPCClient)
	require.True(t, ok)
	t.Cleanup(rpc.Close)
	require.True(t, rpc.Uses(EndpointSignatures))
	require.False(t, rpc.Uses(EndpointGossip))
}

func TestSelectTransport_ChatStartsAttach(t *testing.T) {
	httpClient := NewHTTPClient("http://127.0.0.1:1", "escrow-1", devtest.MustGenerateKey(t))
	got := SelectTransport(httpClient, "gonka1hostchat", ParseRPCEndpoints(EndpointChat), nil)
	rpc, ok := got.(*RPCClient)
	require.True(t, ok)
	t.Cleanup(rpc.Close)
	require.True(t, rpc.Uses(EndpointChat))
	require.True(t, ParseRPCEndpoints(EndpointChat).NeedsAttach())
}

func TestSelectTransport_ChatWithSignaturesStillRPC(t *testing.T) {
	httpClient := NewHTTPClient("http://127.0.0.1:1", "escrow-1", devtest.MustGenerateKey(t))
	got := SelectTransport(httpClient, "gonka1hostchat", ParseRPCEndpoints(EndpointChat+","+EndpointSignatures), nil)
	rpc, ok := got.(*RPCClient)
	require.True(t, ok)
	t.Cleanup(rpc.Close)
	require.True(t, rpc.Uses(EndpointSignatures))
	require.True(t, rpc.Uses(EndpointChat))
}

func TestRPCClient_UsesOnlyWiredMethods(t *testing.T) {
	httpClient := NewHTTPClient("http://127.0.0.1:1", "escrow-1", devtest.MustGenerateKey(t))
	rpc := SelectTransport(httpClient, "gonka1uses", ParseRPCEndpoints(
		EndpointSignatures+","+EndpointGossip+","+EndpointRepair+","+EndpointChat,
	), nil).(*RPCClient)
	t.Cleanup(rpc.Close)
	require.True(t, rpc.Uses(EndpointSignatures))
	require.True(t, rpc.endpoints.Has(EndpointGossip))
	require.True(t, rpc.Uses(EndpointGossip))
	require.True(t, rpc.endpoints.Has(EndpointRepair))
	require.True(t, rpc.Uses(EndpointRepair))
	require.True(t, rpc.Uses(EndpointChat))
}

func TestSelectTransport_EmptyHostAddressKeepsHTTP(t *testing.T) {
	signer := devtest.MustGenerateKey(t)
	a := NewHTTPClient("http://peer-a.example", "escrow-1", signer)
	b := NewHTTPClient("http://peer-b.example", "escrow-1", signer)
	set := ParseRPCEndpoints(EndpointSignatures)
	gotA := SelectTransport(a, "", set, nil)
	gotB := SelectTransport(b, "  ", set, nil)
	require.Same(t, a, gotA)
	require.Same(t, b, gotB)
	require.NotSame(t, gotA, gotB)

	ver := peerConnConfigFromClient(a, "", nil).version()
	peerConnMu.Lock()
	_, collapsed := peerConnRegistry["@"+ver]
	peerConnMu.Unlock()
	require.False(t, collapsed, "empty HostAddress must not share a PeerConn")
}

func TestPeerConnConfigFromClient_H2DefaultOnInferenceOrigin(t *testing.T) {
	t.Setenv(envRPCH2Upgrade, "")
	httpClient := NewHTTPClient("http://versiond-router:8080/devshard/v6", "escrow-1", devtest.MustGenerateKey(t))
	cfg := peerConnConfigFromClient(httpClient, "gonka1host", nil)
	require.Equal(t, "http://versiond-router:8080/devshard/v6", cfg.DialSet.InferenceURL)
	require.Equal(t, "http://versiond-router:8080", cfg.DialSet.H2URL)
	require.False(t, cfg.GRPC, "unset DEVSHARD_RPC_GRPC stays Connect on h2")
}

func TestPeerConnConfigFromClient_UpgradeOffNoH2(t *testing.T) {
	t.Setenv(envRPCH2Upgrade, "false")
	httpClient := NewHTTPClient("http://versiond-router:8080", "escrow-1", devtest.MustGenerateKey(t))
	cfg := peerConnConfigFromClient(httpClient, "gonka1host", nil)
	require.Empty(t, cfg.DialSet.H2URL)
}

func TestPeerConnConfigFromClient_GRPCRequiresH2(t *testing.T) {
	httpClient := NewHTTPClient("http://versiond-router:8080", "escrow-1", devtest.MustGenerateKey(t))

	t.Setenv(envRPCH2GRPC, "1")
	t.Setenv(envRPCH2Upgrade, "off")
	cfg := peerConnConfigFromClient(httpClient, "gonka1host", nil)
	require.False(t, cfg.GRPC, "gRPC must stay off when H2URL is empty")

	t.Setenv(envRPCH2Upgrade, "1")
	cfg = peerConnConfigFromClient(httpClient, "gonka1host", nil)
	require.NotEmpty(t, cfg.DialSet.H2URL)
	require.True(t, cfg.GRPC)

	t.Setenv(envRPCH2GRPC, "")
	cfg = peerConnConfigFromClient(httpClient, "gonka1host", nil)
	require.False(t, cfg.GRPC, "unset DEVSHARD_RPC_GRPC stays Connect on h2")
}

func TestPoolWatchRoundTripper_IncrementsExhausted(t *testing.T) {
	peer := "gonka1pool"
	before := testutil.ToFloat64(observability.PeerPoolExhaustedCounter(peer))
	rt := &poolWatchRoundTripper{
		base: roundTripFunc(func(*http.Request) (*http.Response, error) {
			return &http.Response{StatusCode: 200, Body: http.NoBody}, nil
		}),
		peer: peer,
		max:  1,
	}
	rt.inflight.Store(1)
	resp, err := rt.RoundTrip(httptest.NewRequest(http.MethodGet, "http://example.invalid/", nil))
	require.NoError(t, err)
	require.NotNil(t, resp)
	require.Equal(t, int32(1), rt.inflight.Load(), "NoBody is not a live stream")
	require.Equal(t, 1.0, testutil.ToFloat64(observability.PeerPoolExhaustedCounter(peer))-before)
}

func TestPoolWatchRoundTripper_FitsMaxConnsThenExhausts(t *testing.T) {
	peer := "gonka1poolcap"
	max := 4
	before := testutil.ToFloat64(observability.PeerPoolExhaustedCounter(peer))
	var bodies []io.Closer
	t.Cleanup(func() {
		for _, b := range bodies {
			if b != nil {
				_ = b.Close()
			}
		}
	})
	rt := &poolWatchRoundTripper{
		base: roundTripFunc(func(*http.Request) (*http.Response, error) {
			return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader("ok"))}, nil
		}),
		peer: peer,
		max:  max,
	}
	for i := 0; i < max; i++ {
		resp, err := rt.RoundTrip(httptest.NewRequest(http.MethodGet, "http://example.invalid/", nil))
		require.NoError(t, err)
		bodies = append(bodies, resp.Body)
	}
	require.Equal(t, int32(max), rt.inflight.Load())
	require.Equal(t, 0.0, testutil.ToFloat64(observability.PeerPoolExhaustedCounter(peer))-before,
		"MaxConns inflight (Watch + chats) must not increment exhausted")
	resp, err := rt.RoundTrip(httptest.NewRequest(http.MethodGet, "http://example.invalid/", nil))
	require.NoError(t, err)
	bodies = append(bodies, resp.Body)
	require.Equal(t, 1.0, testutil.ToFloat64(observability.PeerPoolExhaustedCounter(peer))-before)
}

func TestPoolWatchRoundTripper_CountsUntilBodyClose(t *testing.T) {
	rt := &poolWatchRoundTripper{
		base: roundTripFunc(func(*http.Request) (*http.Response, error) {
			return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader("ok"))}, nil
		}),
		peer: "gonka1watchpool",
		max:  100,
	}
	resp, err := rt.RoundTrip(httptest.NewRequest(http.MethodGet, "http://example.invalid/", nil))
	require.NoError(t, err)
	require.Equal(t, int32(1), rt.inflight.Load(), "Watch inflight lasts until Body.Close")
	require.NoError(t, resp.Body.Close())
	require.Equal(t, int32(0), rt.inflight.Load())
	require.NoError(t, resp.Body.Close())
	require.Equal(t, int32(0), rt.inflight.Load(), "Close is idempotent")
}

func TestPoolWatchRoundTripper_ErrorDropsInflight(t *testing.T) {
	rt := &poolWatchRoundTripper{
		base: roundTripFunc(func(*http.Request) (*http.Response, error) {
			return nil, io.EOF
		}),
	}
	_, err := rt.RoundTrip(httptest.NewRequest(http.MethodGet, "http://example.invalid/", nil))
	require.Error(t, err)
	require.Equal(t, int32(0), rt.inflight.Load())
}

func TestPeerConnWrappersForwardCloseIdleConnections(t *testing.T) {
	inner := &closeIdleRT{}
	rt := DefaultHostConnectionTracker().WrapRoundTripper(&poolWatchRoundTripper{base: inner, max: 4})
	c, ok := rt.(interface{ CloseIdleConnections() })
	require.True(t, ok)
	c.CloseIdleConnections()
	require.Equal(t, int32(1), inner.n.Load())
}

type closeIdleRT struct {
	n atomic.Int32
	roundTripFunc
}

func (c *closeIdleRT) CloseIdleConnections() {
	c.n.Add(1)
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestParseRPCEndpoints(t *testing.T) {
	require.True(t, ParseRPCEndpoints("").Empty())
	set := ParseRPCEndpoints("gossip, diffs")
	require.True(t, set.Has(EndpointGossip))
	require.True(t, set.Has(EndpointDiffs))
	require.False(t, set.Has(EndpointSignatures))
}

func TestClassifyUnwiredRPCEndpoints(t *testing.T) {
	unwired, unknown := classifyUnwiredRPCEndpoints(ParseRPCEndpoints(EndpointSignatures))
	require.Empty(t, unwired)
	require.Empty(t, unknown)

	unwired, unknown = classifyUnwiredRPCEndpoints(EndpointSet{})
	require.Empty(t, unwired)
	require.Empty(t, unknown)

	unwired, unknown = classifyUnwiredRPCEndpoints(ParseRPCEndpoints("gossip,typo,chat"))
	require.Empty(t, unwired)
	require.Equal(t, []string{"typo"}, unknown)
}

func TestSelectTransport_UnwiredNamesWarnOnce(t *testing.T) {
	resetUnwiredRPCWarnForTest()
	capLog := &warnCaptureLogger{}
	logging.SetLogger(capLog)
	t.Cleanup(func() { logging.SetLogger(discardRestLogger{}) })

	httpClient := NewHTTPClient("http://127.0.0.1:1", "escrow-1", devtest.MustGenerateKey(t))
	got := SelectTransport(httpClient, "gonka1warn", ParseRPCEndpoints("typo"), nil)
	require.Same(t, httpClient, got)
	require.Len(t, capLog.warns, 1)
	require.Contains(t, capLog.warns[0], "typo")

	_ = SelectTransport(httpClient, "gonka1warn", ParseRPCEndpoints("typo"), nil)
	require.Len(t, capLog.warns, 1, "unwired-name warn is one-shot")

	// A wired name starts the attach loop. A refused dial logs its own
	// warning, so only the unwired-name warning is forbidden here.
	resetUnwiredRPCWarnForTest()
	before := len(capLog.warns)
	wired := SelectTransport(httpClient, "gonka1warn", ParseRPCEndpoints(EndpointSignatures), nil)
	client, ok := wired.(*RPCClient)
	require.True(t, ok)
	client.Close()
	for _, line := range capLog.warns[before:] {
		require.NotContains(t, line, "not served over Connect", "wired names must not warn: %s", line)
	}
}

func TestIsRetryableNonInference_ConnectCodes(t *testing.T) {
	require.False(t, IsRetryableNonInference(connect.NewError(connect.CodeUnauthenticated, errors.New("handshake required"))))
	require.True(t, IsRetryableNonInference(connect.NewError(connect.CodeResourceExhausted, errors.New("busy"))))
	require.True(t, IsRetryableNonInference(connect.NewError(connect.CodeResourceExhausted, errors.New("too many sessions"))))
	require.True(t, IsRetryableNonInference(connect.NewError(connect.CodeResourceExhausted, errors.New("rate limit exceeded"))))
	require.True(t, IsRetryableNonInference(connect.NewError(connect.CodeResourceExhausted, errors.New("too many diffs requests"))))
	require.True(t, IsRetryableNonInference(connect.NewError(connect.CodeResourceExhausted, errors.New("too many attach attempts"))))
	require.True(t, IsRetryableNonInference(connect.NewError(connect.CodeUnavailable, errors.New("host initializing"))))
	require.False(t, IsRetryableNonInference(context.Canceled))
	require.False(t, IsRetryableNonInference(ErrPeerNotReady))
	require.False(t, IsRetryableNonInference(connect.NewError(connect.CodeInvalidArgument, errors.New("bad"))))
	require.False(t, IsRetryableNonInference(connect.NewError(connect.CodeResourceExhausted,
		fmt.Errorf("message size %d is larger than configured max %d", 17, 16))))
	require.False(t, IsRetryableNonInference(connect.NewError(connect.CodeResourceExhausted,
		fmt.Errorf("compressed message size %d exceeds sendMaxBytes %d", 17, 16))))
	require.False(t, IsRetryableNonInference(connect.NewError(connect.CodeResourceExhausted,
		fmt.Errorf("connect: exceeded %d byte http.MaxBytesReader limit", 16))))
	require.False(t, IsRetryableNonInference(connect.NewError(connect.CodeResourceExhausted,
		errors.New("attach request too large"))))
	require.False(t, IsRetryableNonInference(fmt.Errorf("get signatures: %w",
		connect.NewError(connect.CodeResourceExhausted, fmt.Errorf("message size %d is larger than configured max %d", 17, 16)))),
		"rpcRetry wrappers must still fail fast")
}

func TestRPCRetry_RateLimitRetriesThenGivesUp(t *testing.T) {
	var n atomic.Int32
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	start := time.Now()
	err := rpcRetry(ctx, func() error {
		n.Add(1)
		return connect.NewError(connect.CodeResourceExhausted, errors.New("rate limit exceeded"))
	})
	require.Error(t, err)
	require.Equal(t, connect.CodeResourceExhausted, connect.CodeOf(err))
	require.Greater(t, n.Load(), int32(1), "resource_exhausted rate limits must retry")
	require.Less(t, time.Since(start), time.Second)
}

func TestRPCRetry_RetryAfterLongerThanBudgetFailsFast(t *testing.T) {
	var n atomic.Int32
	start := time.Now()
	err := rpcRetry(context.Background(), func() error {
		n.Add(1)
		ce := connect.NewError(connect.CodeResourceExhausted, errors.New("rate limit exceeded"))
		ce.Meta().Set("Retry-After", "60")
		return ce
	})
	require.Error(t, err)
	require.Equal(t, connect.CodeResourceExhausted, connect.CodeOf(err))
	require.Equal(t, int32(1), n.Load(), "Retry-After longer than the 5s budget must not hammer")
	require.Less(t, time.Since(start), time.Second)
}

func TestRPCRetry_RetryAfterFitsBudget(t *testing.T) {
	var n atomic.Int32
	start := time.Now()
	err := rpcRetry(context.Background(), func() error {
		if n.Add(1) == 1 {
			ce := connect.NewError(connect.CodeResourceExhausted, errors.New("rate limit exceeded"))
			ce.Meta().Set("Retry-After", "1")
			return ce
		}
		return nil
	})
	require.NoError(t, err)
	require.Equal(t, int32(2), n.Load())
	require.GreaterOrEqual(t, time.Since(start), time.Second)
}

const hugeRetryAfterSeconds = "20211507185753197"

// Test flow:
// 1. A plain error and a connect error without Retry-After give no wait.
// 2. A Retry-After in delta-seconds gives that many seconds.
// 3. A Retry-After HTTP date gives the time left until it.
// 4. A delta-seconds value whose nanosecond product wraps int64 still gives a long wait.
func TestConnectRetryAfter(t *testing.T) {
	require.Zero(t, connectRetryAfter(errors.New("plain")))
	ce := connect.NewError(connect.CodeResourceExhausted, errors.New("rate limit exceeded"))
	require.Zero(t, connectRetryAfter(ce))
	ce.Meta().Set("Retry-After", "7")
	require.Equal(t, 7*time.Second, connectRetryAfter(ce))
	when := time.Now().UTC().Add(30 * time.Second)
	ce.Meta().Set("Retry-After", when.Format(http.TimeFormat))
	got := connectRetryAfter(ce)
	require.InDelta(t, float64(30*time.Second), float64(got), float64(2*time.Second))
	ce.Meta().Set("Retry-After", hugeRetryAfterSeconds)
	require.GreaterOrEqual(t, connectRetryAfter(ce), time.Hour, "a huge delta-seconds value must not wrap")
}

// Test flow:
// 1. rpcRetry calls a function that always fails resource_exhausted with a Retry-After of 20211507185753197 seconds.
// 2. The wait is beyond the retry budget, so rpcRetry returns the error after one call instead of retrying a wrapped short wait.
func TestRPCRetry_HugeRetryAfterFailsFast(t *testing.T) {
	var n atomic.Int32
	err := rpcRetry(context.Background(), func() error {
		n.Add(1)
		ce := connect.NewError(connect.CodeResourceExhausted, errors.New("rate limit exceeded"))
		ce.Meta().Set("Retry-After", hugeRetryAfterSeconds)
		return ce
	})
	require.Error(t, err)
	require.Equal(t, int32(1), n.Load(), "a Retry-After beyond the budget is returned, not retried")
}

func TestRPCRetry_MessageTooLargeFailsFast(t *testing.T) {
	var n atomic.Int32
	start := time.Now()
	err := rpcRetry(context.Background(), func() error {
		n.Add(1)
		return connect.NewError(connect.CodeResourceExhausted,
			fmt.Errorf("message size %d is larger than configured max %d", 17, 16))
	})
	require.Error(t, err)
	require.Equal(t, connect.CodeResourceExhausted, connect.CodeOf(err))
	require.Equal(t, int32(1), n.Load(), "oversize ResourceExhausted must not retry")
	require.Less(t, time.Since(start), time.Second, "must not spend the 5s non-inference budget")
}

func TestRPCRetry_UnauthenticatedOnce(t *testing.T) {
	var n atomic.Int32
	start := time.Now()
	err := rpcRetry(context.Background(), func() error {
		n.Add(1)
		return connect.NewError(connect.CodeUnauthenticated, errors.New("stale"))
	})
	require.Error(t, err)
	require.Equal(t, connect.CodeUnauthenticated, connect.CodeOf(err))
	require.Equal(t, int32(2), n.Load(), "one retry for a token race, then fail")
	require.GreaterOrEqual(t, time.Since(start), 100*time.Millisecond, "the unauthenticated retry waits for the barrier")
	require.Less(t, time.Since(start), time.Second, "must not spend the 5s non-inference budget")
}

func TestRPCRetry_UnauthenticatedThenOK(t *testing.T) {
	var n atomic.Int32
	start := time.Now()
	err := rpcRetry(context.Background(), func() error {
		if n.Add(1) == 1 {
			return connect.NewError(connect.CodeUnauthenticated, errors.New("stale"))
		}
		return nil
	})
	require.NoError(t, err)
	require.Equal(t, int32(2), n.Load(), "one retry, no second Attach")
	require.GreaterOrEqual(t, time.Since(start), 100*time.Millisecond)
	require.Less(t, time.Since(start), time.Second)
}

func TestAcquirePeerConn_ReleaseDuringBuildDoesNotRegister(t *testing.T) {
	t.Cleanup(ResetOutboundPeerReleaseForTest)
	testPeerConnBeforeInsert = func() { outboundPeerReleased.Store(true) }
	t.Cleanup(func() { testPeerConnBeforeInsert = nil })

	peer := devtest.MustGenerateKey(t)
	host := "gonka1releaseduringbuild"
	pc := acquirePeerConn(PeerConnConfig{
		BaseURL:     "http://127.0.0.1:1",
		HostAddress: host,
		Signer:      peer,
		DirectMux:   true,
	})
	t.Cleanup(pc.Close)
	require.Error(t, pc.ctx.Err())
	require.Zero(t, pc.refs.Load())
	require.False(t, PeerConnRegistered(host, "direct"))
}

func TestPeerConn_ReleaseSharedKeepsRegistry(t *testing.T) {
	peer := devtest.MustGenerateKey(t)
	host := "gonka1relshare"
	cfg := PeerConnConfig{
		BaseURL:     "http://127.0.0.1:1",
		HostAddress: host,
		Signer:      peer,
		DirectMux:   true,
		BackoffMin:  10 * time.Millisecond,
		BackoffMax:  50 * time.Millisecond,
	}
	a := acquirePeerConn(cfg)
	b := acquirePeerConn(cfg)
	require.Same(t, a, b)
	require.Equal(t, int32(2), a.refs.Load())
	a.Release()
	require.True(t, PeerConnRegistered(host, "direct"), "first Release must keep the shared PeerConn")
	require.Equal(t, int32(1), b.refs.Load())
	b.Release()
	require.False(t, PeerConnRegistered(host, "direct"))
	select {
	case <-a.done:
	case <-time.After(time.Second):
		t.Fatal("attach loop still running after last Release")
	}
}

func TestRPCClient_CloseIdempotent(t *testing.T) {
	peer := devtest.MustGenerateKey(t)
	host := "gonka1relidem"
	httpClient := NewHTTPClient("http://127.0.0.1:1", "escrow-1", peer)
	rpc := SelectTransport(httpClient, host, ParseRPCEndpoints(EndpointSignatures), nil).(*RPCClient)
	rpc.Close()
	rpc.Close()
	require.False(t, PeerConnRegistered(host, peerConnConfigFromClient(httpClient, host, nil).version()))
}

func TestRPCClient_WithoutAdmissionCloseDoesNotRelease(t *testing.T) {
	peer := devtest.MustGenerateKey(t)
	host := "gonka1cloneclose"
	httpClient := NewHTTPClient("http://127.0.0.1:1", "escrow-1", peer)
	rpc := SelectTransport(httpClient, host, ParseRPCEndpoints(EndpointSignatures), nil).(*RPCClient)
	t.Cleanup(rpc.Close)
	clone, ok := rpc.WithoutAdmission().(*RPCClient)
	require.True(t, ok)
	require.Same(t, rpc.conn, clone.conn)
	require.False(t, clone.ownsConn)
	clone.Close()
	require.True(t, PeerConnRegistered(host, peerConnConfigFromClient(httpClient, host, nil).version()),
		"finalize clone Close must not Release the parent's PeerConn")
	rpc.Close()
	require.False(t, PeerConnRegistered(host, peerConnConfigFromClient(httpClient, host, nil).version()))
}

// CloneWithSigner must not open a second PeerConn. RepairProbe clones to
// the host key on the stored Attach; a new handshake would be a product change.
func TestRPCClient_CloneWithSignerKeepsConn(t *testing.T) {
	peer := devtest.MustGenerateKey(t)
	host := "gonka1clonesigner"
	httpClient := NewHTTPClient("http://127.0.0.1:1", "escrow-1", peer)
	rpc := SelectTransport(httpClient, host, ParseRPCEndpoints(EndpointSignatures+","+EndpointRepair), nil).(*RPCClient)
	t.Cleanup(rpc.Close)
	clone := rpc.cloneWithSigner(devtest.MustGenerateKey(t), time.Second)
	require.Same(t, rpc.conn, clone.conn)
	require.False(t, clone.ownsConn)
	require.True(t, clone.Uses(EndpointSignatures))
	require.True(t, clone.endpoints.Has(EndpointRepair))
	require.True(t, clone.Uses(EndpointRepair))
	clone.Close()
	require.True(t, PeerConnRegistered(host, peerConnConfigFromClient(httpClient, host, nil).version()),
		"signer clone Close must not Release the parent's PeerConn")
}

func TestSelectTransport_DifferentSignersDoNotSharePeerConn(t *testing.T) {
	host := "gonka1twosigners"
	a := NewHTTPClient("http://127.0.0.1:1", "escrow-a", devtest.MustGenerateKey(t))
	b := NewHTTPClient("http://127.0.0.1:1", "escrow-b", devtest.MustGenerateKey(t))
	set := ParseRPCEndpoints(EndpointSignatures)
	rpcA := SelectTransport(a, host, set, nil).(*RPCClient)
	rpcB := SelectTransport(b, host, set, nil).(*RPCClient)
	t.Cleanup(rpcA.Close)
	t.Cleanup(rpcB.Close)
	require.NotSame(t, rpcA.conn, rpcB.conn)
	require.Equal(t, a.signer.Address(), rpcA.conn.cfg.Signer.Address())
	require.Equal(t, b.signer.Address(), rpcB.conn.cfg.Signer.Address())
}

func TestSelectTransport_SameSignerSameURLSharesPeerConn(t *testing.T) {
	host := "gonka1sameurl"
	signer := devtest.MustGenerateKey(t)
	a := NewHTTPClient("http://peer-a.example", "escrow-1", signer)
	b := NewHTTPClient("http://peer-a.example/", "escrow-2", signer)
	set := ParseRPCEndpoints(EndpointSignatures)
	rpcA := SelectTransport(a, host, set, nil).(*RPCClient)
	rpcB := SelectTransport(b, host, set, nil).(*RPCClient)
	t.Cleanup(rpcA.Close)
	t.Cleanup(rpcB.Close)
	require.Same(t, rpcA.conn, rpcB.conn)
}

func TestSelectTransport_ChangedURLGetsNewPeerConn(t *testing.T) {
	host := "gonka1twourls"
	signer := devtest.MustGenerateKey(t)
	a := NewHTTPClient("http://peer-a.example", "escrow-1", signer)
	b := NewHTTPClient("http://peer-b.example", "escrow-2", signer)
	set := ParseRPCEndpoints(EndpointSignatures)
	rpcA := SelectTransport(a, host, set, nil).(*RPCClient)
	rpcB := SelectTransport(b, host, set, nil).(*RPCClient)
	t.Cleanup(rpcB.Close)
	require.NotSame(t, rpcA.conn, rpcB.conn)
	require.Contains(t, rpcA.conn.cfg.connectBase(a.escrowID), "peer-a.example")
	require.Contains(t, rpcB.conn.cfg.connectBase(b.escrowID), "peer-b.example")

	c := NewHTTPClient("http://peer-b.example", "escrow-3", signer)
	rpcC := SelectTransport(c, host, set, nil).(*RPCClient)
	t.Cleanup(rpcC.Close)
	require.Same(t, rpcB.conn, rpcC.conn)

	old := rpcA.conn
	select {
	case <-old.ctx.Done():
		t.Fatal("superseded PeerConn closed while an escrow still holds it")
	default:
	}
	rpcA.Close()
	select {
	case <-old.ctx.Done():
	case <-time.After(time.Second):
		t.Fatal("superseded PeerConn not closed after its last release")
	}
	peerConnMu.Lock()
	_, tracked := peerConnSuperseded[old]
	current := peerConnRegistry[rpcB.conn.key]
	peerConnMu.Unlock()
	require.False(t, tracked)
	require.Same(t, rpcB.conn, current)
}

func TestSelectTransport_AlternatingURLsReuseLiveConns(t *testing.T) {
	host := "gonka1alternating"
	signer := devtest.MustGenerateKey(t)
	set := ParseRPCEndpoints(EndpointSignatures)
	urls := []string{"http://peer-a.example", "http://peer-b.example"}
	seen := map[string]*PeerConn{}
	for i := 0; i < 20; i++ {
		u := urls[i%2]
		c := SelectTransport(NewHTTPClient(u, fmt.Sprintf("escrow-%d", i), signer), host, set, nil).(*RPCClient)
		t.Cleanup(c.Close)
		if prev, ok := seen[u]; ok {
			require.Same(t, prev, c.conn)
		} else {
			seen[u] = c.conn
		}
	}
	peerConnMu.Lock()
	superseded := 0
	for pc := range peerConnSuperseded {
		if strings.HasPrefix(pc.key, host+"@") {
			superseded++
		}
	}
	peerConnMu.Unlock()
	require.Equal(t, 1, superseded)
}

func TestPeerConnRegistered_SeesLiveSupersededConn(t *testing.T) {
	host := "gonka1registeredsuperseded"
	signer := devtest.MustGenerateKey(t)
	set := ParseRPCEndpoints(EndpointSignatures)
	a := NewHTTPClient("http://peer-a.example", "escrow-1", signer)
	rpcA := SelectTransport(a, host, set, nil).(*RPCClient)
	t.Cleanup(rpcA.Close)
	rpcB := SelectTransport(NewHTTPClient("http://peer-b.example", "escrow-2", signer), host, set, nil).(*RPCClient)
	rpcB.Close()
	require.True(t, PeerConnRegistered(host, peerConnConfigFromClient(a, host, nil).version()))
	rpcA.Close()
	require.False(t, PeerConnRegistered(host, peerConnConfigFromClient(a, host, nil).version()))
}

func TestReleaseOutboundPeerConns_ClosesSupersededPeerConn(t *testing.T) {
	t.Cleanup(ResetOutboundPeerReleaseForTest)
	host := "gonka1supersededrelease"
	signer := devtest.MustGenerateKey(t)
	a := NewHTTPClient("http://peer-a.example", "escrow-1", signer)
	b := NewHTTPClient("http://peer-b.example", "escrow-2", signer)
	set := ParseRPCEndpoints(EndpointSignatures)
	rpcA := SelectTransport(a, host, set, nil).(*RPCClient)
	rpcB := SelectTransport(b, host, set, nil).(*RPCClient)
	t.Cleanup(rpcA.Close)
	t.Cleanup(rpcB.Close)
	require.NotSame(t, rpcA.conn, rpcB.conn)

	ReleaseOutboundPeerConns()
	for _, pc := range []*PeerConn{rpcA.conn, rpcB.conn} {
		select {
		case <-pc.ctx.Done():
		case <-time.After(time.Second):
			t.Fatal("ReleaseOutboundPeerConns left a PeerConn running")
		}
	}
	peerConnMu.Lock()
	n := len(peerConnSuperseded)
	peerConnMu.Unlock()
	require.Zero(t, n)
}

func TestPeerConn_AcquireReleaseRace(t *testing.T) {
	peer := devtest.MustGenerateKey(t)
	host := "gonka1relrace"
	cfg := PeerConnConfig{
		BaseURL:     "http://127.0.0.1:1",
		HostAddress: host,
		Signer:      peer,
		DirectMux:   true,
		BackoffMin:  5 * time.Millisecond,
		BackoffMax:  20 * time.Millisecond,
	}
	const goroutines = 32
	const iters = 40
	var wg sync.WaitGroup
	wg.Add(goroutines)
	for i := 0; i < goroutines; i++ {
		go func() {
			defer wg.Done()
			for j := 0; j < iters; j++ {
				pc := acquirePeerConn(cfg)
				select {
				case <-pc.done:
					t.Error("acquire returned a closed PeerConn")
				default:
				}
				pc.Release()
			}
		}()
	}
	wg.Wait()
	require.False(t, PeerConnRegistered(host, "direct"))
}
