//go:build devshard_test

package transport_test

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	"devshard/host"
	devtest "devshard/internal/testutil"
	"devshard/transport"
	"devshard/transport/rpcpb/rpcpbconnect"
	"devshard/transport/rpcserver"
	"devshard/types"
)

type usageChallengeClientCore struct {
	queryCore
	serve func(context.Context, uint64, []types.Diff, []*types.UsageChallengeRPCFailure) (*types.UsageChallengeVote, error)
}

func (c usageChallengeClientCore) IsOwner(string) bool { return true }

func (c usageChallengeClientCore) ServeVerifyUsageChallenge(ctx context.Context, id uint64, diffs []types.Diff, failures []*types.UsageChallengeRPCFailure) (*types.UsageChallengeVote, error) {
	return c.serve(ctx, id, diffs, failures)
}

type usageChallengeClientLookup struct {
	queryLookup
	core usageChallengeClientCore
}

func (l usageChallengeClientLookup) SessionForStartProof(string, string, func() ([]types.Diff, error), string) (rpcserver.SessionCore, error) {
	return l.core, nil
}

func TestRPCClient_VerifyUsageChallengeLargeSignedRequest(t *testing.T) {
	id := uint64(7)
	failures := []*types.UsageChallengeRPCFailure{
		{Address: "previous", Code: types.UsageChallengeRPCCode_USAGE_CHALLENGE_RPC_CODE_INVALID_ARGUMENT, FloorAsOfNonce: 8, FloorTimeMs: 2000},
		{Address: "next", Code: types.UsageChallengeRPCCode_USAGE_CHALLENGE_RPC_CODE_UNIMPLEMENTED, FloorAsOfNonce: 9, FloorTimeMs: 2500},
	}
	vote := &types.UsageChallengeVote{VoterSlot: 2, Method: types.UsageChallengeMethod_USAGE_CHALLENGE_METHOD_CPU, Signature: []byte{1, 2, 3}}
	type call struct {
		id       uint64
		diffs    []types.Diff
		failures []*types.UsageChallengeRPCFailure
	}
	gotCalls := make(chan call, 2)
	lookup := usageChallengeClientLookup{core: usageChallengeClientCore{
		serve: func(_ context.Context, id uint64, diffs []types.Diff, failures []*types.UsageChallengeRPCFailure) (*types.UsageChallengeVote, error) {
			gotCalls <- call{id, diffs, failures}
			return vote, nil
		},
	}}
	host := devtest.MustGenerateKey(t).Address()
	peer := devtest.MustGenerateKey(t)
	wire := newWireObserver()
	now := time.Now()
	server, auth := startPeerRPCServerObserved(t, host, rpcserver.PeerAuthConfig{Now: func() time.Time { return now }}, lookup, wire)
	pc := newTestPeerConn(t, server, host, peer, transport.PeerConnConfig{})
	pc.Start()
	waitPeerReady(t, pc)
	rpc := transport.NewRPCClient(transport.NewHTTPClient(server.URL, "escrow-1", peer), pc, transport.ParseRPCEndpoints(transport.EndpointVerifyUsageChallenge))
	t.Cleanup(rpc.Close)
	diff := types.Diff{Nonce: id, Txs: largeHeartbeat(transport.DefaultRPCReadMaxBytes + 1)}
	out, err := rpc.VerifyUsageChallenge(context.Background(), id, []types.Diff{diff}, failures)
	require.NoError(t, err)
	require.True(t, proto.Equal(vote, out))
	require.Len(t, gotCalls, 1)
	got := <-gotCalls
	require.Equal(t, id, got.id)
	require.Len(t, got.diffs, 1)
	require.Equal(t, diff.Nonce, got.diffs[0].Nonce)
	require.Len(t, got.diffs[0].Txs, 1)
	require.True(t, proto.Equal(diff.Txs[0], got.diffs[0].Txs[0]))
	require.Len(t, got.failures, len(failures))
	for i := range failures {
		require.True(t, proto.Equal(failures[i], got.failures[i]))
	}

	procedure := rpcpbconnect.SessionServiceVerifyUsageChallengeProcedure
	require.Equal(t, "gzip", wire.requestEncoding(procedure))
	previousWireBytes := wire.requestBytes(procedure)
	diff.Txs = largeHeartbeat(transport.DefaultRPCLargeReadMaxBytes + 1)
	_, err = rpc.VerifyUsageChallenge(context.Background(), id, []types.Diff{diff}, nil)
	require.Equal(t, connect.CodeResourceExhausted, connect.CodeOf(err), "%v", err)
	require.Empty(t, gotCalls, "the inflated oversize request must not reach the core")
	require.Eventually(t, func() bool {
		return wire.requestBytes(procedure) > previousWireBytes
	}, time.Second, time.Millisecond)
	require.Equal(t, "gzip", wire.requestEncoding(procedure))
	require.Less(t, wire.requestBytes(procedure), transport.DefaultRPCReadMaxBytes, "the inflated size must trigger the limit")
	snapshot := auth.Traffic().Snapshot(now.Add(time.Minute))
	require.Contains(t, snapshot.Host.Endpoints, transport.RPCStatsEndpoint{
		Endpoint: "VerifyUsageChallenge", Zone: transport.RPCZoneShared, Requests: 2,
	})
}

func TestRPCClient_VerifyUsageChallengeDoesNotRetry(t *testing.T) {
	for _, tt := range []struct {
		err  error
		code connect.Code
	}{
		{host.ErrUsageChallengeCatchUp, connect.CodeUnavailable},
		{host.ErrAnswerBusy, connect.CodeResourceExhausted},
	} {
		t.Run(tt.code.String(), func(t *testing.T) {
			var calls atomic.Int32
			lookup := usageChallengeClientLookup{core: usageChallengeClientCore{
				serve: func(context.Context, uint64, []types.Diff, []*types.UsageChallengeRPCFailure) (*types.UsageChallengeVote, error) {
					calls.Add(1)
					return nil, tt.err
				},
			}}
			rpc := newLargeRPCClient(t, lookup, transport.EndpointVerifyUsageChallenge, transport.DefaultClientConfig())
			_, err := rpc.VerifyUsageChallenge(context.Background(), 7, nil, nil)
			require.Equal(t, tt.code, connect.CodeOf(err), "%v", err)
			require.EqualValues(t, 1, calls.Load())
		})
	}
}

func TestRPCClient_VerifyUsageChallengeHonorsDeadline(t *testing.T) {
	cfg := transport.DefaultClientConfig()
	require.Equal(t, 3*time.Minute, cfg.VerifyTimeout)
	cfg.VerifyTimeout = 100 * time.Millisecond
	exited := make(chan struct{})
	lookup := usageChallengeClientLookup{core: usageChallengeClientCore{
		serve: func(ctx context.Context, _ uint64, _ []types.Diff, _ []*types.UsageChallengeRPCFailure) (*types.UsageChallengeVote, error) {
			<-ctx.Done()
			close(exited)
			return nil, ctx.Err()
		},
	}}
	rpc := newLargeRPCClient(t, lookup, transport.EndpointVerifyUsageChallenge, cfg)
	vote, err := rpc.VerifyUsageChallenge(context.Background(), 7, nil, nil)
	require.Equal(t, connect.CodeDeadlineExceeded, connect.CodeOf(err), "%v", err)
	require.Nil(t, vote)
	select {
	case <-exited:
	case <-time.After(time.Second):
		t.Fatal("server did not stop when the RPC deadline elapsed")
	}
}
