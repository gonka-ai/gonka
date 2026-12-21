//go:build devshard_test

package transport_test

import (
	"context"
	"net/http"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	"devshard/host"
	devtest "devshard/internal/testutil"
	"devshard/signing"
	"devshard/transport"
	"devshard/transport/rpcpb/rpcpbconnect"
	"devshard/transport/rpcserver"
	"devshard/types"
)

func newUsageChallengeClient(t *testing.T, address string, signer signing.Signer, lookup rpcserver.SessionLookup, config transport.ClientConfig, wire *wireObserver) (*transport.RPCClient, *rpcserver.PeerAuthHandler) {
	t.Helper()
	const baseURL, escrowID = "http://challenge.test", "escrow-1"
	now := time.Now()
	auth := rpcserver.NewPeerAuthHandler(signing.NewSecp256k1Verifier(), address, rpcserver.PeerAuthConfig{Now: func() time.Time { return now }})
	t.Cleanup(auth.Close)
	mux := rpcserver.NewMux(auth, rpcserver.NewSessionHandler(lookup))
	handler := http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		counted := &countingBody{ReadCloser: request.Body}
		request.Body = counted
		mux.ServeHTTP(writer, request.WithContext(rpcserver.WithEscrowID(request.Context(), escrowID)))
		if wire != nil {
			wire.record(request.URL.Path, request.Header, writer.Header(), counted.n)
		}
	})
	connection, err := transport.NewAttachedPeerForTest(transport.PeerConnConfig{
		BaseURL: baseURL, HostAddress: address, Signer: signer, DirectMux: true, DoorEscrowID: escrowID,
	}, devtest.HandlerRoundTripper{Handler: handler})
	require.NoError(t, err)
	t.Cleanup(connection.Close)
	client := transport.NewRPCClient(transport.NewHTTPClient(baseURL, escrowID, signer, config), connection, transport.ParseRPCEndpoints(transport.EndpointVerifyUsageChallenge))
	t.Cleanup(client.Close)
	return client, auth
}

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

// Test flow:
//  1. Send a large signed verification request.
//  2. Check the complete request reaches the handler.
func TestRPCClient_VerifyUsageChallengeLargeSignedRequest(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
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
		rpc, auth := newUsageChallengeClient(t, host, peer, lookup, transport.DefaultClientConfig(), wire)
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
		require.Greater(t, wire.requestBytes(procedure), previousWireBytes)
		require.Equal(t, "gzip", wire.requestEncoding(procedure))
		require.Less(t, wire.requestBytes(procedure), transport.DefaultRPCReadMaxBytes, "the inflated size must trigger the limit")
		snapshot := auth.Traffic().Snapshot(now.Add(time.Minute))
		require.Contains(t, snapshot.Host.Endpoints, transport.RPCStatsEndpoint{
			Endpoint: "VerifyUsageChallenge", Zone: transport.RPCZoneShared, Requests: 2,
		})
	})
}

// Test flow:
//  1. Return a failure from the verification handler.
//  2. Verify one RPC attempt occurs.
func TestRPCClient_VerifyUsageChallengeDoesNotRetry(t *testing.T) {
	for _, testCase := range []struct {
		err  error
		code connect.Code
	}{
		{host.ErrUsageChallengeCatchUp, connect.CodeUnavailable},
		{host.ErrAnswerBusy, connect.CodeResourceExhausted},
	} {
		t.Run(testCase.code.String(), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var calls atomic.Int32
				lookup := usageChallengeClientLookup{core: usageChallengeClientCore{
					serve: func(context.Context, uint64, []types.Diff, []*types.UsageChallengeRPCFailure) (*types.UsageChallengeVote, error) {
						calls.Add(1)
						return nil, testCase.err
					},
				}}
				rpc, _ := newUsageChallengeClient(t, devtest.MustGenerateKey(t).Address(), devtest.MustGenerateKey(t), lookup, transport.DefaultClientConfig(), nil)
				_, err := rpc.VerifyUsageChallenge(context.Background(), 7, nil, nil)
				require.Equal(t, testCase.code, connect.CodeOf(err), "%v", err)
				require.EqualValues(t, 1, calls.Load())
			})
		})
	}
}

// Test flow:
//  1. Hold the RPC past its deadline.
//  2. Check cancellation and the client error.
func TestRPCClient_VerifyUsageChallengeHonorsDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		config := transport.DefaultClientConfig()
		const defaultTimeout, shortTimeout = 3 * time.Minute, 100 * time.Millisecond
		require.Equal(t, defaultTimeout, config.VerifyTimeout)
		config.VerifyTimeout = shortTimeout
		entered := make(chan struct{})
		exited := make(chan struct{})
		lookup := usageChallengeClientLookup{core: usageChallengeClientCore{
			serve: func(ctx context.Context, _ uint64, _ []types.Diff, _ []*types.UsageChallengeRPCFailure) (*types.UsageChallengeVote, error) {
				close(entered)
				<-ctx.Done()
				close(exited)
				return nil, ctx.Err()
			},
		}}
		rpc, _ := newUsageChallengeClient(t, devtest.MustGenerateKey(t).Address(), devtest.MustGenerateKey(t), lookup, config, nil)
		start := time.Now()
		var vote *types.UsageChallengeVote
		var err error
		done := make(chan struct{})
		go func() {
			defer close(done)
			vote, err = rpc.VerifyUsageChallenge(context.Background(), 7, nil, nil)
		}()
		select {
		case <-entered:
		case <-done:
			t.Fatalf("VerifyUsageChallenge() = %v, want handler entry", err)
		}
		synctest.Wait()
		select {
		case <-done:
			t.Fatal("VerifyUsageChallenge returned before its deadline")
		default:
		}
		<-done
		require.Equal(t, connect.CodeDeadlineExceeded, connect.CodeOf(err), "%v", err)
		require.Nil(t, vote)
		<-exited
		require.Equal(t, shortTimeout, time.Since(start))
	})
}

// Test flow:
//  1. Issue a request with an unset, negative or excessive verification timeout.
//  2. Wait for the handler's cancellation and compare elapsed virtual time to the client ceiling.
func TestRPCClient_VerifyUsageChallengeCapsTimeout(t *testing.T) {
	const (
		inference = 7
		ceiling   = 3 * time.Minute
		unset     = time.Duration(0)
	)
	for _, timeout := range []time.Duration{unset, -time.Second, ceiling + time.Second} {
		t.Run(timeout.String(), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				config := transport.DefaultClientConfig()
				config.VerifyTimeout = timeout
				var entered atomic.Bool
				lookup := usageChallengeClientLookup{core: usageChallengeClientCore{
					serve: func(ctx context.Context, _ uint64, _ []types.Diff, _ []*types.UsageChallengeRPCFailure) (*types.UsageChallengeVote, error) {
						entered.Store(true)
						<-ctx.Done()
						return nil, ctx.Err()
					},
				}}
				rpc, _ := newUsageChallengeClient(t, devtest.MustGenerateKey(t).Address(), devtest.MustGenerateKey(t), lookup, config, nil)
				start := time.Now()
				vote, err := rpc.VerifyUsageChallenge(t.Context(), inference, nil, nil)
				require.True(t, entered.Load())
				require.Equal(t, connect.CodeDeadlineExceeded, connect.CodeOf(err))
				require.Nil(t, vote)
				require.Equal(t, ceiling, time.Since(start))
			})
		})
	}
}
