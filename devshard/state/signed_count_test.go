package state

import (
	"bytes"
	"testing"

	"github.com/stretchr/testify/require"

	"devshard/internal/testutil"
	"devshard/signing"
	"devshard/types"
)

func TestVerifySignedCount_SpanHasFewerTokens(t *testing.T) {
	signer := testSigner(t)
	span := signedCountSpan(t, signer, "escrow-1", 1, []byte("prompt"), nil, 0,
		[]string{contentLine("a"), contentLine("b")}, []int64{1, 2}, 1)
	fault, err := SignedCountFault(span, []byte("prompt"), types.SpanEvidenceBudget(0, 0), allowSigner(signer))
	require.NoError(t, err)
	require.Equal(t, types.ChallengeFault_CHALLENGE_FAULT_STRIKE, fault)
}

func TestVerifySignedCount_SpanHasMoreTokens(t *testing.T) {
	signer := testSigner(t)
	span := signedCountSpan(t, signer, "escrow-1", 1, []byte("prompt"), nil, 0,
		[]string{contentLine("a")}, []int64{1}, 2)
	fault, err := SignedCountFault(span, []byte("prompt"), types.SpanEvidenceBudget(0, 0), allowSigner(signer))
	require.NoError(t, err)
	require.Equal(t, types.ChallengeFault_CHALLENGE_FAULT_STRIKE, fault)
}

func TestVerifySignedCount_Exact(t *testing.T) {
	signer := testSigner(t)
	span := signedCountSpan(t, signer, "escrow-1", 1, []byte("prompt"), nil, 0,
		[]string{contentLine("a"), contentLine("b")}, []int64{1, 2}, 2)
	fault, err := SignedCountFault(span, []byte("prompt"), types.SpanEvidenceBudget(0, 0), allowSigner(signer))
	require.NoError(t, err)
	require.Equal(t, types.ChallengeFault_CHALLENGE_FAULT_NONE, fault)

	prev := span.GetCur()
	next := signedCountSpan(t, signer, "escrow-1", 1, []byte("prompt"), prev, prev.GetTokenCount(),
		[]string{contentLine("c")}, []int64{3}, prev.GetTokenCount()+1)
	fault, err = SignedCountFault(next, []byte("prompt"), types.SpanEvidenceBudget(0, 0), allowSigner(signer))
	require.NoError(t, err)
	require.Equal(t, types.ChallengeFault_CHALLENGE_FAULT_NONE, fault)
}

func TestVerifySignedCount_FirstFrameAnchorsAtStreamStart(t *testing.T) {
	signer := testSigner(t)
	span := signedCountSpan(t, signer, "escrow-1", 1, []byte("prompt"), nil, 0,
		[]string{contentLine("a")}, []int64{7}, 1)
	require.Nil(t, span.GetPrev())
	fault, err := SignedCountFault(span, []byte("prompt"), types.SpanEvidenceBudget(0, 0), allowSigner(signer))
	require.NoError(t, err)
	require.Equal(t, types.ChallengeFault_CHALLENGE_FAULT_NONE, fault)
}

func TestVerifySignedCount_BadSigOrChain(t *testing.T) {
	signer := testSigner(t)
	prompt := []byte("prompt")
	span := signedCountSpan(t, signer, "escrow-1", 1, prompt, nil, 0,
		[]string{contentLine("a")}, []int64{1}, 1)
	span.Cur.Sig[0] ^= 0xff
	_, err := SignedCountFault(span, prompt, types.SpanEvidenceBudget(0, 0), allowSigner(signer))
	require.Error(t, err)

	span = signedCountSpan(t, signer, "escrow-1", 1, prompt, nil, 0,
		[]string{contentLine("a")}, []int64{1}, 1)
	span.SpanBytes[0] ^= 0xff
	_, err = SignedCountFault(span, prompt, types.SpanEvidenceBudget(0, 0), allowSigner(signer))
	require.Error(t, err)
}

func TestVerifySignedCount_TailAndErrorAreNone(t *testing.T) {
	signer := testSigner(t)
	prompt := []byte("prompt")
	done := signedCountSpan(t, signer, "escrow-1", 1, prompt, nil, 0,
		[]string{contentLine("a"), "data: [DONE]\n\n"}, []int64{1, 2}, 4)
	fault, err := SignedCountFault(done, prompt, types.SpanEvidenceBudget(0, 0), allowSigner(signer))
	require.NoError(t, err)
	require.Equal(t, types.ChallengeFault_CHALLENGE_FAULT_NONE, fault)

	errSpan := signedCountSpan(t, signer, "escrow-1", 1, prompt, nil, 0,
		[]string{`data: {"error":{"message":"boom","type":"server_error"}}` + "\n\n"}, []int64{1}, 3)
	fault, err = SignedCountFault(errSpan, prompt, types.SpanEvidenceBudget(0, 0), allowSigner(signer))
	require.NoError(t, err)
	require.Equal(t, types.ChallengeFault_CHALLENGE_FAULT_NONE, fault)
}

func TestVerifySignedCount_CloseBumpIsNone(t *testing.T) {
	signer := testSigner(t)
	prompt := []byte("prompt")
	span := signedCountSpan(t, signer, "escrow-1", 1, prompt, nil, 0, []string{
		contentLine("a"),
		"data: {\"usage\":{\"completion_tokens\":4}}\n\n",
	}, []int64{1, 2}, 4)
	fault, err := SignedCountFault(span, prompt, types.SpanEvidenceBudget(0, 0), allowSigner(signer))
	require.NoError(t, err)
	require.Equal(t, types.ChallengeFault_CHALLENGE_FAULT_NONE, fault)
}

func TestVerifySignedCount_UsageDoesNotHideExtraContent(t *testing.T) {
	signer := testSigner(t)
	prompt := []byte("prompt")
	span := signedCountSpan(t, signer, "escrow-1", 1, prompt, nil, 0, []string{
		contentLine("a"),
		contentLine("b"),
		"data: {\"usage\":{\"completion_tokens\":1}}\n\n",
	}, []int64{1, 2, 3}, 1)
	fault, err := SignedCountFault(span, prompt, types.SpanEvidenceBudget(0, 0), allowSigner(signer))
	require.NoError(t, err)
	require.Equal(t, types.ChallengeFault_CHALLENGE_FAULT_STRIKE, fault)
}

func TestVerifySignedCount_CountGoesBackwards(t *testing.T) {
	signer := testSigner(t)
	prompt := []byte("prompt")
	first := signedCountSpan(t, signer, "escrow-1", 1, prompt, nil, 0,
		[]string{contentLine("a")}, []int64{1}, 1)
	span := signedCountSpan(t, signer, "escrow-1", 1, prompt, first.GetCur(), 1,
		[]string{contentLine("b")}, []int64{2}, 0)
	fault, err := SignedCountFault(span, prompt, types.SpanEvidenceBudget(0, 0), allowSigner(signer))
	require.NoError(t, err)
	require.Equal(t, types.ChallengeFault_CHALLENGE_FAULT_STRIKE, fault)
}

func TestVerifySignedCount_OverBudgetRefusedBeforeScan(t *testing.T) {
	signer := testSigner(t)
	span := signedCountSpan(t, signer, "escrow-1", 1, []byte("prompt"), nil, 0,
		[]string{contentLine("a")}, []int64{1}, 2)
	budget := types.SpanEvidenceBudget(0, 0)
	require.Less(t, budget+1, types.MaxSpanEvidenceAbsolute)
	span.SpanBytes = bytes.Repeat([]byte("x"), budget+1)
	_, err := SignedCountFault(span, []byte("prompt"), budget, allowSigner(signer))
	require.ErrorContains(t, err, "exceeds the evidence budget")
}

func TestApplySignedCount_Cancels(t *testing.T) {
	hosts := errorTimeoutHosts(t)
	sm, user := newTestSM(t, hosts, 10000)
	slot := applyStartConfirm(t, sm, user, hosts, 1)
	pre := sm.SnapshotState()
	reserved := pre.Inferences[1].ReservedCost
	prompt := pre.Inferences[1].PromptHash
	span := signedCountSpan(t, hosts[slot], "escrow-1", 1, prompt, nil, 0,
		[]string{contentLine("a")}, []int64{1}, 2)

	nonce := sm.SnapshotState().LatestNonce + 1
	_, err := sm.ApplyDiff(testutil.SignDiff(t, user, "escrow-1", nonce, []*types.DevshardTx{txSignedCount(&types.MsgSignedCount{
		InferenceId: 1, EscrowId: "escrow-1",
		Span: span,
	})}))
	require.NoError(t, err)

	st := sm.SnapshotState()
	require.Equal(t, types.StatusCancelled, st.Inferences[1].Status)
	require.Equal(t, pre.Balance+reserved, st.Balance)
	require.Equal(t, uint32(1), st.HostStats[slot].Cancelled)
	require.Zero(t, st.HostStats[slot].Missed)
	require.Zero(t, st.HostStats[slot].Invalid)
}

func TestApplySignedCount_OverScheduleBudgetRefused(t *testing.T) {
	hosts := errorTimeoutHosts(t)
	sm, user := newTestSM(t, hosts, 10000)
	slot := applyStartConfirm(t, sm, user, hosts, 1)
	prompt := sm.SnapshotState().Inferences[1].PromptHash
	span := signedCountSpan(t, hosts[slot], "escrow-1", 1, prompt, nil, 0,
		[]string{contentLine("a")}, []int64{1}, 2)
	cfg := sm.Config()
	budget := types.SpanEvidenceBudget(cfg.ChatFrameJoin, cfg.ChatFrameSignEvery)
	require.Less(t, budget, types.MaxSpanEvidenceAbsolute)
	span.SpanBytes = bytes.Repeat([]byte("x"), budget+1)

	nonce := sm.SnapshotState().LatestNonce + 1
	_, err := sm.ApplyDiff(testutil.SignDiff(t, user, "escrow-1", nonce, []*types.DevshardTx{txSignedCount(&types.MsgSignedCount{
		InferenceId: 1, EscrowId: "escrow-1",
		Span: span,
	})}))
	require.ErrorContains(t, err, "exceeds the evidence budget")
	st := sm.SnapshotState()
	require.Equal(t, types.StatusStarted, st.Inferences[1].Status)
	require.Zero(t, st.HostStats[slot].Cancelled)
}

func TestApplySignedCount_ExactIsRefused(t *testing.T) {
	hosts := errorTimeoutHosts(t)
	sm, user := newTestSM(t, hosts, 10000)
	slot := applyStartConfirm(t, sm, user, hosts, 1)
	prompt := sm.SnapshotState().Inferences[1].PromptHash
	span := signedCountSpan(t, hosts[slot], "escrow-1", 1, prompt, nil, 0,
		[]string{contentLine("a")}, []int64{1}, 1)
	nonce := sm.SnapshotState().LatestNonce + 1
	_, err := sm.ApplyDiff(testutil.SignDiff(t, user, "escrow-1", nonce, []*types.DevshardTx{txSignedCount(&types.MsgSignedCount{
		InferenceId: 1, EscrowId: "escrow-1",
		Span: span,
	})}))
	require.Error(t, err)
	st := sm.SnapshotState()
	require.Equal(t, types.StatusStarted, st.Inferences[1].Status)
	require.Zero(t, st.HostStats[slot].Cancelled)
}

func txSignedCount(msg *types.MsgSignedCount) *types.DevshardTx {
	return &types.DevshardTx{Tx: &types.DevshardTx_SignedCount{SignedCount: msg}}
}

func TestApplyChallenge_SignedCountInvalidates(t *testing.T) {
	hosts := errorTimeoutHosts(t)
	sm, user := newTestSM(t, hosts, 10000)
	slot := applyStartConfirm(t, sm, user, hosts, 1)
	pre := sm.SnapshotState()

	votes := challengeVotes(t, hosts, 1, types.ChallengeKind_CHALLENGE_KIND_SIGNED_COUNT_MISMATCH, nil, []uint32{0, 2, 3})
	nonce := sm.SnapshotState().LatestNonce + 1
	_, err := sm.ApplyDiff(testutil.SignDiff(t, user, "escrow-1", nonce, []*types.DevshardTx{txChallenge(&types.MsgChallenge{
		InferenceId: 1,
		Kind:        types.ChallengeKind_CHALLENGE_KIND_SIGNED_COUNT_MISMATCH,
		Votes:       votes,
	})}))
	require.ErrorIs(t, err, types.ErrUnsupportedChallengeKind)

	st := sm.SnapshotState()
	require.Equal(t, types.StatusStarted, st.Inferences[1].Status)
	require.Equal(t, pre.Balance, st.Balance)
	require.Zero(t, st.HostStats[slot].Invalid)
	require.Zero(t, st.HostStats[slot].Cancelled)
}

func contentLine(text string) string {
	return `data: {"choices":[{"delta":{"content":"` + text + `"}}]}` + "\n\n"
}

func signedCountSpan(t *testing.T, signer signing.Signer, escrow string, inferenceID uint64, prompt []byte, prev *types.ChatFrameEvidence, prevCount uint64, lines []string, times []int64, tokenCount uint64) *types.ChatFrameSpanEvidence {
	t.Helper()
	require.Equal(t, len(lines), len(times))
	chunks := make([][]byte, len(lines))
	hashes := make([][]byte, len(lines))
	lengths := make([]uint32, len(lines))
	var body []byte
	for i, line := range lines {
		chunks[i] = []byte(line)
		body = append(body, chunks[i]...)
		hashes[i] = types.ChatFrameChunkHash(chunks[i], times[i])
		lengths[i] = uint32(len(chunks[i]))
	}
	var seed []byte
	if prev != nil && len(prev.GetContentHash()) > 0 {
		seed = prev.GetContentHash()
	} else {
		seed = types.ChatFrameSeed(escrow, inferenceID, prompt)
	}
	sum := types.ChatFrameCombine(seed, hashes)
	cur := signCountedFrame(t, signer, escrow, inferenceID, sum, tokenCount)
	span := &types.ChatFrameSpanEvidence{
		Prev:                 prev,
		SpanBytes:            body,
		ChunkHashes:          hashes,
		Cur:                  cur,
		ChunkLengths:         lengths,
		ChunkTimestampUnixMs: append([]int64(nil), times...),
	}
	if prev != nil {
		require.Equal(t, prevCount, prev.GetTokenCount())
	}
	return span
}

func signCountedFrame(t *testing.T, signer signing.Signer, escrow string, inferenceID uint64, sum []byte, tokenCount uint64) *types.ChatFrameEvidence {
	t.Helper()
	preimage, err := types.CanonicalSignedBytes(&types.ChatFrameSignatureContent{
		EscrowId: escrow, InferenceId: inferenceID, ContentHash: sum, TokenCount: tokenCount,
	})
	require.NoError(t, err)
	full, err := signer.Sign(preimage)
	require.NoError(t, err)
	sig, err := signing.CompactSignature(full)
	require.NoError(t, err)
	return &types.ChatFrameEvidence{
		EscrowId: escrow, InferenceId: inferenceID, ContentHash: append([]byte(nil), sum...),
		TokenCount: tokenCount, Sig: sig,
	}
}
