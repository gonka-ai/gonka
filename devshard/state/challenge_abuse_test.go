package state

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"

	"devshard/signing"
	"devshard/types"
)

func TestChallenge_OfflineExecutor_StillSettles(t *testing.T) {
	t.Run("token count", func(t *testing.T) {
		hosts := errorTimeoutHosts(t)
		sm, user := newTestSM(t, hosts, 10000)
		slot := applyStartConfirm(t, sm, user, hosts, 1)
		fetcher := &offlinePayload{}
		tail := signedTail(t, hosts[slot], "escrow-1", 1, 10)
		fault, err := TokenCountFault(12, tail, "escrow-1", 1, allowSigner(hosts[slot]), fetcher)
		require.NoError(t, err)
		require.Equal(t, types.ChallengeFault_CHALLENGE_FAULT_STRIKE, fault)
		require.Zero(t, fetcher.calls)

		finish := signedFinish(t, hosts, 1, slot, 80, 12, []byte(errorTimeoutResponseHash))
		require.NoError(t, applySignedErrorDiff(t, sm, user,
			txFinish(finish),
			&types.DevshardTx{Tx: &types.DevshardTx_TokenCount{TokenCount: &types.MsgTokenCount{
				InferenceId: 1, EscrowId: "escrow-1", Frame: tail,
			}}},
		))
		st := sm.SnapshotState()
		require.Equal(t, types.StatusCancelled, st.Inferences[1].Status)
		require.Equal(t, uint32(1), st.HostStats[slot].Cancelled)
		require.Zero(t, st.HostStats[slot].Invalid)
		require.Zero(t, st.HostStats[slot].Failed)
		require.Zero(t, fetcher.calls)
	})
	t.Run("empty chunk", func(t *testing.T) {
		hosts := errorTimeoutHosts(t)
		sm, user := newTestSM(t, hosts, 10000)
		slot := applyStartConfirm(t, sm, user, hosts, 1)
		span := signedSpan(t, hosts[slot], "data: {\"choices\":[{\"delta\":{}}]}\n\n")
		require.NoError(t, applySignedErrorDiff(t, sm, user, &types.DevshardTx{Tx: &types.DevshardTx_EmptyChunk{EmptyChunk: &types.MsgEmptyChunk{
			InferenceId: 1, EscrowId: "escrow-1", Span: span,
		}}}))
		st := sm.SnapshotState()
		require.Equal(t, types.StatusCancelled, st.Inferences[1].Status)
		require.Zero(t, st.HostStats[slot].Failed)
		require.Zero(t, st.HostStats[slot].Invalid)
	})
}

func TestChallenge_ForgedChatFrameEvidence_NoInvalid(t *testing.T) {
	hosts := errorTimeoutHosts(t)
	sm, user := newTestSM(t, hosts, 10000)
	slot := applyStartConfirm(t, sm, user, hosts, 1)
	prompt := sm.SnapshotState().Inferences[1].PromptHash

	empty := signedSpan(t, hosts[slot], "data: {\"choices\":[{\"delta\":{}}]}\n\n")
	empty.Cur.Sig[0] ^= 0xff
	count := signedCountSpan(t, hosts[slot], "escrow-1", 1, prompt, nil, 0, []string{contentLine("a")}, []int64{1}, 2)
	count.Cur.Sig[0] ^= 0xff
	before := sm.SnapshotState()

	err := applySignedErrorDiff(t, sm, user, &types.DevshardTx{Tx: &types.DevshardTx_EmptyChunk{EmptyChunk: &types.MsgEmptyChunk{
		InferenceId: 1, EscrowId: "escrow-1", Span: empty,
	}}})
	require.Error(t, err)
	err = applySignedErrorDiff(t, sm, user, txSignedCount(&types.MsgSignedCount{InferenceId: 1, EscrowId: "escrow-1", Span: count}))
	require.Error(t, err)
	_, err = TokenCountFault(12, forgedTail(t, hosts[slot]), "escrow-1", 1, allowSigner(hosts[slot]), &offlinePayload{})
	require.Error(t, err)

	st := sm.SnapshotState()
	require.Equal(t, types.StatusStarted, st.Inferences[1].Status)
	require.Equal(t, before.HostStats[slot].Invalid, st.HostStats[slot].Invalid)
	require.Zero(t, st.HostStats[slot].Cancelled)
	require.Zero(t, st.HostStats[slot].Failed)
	require.Equal(t, before.Balance, st.Balance)
}

func TestChallenge_ReplayedFrameFromOtherInference_Rejected(t *testing.T) {
	hosts := errorTimeoutHosts(t)
	sm, user := newTestSM(t, hosts, 10000)
	slot := applyStartConfirm(t, sm, user, hosts, 1)
	prompt := sm.SnapshotState().Inferences[1].PromptHash
	span := signedSpanAt(t, hosts[slot], "escrow-1", 2, prompt, "data: {\"choices\":[{\"delta\":{}}]}\n\n")
	before := sm.SnapshotState()

	err := applySignedErrorDiff(t, sm, user, &types.DevshardTx{Tx: &types.DevshardTx_EmptyChunk{EmptyChunk: &types.MsgEmptyChunk{
		InferenceId: 1, EscrowId: "escrow-1", Span: span,
	}}})
	require.Error(t, err)
	_, err = TokenCountFault(12, signedTail(t, hosts[slot], "escrow-1", 2, 10), "escrow-1", 1, allowSigner(hosts[slot]), nil)
	require.Error(t, err)

	st := sm.SnapshotState()
	require.Equal(t, types.StatusStarted, st.Inferences[1].Status)
	require.Equal(t, before.HostStats[slot].Invalid, st.HostStats[slot].Invalid)
	require.Zero(t, st.HostStats[slot].Cancelled)
	require.Equal(t, before.Balance, st.Balance)
}

func TestChallenge_StaleFrameAsCur_Rejected(t *testing.T) {
	hosts := errorTimeoutHosts(t)
	sm, user := newTestSM(t, hosts, 10000)
	slot := applyStartConfirm(t, sm, user, hosts, 1)
	prompt := sm.SnapshotState().Inferences[1].PromptHash
	span := staleCurSpan(t, hosts[slot], prompt)
	before := sm.SnapshotState()

	err := applySignedErrorDiff(t, sm, user, &types.DevshardTx{Tx: &types.DevshardTx_EmptyChunk{EmptyChunk: &types.MsgEmptyChunk{
		InferenceId: 1, EscrowId: "escrow-1", Span: span,
	}}})
	require.Error(t, err)
	st := sm.SnapshotState()
	require.Equal(t, types.StatusStarted, st.Inferences[1].Status)
	require.Equal(t, before.HostStats[slot].Invalid, st.HostStats[slot].Invalid)
	require.Zero(t, st.HostStats[slot].Cancelled)
	require.Equal(t, before.Balance, st.Balance)
}

func staleCurSpan(t *testing.T, signer signing.Signer, prompt []byte) *types.ChatFrameSpanEvidence {
	t.Helper()
	first := []byte(contentLine("a"))
	second := []byte(contentLine("b"))
	body := append(append([]byte{}, first...), second...)
	cur := signedErrorFrame(t, signer, "escrow-1", 1, prompt, first)
	return &types.ChatFrameSpanEvidence{
		SpanBytes:            body,
		ChunkHashes:          [][]byte{types.ChatFrameChunkHash(first, 0), types.ChatFrameChunkHash(second, 0)},
		ChunkLengths:         []uint32{uint32(len(first)), uint32(len(second))},
		ChunkTimestampUnixMs: []int64{0, 0},
		Cur:                  cur,
	}
}

func forgedTail(t *testing.T, signer signing.Signer) *types.ChatFrameEvidence {
	t.Helper()
	tail := signedTail(t, signer, "escrow-1", 1, 10)
	tail.Sig[0] ^= 0xff
	return tail
}

type offlinePayload struct {
	calls int
}

func (o *offlinePayload) FetchPayload(uint64) ([]byte, error) {
	o.calls++
	return nil, fmt.Errorf("executor offline")
}
