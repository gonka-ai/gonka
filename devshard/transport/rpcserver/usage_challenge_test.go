package rpcserver

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	"devshard"
	"devshard/host"
	"devshard/internal/testutil"
	"devshard/storage"
	"devshard/transport"
	"devshard/transport/rpcpb"
	"devshard/transport/rpcpb/rpcpbconnect"
	"devshard/types"
)

func usageChallengeSession(t *testing.T, config PeerAuthConfig, lookup SessionLookup) sessionEnv {
	t.Helper()
	const baseURL = "http://session.test"
	auth := newTestAuth(config)
	t.Cleanup(auth.Close)
	handler := withTestEscrow(NewMux(auth, NewSessionHandler(lookup)))
	client := &http.Client{Transport: testutil.HandlerRoundTripper{Handler: handler}}
	signer := testutil.MustGenerateKey(t)
	attached := attachAt(t, rpcpbconnect.NewPeerAuthServiceClient(client, baseURL), signer, []byte("usage-challenge-attach"), attachNowUnix(config))
	return sessionEnv{
		session: rpcpbconnect.NewSessionServiceClient(client, baseURL),
		token:   attached.SessionToken,
		signer:  signer,
	}
}

type usageChallengeStub struct {
	stubCore
	err error
}

func (s usageChallengeStub) ServeVerifyUsageChallenge(context.Context, uint64, []types.Diff, []*types.UsageChallengeRPCFailure) (*types.UsageChallengeVote, error) {
	return nil, s.err
}

// Test flow:
//  1. Return application failures from verification.
//  2. Compare the resulting RPC codes.
func TestVerifyUsageChallenge_ApplicationCodes(t *testing.T) {
	for _, testCase := range []struct {
		name string
		err  error
		code connect.Code
	}{
		{"missing inference", fmt.Errorf("%w: %w", host.ErrUsageChallengeNotAdmitted, types.ErrInferenceNotFound), connect.CodeNotFound},
		{"not admitted", host.ErrUsageChallengeNotAdmitted, connect.CodeFailedPrecondition},
		{"invalid failures", host.ErrUsageChallengeInvalidFailures, connect.CodeInvalidArgument},
		{"catch-up", host.ErrUsageChallengeCatchUp, connect.CodeUnavailable},
		{"capacity", host.ErrAnswerBusy, connect.CodeResourceExhausted},
		{"disabled", devshard.ErrRequestsDisabled, connect.CodeUnavailable},
		{"deadline", context.DeadlineExceeded, connect.CodeDeadlineExceeded},
		{"canceled", context.Canceled, connect.CodeCanceled},
		{"unexpected failure", errors.New("signing failed"), connect.CodeInternal},
		{"missing vote", nil, connect.CodeInternal},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			lookup := stubLookup{core: usageChallengeStub{stubCore: stubCore{owner: true}, err: testCase.err}}
			env := usageChallengeSession(t, PeerAuthConfig{}, lookup)
			_, err := env.session.VerifyUsageChallenge(context.Background(), withSession(connect.NewRequest(
				env.signedEnvelope(t, testEscrowID, &rpcpb.VerifyUsageChallengeRequest{InferenceId: 7})), env.token))
			require.Equal(t, testCase.code, connect.CodeOf(err), "%v", err)
			if errors.Is(testCase.err, devshard.ErrRequestsDisabled) {
				var rpcErr *connect.Error
				require.ErrorAs(t, err, &rpcErr)
				require.Equal(t, transport.DevshardErrorRequestsDisabled, rpcErr.Meta().Get(transport.HeaderDevshardError))
			}
		})
	}
}

// Test flow:
//  1. Submit verification requests with different caller identities.
//  2. Check authorization before the host handles the request.
func TestVerifyUsageChallenge_Authorization(t *testing.T) {
	for _, testCase := range []struct {
		name   string
		lookup SessionLookup
		code   connect.Code
	}{
		{"group member", stubLookup{core: usageChallengeStub{stubCore: stubCore{member: true}}}, connect.CodePermissionDenied},
		{"unsupported core", stubLookup{core: stubCore{owner: true}}, connect.CodeUnimplemented},
		{"unsupported protocol version", stubLookup{err: types.ErrProtocolVersionMismatch}, connect.CodeUnimplemented},
		{"session version conflict", stubLookup{err: storage.ErrSessionVersionConflict}, connect.CodeUnimplemented},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			env := usageChallengeSession(t, PeerAuthConfig{}, testCase.lookup)
			_, err := env.session.VerifyUsageChallenge(context.Background(), withSession(connect.NewRequest(
				env.signedEnvelope(t, testEscrowID, &rpcpb.VerifyUsageChallengeRequest{InferenceId: 7})), env.token))
			require.Equal(t, testCase.code, connect.CodeOf(err), "%v", err)
		})
	}
}

// Test flow:
//  1. Vary verification request sizes.
//  2. Check enforcement of the request limits.
func TestVerifyUsageChallenge_RequestLimits(t *testing.T) {
	env := usageChallengeSession(t, PeerAuthConfig{}, stubLookup{core: stubCore{owner: true}})
	t.Run("malformed diff", func(t *testing.T) {
		inner := &rpcpb.VerifyUsageChallengeRequest{InferenceId: 7, Diffs: []*rpcpb.Diff{{Nonce: 7, Txs: []byte{0xff}}}}
		_, err := env.session.VerifyUsageChallenge(context.Background(), withSession(connect.NewRequest(
			env.signedEnvelope(t, testEscrowID, inner)), env.token))
		require.Equal(t, connect.CodeInvalidArgument, connect.CodeOf(err), "%v", err)
	})
	t.Run("too many diffs", func(t *testing.T) {
		inner := &rpcpb.VerifyUsageChallengeRequest{InferenceId: 7, Diffs: make([]*rpcpb.Diff, transport.CatchUpMaxDiffs+1)}
		_, err := env.session.VerifyUsageChallenge(context.Background(), withSession(connect.NewRequest(
			env.signedEnvelope(t, testEscrowID, inner)), env.token))
		require.Equal(t, connect.CodeResourceExhausted, connect.CodeOf(err), "%v", err)
	})
	t.Run("too many failures", func(t *testing.T) {
		inner := &rpcpb.VerifyUsageChallengeRequest{InferenceId: 7, RpcFailures: make([]*types.UsageChallengeRPCFailure, types.MaxGroupSize+1)}
		_, err := env.session.VerifyUsageChallenge(context.Background(), withSession(connect.NewRequest(
			env.signedEnvelope(t, testEscrowID, inner)), env.token))
		require.Equal(t, connect.CodeResourceExhausted, connect.CodeOf(err), "%v", err)
	})
}

// Test flow:
//  1. Spend the shared peer budget with verification calls.
//  2. Verify further work is refused.
func TestVerifyUsageChallenge_ChargesSharedPeerBudget(t *testing.T) {
	now := time.Now()
	env := usageChallengeSession(t, PeerAuthConfig{
		Now:    func() time.Time { return now },
		Limits: &transport.ChannelLimitConfig{MessagesPerMin: 1, MessagesBurst: 2},
	}, stubLookup{core: usageChallengeStub{stubCore: stubCore{owner: true}, err: host.ErrUsageChallengeNotAdmitted}})
	raw, err := proto.Marshal(&rpcpb.VerifyUsageChallengeRequest{InferenceId: 7})
	require.NoError(t, err)
	envelope, err := transport.SignEnvelope(env.signer, testEscrowID, raw, now.Unix())
	require.NoError(t, err)
	_, err = env.session.VerifyUsageChallenge(context.Background(), withSession(connect.NewRequest(envelope), env.token))
	require.Equal(t, connect.CodeFailedPrecondition, connect.CodeOf(err), "%v", err)
	_, err = env.getSignatures(1)
	require.Equal(t, connect.CodeResourceExhausted, connect.CodeOf(err))
}

// Test flow:
//  1. Route a signed verification request to an existing session without a CPU engine.
//  2. Check the resolution counter uses the challenge label even when verification fails.
func TestVerifyUsageChallengeResolutionRoute(t *testing.T) {
	const (
		counter   = "devshard_session_resolution_total"
		inference = 7
	)
	labels := map[string]string{"route": "rpc_verify_usage_challenge", "status": "ok", "reason": "ok"}
	lookup := stubLookup{core: usageChallengeStub{stubCore: stubCore{owner: true}, err: host.ErrUsageChallengeUnsupported}}
	env := usageChallengeSession(t, PeerAuthConfig{}, lookup)
	before := metricCounter(t, counter, labels)
	_, err := env.session.VerifyUsageChallenge(t.Context(), withSession(connect.NewRequest(
		env.signedEnvelope(t, testEscrowID, &rpcpb.VerifyUsageChallengeRequest{InferenceId: inference})), env.token))
	require.Equal(t, connect.CodeUnimplemented, connect.CodeOf(err))
	require.Equal(t, before+1, metricCounter(t, counter, labels))
}
