package rpcserver

import (
	"context"
	"os"
	"testing"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/require"

	"devshard/transport"
	"devshard/transport/rpcpb/rpcpbconnect"
)

func TestVerifyChallenge_OwnerOnly(t *testing.T) {
	t.Run("group member cannot open", func(t *testing.T) {
		env := newSessionEnv(t, stubLookup{core: stubCore{member: true}}, "escrow-1")
		_, err := env.session.VerifyChallenge(context.Background(), withSession(
			connect.NewRequest(env.signedEnvelope(t, "escrow-1", nil)), env.token))
		require.Error(t, err)
		require.Equal(t, connect.CodePermissionDenied, connect.CodeOf(err))
		require.Contains(t, err.Error(), "restricted to escrow owner")
	})
	t.Run("warm key of a member cannot open", func(t *testing.T) {
		env := newSessionEnv(t, stubLookup{core: stubCore{member: true, owner: false}}, "escrow-1")
		_, err := env.session.VerifyChallenge(context.Background(), withSession(
			connect.NewRequest(env.signedEnvelope(t, "escrow-1", nil)), env.token))
		require.Error(t, err)
		require.Equal(t, connect.CodePermissionDenied, connect.CodeOf(err))
		require.Contains(t, err.Error(), "restricted to escrow owner")
	})
	t.Run("owner can open", func(t *testing.T) {
		env := newSessionEnv(t, stubLookup{core: stubCore{owner: true}}, "escrow-1")
		resp, err := env.session.VerifyChallenge(context.Background(), withSession(
			connect.NewRequest(env.signedEnvelope(t, "escrow-1", nil)), env.token))
		require.NoError(t, err)
		require.Equal(t, "reject", resp.Msg.GetStatus())
		require.Nil(t, resp.Msg.GetVote())
	})
}

func TestRPC_VerifyChallenge_WeightAndEndpoint(t *testing.T) {
	require.Equal(t, transport.RPCWeightVerify, transport.RPCProcedureWeight(rpcpbconnect.SessionServiceVerifyChallengeProcedure))
	require.True(t, transport.AllRPCEndpoints().Has(transport.EndpointVerifyChallenge))
	require.Contains(t, sessionLargeProcedures(), rpcpbconnect.SessionServiceVerifyChallengeProcedure)
	require.Contains(t, AllProcedurePaths(), rpcpbconnect.SessionServiceVerifyChallengeProcedure)
	cfg, err := os.ReadFile("../../testenv/proxy/haproxy-rpc.cfg")
	require.NoError(t, err)
	require.Contains(t, string(cfg), rpcpbconnect.SessionServiceVerifyChallengeProcedure)
}
