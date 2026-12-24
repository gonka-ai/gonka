package rpcserver

import (
	"bytes"
	"context"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/require"

	"devshard/host"
	"devshard/internal/testutil"
	"devshard/transport"
	"devshard/transport/rpcpb"
	"devshard/types"
)

type validationCall struct {
	id    uint64
	diffs []types.Diff
}

type recordingCore struct {
	stubCore
	calls *[]validationCall
}

func (c recordingCore) ServeRequestValidation(id uint64, diffs []types.Diff) host.OnDemandAnswer {
	*c.calls = append(*c.calls, validationCall{id, diffs})
	return host.OnDemandAnswerQuota
}

// Test flow:
//  1. Send the same request as the escrow owner, as another owner, as a group member, for another escrow, signed by a key other than the handshake's, and signed too long ago.
//  2. Expect only the owner's fresh request to reach the host, with its inference and the host's answer returned.
//  3. Expect every other one to be refused before the host sees it.
func TestSessionHandler_RequestValidationOwnerOnly(t *testing.T) {
	inner := &rpcpb.RequestValidationRequest{InferenceId: 7}
	sign := func(t *testing.T, env sessionEnv) *rpcpb.SignedEnvelope {
		return env.signedEnvelope(t, "escrow-1", inner)
	}
	tests := []struct {
		name string
		core stubCore
		sign func(t *testing.T, env sessionEnv) *rpcpb.SignedEnvelope
		code connect.Code
	}{
		{"owner", stubCore{owner: true}, sign, 0},
		{"another owner", stubCore{}, sign, connect.CodePermissionDenied},
		{"group member", stubCore{member: true}, sign, connect.CodePermissionDenied},
		{"another escrow", stubCore{owner: true}, func(t *testing.T, env sessionEnv) *rpcpb.SignedEnvelope {
			return env.signedEnvelope(t, "escrow-2", inner)
		}, connect.CodeInvalidArgument},
		{"another signer", stubCore{owner: true}, func(t *testing.T, env sessionEnv) *rpcpb.SignedEnvelope {
			env.signer = testutil.MustGenerateKey(t)
			return env.signedEnvelope(t, "escrow-1", inner)
		}, connect.CodePermissionDenied},
		{"expired", stubCore{owner: true}, func(t *testing.T, env sessionEnv) *rpcpb.SignedEnvelope {
			signed, err := transport.SignEnvelope(env.signer, "escrow-1", env.signedEnvelope(t, "escrow-1", inner).GetPayload(), time.Now().Add(-time.Hour).Unix())
			require.NoError(t, err)
			return signed
		}, connect.CodeUnauthenticated},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var calls []validationCall
			env := newSessionEnv(t, stubLookup{core: recordingCore{tt.core, &calls}}, "escrow-1")
			resp, err := env.session.RequestValidation(context.Background(), withSession(connect.NewRequest(tt.sign(t, env)), env.token))
			if tt.code != 0 {
				require.Equal(t, tt.code, connect.CodeOf(err))
				require.Empty(t, calls)
				return
			}
			require.NoError(t, err)
			require.Equal(t, rpcpb.OnDemandAnswer_ON_DEMAND_ANSWER_QUOTA, resp.Msg.GetAnswer())
			require.Equal(t, []validationCall{{7, []types.Diff{}}}, calls)
		})
	}
}

// Test flow:
//  1. Send catch-up diffs that make the body larger than the 16 KiB cap of small calls.
//  2. Expect the host to receive every diff.
func TestSessionHandler_RequestValidationLargeCatchUp(t *testing.T) {
	inner := &rpcpb.RequestValidationRequest{InferenceId: 7}
	for nonce := range uint64(400) {
		diff, err := transport.DiffToProto(types.Diff{Nonce: nonce + 1, UserSig: bytes.Repeat([]byte{byte(nonce)}, 65), PostStateRoot: testutil.TestPromptHash[:]})
		require.NoError(t, err)
		inner.Diffs = append(inner.Diffs, diff)
	}
	var calls []validationCall
	env := newSessionEnv(t, stubLookup{core: recordingCore{stubCore{owner: true}, &calls}}, "escrow-1")
	signed := env.signedEnvelope(t, "escrow-1", inner)
	require.Greater(t, len(signed.GetPayload()), 16<<10)

	_, err := env.session.RequestValidation(context.Background(), withSession(connect.NewRequest(signed), env.token))
	require.NoError(t, err)
	require.Len(t, calls, 1)
	require.Len(t, calls[0].diffs, 400)
}
