//go:build devshard_test

package transport_test

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/require"

	"devshard/bridge"
	"devshard/host"
	devtest "devshard/internal/testutil"
	"devshard/signing"
	"devshard/transport"
	"devshard/transport/rpcpb"
	"devshard/transport/rpcpb/rpcpbconnect"
	"devshard/transport/rpcserver"
	"devshard/types"
)

const doorChatSSE = "data: {\"devshard_receipt\":{\"state_sig\":\"c2ln\",\"state_hash\":\"aGFzaA==\",\"nonce\":1,\"receipt\":\"cmVjZWlwdA==\",\"confirmed_at\":1000}}\n\ndata: [DONE]\n\n"

type routedPeerRPC struct {
	srv         *httptest.Server
	handler     http.Handler
	auth        *rpcserver.PeerAuthHandler
	mu          sync.Mutex
	settled     map[string]error
	allows      []string
	watchCancel context.CancelFunc
}

func startRoutedPeerRPC(t *testing.T, hostAddr string, lookup rpcserver.SessionLookup) *routedPeerRPC {
	t.Helper()
	h := newRoutedPeerRPC(t, hostAddr, lookup)
	h.srv = httptest.NewServer(h.handler)
	t.Cleanup(h.srv.Close)
	return h
}

func newRoutedPeerRPC(t *testing.T, hostAddr string, lookup rpcserver.SessionLookup) *routedPeerRPC {
	t.Helper()
	h := &routedPeerRPC{settled: map[string]error{}}
	h.auth = rpcserver.NewPeerAuthHandler(signing.NewSecp256k1Verifier(), hostAddr, rpcserver.PeerAuthConfig{
		Heartbeat: 50 * time.Millisecond,
		Allow: func(ctx context.Context, addr string) (bool, error) {
			_ = addr
			id := rpcserver.EscrowIDFromContext(ctx)
			h.mu.Lock()
			h.allows = append(h.allows, id)
			err := h.settled[id]
			h.mu.Unlock()
			if err != nil {
				return false, err
			}
			if id == transport.HostRPCEscrowID {
				return false, bridge.ErrEscrowNotFound
			}
			return true, nil
		},
	})
	mux := rpcserver.NewMux(h.auth, rpcserver.NewSessionHandler(lookup))
	h.handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		escrow, procedure, ok := cutSessionRPC(r.URL.Path)
		if !ok {
			http.NotFound(w, r)
			return
		}
		u := *r.URL
		u.Path = procedure
		ctx := r.Context()
		if strings.Contains(procedure, "PeerAuthService/Watch") {
			ctx = h.armWatch(ctx)
		}
		r2 := r.WithContext(rpcserver.WithEscrowID(ctx, escrow))
		r2.URL = &u
		mux.ServeHTTP(w, r2)
	})
	t.Cleanup(h.auth.Close)
	return h
}

func (h *routedPeerRPC) armWatch(parent context.Context) context.Context {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.watchCancel != nil {
		h.watchCancel()
	}
	ctx, cancel := context.WithCancel(parent)
	h.watchCancel = cancel
	return ctx
}

func (h *routedPeerRPC) killWatch() {
	h.mu.Lock()
	cancel := h.watchCancel
	h.mu.Unlock()
	if cancel != nil {
		cancel()
	}
}

func (h *routedPeerRPC) settle(id string, err error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.settled[id] = err
}

func (h *routedPeerRPC) attachDoors() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	out := append([]string(nil), h.allows...)
	return out
}

type doorChatCore struct{}

func (doorChatCore) ServeGetSignatures(uint64) (map[uint32][]byte, error) {
	return map[uint32][]byte{1: []byte("sig-99")}, nil
}

func (doorChatCore) AllowsSender(string) bool { return true }

func (doorChatCore) IsOwner(string) bool { return true }

func (doorChatCore) ServeInference(_ context.Context, call transport.InferenceCall) error {
	if call.Sink == nil {
		return nil
	}
	if _, err := call.Sink.Write([]byte(doorChatSSE)); err != nil {
		return err
	}
	call.Sink.Flush()
	return nil
}

type doorLookup struct {
	live string
	core rpcserver.SessionCore
}

func (l doorLookup) SessionServerExisting(id string) (rpcserver.SessionCore, error) {
	if id == l.live {
		return l.core, nil
	}
	return nil, bridge.ErrEscrowSettled
}

func (l doorLookup) SessionForParticipant(id, addr string) (rpcserver.SessionCore, error) {
	_ = addr
	return l.SessionServerExisting(id)
}

func (l doorLookup) SessionForOwner(id, addr string) (rpcserver.SessionCore, error) {
	_ = addr
	return l.SessionServerExisting(id)
}

func (l doorLookup) SessionForStartProof(id, addr string, _ func() ([]types.Diff, error), _ string) (rpcserver.SessionCore, error) {
	return l.SessionForParticipant(id, addr)
}

func newSharedDoorClients(t *testing.T, srv *httptest.Server, hostAddr string, peer signing.Signer, door, live string) (*transport.PeerConn, *transport.RPCClient, *transport.RPCClient) {
	t.Helper()
	return sharedDoorClients(t, sharedDoorConfig(srv.URL, hostAddr, peer, door), door, live)
}

func sharedDoorConfig(baseURL, hostAddr string, peer signing.Signer, door string) transport.PeerConnConfig {
	return transport.PeerConnConfig{
		BaseURL:      baseURL,
		RoutePrefix:  transport.DefaultRoutePrefix(),
		DoorEscrowID: door,
		HostAddress:  hostAddr,
		Signer:       peer,
		WatchStale:   time.Minute,
		BackoffMin:   20 * time.Millisecond,
		BackoffMax:   200 * time.Millisecond,
	}
}

func sharedDoorClients(t *testing.T, cfg transport.PeerConnConfig, door, live string) (*transport.PeerConn, *transport.RPCClient, *transport.RPCClient) {
	t.Helper()
	pc := transport.NewPeerConn(cfg)
	t.Cleanup(pc.Close)
	set := transport.ParseRPCEndpoints(transport.EndpointChat + "," + transport.EndpointSignatures)
	rpcDoor := transport.NewRPCClient(transport.NewHTTPClient(cfg.BaseURL, door, cfg.Signer), pc, set)
	rpcLive := transport.NewRPCClient(transport.NewHTTPClient(cfg.BaseURL, live, cfg.Signer), pc, set)
	return pc, rpcDoor, rpcLive
}

// Test flow:
// 1. Escrow 142, the newest door, is settled on the host and 99 is live.
// 2. The connection starts and tries both doors, never "_".
// 3. It gets a session through 99, and RPCs on 99 work.
func TestPeerConn_AttachRetriesLiveEscrowAfterSettledDoor(t *testing.T) {
	hostAddr := devtest.MustGenerateKey(t).Address()
	peer := devtest.MustGenerateKey(t)
	lookup := doorLookup{live: "99", core: doorChatCore{}}
	h := startRoutedPeerRPC(t, hostAddr, lookup)
	h.settle("142", bridge.ErrEscrowSettled)

	pc, _, rpc99 := newSharedDoorClients(t, h.srv, hostAddr, peer, "142", "99")
	pc.Start()
	waitPeerReady(t, pc)

	require.NotContains(t, h.attachDoors(), transport.HostRPCEscrowID, "first Attach must not use /sessions/_/rpc")
	require.Contains(t, h.attachDoors(), "142")
	require.Contains(t, h.attachDoors(), "99")

	got, err := rpc99.GetSignatures(context.Background(), 1)
	require.NoError(t, err)
	require.Equal(t, map[uint32][]byte{1: []byte("sig-99")}, got)

	var stream strings.Builder
	resp, err := rpc99.Send(context.Background(), host.HostRequest{
		Nonce: 1,
		Payload: &host.InferencePayload{
			Prompt:    []byte("x"),
			Model:     "llama",
			MaxTokens: 1,
			StartedAt: 1,
		},
	}, &stream, nil)
	require.NoError(t, err)
	require.NotNil(t, resp)
	require.Equal(t, uint64(1), resp.Nonce)
}

// Test flow:
// 1. The first session is attached through 142, the newest door.
// 2. 142 settles and the Watch stream is cut.
// 3. The connection gets a new token, and the last Attach is on 99.
func TestPeerConn_ReattachAfterWatchKillUsesLiveEscrow(t *testing.T) {
	hostAddr := devtest.MustGenerateKey(t).Address()
	peer := devtest.MustGenerateKey(t)
	lookup := doorLookup{live: "99", core: doorChatCore{}}
	h := startRoutedPeerRPC(t, hostAddr, lookup)

	pc, _, rpc99 := newSharedDoorClients(t, h.srv, hostAddr, peer, "142", "99")
	pc.Start()
	first := append([]byte(nil), waitPeerReady(t, pc)...)
	require.Equal(t, []string{"142"}, h.attachDoors(), "first handshake uses the newest door")

	h.settle("142", bridge.ErrEscrowSettled)
	h.killWatch()

	require.Eventually(t, func() bool {
		tok := pc.LiveToken()
		return pc.Ready() && len(tok) > 0 && string(tok) != string(first)
	}, 3*time.Second, 10*time.Millisecond)

	allows := h.attachDoors()
	require.NotContains(t, allows, transport.HostRPCEscrowID)
	require.Equal(t, "99", allows[len(allows)-1], "re-Attach after session loss must land on the live escrow")

	got, err := rpc99.GetSignatures(context.Background(), 1)
	require.NoError(t, err)
	require.Equal(t, map[uint32][]byte{1: []byte("sig-99")}, got)

	_, err = rpc99.Send(context.Background(), host.HostRequest{
		Nonce: 1,
		Payload: &host.InferencePayload{
			Prompt:    []byte("x"),
			Model:     "llama",
			MaxTokens: 1,
			StartedAt: 1,
		},
	}, io.Discard, nil)
	require.NoError(t, err)
}

func stealSessionOnDoor(t *testing.T, httpClient connect.HTTPClient, baseURL, hostAddr, door string, signer signing.Signer) {
	t.Helper()
	base := baseURL + transport.DefaultRoutePrefix() + "/sessions/" + door + "/rpc"
	client := rpcpbconnect.NewPeerAuthServiceClient(httpClient, base)
	nonce := []byte("stolen-door-attach-nonce-01")
	ts := time.Now().Unix()
	sig, err := transport.SignAttach(signer, hostAddr, ts, signer.Address(), nonce, transport.AttachProtocolVersion, nil)
	require.NoError(t, err)
	_, err = client.Attach(context.Background(), connect.NewRequest(&rpcpb.AttachRequest{
		PeerAddress:     signer.Address(),
		AttachNonce:     nonce,
		ProtocolVersion: transport.AttachProtocolVersion,
		HostAddress:     hostAddr,
		Timestamp:       ts,
		Signature:       sig,
	}))
	require.NoError(t, err)
}

// Test flow:
// 1. The session is attached through 142, then 142 settles.
// 2. The same peer attaches separately through 99.
// 3. The connection keeps its token, sends no Attach of its own, and RPCs on 99 work.
func TestPeerConn_ReattachWhileLiveSessionRechecksSettledDoor(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const baseURL = "http://peer.test"
		transport.BubblePeerReleaseChannelForTest(t)
		hostAddr := devtest.MustGenerateKey(t).Address()
		peer := devtest.MustGenerateKey(t)
		lookup := doorLookup{live: "99", core: doorChatCore{}}
		h := newRoutedPeerRPC(t, hostAddr, lookup)
		cfg := sharedDoorConfig(baseURL, hostAddr, peer, "142")
		t.Cleanup(cfg.ServeInMemoryForTest(h.handler))

		pc, _, rpc99 := sharedDoorClients(t, cfg, "142", "99")
		pc.Start()
		synctest.Wait()
		require.True(t, pc.Ready())
		first := append([]byte(nil), pc.LiveToken()...)
		require.Equal(t, []string{"142"}, h.attachDoors())

		h.settle("142", bridge.ErrEscrowSettled)
		stealSessionOnDoor(t, handlerClient{h.handler}, baseURL, hostAddr, "99", peer)

		time.Sleep(400 * time.Millisecond)
		synctest.Wait()
		require.True(t, pc.Ready())
		require.Equal(t, string(first), string(pc.LiveToken()), "another Attach must not drop the live token")

		allows := h.attachDoors()
		require.Equal(t, []string{"142", "99"}, allows,
			"the live process must not re-Attach when its door settles")

		got, err := rpc99.GetSignatures(context.Background(), 1)
		require.NoError(t, err)
		require.Equal(t, map[uint32][]byte{1: []byte("sig-99")}, got)
	})
}

type handlerClient struct{ handler http.Handler }

func (c handlerClient) Do(r *http.Request) (*http.Response, error) {
	rec := httptest.NewRecorder()
	c.handler.ServeHTTP(rec, r)
	return rec.Result(), nil
}

// Test flow:
// 1. The session is attached through 142, and the client of 99 calls WaitReady.
// 2. 142 settles and the Watch stream is cut.
// 3. The next Attach goes to 99, and 142 is not tried again.
func TestPeerConn_WaitReadyOwnEscrowIsNextDoor(t *testing.T) {
	hostAddr := devtest.MustGenerateKey(t).Address()
	peer := devtest.MustGenerateKey(t)
	lookup := doorLookup{live: "99", core: doorChatCore{}}
	h := startRoutedPeerRPC(t, hostAddr, lookup)

	pc, _, rpc99 := newSharedDoorClients(t, h.srv, hostAddr, peer, "142", "99")
	pc.Start()
	first := append([]byte(nil), waitPeerReady(t, pc)...)
	require.Equal(t, []string{"142"}, h.attachDoors())
	require.NoError(t, rpc99.WaitReady(context.Background()))

	h.settle("142", bridge.ErrEscrowSettled)
	h.killWatch()

	require.Eventually(t, func() bool {
		tok := pc.LiveToken()
		return pc.Ready() && len(tok) > 0 && string(tok) != string(first)
	}, 3*time.Second, 10*time.Millisecond)

	allows := h.attachDoors()
	require.GreaterOrEqual(t, len(allows), 2)
	require.Equal(t, "99", allows[1], "WaitReady on 99 must Attach 99 first after token loss")
	require.NotContains(t, allows[1:], "142")
}

func TestPeerConn_WaitReadyFailsWhenEveryDoorSettled(t *testing.T) {
	hostAddr := devtest.MustGenerateKey(t).Address()
	peer := devtest.MustGenerateKey(t)
	lookup := doorLookup{live: "99", core: doorChatCore{}}
	h := startRoutedPeerRPC(t, hostAddr, lookup)

	pc, _, rpc99 := newSharedDoorClients(t, h.srv, hostAddr, peer, "42", "99")
	pc.Start()
	waitPeerReady(t, pc)

	h.settle("42", bridge.ErrEscrowSettled)
	h.settle("99", bridge.ErrEscrowNotFound)
	h.killWatch()

	require.Eventually(t, func() bool {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
		defer cancel()
		err := rpc99.WaitReady(ctx)
		return err != nil && strings.Contains(err.Error(), "no attach door")
	}, 3*time.Second, 20*time.Millisecond)

	start := time.Now()
	err := rpc99.WaitReady(context.Background())
	require.ErrorIs(t, err, transport.ErrPeerNotReady)
	require.Contains(t, err.Error(), "no attach door")
	require.Less(t, time.Since(start), 300*time.Millisecond, "exhausted doors must not park on Attach backoff")

	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	_, err = rpc99.Send(ctx, host.HostRequest{
		Nonce: 1,
		Payload: &host.InferencePayload{
			Prompt:    []byte("x"),
			Model:     "llama",
			MaxTokens: 1,
			StartedAt: 1,
		},
	}, io.Discard, nil)
	require.ErrorIs(t, err, transport.ErrPeerNotReady)
}
