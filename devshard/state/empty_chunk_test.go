package state

import (
	"bytes"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"devshard/signing"
	"devshard/types"
)

func signedSpan(t *testing.T, signer signing.Signer, body string) *types.ChatFrameSpanEvidence {
	t.Helper()
	return signedSpanAt(t, signer, "escrow-1", 1, []byte("prompt"), body)
}

func signedSpanAt(t *testing.T, signer signing.Signer, escrow string, inferenceID uint64, prompt []byte, body string) *types.ChatFrameSpanEvidence {
	t.Helper()
	raw := []byte(body)
	frame := signedErrorFrame(t, signer, escrow, inferenceID, prompt, raw)
	return &types.ChatFrameSpanEvidence{
		SpanBytes:   raw,
		ChunkHashes: [][]byte{types.ChatFrameChunkHash(raw, 0)},
		Cur:         frame,
	}
}

func allowSigner(signer signing.Signer) func(string) bool {
	return func(addr string) bool { return addr == signer.Address() }
}

func TestVerifyEmptyChunk_EmptyContentDataEventInSignedSpan(t *testing.T) {
	signer := testSigner(t)
	span := signedSpan(t, signer, "data: {\"choices\":[{\"delta\":{}}]}\n\n")
	fault, err := EmptyChunkFault(span, []byte("prompt"), 0, allowSigner(signer))
	require.NoError(t, err)
	require.Equal(t, types.ChallengeFault_CHALLENGE_FAULT_STRIKE, fault)
}

func TestVerifyEmptyChunk_SpilledIgnorableEventIsNotStrike(t *testing.T) {
	signer := testSigner(t)
	pad := strings.Repeat("q", types.ChatGzipCoalesceMax)
	body := `data: {"choices":[{"delta":{},"extra":"` + pad + `"}]}` + "\n\n"
	require.Greater(t, len(body), types.ChatGzipCoalesceMax)
	span := signedSpan(t, signer, body)
	fault, err := EmptyChunkFault(span, []byte("prompt"), 0, allowSigner(signer))
	require.NoError(t, err)
	require.Equal(t, types.ChallengeFault_CHALLENGE_FAULT_NONE, fault)
}

func TestVerifyEmptyChunk_SpilledIgnorableDoesNotBlockOtherStrike(t *testing.T) {
	signer := testSigner(t)
	pad := strings.Repeat("q", types.ChatGzipCoalesceMax)
	body := `data: {"choices":[{"delta":{},"extra":"` + pad + `"}]}` + "\n\n" +
		"data: {\"choices\":[{\"delta\":{}}]}\n\n"
	span := signedSpan(t, signer, body)
	fault, err := EmptyChunkFault(span, []byte("prompt"), 0, allowSigner(signer))
	require.NoError(t, err)
	require.Equal(t, types.ChallengeFault_CHALLENGE_FAULT_STRIKE, fault)
}

func TestVerifyEmptyChunk_RoleOnlyAndEmptyDelta(t *testing.T) {
	signer := testSigner(t)
	for _, body := range []string{
		"data: {\"choices\":[{\"delta\":{\"role\":\"assistant\",\"content\":\"\"}}]}\n\n",
		"data: {\"choices\":[{\"delta\":{\"content\":\"\"}}]}\n\n",
	} {
		span := signedSpan(t, signer, body)
		fault, err := EmptyChunkFault(span, []byte("prompt"), 0, allowSigner(signer))
		require.NoError(t, err)
		require.Equal(t, types.ChallengeFault_CHALLENGE_FAULT_STRIKE, fault, body)
	}
}

func TestVerifyEmptyChunk_OnlyDoneSpanIsStrike(t *testing.T) {
	signer := testSigner(t)
	span := signedSpan(t, signer, "data: [DONE]\n\n")
	fault, err := EmptyChunkFault(span, []byte("prompt"), 0, allowSigner(signer))
	require.NoError(t, err)
	require.Equal(t, types.ChallengeFault_CHALLENGE_FAULT_STRIKE, fault)
}

func TestVerifyEmptyChunk_OmittedPrevSigCannotSliceDone(t *testing.T) {
	signer := testSigner(t)
	span := slicedDoneSpan(t, signer, false)
	_, err := EmptyChunkFault(span, []byte("prompt"), 0, allowSigner(signer))
	require.Error(t, err)
}

func TestVerifyEmptyChunk_ExecutorSignedDoneOnlySpanIsStrike(t *testing.T) {
	signer := testSigner(t)
	span := slicedDoneSpan(t, signer, true)
	fault, err := EmptyChunkFault(span, []byte("prompt"), 0, allowSigner(signer))
	require.NoError(t, err)
	require.Equal(t, types.ChallengeFault_CHALLENGE_FAULT_STRIKE, fault)
}

func TestVerifyEmptyChunk_FinishThenDoneZeroContentIsNone(t *testing.T) {
	signer := testSigner(t)
	body := "data: {\"choices\":[{\"delta\":{},\"finish_reason\":\"stop\"}]}\n\n" + "data: [DONE]\n\n"
	span := signedSpan(t, signer, body)
	fault, err := EmptyChunkFault(span, []byte("prompt"), 0, allowSigner(signer))
	require.NoError(t, err)
	require.Equal(t, types.ChallengeFault_CHALLENGE_FAULT_NONE, fault)
}

func TestVerifyEmptyChunk_ContentThenDoneWithoutFinishIsNone(t *testing.T) {
	signer := testSigner(t)
	body := "data: {\"choices\":[{\"delta\":{\"content\":\"Hi\"}}]}\n\n" + "data: [DONE]\n\n"
	span := signedSpan(t, signer, body)
	fault, err := EmptyChunkFault(span, []byte("prompt"), 0, allowSigner(signer))
	require.NoError(t, err)
	require.Equal(t, types.ChallengeFault_CHALLENGE_FAULT_NONE, fault)
}

func TestVerifyEmptyChunk_ErrorBesideEmptyDataIsStrike(t *testing.T) {
	signer := testSigner(t)
	body := "data: {\"choices\":[{\"delta\":{}}]}\n\n" + "data: {\"error\":{\"message\":\"boom\"}}\n\n"
	span := signedSpan(t, signer, body)
	fault, err := EmptyChunkFault(span, []byte("prompt"), 0, allowSigner(signer))
	require.NoError(t, err)
	require.Equal(t, types.ChallengeFault_CHALLENGE_FAULT_STRIKE, fault)
}

func TestVerifyEmptyChunk_ErrorThenDoneIsNone(t *testing.T) {
	signer := testSigner(t)
	body := "data: {\"error\":{\"message\":\"boom\"}}\n\n" + "data: [DONE]\n\n"
	span := signedSpan(t, signer, body)
	fault, err := EmptyChunkFault(span, []byte("prompt"), 0, allowSigner(signer))
	require.NoError(t, err)
	require.Equal(t, types.ChallengeFault_CHALLENGE_FAULT_NONE, fault)
}

func TestVerifyEmptyChunk_CommentLineIsNotStrike(t *testing.T) {
	signer := testSigner(t)
	span := signedSpan(t, signer, ": keep-alive\n\n")
	fault, err := EmptyChunkFault(span, []byte("prompt"), 0, allowSigner(signer))
	require.NoError(t, err)
	require.Equal(t, types.ChallengeFault_CHALLENGE_FAULT_NONE, fault)
}

func TestVerifyEmptyChunk_FinishAndUsageEventsAreNotEmpty(t *testing.T) {
	signer := testSigner(t)
	body := "data: {\"usage\":{\"completion_tokens\":1}}\n\n"
	span := signedSpan(t, signer, body)
	fault, err := EmptyChunkFault(span, []byte("prompt"), 0, allowSigner(signer))
	require.NoError(t, err)
	require.Equal(t, types.ChallengeFault_CHALLENGE_FAULT_NONE, fault)
}

func TestVerifyEmptyChunk_BadSigOrBrokenHashChain(t *testing.T) {
	signer := testSigner(t)
	span := signedSpan(t, signer, "data: {\"choices\":[{\"delta\":{}}]}\n\n")
	span.Cur.Sig = []byte("bad")
	_, err := EmptyChunkFault(span, []byte("prompt"), 0, allowSigner(signer))
	require.Error(t, err)

	span = signedSpan(t, signer, "data: {\"choices\":[{\"delta\":{}}]}\n\n")
	span.SpanBytes = append([]byte("x"), span.SpanBytes...)
	_, err = EmptyChunkFault(span, []byte("prompt"), 0, allowSigner(signer))
	require.Error(t, err)
}

func TestVerifyEmptyChunk_ForgedMidstate(t *testing.T) {
	signer := testSigner(t)
	span := signedSpan(t, signer, "data: [DONE]\n\n")
	span.ChunkHashes[0][len(span.ChunkHashes[0])-1] ^= 0xff
	_, err := EmptyChunkFault(span, []byte("prompt"), 0, allowSigner(signer))
	require.Error(t, err)
}

func TestVerifyEmptyChunk_NoExecutorDial(t *testing.T) {
	signer := testSigner(t)
	span := signedSpan(t, signer, "data: [DONE]\n\n")
	fault, err := EmptyChunkFault(span, []byte("prompt"), 0, allowSigner(signer))
	require.NoError(t, err)
	require.Equal(t, types.ChallengeFault_CHALLENGE_FAULT_STRIKE, fault)
}

func TestApplyEmptyChunk_NoVotes(t *testing.T) {
	hosts := errorTimeoutHosts(t)
	sm, user := newTestSM(t, hosts, 10000)
	slot := applyStartConfirm(t, sm, user, hosts, 1)
	pre := sm.SnapshotState()
	span := signedSpan(t, hosts[slot], "data: {\"choices\":[{\"delta\":{}}]}\n\n")
	require.NoError(t, applySignedErrorDiff(t, sm, user, &types.DevshardTx{Tx: &types.DevshardTx_EmptyChunk{EmptyChunk: &types.MsgEmptyChunk{
		InferenceId: 1, EscrowId: "escrow-1", Span: span,
	}}}))
	state := sm.SnapshotState()
	require.Equal(t, types.StatusCancelled, state.Inferences[1].Status)
	require.Equal(t, uint32(1), state.HostStats[slot].Cancelled)
	require.Equal(t, uint32(0), state.HostStats[slot].Invalid)
	require.Equal(t, uint32(0), state.HostStats[slot].Missed)
	require.Equal(t, uint64(10000), state.Balance)
	require.Equal(t, pre.HostStats[slot].Cost, state.HostStats[slot].Cost)
}

func TestApplyEmptyChunk_SlicedDoneRefused(t *testing.T) {
	hosts := errorTimeoutHosts(t)
	sm, user := newTestSM(t, hosts, 10000)
	slot := applyStartConfirm(t, sm, user, hosts, 1)
	span := slicedDoneSpan(t, hosts[slot], false)
	before := sm.SnapshotState()
	err := applySignedErrorDiff(t, sm, user, &types.DevshardTx{Tx: &types.DevshardTx_EmptyChunk{EmptyChunk: &types.MsgEmptyChunk{
		InferenceId: 1, EscrowId: "escrow-1", Span: span,
	}}})
	require.Error(t, err)
	after := sm.SnapshotState()
	require.Equal(t, types.StatusStarted, after.Inferences[1].Status)
	require.Equal(t, before.Balance, after.Balance)
	require.Equal(t, before.HostStats[slot].Invalid, after.HostStats[slot].Invalid)
}

func TestApplyEmptyChunk_SecondCopyRefused(t *testing.T) {
	hosts := errorTimeoutHosts(t)
	sm, user := newTestSM(t, hosts, 10000)
	slot := applyStartConfirm(t, sm, user, hosts, 1)
	span := signedSpan(t, hosts[slot], "data: {\"choices\":[{\"delta\":{}}]}\n\n")
	tx := &types.DevshardTx{Tx: &types.DevshardTx_EmptyChunk{EmptyChunk: &types.MsgEmptyChunk{
		InferenceId: 1, EscrowId: "escrow-1", Span: span,
	}}}
	require.NoError(t, applySignedErrorDiff(t, sm, user, tx))
	before := sm.SnapshotState()

	err := applySignedErrorDiff(t, sm, user, tx)
	require.Error(t, err)
	after := sm.SnapshotState()
	require.Equal(t, types.StatusCancelled, after.Inferences[1].Status)
	require.Equal(t, before.HostStats[slot].Cancelled, after.HostStats[slot].Cancelled)
	require.Equal(t, before.HostStats[slot].Invalid, after.HostStats[slot].Invalid)
	require.Equal(t, before.Balance, after.Balance)
}

func TestApplyEmptyChunk_BadSpanRefused(t *testing.T) {
	hosts := errorTimeoutHosts(t)
	sm, user := newTestSM(t, hosts, 10000)
	slot := applyStartConfirm(t, sm, user, hosts, 1)
	span := signedSpan(t, hosts[slot], "data: [DONE]\n\n")
	span.Cur.Sig[0] ^= 0xff
	before := sm.SnapshotState()
	err := applySignedErrorDiff(t, sm, user, &types.DevshardTx{Tx: &types.DevshardTx_EmptyChunk{EmptyChunk: &types.MsgEmptyChunk{
		InferenceId: 1, EscrowId: "escrow-1", Span: span,
	}}})
	require.Error(t, err)
	after := sm.SnapshotState()
	require.Equal(t, types.StatusStarted, after.Inferences[1].Status)
	require.Equal(t, before.Balance, after.Balance)
	require.Equal(t, before.HostStats[slot].Invalid, after.HostStats[slot].Invalid)
}

func TestVerifyEmptyChunk_OpensOneChunkOfTheSignature(t *testing.T) {
	signer := testSigner(t)
	const escrow = "escrow-1"
	prompt := []byte("prompt")
	left := []byte("data: {\"choices\":[{\"delta\":{\"content\":\"a\"}}]}\n\n")
	empty := []byte("data: {\"choices\":[{\"delta\":{}}]}\n\n")
	right := []byte("data: {\"choices\":[{\"delta\":{\"content\":\"z\"}}]}\n\n")
	hashes := [][]byte{
		types.ChatFrameChunkHash(left, 0),
		types.ChatFrameChunkHash(empty, 0),
		types.ChatFrameChunkHash(right, 0),
	}
	content := types.ChatFrameCombine(types.ChatFrameSeed(escrow, 1, prompt), hashes)
	span := &types.ChatFrameSpanEvidence{
		SpanBytes:     empty,
		ChunkHashes:   hashes,
		RevealedIndex: 1,
		Cur:           signContentHash(t, signer, escrow, 1, content),
	}
	fault, err := EmptyChunkFault(span, prompt, 0, allowSigner(signer))
	require.NoError(t, err)
	require.Equal(t, types.ChallengeFault_CHALLENGE_FAULT_STRIKE, fault)
	require.Less(t, len(span.GetSpanBytes()), len(left)+len(empty)+len(right))

	span.ChunkHashes[0][0] ^= 0xff
	_, err = EmptyChunkFault(span, prompt, 0, allowSigner(signer))
	require.Error(t, err)
}

func TestApplyEmptyChunk_OversizedRevealedChunkRefused(t *testing.T) {
	hosts := errorTimeoutHosts(t)
	sm, user := newTestSM(t, hosts, 10000)
	slot := applyStartConfirm(t, sm, user, hosts, 1)
	body := bytes.Repeat([]byte("a"), types.RevealedChunkCap(0)+1)
	span := signedSpanAt(t, hosts[slot], "escrow-1", 1, []byte("prompt"), string(body))
	before := sm.SnapshotState()
	err := applySignedErrorDiff(t, sm, user, &types.DevshardTx{Tx: &types.DevshardTx_EmptyChunk{EmptyChunk: &types.MsgEmptyChunk{
		InferenceId: 1, EscrowId: "escrow-1", Span: span,
	}}})
	require.Error(t, err)
	after := sm.SnapshotState()
	require.Equal(t, types.StatusStarted, after.Inferences[1].Status)
	require.Equal(t, before.Balance, after.Balance)
	require.Equal(t, before.HostStats[slot].Invalid, after.HostStats[slot].Invalid)
}

func testSigner(t *testing.T) *signing.Secp256k1Signer {
	t.Helper()
	return errorTimeoutHosts(t)[0]
}

// slicedDoneSpan is a finish_reason event and then [DONE], submitted as a
// span whose bytes are only [DONE]. signPrev reports whether the executor
// signed the cut before [DONE].
func slicedDoneSpan(t *testing.T, signer signing.Signer, signPrev bool) *types.ChatFrameSpanEvidence {
	t.Helper()
	const escrow = "escrow-1"
	const inferenceID = 1
	prompt := []byte("prompt")
	finish := []byte("data: {\"choices\":[{\"delta\":{},\"finish_reason\":\"stop\"}]}\n\n")
	done := []byte("data: [DONE]\n\n")
	finishHash := types.ChatFrameChunkHash(finish, 0)
	doneHash := types.ChatFrameChunkHash(done, 0)
	prevContent := types.ChatFrameCombine(types.ChatFrameSeed(escrow, inferenceID, prompt), [][]byte{finishHash})
	curContent := types.ChatFrameCombine(prevContent, [][]byte{doneHash})
	prev := &types.ChatFrameEvidence{EscrowId: escrow, InferenceId: inferenceID, ContentHash: prevContent}
	if signPrev {
		prev = signContentHash(t, signer, escrow, inferenceID, prevContent)
	}
	return &types.ChatFrameSpanEvidence{
		Prev:          prev,
		SpanBytes:     done,
		ChunkHashes:   [][]byte{doneHash},
		RevealedIndex: 0,
		Cur:           signContentHash(t, signer, escrow, inferenceID, curContent),
	}
}

func TestVerifyEmptyChunk_CapFollowsJoin(t *testing.T) {
	signer := testSigner(t)
	narrow := emptyChunkBesideContent(40 << 10)
	wide := emptyChunkBesideContent(100 << 10)
	require.Greater(t, len(narrow), types.RevealedChunkCap(2))
	require.Less(t, len(narrow), types.RevealedChunkCap(0))
	require.Greater(t, len(wide), types.RevealedChunkCap(0))
	require.Less(t, len(wide), types.RevealedChunkCap(10))

	narrowSpan := signedSpan(t, signer, narrow)
	wideSpan := signedSpan(t, signer, wide)

	_, err := EmptyChunkFault(narrowSpan, []byte("prompt"), 2, allowSigner(signer))
	require.ErrorContains(t, err, "empty chunk exceeds the chunk cap")
	fault, err := EmptyChunkFault(narrowSpan, []byte("prompt"), 0, allowSigner(signer))
	require.NoError(t, err)
	require.Equal(t, types.ChallengeFault_CHALLENGE_FAULT_STRIKE, fault)

	_, err = EmptyChunkFault(wideSpan, []byte("prompt"), 0, allowSigner(signer))
	require.ErrorContains(t, err, "empty chunk exceeds the chunk cap")
	fault, err = EmptyChunkFault(wideSpan, []byte("prompt"), 10, allowSigner(signer))
	require.NoError(t, err)
	require.Equal(t, types.ChallengeFault_CHALLENGE_FAULT_STRIKE, fault)
	fault, err = EmptyChunkFault(wideSpan, []byte("prompt"), 80, allowSigner(signer))
	require.NoError(t, err)
	require.Equal(t, types.ChallengeFault_CHALLENGE_FAULT_STRIKE, fault)
}

func TestApplyEmptyChunk_CapFollowsJoin(t *testing.T) {
	narrow := emptyChunkBesideContent(40 << 10)
	wide := emptyChunkBesideContent(100 << 10)

	t.Run("join 2 refuses a chunk the default keeps", func(t *testing.T) {
		hosts := errorTimeoutHosts(t)
		sm, user := newTestSM(t, hosts, 10000)
		slot := applyStartConfirm(t, sm, user, hosts, 1)
		setChatFrameJoin(sm, 2)
		span := signedSpan(t, hosts[slot], narrow)
		err := applySignedErrorDiff(t, sm, user, emptyChunkTx(span))
		require.ErrorContains(t, err, "empty chunk exceeds the chunk cap")
		require.Equal(t, types.StatusStarted, sm.SnapshotState().Inferences[1].Status)

		sm, user = newTestSM(t, hosts, 10000)
		slot = applyStartConfirm(t, sm, user, hosts, 1)
		span = signedSpan(t, hosts[slot], narrow)
		require.NoError(t, applySignedErrorDiff(t, sm, user, emptyChunkTx(span)))
		state := sm.SnapshotState()
		require.Equal(t, types.StatusCancelled, state.Inferences[1].Status)
		require.Equal(t, uint32(1), state.HostStats[slot].Cancelled)
	})

	t.Run("join 10 and join 80 keep a chunk past the default cap", func(t *testing.T) {
		for _, join := range []uint32{10, 80} {
			hosts := errorTimeoutHosts(t)
			sm, user := newTestSM(t, hosts, 10000)
			slot := applyStartConfirm(t, sm, user, hosts, 1)
			setChatFrameJoin(sm, join)
			span := signedSpan(t, hosts[slot], wide)
			require.NoError(t, applySignedErrorDiff(t, sm, user, emptyChunkTx(span)))
			state := sm.SnapshotState()
			require.Equal(t, types.StatusCancelled, state.Inferences[1].Status, "join %d", join)
			require.Equal(t, uint32(1), state.HostStats[slot].Cancelled, "join %d", join)
		}
	})
}

func emptyChunkTx(span *types.ChatFrameSpanEvidence) *types.DevshardTx {
	return &types.DevshardTx{Tx: &types.DevshardTx_EmptyChunk{EmptyChunk: &types.MsgEmptyChunk{
		InferenceId: 1, EscrowId: "escrow-1", Span: span,
	}}}
}

func setChatFrameJoin(sm *StateMachine, join uint32) {
	sm.mu.Lock()
	sm.state.Config.ChatFrameJoin = join
	sm.mu.Unlock()
}

func emptyChunkBesideContent(extra int) string {
	return "data: {\"choices\":[{\"delta\":{}}]}\n\n" +
		"data: {\"choices\":[{\"delta\":{\"content\":\"" + strings.Repeat("q", extra) + "\"}}]}\n\n"
}

func signContentHash(t *testing.T, signer signing.Signer, escrow string, inferenceID uint64, sum []byte) *types.ChatFrameEvidence {
	t.Helper()
	preimage, err := types.CanonicalSignedBytes(&types.ChatFrameSignatureContent{
		EscrowId: escrow, InferenceId: inferenceID, ContentHash: sum,
	})
	require.NoError(t, err)
	full, err := signer.Sign(preimage)
	require.NoError(t, err)
	sig, err := signing.CompactSignature(full)
	require.NoError(t, err)
	return &types.ChatFrameEvidence{
		EscrowId: escrow, InferenceId: inferenceID, ContentHash: append([]byte(nil), sum...), Sig: sig,
	}
}
