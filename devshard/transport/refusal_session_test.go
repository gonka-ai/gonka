//go:build devshard_test

package transport_test

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"devshard/bridge"
	"devshard/host"
	devtest "devshard/internal/testutil"
	"devshard/transport"
	"devshard/types"
)

// lockedOutExecutor is an executor that has refused this verifier's only door as not found, so the connection has no session and no usable door.
func lockedOutExecutor(t *testing.T) (h *routedPeerRPC, rpc *transport.RPCClient, stateHits, challengeHits *atomic.Int32) {
	t.Helper()
	hostAddr := devtest.MustGenerateKey(t).Address()
	peer := devtest.MustGenerateKey(t)
	stateHits, challengeHits = new(atomic.Int32), new(atomic.Int32)
	h = startRoutedPeerRPC(t, hostAddr, retryRPCLookup{core: retryRPCCore{stateHits: stateHits, challengeHits: challengeHits}})
	h.settle("99", bridge.ErrEscrowNotFound)
	pc := transport.NewPeerConn(transport.PeerConnConfig{
		BaseURL: h.srv.URL, RoutePrefix: transport.DefaultRoutePrefix(), DoorEscrowID: "99",
		HostAddress: hostAddr, Signer: peer, WatchStale: time.Minute,
	})
	t.Cleanup(pc.Close)
	rpc = transport.NewRPCClient(transport.NewHTTPClient(h.srv.URL, "99", peer), pc,
		transport.ParseRPCEndpoints(transport.EndpointState+","+transport.EndpointChallengeReceipt))
	pc.Start()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	require.ErrorContains(t, rpc.WaitReady(ctx), "no attach door")
	return h, rpc, stateHits, challengeHits
}

// Test flow:
// 1. The executor refused the verifier's only door while its chain node lagged, and has caught up since.
// 2. The verifier votes on a refused timeout before the door's reopening is due.
// 3. The executor is asked for its tip and challenged before the vote.
func TestServeVerifyTimeout_LockedOutVerifierContactsTheExecutor(t *testing.T) {
	h, rpc, stateHits, challengeHits := lockedOutExecutor(t)
	h.settle("99", nil)
	srv, _ := newRefusalJournalServerClock(t, 1, false)
	srv.SetPeerClients(map[int]transport.HostPeerClient{1: rpc})

	_, err := srv.ServeVerifyTimeout(context.Background(), refusalPayloadRequest())
	require.NoError(t, err)
	require.NotZero(t, stateHits.Load(), "voted without reading the executor's tip")
	require.NotZero(t, challengeHits.Load(), "voted without challenging the executor")
}

// Test flow:
// 1. The same locked-out verifier sends the bare challenge of an execution timeout.
// 2. It reaches the executor.
func TestRPCClient_ChallengeReceiptReopensARefusedDoor(t *testing.T) {
	h, rpc, _, challengeHits := lockedOutExecutor(t)
	h.settle("99", nil)

	_, _, err := rpc.ChallengeReceipt(context.Background(), 1, nil, nil)
	require.NoError(t, err)
	require.EqualValues(t, 1, challengeHits.Load())
}

// Test flow:
// 1. The executor keeps refusing the verifier's only door.
// 2. The verifier votes on a refused timeout.
// 3. The door is tried once more and the timeout is accepted, so refusing Attach does not spare an executor the miss.
func TestServeVerifyTimeout_ExecutorRefusingAttachIsUnreachable(t *testing.T) {
	h, rpc, _, _ := lockedOutExecutor(t)
	srv, _ := newRefusalJournalServerClock(t, 1, false)
	srv.SetPeerClients(map[int]transport.HostPeerClient{1: rpc})

	resp, err := srv.ServeVerifyTimeout(context.Background(), refusalPayloadRequest())
	require.NoError(t, err)
	require.True(t, resp.Accept)
	require.Equal(t, []string{"99", "99"}, h.attachDoors())
}

// Test flow:
// 1. The verifier has no session, and the caller of the challenge has already gone.
// 2. The error is the caller's cancellation, not a missing session, which would count as an absent executor.
func TestRPCClient_CancelledVoteIsNotAMissingSession(t *testing.T) {
	_, rpc, _, _ := lockedOutExecutor(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	_, _, err := rpc.SessionHead(ctx)
	require.ErrorIs(t, err, context.Canceled)
	require.NotErrorIs(t, err, transport.ErrPeerNotReady)
}

// Test flow:
// 1. The same locked-out verifier sends a challenge that carries a page of diffs, with the payload and as catch-up.
// 2. Each send waits for a session, on the refused door too, and reaches the executor.
func TestRPCClient_ChallengePagesReopenARefusedDoor(t *testing.T) {
	page := []types.DiffWire{{Nonce: 1}}
	for name, send := range map[string]func(*transport.RPCClient) error{
		"with the payload": func(rpc *transport.RPCClient) error {
			_, _, err := rpc.ChallengeReceiptWires(context.Background(), 1, nil, page, nil)
			return err
		},
		"catch-up": func(rpc *transport.RPCClient) error {
			call, err := rpc.PrepareChallengeCatchUp(1, page, nil, "")
			if err != nil {
				return err
			}
			return call(context.Background())
		},
	} {
		t.Run(name, func(t *testing.T) {
			h, rpc, _, challengeHits := lockedOutExecutor(t)
			h.settle("99", nil)

			require.NoError(t, send(rpc))
			require.EqualValues(t, 1, challengeHits.Load())
		})
	}
}

// Test flow:
// 1. The verifier's process releases its peers, or closes this one connection, before a vote on a refused timeout.
// 2. The vote fails with the release error, not a missing session, so no timeout is signed against the executor.
func TestServeVerifyTimeout_ReleasedPeerIsNotAnAbsentExecutor(t *testing.T) {
	for name, release := range map[string]func(*testing.T, *transport.RPCClient){
		"process retiring": func(t *testing.T, _ *transport.RPCClient) {
			t.Cleanup(transport.ResetOutboundPeerReleaseForTest)
			transport.ReleaseOutboundPeerConns()
		},
		"connection closed": func(_ *testing.T, rpc *transport.RPCClient) { rpc.Close() },
	} {
		t.Run(name, func(t *testing.T) {
			_, rpc, _, _ := lockedOutExecutor(t)
			srv, _ := newRefusalJournalServerClock(t, 1, false)
			srv.SetPeerClients(map[int]transport.HostPeerClient{1: rpc})
			release(t, rpc)

			_, err := srv.ServeVerifyTimeout(context.Background(), refusalPayloadRequest())
			require.ErrorIs(t, err, host.ErrPeerReleased)
			_, _, err = rpc.ChallengeReceipt(context.Background(), 1, nil, nil)
			require.ErrorIs(t, err, host.ErrPeerReleased)
			require.NotErrorIs(t, err, transport.ErrPeerNotReady)
		})
	}
}

// Test flow:
// 1. The verifier's process releases its peers while the executor is answering the tip read, and the read fails.
// 2. The failure is reported as the release, so it is not counted against the executor.
func TestRPCClient_ReleaseDuringACallIsNotTheExecutorsFailure(t *testing.T) {
	t.Cleanup(transport.ResetOutboundPeerReleaseForTest)
	hostAddr, peer := devtest.MustGenerateKey(t).Address(), devtest.MustGenerateKey(t)
	core := retryRPCCore{onState: func() error {
		transport.ReleaseOutboundPeerConns()
		return errors.New("cut off")
	}}
	h := startRoutedPeerRPC(t, hostAddr, retryRPCLookup{core: core})
	pc := transport.NewPeerConn(transport.PeerConnConfig{
		BaseURL: h.srv.URL, RoutePrefix: transport.DefaultRoutePrefix(), DoorEscrowID: "99",
		HostAddress: hostAddr, Signer: peer, WatchStale: time.Minute,
	})
	t.Cleanup(pc.Close)
	rpc := transport.NewRPCClient(transport.NewHTTPClient(h.srv.URL, "99", peer), pc, transport.ParseRPCEndpoints(transport.EndpointState))
	pc.Start()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	require.NoError(t, rpc.WaitReady(ctx))

	_, _, err := rpc.SessionHead(ctx)
	require.ErrorIs(t, err, host.ErrPeerReleased)
}
