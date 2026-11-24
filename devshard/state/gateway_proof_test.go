package state

import (
	"crypto/sha256"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"devshard/types"
)

func TestGateway_SignedErrorDiffHasNoChallenge(t *testing.T) {
	signer := testSigner(t)
	prefix, envelope := signedErrorEvent(t, "boom")
	sum := sha256.Sum256(envelope)
	frame := signedErrorFrame(t, signer, "escrow-1", 1, []byte("prompt"), prefix)
	rec := types.InferenceRecord{PromptHash: []byte("prompt"), ResponseHash: sum[:]}
	err := CheckSignedError("escrow-1", rec.PromptHash, rec.ResponseHash, rec.ServedHash, prefix, envelope, frame, allowSigner(signer))
	require.NoError(t, err)
	tx, votes := terminalErrorPlan("escrow-1", rec, prefix, envelope, frame, allowSigner(signer))
	require.NotNil(t, tx.GetSignedError())
	require.Nil(t, tx.GetChallenge())
	require.Nil(t, tx.GetErrorMiss())
	require.False(t, votes)
}

func TestGateway_EmptyChunkProofInDiff(t *testing.T) {
	signer := testSigner(t)
	span := signedSpan(t, signer, "data: {\"choices\":[{\"delta\":{}}]}\n\n")
	tx, challenge := emptyChunkPlan(1, span, []byte("prompt"), allowSigner(signer))
	require.NotNil(t, tx.GetEmptyChunk())
	require.Nil(t, tx.GetChallenge())
	require.False(t, challenge)
}

func TestGateway_SpilledIgnorable_NoEmptyChunk(t *testing.T) {
	signer := testSigner(t)
	pad := strings.Repeat("q", types.ChatGzipCoalesceMax)
	body := `data: {"choices":[{"delta":{},"extra":"` + pad + `"}]}` + "\n\n"
	span := signedSpan(t, signer, body)
	tx, challenge := emptyChunkPlan(1, span, []byte("prompt"), allowSigner(signer))
	require.Nil(t, tx)
	require.False(t, challenge)
}

func TestGateway_DoneWithoutFinish_NoEmptyChunk(t *testing.T) {
	signer := testSigner(t)
	body := "data: {\"choices\":[{\"delta\":{\"content\":\"Hi\"}}]}\n\n" + "data: [DONE]\n\n"
	span := signedSpan(t, signer, body)
	tx, challenge := emptyChunkPlan(1, span, []byte("prompt"), allowSigner(signer))
	require.Nil(t, tx)
	require.False(t, challenge)
}

func TestGateway_NoFrameEmptyStream_NoStrike(t *testing.T) {
	tx, challenge := emptyChunkPlan(1, nil, []byte("prompt"), func(string) bool { return true })
	require.Nil(t, tx)
	require.False(t, challenge)
}

func terminalErrorPlan(escrow string, rec types.InferenceRecord, prefix, envelope []byte, frame *types.ChatFrameEvidence, allowed func(string) bool) (tx *types.DevshardTx, collectVotes bool) {
	if err := CheckSignedError(escrow, rec.PromptHash, rec.ResponseHash, rec.ServedHash, prefix, envelope, frame, allowed); err == nil {
		return &types.DevshardTx{Tx: &types.DevshardTx_SignedError{SignedError: &types.MsgSignedError{
			InferenceId: frame.GetInferenceId(),
			Event:       prefix,
			Response:    envelope,
			Frame:       frame,
		}}}, false
	}
	return nil, true
}

func emptyChunkPlan(inferenceID uint64, span *types.ChatFrameSpanEvidence, prompt []byte, allowed func(string) bool) (tx *types.DevshardTx, runChallenge bool) {
	if span == nil {
		return nil, false
	}
	fault, err := EmptyChunkFault(span, prompt, allowed)
	if err != nil || fault != types.ChallengeFault_CHALLENGE_FAULT_STRIKE {
		return nil, false
	}
	return &types.DevshardTx{Tx: &types.DevshardTx_EmptyChunk{EmptyChunk: &types.MsgEmptyChunk{
		InferenceId: inferenceID,
		Span:        span,
	}}}, false
}
