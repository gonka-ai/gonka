package state

import (
	"bytes"
	"testing"

	"github.com/stretchr/testify/require"

	"devshard/internal/testutil"
	"devshard/signing"
	"devshard/types"
)

func TestVerifyFalseEnd_ContentMarkedAsEndIsStrike(t *testing.T) {
	signer := testSigner(t)
	span := falseEndSpan(t, signer, []byte("prompt"), []string{contentLine("a")}, []int64{1}, 1)
	fault, err := FalseEndFault(span, []byte("prompt"), types.SpanEvidenceBudget(0, 0), allowSigner(signer))
	require.NoError(t, err)
	require.Equal(t, types.ChallengeFault_CHALLENGE_FAULT_STRIKE, fault)
}

func TestVerifyFalseEnd_DoneIsNone(t *testing.T) {
	signer := testSigner(t)
	span := falseEndSpan(t, signer, []byte("prompt"), []string{contentLine("a"), "data: [DONE]\n\n"}, []int64{1, 2}, 1)
	fault, err := FalseEndFault(span, []byte("prompt"), types.SpanEvidenceBudget(0, 0), allowSigner(signer))
	require.NoError(t, err)
	require.Equal(t, types.ChallengeFault_CHALLENGE_FAULT_NONE, fault)
}

func TestVerifyFalseEnd_ErrorIsNone(t *testing.T) {
	signer := testSigner(t)
	span := falseEndSpan(t, signer, []byte("prompt"), []string{`data: {"error":{"message":"boom"}}` + "\n\n"}, []int64{1}, 0)
	fault, err := FalseEndFault(span, []byte("prompt"), types.SpanEvidenceBudget(0, 0), allowSigner(signer))
	require.NoError(t, err)
	require.Equal(t, types.ChallengeFault_CHALLENGE_FAULT_NONE, fault)
}

func TestVerifyFalseEnd_UnmarkedFrameIsRefused(t *testing.T) {
	signer := testSigner(t)
	span := signedCountSpan(t, signer, "escrow-1", 1, []byte("prompt"), nil, 0, []string{contentLine("a")}, []int64{1}, 1)
	_, err := FalseEndFault(span, []byte("prompt"), types.SpanEvidenceBudget(0, 0), allowSigner(signer))
	require.ErrorContains(t, err, "not marked")
}

func TestVerifyFalseEnd_OverBudgetRefusedBeforeScan(t *testing.T) {
	signer := testSigner(t)
	span := falseEndSpan(t, signer, []byte("prompt"), []string{contentLine("a")}, []int64{1}, 1)
	budget := types.SpanEvidenceBudget(0, 0)
	require.Less(t, budget+1, types.MaxSpanEvidenceAbsolute)
	span.SpanBytes = bytes.Repeat([]byte("x"), budget+1)
	_, err := FalseEndFault(span, []byte("prompt"), budget, allowSigner(signer))
	require.ErrorContains(t, err, "exceeds the evidence budget")
}

func TestApplyFalseEnd_Cancels(t *testing.T) {
	hosts := errorTimeoutHosts(t)
	sm, user := newTestSM(t, hosts, 10000)
	slot := applyStartConfirm(t, sm, user, hosts, 1)
	pre := sm.SnapshotState()
	reserved := pre.Inferences[1].ReservedCost
	prompt := pre.Inferences[1].PromptHash
	span := falseEndSpan(t, hosts[slot], prompt, []string{contentLine("a")}, []int64{1}, 1)

	nonce := sm.SnapshotState().LatestNonce + 1
	_, err := sm.ApplyDiff(testutil.SignDiff(t, user, "escrow-1", nonce, []*types.DevshardTx{txFalseEnd(&types.MsgFalseEnd{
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

	_, err = sm.ApplyDiff(testutil.SignDiff(t, user, "escrow-1", nonce+1, []*types.DevshardTx{txFalseEnd(&types.MsgFalseEnd{
		InferenceId: 1, EscrowId: "escrow-1",
		Span: span,
	})}))
	require.ErrorContains(t, err, "cancelled is final")
	require.Equal(t, uint32(1), sm.SnapshotState().HostStats[slot].Cancelled)
}

func TestApplyFalseEnd_OverScheduleBudgetRefused(t *testing.T) {
	hosts := errorTimeoutHosts(t)
	sm, user := newTestSM(t, hosts, 10000)
	slot := applyStartConfirm(t, sm, user, hosts, 1)
	prompt := sm.SnapshotState().Inferences[1].PromptHash
	span := falseEndSpan(t, hosts[slot], prompt, []string{contentLine("a")}, []int64{1}, 1)
	cfg := sm.Config()
	budget := types.SpanEvidenceBudget(cfg.ChatFrameJoin, cfg.ChatFrameSignEvery)
	require.Less(t, budget, types.MaxSpanEvidenceAbsolute)
	span.SpanBytes = bytes.Repeat([]byte("x"), budget+1)

	nonce := sm.SnapshotState().LatestNonce + 1
	_, err := sm.ApplyDiff(testutil.SignDiff(t, user, "escrow-1", nonce, []*types.DevshardTx{txFalseEnd(&types.MsgFalseEnd{
		InferenceId: 1, EscrowId: "escrow-1",
		Span: span,
	})}))
	require.ErrorContains(t, err, "exceeds the evidence budget")
	st := sm.SnapshotState()
	require.Equal(t, types.StatusStarted, st.Inferences[1].Status)
	require.Zero(t, st.HostStats[slot].Cancelled)
}

func falseEndSpan(t *testing.T, signer signing.Signer, prompt []byte, lines []string, times []int64, tokenCount uint64) *types.ChatFrameSpanEvidence {
	t.Helper()
	span := signedCountSpan(t, signer, "escrow-1", 1, prompt, nil, 0, lines, times, tokenCount)
	cur := span.GetCur()
	preimage, err := types.CanonicalSignedBytes(&types.ChatFrameSignatureContent{
		EscrowId: cur.GetEscrowId(), InferenceId: cur.GetInferenceId(),
		ContentHash: cur.GetContentHash(), TokenCount: cur.GetTokenCount(), EndOfStream: true,
	})
	require.NoError(t, err)
	full, err := signer.Sign(preimage)
	require.NoError(t, err)
	sig, err := signing.CompactSignature(full)
	require.NoError(t, err)
	cur.Sig = sig
	cur.EndOfStream = true
	return span
}

func txFalseEnd(msg *types.MsgFalseEnd) *types.DevshardTx {
	return &types.DevshardTx{Tx: &types.DevshardTx_FalseEnd{FalseEnd: msg}}
}
