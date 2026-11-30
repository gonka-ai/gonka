package state

import (
	"testing"

	"github.com/stretchr/testify/require"

	"devshard/signing"
	"devshard/types"
)

func TestCancelledIsFinal(t *testing.T) {
	t.Run("empty chunk", func(t *testing.T) {
		sm, user, hosts, slot := cancelByEmptyChunk(t)
		prompt := sm.SnapshotState().Inferences[1].PromptHash
		same := &types.DevshardTx{Tx: &types.DevshardTx_EmptyChunk{EmptyChunk: &types.MsgEmptyChunk{
			InferenceId: 1, EscrowId: "escrow-1", Span: signedSpan(t, hosts[slot], "data: {\"choices\":[{\"delta\":{}}]}\n\n"),
		}}}
		other := txSignedCount(&types.MsgSignedCount{InferenceId: 1, EscrowId: "escrow-1", Span: signedCountSpan(t, hosts[slot], "escrow-1", 1, prompt, nil, 0,
			[]string{contentLine("a")}, []int64{1}, 2)})
		assertCancelledStays(t, sm, user, same, other)
	})
	t.Run("signed count", func(t *testing.T) {
		sm, user, hosts, slot := cancelBySignedCount(t)
		prompt := sm.SnapshotState().Inferences[1].PromptHash
		same := txSignedCount(&types.MsgSignedCount{InferenceId: 1, EscrowId: "escrow-1", Span: signedCountSpan(t, hosts[slot], "escrow-1", 1, prompt, nil, 0,
			[]string{contentLine("a")}, []int64{1}, 2)})
		other := &types.DevshardTx{Tx: &types.DevshardTx_EmptyChunk{EmptyChunk: &types.MsgEmptyChunk{
			InferenceId: 1, EscrowId: "escrow-1", Span: signedSpan(t, hosts[slot], "data: {\"choices\":[{\"delta\":{}}]}\n\n"),
		}}}
		assertCancelledStays(t, sm, user, same, other)
	})
}

func TestApplyCancelProof_SecondInOneDiffIsNoop(t *testing.T) {
	hosts := errorTimeoutHosts(t)
	slotSigner := func(t *testing.T) (*StateMachine, *signing.Secp256k1Signer, uint32) {
		t.Helper()
		sm, user := newTestSM(t, hosts, 10000)
		slot := applyStartConfirm(t, sm, user, hosts, 1)
		return sm, user, slot
	}
	emptyTx := func(slot uint32) *types.DevshardTx {
		return &types.DevshardTx{Tx: &types.DevshardTx_EmptyChunk{EmptyChunk: &types.MsgEmptyChunk{
			InferenceId: 1, EscrowId: "escrow-1", Span: signedSpan(t, hosts[slot], "data: {\"choices\":[{\"delta\":{}}]}\n\n"),
		}}}
	}
	countTx := func(slot uint32, prompt []byte, signed uint64) *types.DevshardTx {
		return txSignedCount(&types.MsgSignedCount{InferenceId: 1, EscrowId: "escrow-1", Span: signedCountSpan(t, hosts[slot], "escrow-1", 1, prompt, nil, 0,
			[]string{contentLine("a")}, []int64{1}, signed)})
	}
	assertCancelledOnce := func(t *testing.T, sm *StateMachine, before types.EscrowState, slot uint32) {
		t.Helper()
		after := sm.SnapshotState()
		require.Equal(t, types.StatusCancelled, after.Inferences[1].Status)
		require.Equal(t, before.Balance+before.Inferences[1].ReservedCost, after.Balance)
		require.Equal(t, uint32(1), after.HostStats[slot].Cancelled)
		require.Zero(t, after.HostStats[slot].Missed)
		require.Zero(t, after.HostStats[slot].Invalid)
	}

	t.Run("empty then signed count", func(t *testing.T) {
		sm, user, slot := slotSigner(t)
		before := sm.SnapshotState()
		err := applySignedErrorDiff(t, sm, user, emptyTx(slot), countTx(slot, before.Inferences[1].PromptHash, 2))
		require.NoError(t, err)
		assertCancelledOnce(t, sm, before, slot)
	})
	t.Run("signed count then empty", func(t *testing.T) {
		sm, user, slot := slotSigner(t)
		before := sm.SnapshotState()
		err := applySignedErrorDiff(t, sm, user, countTx(slot, before.Inferences[1].PromptHash, 2), emptyTx(slot))
		require.NoError(t, err)
		assertCancelledOnce(t, sm, before, slot)
	})
	t.Run("strike then a proof that is not a strike", func(t *testing.T) {
		sm, user, slot := slotSigner(t)
		before := sm.SnapshotState()
		err := applySignedErrorDiff(t, sm, user, emptyTx(slot), countTx(slot, before.Inferences[1].PromptHash, 1))
		require.NoError(t, err)
		assertCancelledOnce(t, sm, before, slot)
	})
}

func cancelByEmptyChunk(t *testing.T) (*StateMachine, *signing.Secp256k1Signer, []*signing.Secp256k1Signer, uint32) {
	t.Helper()
	hosts := errorTimeoutHosts(t)
	sm, user := newTestSM(t, hosts, 10000)
	slot := applyStartConfirm(t, sm, user, hosts, 1)
	span := signedSpan(t, hosts[slot], "data: {\"choices\":[{\"delta\":{}}]}\n\n")
	require.NoError(t, applySignedErrorDiff(t, sm, user, &types.DevshardTx{Tx: &types.DevshardTx_EmptyChunk{EmptyChunk: &types.MsgEmptyChunk{
		InferenceId: 1, EscrowId: "escrow-1", Span: span,
	}}}))
	require.Equal(t, types.StatusCancelled, sm.SnapshotState().Inferences[1].Status)
	return sm, user, hosts, slot
}

func cancelBySignedCount(t *testing.T) (*StateMachine, *signing.Secp256k1Signer, []*signing.Secp256k1Signer, uint32) {
	t.Helper()
	hosts := errorTimeoutHosts(t)
	sm, user := newTestSM(t, hosts, 10000)
	slot := applyStartConfirm(t, sm, user, hosts, 1)
	prompt := sm.SnapshotState().Inferences[1].PromptHash
	span := signedCountSpan(t, hosts[slot], "escrow-1", 1, prompt, nil, 0,
		[]string{contentLine("a")}, []int64{1}, 2)
	require.NoError(t, applySignedErrorDiff(t, sm, user, txSignedCount(&types.MsgSignedCount{
		InferenceId: 1, EscrowId: "escrow-1", Span: span,
	})))
	require.Equal(t, types.StatusCancelled, sm.SnapshotState().Inferences[1].Status)
	return sm, user, hosts, slot
}

func TestApplyCancelProof_OtherEscrowRefused(t *testing.T) {
	hosts := errorTimeoutHosts(t)
	sm, user := newTestSM(t, hosts, 10000)
	slot := applyStartConfirm(t, sm, user, hosts, 1)
	prompt := []byte("prompt")
	other := "other-escrow"
	before := sm.SnapshotState()

	foreignEmpty := signedSpanAt(t, hosts[slot], other, 1, prompt, "data: {\"choices\":[{\"delta\":{}}]}\n\n")
	foreignCount := signedCountSpan(t, hosts[slot], other, 1, prompt, nil, 0, []string{contentLine("a")}, []int64{1}, 2)
	foreignEnd := signedCountSpan(t, hosts[slot], other, 1, prompt, nil, 0, []string{contentLine("nope")}, []int64{1}, 1)
	markEndOfStream(t, hosts[slot], foreignEnd)

	home := signedSpan(t, hosts[slot], "data: {\"choices\":[{\"delta\":{}}]}\n\n")
	cases := []struct {
		name string
		tx   *types.DevshardTx
	}{
		{name: "empty chunk message", tx: &types.DevshardTx{Tx: &types.DevshardTx_EmptyChunk{EmptyChunk: &types.MsgEmptyChunk{
			InferenceId: 1, EscrowId: other, Span: home,
		}}}},
		{name: "empty chunk span", tx: &types.DevshardTx{Tx: &types.DevshardTx_EmptyChunk{EmptyChunk: &types.MsgEmptyChunk{
			InferenceId: 1, EscrowId: "escrow-1", Span: foreignEmpty,
		}}}},
		{name: "signed count span", tx: txSignedCount(&types.MsgSignedCount{
			InferenceId: 1, EscrowId: "escrow-1", Span: foreignCount,
		})},
		{name: "false end span", tx: txFalseEnd(&types.MsgFalseEnd{
			InferenceId: 1, EscrowId: "escrow-1", Span: foreignEnd,
		})},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := applySignedErrorDiff(t, sm, user, tc.tx)
			require.ErrorIs(t, err, types.ErrEscrowIDMismatch)
			after := sm.SnapshotState()
			require.Equal(t, types.StatusStarted, after.Inferences[1].Status)
			require.Equal(t, before.Balance, after.Balance)
			require.Zero(t, after.HostStats[slot].Cancelled)
		})
	}
}

func markEndOfStream(t *testing.T, signer signing.Signer, span *types.ChatFrameSpanEvidence) {
	t.Helper()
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
}

func assertCancelledStays(t *testing.T, sm *StateMachine, user *signing.Secp256k1Signer, again ...*types.DevshardTx) {
	t.Helper()
	before := sm.SnapshotState()
	slot := before.Inferences[1].ExecutorSlot
	refusals := []struct {
		name string
		tx   *types.DevshardTx
	}{
		{name: "finish", tx: txFinish(&types.MsgFinishInference{InferenceId: 1, EscrowId: "escrow-1"})},
		{name: "timeout", tx: &types.DevshardTx{Tx: &types.DevshardTx_TimeoutInference{TimeoutInference: &types.MsgTimeoutInference{
			InferenceId: 1, Reason: types.TimeoutReason_TIMEOUT_REASON_EXECUTION,
		}}}},
		{name: "challenge", tx: txChallenge(&types.MsgChallenge{InferenceId: 1, Kind: types.ChallengeKind_CHALLENGE_KIND_TOKEN_COUNT})},
		{name: "token_count", tx: &types.DevshardTx{Tx: &types.DevshardTx_TokenCount{TokenCount: &types.MsgTokenCount{
			InferenceId: 1, EscrowId: "escrow-1",
		}}}},
		{name: "validation", tx: &types.DevshardTx{Tx: &types.DevshardTx_Validation{Validation: &types.MsgValidation{
			InferenceId: 1, ValidatorSlot: 0, EscrowId: "escrow-1",
		}}}},
		{name: "validation_vote", tx: &types.DevshardTx{Tx: &types.DevshardTx_ValidationVote{ValidationVote: &types.MsgValidationVote{
			InferenceId: 1, VoterSlot: 0,
		}}}},
		{name: "error_miss", tx: txErrorMiss(&types.MsgErrorMiss{InferenceId: 1})},
		{name: "signed_error", tx: txSignedError(&types.MsgSignedError{InferenceId: 1})},
	}
	for _, extra := range again {
		name := "second_proof"
		switch extra.GetTx().(type) {
		case *types.DevshardTx_EmptyChunk:
			name = "second_empty_chunk"
		case *types.DevshardTx_SignedCount:
			name = "second_signed_count"
		}
		refusals = append(refusals, struct {
			name string
			tx   *types.DevshardTx
		}{name: name, tx: extra})
	}
	for _, refusal := range refusals {
		t.Run(refusal.name, func(t *testing.T) {
			err := applySignedErrorDiff(t, sm, user, refusal.tx)
			require.ErrorContains(t, err, terminalFollowUpError(refusal.tx, "cancelled is final"))
			if refusal.tx.GetChallenge() != nil {
				require.ErrorIs(t, err, types.ErrUnsupportedChallengeKind)
			}
			st := sm.SnapshotState()
			require.Equal(t, types.StatusCancelled, st.Inferences[1].Status)
			require.Equal(t, before.HostStats[slot].Cancelled, st.HostStats[slot].Cancelled)
			require.Equal(t, before.HostStats[slot].Missed, st.HostStats[slot].Missed)
			require.Equal(t, before.HostStats[slot].Invalid, st.HostStats[slot].Invalid)
			require.Equal(t, before.Balance, st.Balance)
		})
	}
}

// terminalFollowUpError is the refusal a later tx must produce. A bare
// MsgChallenge of a kind proved in the diff is refused before the record is
// loaded, so it never reaches the cancelled or failed finality check. The
// matching proof message still does.
func terminalFollowUpError(tx *types.DevshardTx, final string) string {
	if ch := tx.GetChallenge(); ch != nil {
		switch ch.GetKind() {
		case types.ChallengeKind_CHALLENGE_KIND_EMPTY_CHUNK,
			types.ChallengeKind_CHALLENGE_KIND_SIGNED_COUNT_MISMATCH,
			types.ChallengeKind_CHALLENGE_KIND_TOKEN_COUNT,
			types.ChallengeKind_CHALLENGE_KIND_CONTEXT_LIMIT:
			return "proved in the diff"
		}
	}
	return final
}
