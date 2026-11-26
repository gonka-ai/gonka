package user

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"

	"common/completionapi"

	"devshard/internal/testutil"
	"devshard/signing"
	"devshard/types"
)

func TestSignedErrorMessage_UsesPendingFinishWhileStarted(t *testing.T) {
	session, hosts, _ := setupSession(t, 3, 100000, 10)
	params := InferenceParams{
		Model: "llama", Prompt: testutil.TestPrompt,
		InputLength: 100, MaxTokens: testutil.TestMaxTokens, StartedAt: 1000,
	}
	nonce, execIdx := startConfirmForErrorMiss(t, session, hosts, params)
	rec, ok := session.StateMachine().GetInference(nonce)
	require.True(t, ok)
	require.Equal(t, types.StatusStarted, rec.Status)
	require.Empty(t, rec.ResponseHash)

	line := `data: {"error":{"message":"boom","type":"server_error"}}`
	envelope, err := json.Marshal(completionapi.SerializedStreamedResponse{Events: []string{line}})
	require.NoError(t, err)
	prefix := []byte(line + "\n\n")
	span := signChatErrorSpan(t, hosts[execIdx], "escrow-1", nonce, rec.PromptHash, prefix)

	require.Nil(t, session.SignedErrorMessage(execIdx, nonce, envelope, span))

	finishTx, _ := signedErrorFinishTx(t, hosts, nonce, execIdx, envelope)
	session.mu.Lock()
	session.addPendingTx(finishTx)
	session.mu.Unlock()

	msg := session.SignedErrorMessage(execIdx, nonce, envelope, span)
	require.NotNil(t, msg)
	require.Equal(t, prefix, msg.Event)
	require.Equal(t, envelope, msg.Response)
	require.Equal(t, types.StatusStarted, session.StateMachine().SnapshotState().Inferences[nonce].Status)
}

func signChatErrorSpan(t *testing.T, signer *signing.Secp256k1Signer, escrow string, inferenceID uint64, prompt, event []byte) *types.ChatFrameSpanEvidence {
	t.Helper()
	frame := signChatPrefix(t, signer, escrow, inferenceID, prompt, event)
	return &types.ChatFrameSpanEvidence{
		SpanBytes:   append([]byte(nil), event...),
		ChunkHashes: [][]byte{types.ChatFrameChunkHash(event, 0)},
		Cur:         frame,
	}
}

func signChatPrefix(t *testing.T, signer *signing.Secp256k1Signer, escrow string, inferenceID uint64, prompt, prefix []byte) *types.ChatFrameEvidence {
	t.Helper()
	sum := types.ChatFrameCombine(types.ChatFrameSeed(escrow, inferenceID, prompt), [][]byte{types.ChatFrameChunkHash(prefix, 0)})
	preimage, err := types.CanonicalSignedBytes(&types.ChatFrameSignatureContent{
		EscrowId: escrow, InferenceId: inferenceID, ContentHash: sum,
	})
	require.NoError(t, err)
	full, err := signer.Sign(preimage)
	require.NoError(t, err)
	sig, err := signing.CompactSignature(full)
	require.NoError(t, err)
	return &types.ChatFrameEvidence{
		EscrowId: escrow, InferenceId: inferenceID, ContentHash: sum, Sig: sig,
	}
}
