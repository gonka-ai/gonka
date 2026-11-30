package state

import (
	"crypto/sha256"
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"

	"common/completionapi"

	"devshard/internal/testutil"
	"devshard/signing"
	"devshard/types"
)

func signedErrorEvent(t *testing.T, message string) (prefix, envelope []byte) {
	t.Helper()
	return signedErrorBodies(t, `data: {"error":{"message":"`+message+`","type":"server_error"}}`)
}

func signedErrorBodies(t *testing.T, line string) (prefix, envelope []byte) {
	t.Helper()
	envelope, err := json.Marshal(completionapi.SerializedStreamedResponse{Events: []string{line}})
	require.NoError(t, err)
	return []byte(line + "\n\n"), envelope
}

func signedErrorFrame(t *testing.T, signer signing.Signer, escrow string, inferenceID uint64, prompt, event []byte) *types.ChatFrameEvidence {
	t.Helper()
	sum := types.ChatFrameCombine(types.ChatFrameSeed(escrow, inferenceID, prompt), [][]byte{types.ChatFrameChunkHash(event, 0)})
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

func signedErrorSpan(t *testing.T, signer signing.Signer, escrow string, inferenceID uint64, prompt, event []byte) *types.ChatFrameSpanEvidence {
	t.Helper()
	return &types.ChatFrameSpanEvidence{
		SpanBytes:   append([]byte(nil), event...),
		ChunkHashes: [][]byte{types.ChatFrameChunkHash(event, 0)},
		Cur:         signedErrorFrame(t, signer, escrow, inferenceID, prompt, event),
	}
}

func signedErrorSpanAfter(t *testing.T, signer signing.Signer, prev *types.ChatFrameEvidence, event []byte) *types.ChatFrameSpanEvidence {
	t.Helper()
	chunk := types.ChatFrameChunkHash(event, 0)
	sum := types.ChatFrameCombine(prev.GetContentHash(), [][]byte{chunk})
	preimage, err := types.CanonicalSignedBytes(&types.ChatFrameSignatureContent{
		EscrowId: prev.GetEscrowId(), InferenceId: prev.GetInferenceId(), ContentHash: sum,
	})
	require.NoError(t, err)
	full, err := signer.Sign(preimage)
	require.NoError(t, err)
	sig, err := signing.CompactSignature(full)
	require.NoError(t, err)
	return &types.ChatFrameSpanEvidence{
		Prev:        prev,
		SpanBytes:   append([]byte(nil), event...),
		ChunkHashes: [][]byte{chunk},
		Cur: &types.ChatFrameEvidence{
			EscrowId: prev.GetEscrowId(), InferenceId: prev.GetInferenceId(), ContentHash: sum, Sig: sig,
		},
	}
}

func msgSignedError(id uint64, envelope []byte, span *types.ChatFrameSpanEvidence) *types.MsgSignedError {
	return &types.MsgSignedError{
		InferenceId: id,
		Event:       append([]byte(nil), span.GetSpanBytes()...),
		Response:    envelope,
		Span:        span,
	}
}

func txSignedError(msg *types.MsgSignedError) *types.DevshardTx {
	return &types.DevshardTx{Tx: &types.DevshardTx_SignedError{SignedError: msg}}
}

func applySignedErrorDiff(t *testing.T, sm *StateMachine, user *signing.Secp256k1Signer, txs ...*types.DevshardTx) error {
	t.Helper()
	nonce := sm.SnapshotState().LatestNonce + 1
	_, err := sm.ApplyDiff(testutil.SignDiff(t, user, "escrow-1", nonce, txs))
	return err
}

func TestApplySignedError_VerifiedErrorIsMiss(t *testing.T) {
	hosts := errorTimeoutHosts(t)
	sm, user := newTestSM(t, hosts, 10000)
	slot := applyStartConfirm(t, sm, user, hosts, 1)
	pre := sm.SnapshotState()
	prefix, envelope := signedErrorEvent(t, "boom")
	sum := sha256.Sum256(envelope)
	span := signedErrorSpan(t, hosts[slot], "escrow-1", 1, []byte("prompt"), prefix)
	finish := signedFinish(t, hosts, 1, slot, 80, 40, sum[:])

	require.NoError(t, applySignedErrorDiff(t, sm, user, txFinish(finish), txSignedError(msgSignedError(1, envelope, span))))

	state := sm.SnapshotState()
	rec := state.Inferences[1]
	require.Equal(t, types.StatusFailed, rec.Status)
	require.Equal(t, uint32(1), state.HostStats[slot].Failed)
	require.Equal(t, uint32(0), state.HostStats[slot].Missed)
	require.Equal(t, uint32(0), state.HostStats[slot].Invalid)
	require.Equal(t, pre.HostStats[slot].Cost, state.HostStats[slot].Cost)
	require.Equal(t, uint64(10000), state.Balance)
}

func TestApplySignedError_FinishSortsFirst(t *testing.T) {
	hosts := errorTimeoutHosts(t)
	sm, user := newTestSM(t, hosts, 10000)
	slot := applyStartConfirm(t, sm, user, hosts, 1)
	prefix, envelope := signedErrorEvent(t, "boom")
	sum := sha256.Sum256(envelope)
	span := signedErrorSpan(t, hosts[slot], "escrow-1", 1, []byte("prompt"), prefix)
	finish := signedFinish(t, hosts, 1, slot, 80, 40, sum[:])
	msg := msgSignedError(1, envelope, span)

	err := applySignedErrorDiff(t, sm, user, txSignedError(msg), txFinish(finish))
	require.Error(t, err)
	require.Equal(t, types.StatusStarted, sm.SnapshotState().Inferences[1].Status)

	require.NoError(t, applySignedErrorDiff(t, sm, user, txFinish(finish), txSignedError(msg)))
	require.Equal(t, types.StatusFailed, sm.SnapshotState().Inferences[1].Status)
}

func TestApplySignedError_SecondCopyRefused(t *testing.T) {
	hosts := errorTimeoutHosts(t)
	sm, user := newTestSM(t, hosts, 10000)
	slot := applyStartConfirm(t, sm, user, hosts, 1)
	prefix, envelope := signedErrorEvent(t, "boom")
	sum := sha256.Sum256(envelope)
	span := signedErrorSpan(t, hosts[slot], "escrow-1", 1, []byte("prompt"), prefix)
	finish := signedFinish(t, hosts, 1, slot, 80, 40, sum[:])
	msg := msgSignedError(1, envelope, span)
	require.NoError(t, applySignedErrorDiff(t, sm, user, txFinish(finish), txSignedError(msg)))
	before := sm.SnapshotState()

	err := applySignedErrorDiff(t, sm, user, txSignedError(msg))
	require.Error(t, err)
	after := sm.SnapshotState()
	require.Equal(t, types.StatusFailed, after.Inferences[1].Status)
	require.Equal(t, before.HostStats[slot].Failed, after.HostStats[slot].Failed)
	require.Equal(t, before.HostStats[slot].Missed, after.HostStats[slot].Missed)
	require.Equal(t, before.Balance, after.Balance)
}

func TestApplySignedError_BadSigRejected(t *testing.T) {
	hosts := errorTimeoutHosts(t)
	sm, user := newTestSM(t, hosts, 10000)
	slot := applyStartConfirm(t, sm, user, hosts, 1)
	prefix, envelope := signedErrorEvent(t, "boom")
	sum := sha256.Sum256(envelope)
	span := signedErrorSpan(t, hosts[slot], "escrow-1", 1, []byte("prompt"), prefix)
	span.Cur.Sig = []byte("not-a-signature")
	finish := signedFinish(t, hosts, 1, slot, 80, 40, sum[:])
	require.NoError(t, applySignedErrorDiff(t, sm, user, txFinish(finish)))
	before := sm.SnapshotState()

	err := applySignedErrorDiff(t, sm, user, txSignedError(msgSignedError(1, envelope, span)))
	require.Error(t, err)
	after := sm.SnapshotState()
	require.Equal(t, types.StatusFinished, after.Inferences[1].Status)
	require.Equal(t, before.Balance, after.Balance)
	require.Equal(t, before.HostStats[slot].Missed, after.HostStats[slot].Missed)
}

func TestApplySignedError_NotAnErrorRejected(t *testing.T) {
	hosts := errorTimeoutHosts(t)
	sm, user := newTestSM(t, hosts, 10000)
	slot := applyStartConfirm(t, sm, user, hosts, 1)
	prefix, envelope := signedErrorBodies(t, `data: {"choices":[{"delta":{"content":"Hi"}}]}`)
	sum := sha256.Sum256(envelope)
	span := signedErrorSpan(t, hosts[slot], "escrow-1", 1, []byte("prompt"), prefix)
	finish := signedFinish(t, hosts, 1, slot, 80, 40, sum[:])
	require.NoError(t, applySignedErrorDiff(t, sm, user, txFinish(finish)))

	err := applySignedErrorDiff(t, sm, user, txSignedError(msgSignedError(1, envelope, span)))
	require.Error(t, err)
	require.Equal(t, types.StatusFinished, sm.SnapshotState().Inferences[1].Status)
}

func TestApplySignedError_ContextLengthFails(t *testing.T) {
	for _, message := range []string{
		"This model's maximum context length is 131072 tokens. However, you requested 150000 tokens.",
		"context length exceeded",
	} {
		t.Run(message, func(t *testing.T) {
			hosts := errorTimeoutHosts(t)
			sm, user := newTestSM(t, hosts, 10000)
			slot := applyStartConfirm(t, sm, user, hosts, 1)
			prefix, envelope := signedErrorEvent(t, message)
			sum := sha256.Sum256(envelope)
			span := signedErrorSpan(t, hosts[slot], "escrow-1", 1, []byte("prompt"), prefix)
			finish := signedFinish(t, hosts, 1, slot, 80, 40, sum[:])

			require.NoError(t, applySignedErrorDiff(t, sm, user, txFinish(finish)))
			err := applySignedErrorDiff(t, sm, user, txSignedError(msgSignedError(1, envelope, span)))
			require.Error(t, err)
			state := sm.SnapshotState()
			require.Equal(t, types.StatusFinished, state.Inferences[1].Status)
			require.Zero(t, state.HostStats[slot].Failed)
			require.Zero(t, state.HostStats[slot].Missed)
		})
	}
}

func TestApplySignedError_FailedIsFinal(t *testing.T) {
	hosts := errorTimeoutHosts(t)
	sm, user := newTestSM(t, hosts, 10000)
	slot := applyStartConfirm(t, sm, user, hosts, 1)
	prefix, envelope := signedErrorEvent(t, "boom")
	sum := sha256.Sum256(envelope)
	span := signedErrorSpan(t, hosts[slot], "escrow-1", 1, []byte("prompt"), prefix)
	finish := signedFinish(t, hosts, 1, slot, 80, 40, sum[:])
	msg := msgSignedError(1, envelope, span)
	require.NoError(t, applySignedErrorDiff(t, sm, user, txFinish(finish), txSignedError(msg)))
	before := sm.SnapshotState()

	follow := []*types.DevshardTx{
		txFinish(&types.MsgFinishInference{InferenceId: 1, EscrowId: "escrow-1"}),
		{Tx: &types.DevshardTx_TimeoutInference{TimeoutInference: &types.MsgTimeoutInference{
			InferenceId: 1, Reason: types.TimeoutReason_TIMEOUT_REASON_EXECUTION,
		}}},
		txChallenge(&types.MsgChallenge{InferenceId: 1, Kind: types.ChallengeKind_CHALLENGE_KIND_TOKEN_COUNT}),
		{Tx: &types.DevshardTx_TokenCount{TokenCount: &types.MsgTokenCount{
			InferenceId: 1, EscrowId: "escrow-1",
		}}},
		{Tx: &types.DevshardTx_Validation{Validation: &types.MsgValidation{
			InferenceId: 1, ValidatorSlot: 0, EscrowId: "escrow-1",
		}}},
		{Tx: &types.DevshardTx_ValidationVote{ValidationVote: &types.MsgValidationVote{
			InferenceId: 1, VoterSlot: 0,
		}}},
		txErrorMiss(&types.MsgErrorMiss{InferenceId: 1}),
		txSignedError(msg),
	}
	for _, tx := range follow {
		err := applySignedErrorDiff(t, sm, user, tx)
		require.ErrorContains(t, err, terminalFollowUpError(tx, "failed is final"))
		if tx.GetChallenge() != nil {
			require.ErrorIs(t, err, types.ErrUnsupportedChallengeKind)
		}
		st := sm.SnapshotState()
		require.Equal(t, types.StatusFailed, st.Inferences[1].Status)
		require.Equal(t, before.HostStats[slot].Failed, st.HostStats[slot].Failed)
		require.Equal(t, before.HostStats[slot].Missed, st.HostStats[slot].Missed)
		require.Equal(t, before.Balance, st.Balance)
	}
}

func TestCheckSignedError_EnvelopeIsNotTheFramePrefix(t *testing.T) {
	signer := testSigner(t)
	prefix, envelope := signedErrorEvent(t, "boom")
	span := signedErrorSpan(t, signer, "escrow-1", 1, []byte("prompt"), envelope)
	span.SpanBytes = prefix
	sum := sha256.Sum256(envelope)
	err := CheckSignedError("escrow-1", []byte("prompt"), sum[:], nil, span, envelope, allowSigner(signer))
	require.ErrorContains(t, err, "signed error event does not match the frame hash")
}

func TestCheckSignedError_ProtocolLineStaysOutOfTheEnvelope(t *testing.T) {
	signer := testSigner(t)
	line := `data: {"error":{"message":"boom","type":"server_error"}}`
	prefix := append([]byte("data: {\"devshard_receipt\":{}}\n\n"), []byte(line+"\n\n")...)
	envelope, err := json.Marshal(completionapi.SerializedStreamedResponse{Events: []string{line}})
	require.NoError(t, err)
	span := signedErrorSpan(t, signer, "escrow-1", 1, []byte("prompt"), prefix)
	sum := sha256.Sum256(envelope)
	err = CheckSignedError("escrow-1", []byte("prompt"), sum[:], nil, span, envelope, allowSigner(signer))
	require.NoError(t, err)
}

func TestCheckSignedError_ReceiptChunkThenError(t *testing.T) {
	signer := testSigner(t)
	prompt := []byte("prompt")
	receipt := []byte("data: {\"devshard_receipt\":{}}\n\n")
	line := `data: {"error":{"message":"boom","type":"server_error"}}`
	event := []byte(line + "\n\n")
	prev := signedErrorFrame(t, signer, "escrow-1", 1, prompt, receipt)
	span := signedErrorSpanAfter(t, signer, prev, event)
	envelope, err := json.Marshal(completionapi.SerializedStreamedResponse{Events: []string{line}})
	require.NoError(t, err)
	sum := sha256.Sum256(envelope)

	err = CheckSignedError("escrow-1", prompt, sum[:], nil, span, envelope, allowSigner(signer))
	require.NoError(t, err)

	whole := append(append([]byte{}, receipt...), event...)
	seeded := signedErrorSpan(t, signer, "escrow-1", 1, prompt, whole)
	seeded.SpanBytes = event
	seeded.ChunkHashes = span.ChunkHashes
	seeded.Prev = prev
	err = CheckSignedError("escrow-1", prompt, sum[:], nil, seeded, envelope, allowSigner(signer))
	require.ErrorContains(t, err, "signed error event does not match the frame hash")
}

func TestCheckSignedError_ContentSignatureThenError(t *testing.T) {
	signer := testSigner(t)
	prompt := []byte("prompt")
	contentLine := `data: {"choices":[{"delta":{"content":"Hi"}}]}`
	content := []byte(contentLine + "\n\n")
	line := `data: {"error":{"message":"boom","type":"server_error"}}`
	event := []byte(line + "\n\n")
	prev := signedErrorFrame(t, signer, "escrow-1", 1, prompt, content)
	span := signedErrorSpanAfter(t, signer, prev, event)
	envelope, err := json.Marshal(completionapi.SerializedStreamedResponse{Events: []string{contentLine, line}})
	require.NoError(t, err)
	sum := sha256.Sum256(envelope)
	require.NoError(t, CheckSignedError("escrow-1", prompt, sum[:], nil, span, envelope, allowSigner(signer)))
}

func TestApplySignedError_OversizeKeepsTheVote(t *testing.T) {
	hosts := errorTimeoutHosts(t)
	sm, user := newTestSM(t, hosts, 10000)
	slot := applyStartConfirm(t, sm, user, hosts, 1)
	hash := []byte(errorTimeoutResponseHash)
	finish := signedFinish(t, hosts, 1, slot, 80, 40, hash)
	require.NoError(t, applySignedErrorDiff(t, sm, user, txFinish(finish)))

	huge := bytesRepeat(types.MaxSignedErrorProofBytes + 1)
	err := applySignedErrorDiff(t, sm, user, txSignedError(&types.MsgSignedError{
		InferenceId: 1,
		Event:       huge,
		Span:        &types.ChatFrameSpanEvidence{SpanBytes: huge, Cur: &types.ChatFrameEvidence{EscrowId: "escrow-1", InferenceId: 1}},
	}))
	require.ErrorIs(t, err, ErrSignedErrorOversize)
	require.Equal(t, types.StatusFinished, sm.SnapshotState().Inferences[1].Status)

	votes := errorTimeoutVotes(t, hosts, 1, hash, []uint32{0, 2, 3})
	require.NoError(t, applySignedErrorDiff(t, sm, user, txErrorMiss(&types.MsgErrorMiss{
		InferenceId: 1, Votes: votes,
	})))
	state := sm.SnapshotState()
	require.Equal(t, types.StatusTimedOut, state.Inferences[1].Status)
	require.Equal(t, uint32(1), state.HostStats[slot].Missed)
}

func bytesRepeat(n int) []byte {
	out := make([]byte, n)
	for i := range out {
		out[i] = 'a'
	}
	return out
}
