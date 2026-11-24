package transport

import (
	"bytes"
	"context"
	"testing"

	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	"devshard/host"
	"devshard/internal/testutil"
	"devshard/signing"
	"devshard/types"
)

func TestSpanEvidenceBudget_DerivedFromJoinSignEvery(t *testing.T) {
	for _, pair := range [][2]uint32{{1, 1}, {5, 13}, {7, 11}} {
		join, every := pair[0], pair[1]
		want := int(every)*int(join)*types.ChatGzipCoalesceMax + types.SpanEvidenceSlack
		require.Equal(t, want, types.SpanEvidenceBudget(join, every))
	}
}

func TestSpanEvidenceBudget_DefaultsFitAbsolute(t *testing.T) {
	got := types.SpanEvidenceBudget(types.DefaultChatFrameJoin, types.DefaultChatFrameSignEvery)
	require.LessOrEqual(t, got, types.MaxSpanEvidenceAbsolute)
}

func TestSpanEvidenceBudget_RejectsScheduleOverAbsolute(t *testing.T) {
	require.Error(t, types.AdmitChatFrameSchedule(types.DefaultChatFrameJoin, 4096))
	require.NoError(t, types.AdmitChatFrameSchedule(types.DefaultChatFrameJoin, types.DefaultChatFrameSignEvery))
}

func TestSpanEvidenceBudget_RejectsWrappedProduct(t *testing.T) {
	// 1<<25 * 1<<25 * ChatGzipCoalesceMax is 2^64. An int multiply wraps to the slack.
	join, every := uint32(1<<25), uint32(1<<25)
	require.Greater(t, types.SpanEvidenceBudget(join, every), types.MaxSpanEvidenceAbsolute)
	require.Error(t, types.AdmitChatFrameSchedule(join, every))
	cfg := types.SessionConfig{ChatFrameJoin: 5, ChatFrameSignEvery: 13}
	require.Error(t, types.SetChatFrameSchedule(&cfg, join, every))
	require.Equal(t, uint32(5), cfg.ChatFrameJoin)
	require.Equal(t, uint32(13), cfg.ChatFrameSignEvery)

	// 1<<24 * 1<<25 * ChatGzipCoalesceMax is 2^63, which wraps negative in int.
	require.Error(t, types.AdmitChatFrameSchedule(1<<24, 1<<25))
	// The join*signEvery product itself does not fit in uint64.
	require.Error(t, types.AdmitChatFrameSchedule(^uint32(0), ^uint32(0)))
}

func TestSpanEvidenceBudget_RejectsAtSessionParamSet(t *testing.T) {
	cfg := types.SessionConfig{ChatFrameJoin: 5, ChatFrameSignEvery: 13}
	err := types.SetChatFrameSchedule(&cfg, 64, 4096)
	require.Error(t, err)
	require.Equal(t, uint32(5), cfg.ChatFrameJoin)
	require.Equal(t, uint32(13), cfg.ChatFrameSignEvery)
	require.NoError(t, types.SetChatFrameSchedule(&cfg, 5, 13))
	require.Equal(t, uint32(5), cfg.ChatFrameJoin)
}

func TestGateway_RetainsTailChatFrameEvidence(t *testing.T) {
	body := contentEvent("Hi") + finishEvent() + "data: [DONE]\n\n"
	v := verifySigned(t, body, 1, 0)
	snap := v.EvidenceSnapshot()
	require.NotNil(t, snap.Tail)
	require.Equal(t, "escrow-1", snap.Tail.EscrowId)
	require.Equal(t, uint64(1), snap.Tail.InferenceId)
	require.Len(t, snap.Tail.ContentHash, 32)
	require.NotEmpty(t, snap.Tail.Sig)
	require.Equal(t, uint64(1), snap.Tail.TokenCount)

	store := host.NewMemoryChallengeEvidenceStore()
	require.NoError(t, store.Apply(context.Background(), "escrow-1", 1, "executor-a", snap))
	got, ok, err := store.Get(context.Background(), "escrow-1", 1, "executor-a")
	require.NoError(t, err)
	require.True(t, ok)
	require.Equal(t, snap.Tail.ContentHash, got.Tail.ContentHash)
	require.Equal(t, snap.Tail.Sig, got.Tail.Sig)
}

func TestGateway_EvidenceMatchesTransportHelper(t *testing.T) {
	body := contentEvent("Hi") + finishEvent() + "data: [DONE]\n\n"
	key := testutil.MustGenerateKey(t)
	v := verifySignedKey(t, key, body, 1, 0)
	ev := NewChatFrameEvidence(v.tail.EscrowId, v.tail.InferenceId, v.tail.ContentHash, v.tail.TokenCount, v.tail.Sig)
	require.True(t, ev.Verify(key.PublicKeyBytes()))
}

func TestGateway_StreamCompleteFlag(t *testing.T) {
	full := contentEvent("Hi") + finishEvent() + "data: [DONE]\n\n"
	require.True(t, verifySigned(t, full, 1, 0).EvidenceSnapshot().Complete)
	require.False(t, verifySigned(t, contentEvent("Hi")+"data: [DONE]\n\n", 1, 0).EvidenceSnapshot().Complete)
	require.False(t, verifySigned(t, contentEvent("Hi")+finishEvent(), 1, 0).EvidenceSnapshot().Complete)

	cut := verifySigned(t, full, 1, 0)
	cut.NoteCut()
	require.False(t, cut.EvidenceSnapshot().Complete)

	unsigned := NewChatFrameVerifier("escrow-1", 1, testPromptHash, func(string) bool { return true })
	unsigned.Close()
	require.Nil(t, unsigned.EvidenceSnapshot().Tail)
}

func TestGateway_EmptyEventMarksOnlyTheSpanThatContainsIt(t *testing.T) {
	first := contentEvent("one")
	empty := emptyDeltaEvent()
	third := contentEvent("three")
	fourth := contentEvent("four")
	key := testutil.MustGenerateKey(t)
	signer := NewChatFrameSigner(key, "escrow-1", 1, testPromptHash)
	signer.add([]byte(first))
	sig1, n1, err := signer.sign(1, testChunkTime)
	require.NoError(t, err)
	signer.add([]byte(empty))
	sig2, n2, err := signer.sign(1, testChunkTime)
	require.NoError(t, err)
	signer.add([]byte(third))
	sig3, n3, err := signer.sign(2, testChunkTime)
	require.NoError(t, err)
	signer.add([]byte(fourth))
	sig4, n4, err := signer.sign(3, testChunkTime)
	require.NoError(t, err)

	v := NewChatFrameVerifier("escrow-1", 1, testPromptHash, func(addr string) bool { return addr == key.Address() })
	v.Frame(sig1, n1, 1, testChunkTime)
	v.Write([]byte(first))
	v.Frame(sig2, n2, 1, testChunkTime)
	v.Write([]byte(empty))
	v.Frame(sig3, n3, 2, testChunkTime)
	v.Write([]byte(third))
	// The empty event is classified after span 3 has already been signed.
	noteFinishedEvents(v, []byte(first+empty+third))
	require.Empty(t, v.spanFault)
	snap := v.EvidenceSnapshot()
	require.Len(t, snap.Violations, 1)
	require.Equal(t, []byte(empty), snap.Violations[0].SpanBytes)

	v.Frame(sig4, n4, 3, testChunkTime)
	v.Write([]byte(fourth))
	noteFinishedEvents(v, []byte(fourth))
	v.Close()
	snap = v.EvidenceSnapshot()
	require.Len(t, snap.Violations, 1)
	require.Equal(t, []byte(empty), snap.Violations[0].SpanBytes)
	require.Empty(t, v.spanFault)
}

func TestGateway_DoneOnlyChunkAfterFinishIsStrike(t *testing.T) {
	finish := finishEvent()
	done := "data: [DONE]\n\n"
	key := testutil.MustGenerateKey(t)
	signer := NewChatFrameSigner(key, "escrow-1", 1, testPromptHash)
	signer.add([]byte(finish))
	sig1, n1, err := signer.sign(0, testChunkTime)
	require.NoError(t, err)
	signer.add([]byte(done))
	sig2, n2, err := signer.sign(1, testChunkTime)
	require.NoError(t, err)

	v := NewChatFrameVerifier("escrow-1", 1, testPromptHash, func(addr string) bool { return addr == key.Address() })
	v.Frame(sig1, n1, 0, testChunkTime)
	v.Write([]byte(finish))
	v.Frame(sig2, n2, 1, testChunkTime)
	v.Write([]byte(done))
	noteFinishedEvents(v, []byte(finish+done))
	v.Close()

	snap := v.EvidenceSnapshot()
	require.Len(t, snap.Violations, 1)
	require.Equal(t, []byte(done), snap.Violations[0].SpanBytes)
}

func TestGateway_FinishAndDoneInOneChunkIsNotEmpty(t *testing.T) {
	body := finishEvent() + "data: [DONE]\n\n"
	key := testutil.MustGenerateKey(t)
	signer := NewChatFrameSigner(key, "escrow-1", 1, testPromptHash)
	signer.add([]byte(body))
	sig, n, err := signer.sign(1, testChunkTime)
	require.NoError(t, err)

	v := NewChatFrameVerifier("escrow-1", 1, testPromptHash, func(addr string) bool { return addr == key.Address() })
	v.Frame(sig, n, 1, testChunkTime)
	v.Write([]byte(body))
	noteFinishedEvents(v, []byte(body))
	v.Close()
	require.Empty(t, v.EvidenceSnapshot().Violations)
}

func TestGateway_EmptyEventInOpenSpanMarksThatSpan(t *testing.T) {
	empty := emptyDeltaEvent()
	next := contentEvent("next")
	key := testutil.MustGenerateKey(t)
	signer := NewChatFrameSigner(key, "escrow-1", 1, testPromptHash)
	signer.add([]byte(empty))
	sig1, n1, err := signer.sign(0, testChunkTime)
	require.NoError(t, err)
	signer.add([]byte(next))
	sig2, n2, err := signer.sign(1, testChunkTime)
	require.NoError(t, err)

	v := NewChatFrameVerifier("escrow-1", 1, testPromptHash, func(addr string) bool { return addr == key.Address() })
	v.Write([]byte(empty))
	v.NoteEvent([]byte(empty))
	require.Equal(t, "empty_chunk", v.spanFault)
	require.Empty(t, v.EvidenceSnapshot().Violations)

	v.Frame(sig1, n1, 0, testChunkTime)
	require.Empty(t, v.spanFault)
	snap := v.EvidenceSnapshot()
	require.Len(t, snap.Violations, 1)
	require.Equal(t, []byte(empty), snap.Violations[0].SpanBytes)

	v.Write([]byte(next))
	v.NoteEvent([]byte(next))
	v.Frame(sig2, n2, 1, testChunkTime)
	v.Close()
	snap = v.EvidenceSnapshot()
	require.Len(t, snap.Violations, 1)
	require.Equal(t, []byte(empty), snap.Violations[0].SpanBytes)
}

func TestGateway_DoneWithoutContentMarksOnlyItsSpan(t *testing.T) {
	done := "data: [DONE]\n\n"
	next := contentEvent("after")
	key := testutil.MustGenerateKey(t)
	signer := NewChatFrameSigner(key, "escrow-1", 1, testPromptHash)
	signer.add([]byte(done))
	sig1, n1, err := signer.sign(0, testChunkTime)
	require.NoError(t, err)
	signer.add([]byte(next))
	sig2, n2, err := signer.sign(1, testChunkTime)
	require.NoError(t, err)

	v := NewChatFrameVerifier("escrow-1", 1, testPromptHash, func(addr string) bool { return addr == key.Address() })
	v.Frame(sig1, n1, 0, testChunkTime)
	v.Write([]byte(done))
	v.Frame(sig2, n2, 1, testChunkTime)
	v.Write([]byte(next))
	noteFinishedEvents(v, []byte(done))
	require.Empty(t, v.spanFault)
	snap := v.EvidenceSnapshot()
	require.Len(t, snap.Violations, 1)
	require.Equal(t, []byte(done), snap.Violations[0].SpanBytes)
	noteFinishedEvents(v, []byte(next))
	v.Close()
	require.Len(t, v.EvidenceSnapshot().Violations, 1)
}

func TestGateway_SettledCleanSpanDropsBytes(t *testing.T) {
	first := contentEvent("one")
	second := contentEvent("two")
	key := testutil.MustGenerateKey(t)
	signer := NewChatFrameSigner(key, "escrow-1", 1, testPromptHash)
	signer.add([]byte(first))
	sig1, n1, err := signer.sign(1, testChunkTime)
	require.NoError(t, err)
	signer.add([]byte(second))
	sig2, n2, err := signer.sign(2, testChunkTime)
	require.NoError(t, err)

	v := NewChatFrameVerifier("escrow-1", 1, testPromptHash, func(addr string) bool { return addr == key.Address() })
	v.Frame(sig1, n1, 1, testChunkTime)
	v.Write([]byte(first))
	require.Equal(t, []byte(first), v.closedSpans[0].span.SpanBytes)
	v.NoteEvent([]byte(first))
	require.Equal(t, []byte(first), v.closedSpans[0].span.SpanBytes)
	require.NotNil(t, v.EvidenceSnapshot().Tail)

	v.Frame(sig2, n2, 2, testChunkTime)
	v.Write([]byte(second))
	require.Equal(t, []byte(second), v.closedSpans[1].span.SpanBytes)
	v.NoteEvent([]byte(second))
	v.Close()
	require.Empty(t, v.closedSpans[0].span.SpanBytes)
	require.Empty(t, v.closedSpans[1].span.SpanBytes)
	require.Empty(t, v.EvidenceSnapshot().Violations)
	require.NotNil(t, v.EvidenceSnapshot().Tail)
	require.Equal(t, uint64(2), v.EvidenceSnapshot().Tail.TokenCount)
}

func TestGateway_ViolationSpanKeepsBytesAfterCleanSpansDrop(t *testing.T) {
	first := contentEvent("one")
	empty := emptyDeltaEvent()
	third := contentEvent("three")
	key := testutil.MustGenerateKey(t)
	signer := NewChatFrameSigner(key, "escrow-1", 1, testPromptHash)
	signer.add([]byte(first))
	sig1, n1, err := signer.sign(1, testChunkTime)
	require.NoError(t, err)
	signer.add([]byte(empty))
	sig2, n2, err := signer.sign(1, testChunkTime)
	require.NoError(t, err)
	signer.add([]byte(third))
	sig3, n3, err := signer.sign(2, testChunkTime)
	require.NoError(t, err)

	v := NewChatFrameVerifier("escrow-1", 1, testPromptHash, func(addr string) bool { return addr == key.Address() })
	v.Frame(sig1, n1, 1, testChunkTime)
	v.Write([]byte(first))
	v.Frame(sig2, n2, 1, testChunkTime)
	v.Write([]byte(empty))
	v.Frame(sig3, n3, 2, testChunkTime)
	v.Write([]byte(third))
	noteFinishedEvents(v, []byte(first+empty+third))
	v.Close()

	require.Empty(t, v.closedSpans[0].span.SpanBytes)
	require.Equal(t, []byte(empty), v.closedSpans[1].span.SpanBytes)
	require.NotEmpty(t, v.closedSpans[1].span.ChunkHashes)
	require.Empty(t, v.closedSpans[2].span.SpanBytes)
	snap := v.EvidenceSnapshot()
	require.Len(t, snap.Violations, 1)
	require.Equal(t, []byte(empty), snap.Violations[0].SpanBytes)
	require.NotNil(t, snap.Tail)
}

func TestGateway_TailWritesCoalesceUntilTheNextFrame(t *testing.T) {
	first := contentEvent("one")
	second := contentEvent("two")
	key := testutil.MustGenerateKey(t)
	signer := NewChatFrameSigner(key, "escrow-1", 1, testPromptHash)
	signer.add([]byte(first))
	sig1, n1, err := signer.sign(1, testChunkTime)
	require.NoError(t, err)
	signer.add([]byte(second))
	sig2, n2, err := signer.sign(2, testChunkTime)
	require.NoError(t, err)

	var snaps []host.ChatEvidenceSnapshot
	v := NewChatFrameVerifier("escrow-1", 1, testPromptHash, func(addr string) bool { return addr == key.Address() })
	v.SetEvidenceSink(func(snap host.ChatEvidenceSnapshot) { snaps = append(snaps, snap) })
	v.Frame(sig1, n1, 1, testChunkTime)
	v.Frame(sig2, n2, 2, testChunkTime)
	v.Write([]byte(first + second))
	noteFinishedEvents(v, []byte(first+second))
	require.Empty(t, snaps)
	require.NotNil(t, v.tail)

	v.Frame([]byte{1}, n2+1, 2, testChunkTime)
	require.Len(t, snaps, 1)
	require.Equal(t, v.tail.ContentHash, snaps[0].Tail.ContentHash)
	require.False(t, snaps[0].Complete)
	v.Close()
	require.Len(t, snaps, 1)
}

func TestGateway_CloseWritesWhenCompleteChanges(t *testing.T) {
	body := contentEvent("Hi") + finishEvent() + "data: [DONE]\n\n"
	key := testutil.MustGenerateKey(t)
	signer := NewChatFrameSigner(key, "escrow-1", 1, testPromptHash)
	signer.add([]byte(body))
	sig, n, err := signer.sign(1, testChunkTime)
	require.NoError(t, err)

	var snaps []host.ChatEvidenceSnapshot
	v := NewChatFrameVerifier("escrow-1", 1, testPromptHash, func(addr string) bool { return addr == key.Address() })
	v.SetEvidenceSink(func(snap host.ChatEvidenceSnapshot) { snaps = append(snaps, snap) })
	v.Frame(sig, n, 1, testChunkTime)
	v.Write([]byte(body))
	v.flushTail()
	require.Len(t, snaps, 1)
	require.False(t, snaps[0].Complete)
	noteFinishedEvents(v, []byte(body))
	v.Close()
	require.Len(t, snaps, 2)
	require.True(t, snaps[1].Complete)
	require.Equal(t, snaps[0].Tail.ContentHash, snaps[1].Tail.ContentHash)
}

func TestGateway_ViolationWritesBeforeTheNextFrame(t *testing.T) {
	first := contentEvent("one")
	empty := emptyDeltaEvent()
	key := testutil.MustGenerateKey(t)
	signer := NewChatFrameSigner(key, "escrow-1", 1, testPromptHash)
	signer.add([]byte(first))
	sig1, n1, err := signer.sign(1, testChunkTime)
	require.NoError(t, err)
	signer.add([]byte(empty))
	sig2, n2, err := signer.sign(1, testChunkTime)
	require.NoError(t, err)

	var snaps []host.ChatEvidenceSnapshot
	v := NewChatFrameVerifier("escrow-1", 1, testPromptHash, func(addr string) bool { return addr == key.Address() })
	v.SetEvidenceSink(func(snap host.ChatEvidenceSnapshot) { snaps = append(snaps, snap) })
	v.Frame(sig1, n1, 1, testChunkTime)
	v.Write([]byte(first))
	noteFinishedEvents(v, []byte(first))
	require.Empty(t, snaps)
	v.Frame(sig2, n2, 1, testChunkTime)
	require.Len(t, snaps, 1)
	v.Write([]byte(empty))
	noteFinishedEvents(v, []byte(empty))
	require.Len(t, snaps, 2)
	require.Len(t, snaps[1].Violations, 1)
	require.Equal(t, []byte(empty), snaps[1].Violations[0].SpanBytes)
	v.Close()
	require.Len(t, snaps, 2)
}

func TestGateway_SpanCapturedAtViolation(t *testing.T) {
	second := contentEvent("two")
	v := verifyTwoSpans(t, contentEvent("one"), 1, second, 9)
	span := v.EvidenceSnapshot().Violations
	require.Len(t, span, 1)
	require.Equal(t, []byte(second), span[0].SpanBytes)
	require.NotNil(t, span[0].Prev)
}

func TestSpanChainHolds_StreamStartMidstate(t *testing.T) {
	body := contentEvent("Hi")
	v := verifySigned(t, body, 9, 0)
	span := v.EvidenceSnapshot().Violations[0]
	require.Nil(t, span.GetPrev())
	require.NoError(t, SpanChainHolds(span, testPromptHash))
	require.Error(t, SpanChainHolds(span, bytes.Repeat([]byte{9}, 32)))

	forged := proto.Clone(span).(*types.ChatFrameSpanEvidence)
	forged.ChunkHashes[0][0] ^= 0xff
	require.Error(t, SpanChainHolds(forged, testPromptHash))
}

func TestGateway_SpanMidstateVerifies(t *testing.T) {
	v := verifyTwoSpans(t, contentEvent("one"), 1, contentEvent("two"), 9)
	span := v.EvidenceSnapshot().Violations[0]
	require.NoError(t, SpanChainHolds(span, testPromptHash))
	require.Equal(t, types.ChatFrameChunkHash(span.GetSpanBytes(), span.GetRevealedTimestampUnixMs()), span.GetChunkHashes()[span.GetRevealedIndex()])
}

func TestGateway_AdmittedScheduleNeverDropsSpan(t *testing.T) {
	body := contentEvent("Hi") + finishEvent() + "data: [DONE]\n\n"
	v := verifySigned(t, body, 1, types.SpanEvidenceBudget(5, 13))
	require.Empty(t, v.EvidenceSnapshot().Overflow)
	require.NotNil(t, v.EvidenceSnapshot().Tail)
}

func TestGateway_NearBudgetSpanRetainedAndStrikeable(t *testing.T) {
	body := contentEvent("Hi")
	v := verifySigned(t, body, 9, len(body)+8)
	snap := v.EvidenceSnapshot()
	require.NotEmpty(t, snap.Violations)
	require.Less(t, len(snap.Violations[0].SpanBytes), len(body)+8)
	require.Empty(t, snap.Overflow)
}

func TestGateway_BudgetOverflowIsErrorNotSilentDrop(t *testing.T) {
	body := contentEvent("Hi") + contentEvent("there")
	key := testutil.MustGenerateKey(t)
	signer := NewChatFrameSigner(key, "escrow-1", 1, testPromptHash)
	signer.add([]byte(body))
	sig, n, err := signer.sign(2, testChunkTime)
	require.NoError(t, err)
	v := NewChatFrameVerifier("escrow-1", 1, testPromptHash, func(addr string) bool { return addr == key.Address() })
	v.SetSpanBudget(4)
	v.Frame(sig, n, 2, testChunkTime)
	v.Write([]byte(body))
	require.NotEmpty(t, v.EvidenceSnapshot().Overflow)
	require.Empty(t, v.EvidenceSnapshot().Violations)
	require.Empty(t, v.Check().Invalid)
}

func TestGateway_UnsignedStreamHasNoEvidence(t *testing.T) {
	store := host.NewMemoryChallengeEvidenceStore()
	_, ok, err := store.Get(context.Background(), "escrow-1", 1, "executor-a")
	require.NoError(t, err)
	require.False(t, ok)
}

func TestVerifySpan_OverBudgetEvidenceRejected(t *testing.T) {
	budget := types.SpanEvidenceBudget(0, 0)
	over := &types.VerifyChallengeEvidence{Evidence: &types.VerifyChallengeEvidence_Span{Span: &types.ChatFrameSpanEvidence{
		SpanBytes: make([]byte, budget+1),
	}}}
	require.Equal(t, host.ChallengeCauseOversizeEvidence, host.SpanBudgetCause(budget, over))
	under := &types.VerifyChallengeEvidence{Evidence: &types.VerifyChallengeEvidence_Span{Span: &types.ChatFrameSpanEvidence{
		SpanBytes: make([]byte, 8),
	}}}
	require.Empty(t, host.SpanBudgetCause(budget, under))
}

func emptyDeltaEvent() string {
	return "data: {\"choices\":[{\"delta\":{}}]}\n\n"
}

func finishEvent() string {
	return `data: {"choices":[{"delta":{},"finish_reason":"stop"}],"usage":{"completion_tokens":1}}` + "\n\n"
}

func verifySigned(t *testing.T, body string, count uint64, budget int) *ChatFrameVerifier {
	t.Helper()
	return verifySignedKey(t, testutil.MustGenerateKey(t), body, count, budget)
}

func verifySignedKey(t *testing.T, key *signing.Secp256k1Signer, body string, count uint64, budget int) *ChatFrameVerifier {
	t.Helper()
	signer := NewChatFrameSigner(key, "escrow-1", 1, testPromptHash)
	signer.add([]byte(body))
	sig, n, err := signer.sign(count, testChunkTime)
	require.NoError(t, err)
	v := NewChatFrameVerifier("escrow-1", 1, testPromptHash, func(addr string) bool { return addr == key.Address() })
	if budget > 0 {
		v.SetSpanBudget(budget)
	}
	v.Frame(sig, n, count, testChunkTime)
	v.Write([]byte(body))
	noteFinishedEvents(v, []byte(body))
	v.Close()
	return v
}

func verifyTwoSpans(t *testing.T, first string, count1 uint64, second string, count2 uint64) *ChatFrameVerifier {
	t.Helper()
	key := testutil.MustGenerateKey(t)
	signer := NewChatFrameSigner(key, "escrow-1", 1, testPromptHash)
	signer.add([]byte(first))
	sig1, n1, err := signer.sign(count1, testChunkTime)
	require.NoError(t, err)
	signer.add([]byte(second))
	sig2, n2, err := signer.sign(count2, testChunkTime)
	require.NoError(t, err)
	v := NewChatFrameVerifier("escrow-1", 1, testPromptHash, func(addr string) bool { return addr == key.Address() })
	v.Frame(sig1, n1, count1, testChunkTime)
	v.Write([]byte(first))
	noteFinishedEvents(v, []byte(first))
	v.Frame(sig2, n2, count2, testChunkTime)
	v.Write([]byte(second))
	noteFinishedEvents(v, []byte(second))
	v.Close()
	return v
}

func TestChatFrameVerifier_KeepsSignedPrefixUnderTheCap(t *testing.T) {
	v := NewChatFrameVerifier("escrow-1", 1, []byte("prompt"), func(string) bool { return true })
	body := []byte("data: {\"error\":{\"message\":\"boom\"}}\n\n")
	v.Write(body)
	require.Equal(t, body, v.EvidenceSnapshot().Prefix)
}

func TestChatFrameVerifier_DropsPrefixOverTheCap(t *testing.T) {
	v := NewChatFrameVerifier("escrow-1", 1, []byte("prompt"), func(string) bool { return true })
	v.Write(bytes.Repeat([]byte("a"), types.MaxSignedErrorProofBytes+1))
	require.Nil(t, v.EvidenceSnapshot().Prefix)
}
