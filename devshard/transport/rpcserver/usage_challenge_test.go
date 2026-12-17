package rpcserver

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	"devshard"
	"devshard/host"
	"devshard/storage"
	"devshard/transport"
	"devshard/transport/rpcpb"
	"devshard/types"
)

type usageChallengeStub struct {
	stubCore
	err error
}

func (s usageChallengeStub) ServeVerifyUsageChallenge(context.Context, uint64, []types.Diff, []*types.UsageChallengeRPCFailure) (*types.UsageChallengeVote, error) {
	return nil, s.err
}

func TestVerifyUsageChallenge_ApplicationCodes(t *testing.T) {
	for _, tt := range []struct {
		name string
		err  error
		code connect.Code
	}{
		{"unsupported engine", host.ErrUsageChallengeUnsupported, connect.CodeUnimplemented},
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
		t.Run(tt.name, func(t *testing.T) {
			lookup := stubLookup{core: usageChallengeStub{stubCore: stubCore{owner: true}, err: tt.err}}
			env := newSessionEnv(t, lookup, testEscrowID)
			_, err := env.session.VerifyUsageChallenge(context.Background(), withSession(connect.NewRequest(
				env.signedEnvelope(t, testEscrowID, &rpcpb.VerifyUsageChallengeRequest{InferenceId: 7})), env.token))
			require.Equal(t, tt.code, connect.CodeOf(err), "%v", err)
			if errors.Is(tt.err, devshard.ErrRequestsDisabled) {
				var rpcErr *connect.Error
				require.ErrorAs(t, err, &rpcErr)
				require.Equal(t, transport.DevshardErrorRequestsDisabled, rpcErr.Meta().Get(transport.HeaderDevshardError))
			}
		})
	}
}

func TestVerifyUsageChallenge_Authorization(t *testing.T) {
	for _, tt := range []struct {
		name   string
		lookup SessionLookup
		code   connect.Code
	}{
		{"group member", stubLookup{core: usageChallengeStub{stubCore: stubCore{member: true}}}, connect.CodePermissionDenied},
		{"unsupported core", stubLookup{core: stubCore{owner: true}}, connect.CodeUnimplemented},
		{"unsupported protocol version", stubLookup{err: types.ErrProtocolVersionMismatch}, connect.CodeUnimplemented},
		{"session version conflict", stubLookup{err: storage.ErrSessionVersionConflict}, connect.CodeUnimplemented},
	} {
		t.Run(tt.name, func(t *testing.T) {
			env := newSessionEnv(t, tt.lookup, testEscrowID)
			_, err := env.session.VerifyUsageChallenge(context.Background(), withSession(connect.NewRequest(
				env.signedEnvelope(t, testEscrowID, &rpcpb.VerifyUsageChallengeRequest{InferenceId: 7})), env.token))
			require.Equal(t, tt.code, connect.CodeOf(err), "%v", err)
		})
	}
}

func TestVerifyUsageChallenge_RequestLimits(t *testing.T) {
	env := newSessionEnv(t, stubLookup{core: stubCore{owner: true}}, testEscrowID)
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

func TestVerifyUsageChallenge_ChargesSharedPeerBudget(t *testing.T) {
	now := time.Now()
	env := startLimitEnv(t, PeerAuthConfig{
		Now:    func() time.Time { return now },
		Limits: &transport.ChannelLimitConfig{MessagesPerMin: 1, MessagesBurst: 2},
	}, stubLookup{core: usageChallengeStub{stubCore: stubCore{owner: true}, err: host.ErrUsageChallengeNotAdmitted}})
	raw, err := proto.Marshal(&rpcpb.VerifyUsageChallengeRequest{InferenceId: 7})
	require.NoError(t, err)
	envelope, err := transport.SignEnvelope(env.signer, testEscrowID, raw, now.Unix())
	require.NoError(t, err)
	_, err = env.session.VerifyUsageChallenge(context.Background(), withSession(connect.NewRequest(envelope), env.token))
	require.Equal(t, connect.CodeFailedPrecondition, connect.CodeOf(err), "%v", err)
	require.Equal(t, connect.CodeResourceExhausted, connect.CodeOf(env.getSigs()))
}
