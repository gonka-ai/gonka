package transport_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/require"

	"devshard"
	"devshard/host"
	"devshard/internal/statetest"
	devtest "devshard/internal/testutil"
	"devshard/signing"
	"devshard/storage"
	"devshard/stub"
	"devshard/transport"
	"devshard/transport/rpcpb"
	"devshard/transport/rpcpb/rpcpbconnect"
	"devshard/transport/rpcserver"
	"devshard/types"
)

type ownerServerLookup struct {
	retryRPCLookup
	t       *testing.T
	foreign bool
}

func (l ownerServerLookup) SessionForOwner(_, addr string) (rpcserver.SessionCore, error) {
	if l.foreign {
		addr = devtest.MustGenerateKey(l.t).Address()
	}
	srv, _ := newOnDemandServer(l.t, addr)
	return srv, nil
}

func newOnDemandServer(t *testing.T, owner string, opts ...host.HostOption) (*transport.Server, *host.Host) {
	t.Helper()
	signer := devtest.MustGenerateKey(t)
	group := devtest.MakeGroup([]*signing.Secp256k1Signer{signer})
	sm := statetest.MustStateMachine(t, "escrow-1", devtest.DefaultConfig(1), group, 100_000, owner, signing.NewSecp256k1Verifier())
	h, err := host.NewHost(sm, signer, stub.NewInferenceEngine(), "escrow-1", group, nil, opts...)
	require.NoError(t, err)
	srv, err := transport.NewServer(h, storage.NewMemory(), signing.NewSecp256k1Verifier(), owner)
	require.NoError(t, err)
	return srv, h
}

// Test flow:
//  1. Call a real host server through the Connect client as the escrow owner and expect the host's own answer.
//  2. Call a host whose escrow belongs to somebody else and expect a refusal that is not "unknown call".
func TestRPCClientRequestValidation_RealServer(t *testing.T) {
	rpc := newLargeRPCClient(t, ownerServerLookup{t: t}, transport.EndpointState, transport.DefaultClientConfig())
	t.Cleanup(rpc.Close)
	answer, err := rpc.RequestValidation(context.Background(), 1, nil)
	require.NoError(t, err)
	require.Equal(t, host.OnDemandAnswerNotFinished, answer)

	foreign := newLargeRPCClient(t, ownerServerLookup{t: t, foreign: true}, transport.EndpointState, transport.DefaultClientConfig())
	t.Cleanup(foreign.Close)
	_, err = foreign.RequestValidation(context.Background(), 1, nil)
	require.Equal(t, connect.CodePermissionDenied, connect.CodeOf(err))
	require.NotErrorIs(t, err, transport.ErrRequestValidationUnsupported)
}

// Test flow:
//  1. Serve a host that does not know the procedure, as a build before this call does.
//  2. Expect the client to return ErrRequestValidationUnsupported and no answer.
func TestRPCClientRequestValidation_UnknownCall(t *testing.T) {
	hostAddr := devtest.MustGenerateKey(t).Address()
	peer := devtest.MustGenerateKey(t)
	auth := rpcserver.NewPeerAuthHandler(signing.NewSecp256k1Verifier(), hostAddr, rpcserver.PeerAuthConfig{})
	t.Cleanup(auth.Close)
	mux := rpcserver.NewMux(auth, rpcserver.NewSessionHandler(ownerServerLookup{t: t}))
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == rpcpbconnect.SessionServiceRequestValidationProcedure {
			r.URL.Path += "Unknown"
		}
		mux.ServeHTTP(w, r.WithContext(rpcserver.WithEscrowID(r.Context(), "escrow-1")))
	}))
	t.Cleanup(srv.Close)
	pc := newTestPeerConn(t, srv, hostAddr, peer, transport.PeerConnConfig{})
	pc.Start()
	waitPeerReady(t, pc)
	rpc := transport.NewRPCClient(transport.NewHTTPClient(srv.URL, "escrow-1", peer), pc, transport.AllRPCEndpoints())
	t.Cleanup(rpc.Close)

	answer, err := rpc.RequestValidation(context.Background(), 1, nil)
	require.ErrorIs(t, err, transport.ErrRequestValidationUnsupported)
	require.Equal(t, host.OnDemandAnswerUnspecified, answer)
}

// Test flow:
//  1. Send catch-up diffs to a host that takes requests and expect it to apply them before it answers.
//  2. Send the same to a host with requests disabled and expect "unavailable" and no applied diff.
func TestServeRequestValidation_CatchUp(t *testing.T) {
	user := devtest.MustGenerateKey(t)
	diffs := []types.Diff{devtest.SignDiff(t, user, "escrow-1", 1, []*types.DevshardTx{devtest.StartTx(1)})}

	srv, h := newOnDemandServer(t, user.Address())
	require.Equal(t, host.OnDemandAnswerNotFinished, srv.ServeRequestValidation(1, diffs))
	require.EqualValues(t, 1, h.LatestNonce())

	srv, h = newOnDemandServer(t, user.Address(), host.WithAvailabilityProvider(devshard.NewAvailabilityTracker(false, 100, 7)))
	require.Equal(t, host.OnDemandAnswerUnavailable, srv.ServeRequestValidation(1, diffs))
	require.Zero(t, h.LatestNonce())
}

// Test flow:
//  1. Walk every value of the wire enum.
//  2. Expect the host constant with the same number to carry the same name.
func TestOnDemandAnswerMatchesTheWire(t *testing.T) {
	for value, name := range rpcpb.OnDemandAnswer_name {
		require.Equal(t, strings.ToLower(strings.TrimPrefix(name, "ON_DEMAND_ANSWER_")), host.OnDemandAnswer(value).String())
	}
}
