package host

import (
	"bytes"
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"devshard/internal/testutil"
	"devshard/signing"
	"devshard/types"
)

type recordingVotes struct {
	votes []*types.ChallengeVote
}

func (r *recordingVotes) Get(context.Context, string, uint64, types.ChallengeKind, []byte) (*types.ChallengeVote, bool, error) {
	return nil, false, nil
}

func (r *recordingVotes) PutIfAbsent(_ context.Context, _ string, _ uint64, _ types.ChallengeKind, _ []byte, vote *types.ChallengeVote) (*types.ChallengeVote, error) {
	r.votes = append(r.votes, vote)
	return vote, nil
}

func (r *recordingVotes) PruneBefore(context.Context, time.Time) error { return nil }

func finishedRec() *types.InferenceRecord {
	return &types.InferenceRecord{
		Status:       types.StatusFinished,
		ResponseHash: testutil.TestResponseHash,
	}
}

func TestVerifyChallenge_UnsupportedKind(t *testing.T) {
	signer := testutil.MustGenerateKey(t)
	store := &recordingVotes{}
	for _, kind := range []types.ChallengeKind{types.ChallengeKind_CHALLENGE_KIND_UNSPECIFIED, 99} {
		got, err := DecideChallenge("escrow-1", 1, finishedRec(), false, kind, nil, nil, nil, signer, 0, store, nil, 0)
		require.NoError(t, err)
		require.Equal(t, ChallengeStatusReject, got.Status)
		require.Equal(t, ChallengeCauseUnsupportedKind, got.Cause)
		require.Nil(t, got.Vote)
	}
	require.Empty(t, store.votes)
}

func TestVerifyChallenge_KindNotReady_PerKind(t *testing.T) {
	signer := testutil.MustGenerateKey(t)
	unimplemented := []types.ChallengeKind{
		types.ChallengeKind_CHALLENGE_KIND_EMPTY_CHUNK,
	}
	for _, kind := range unimplemented {
		got, err := DecideChallenge("escrow-1", 1, finishedRec(), false, kind, nil, nil, nil, signer, 0, nil, nil, 0)
		require.NoError(t, err)
		require.Equal(t, ChallengeCauseKindNotReady, got.Cause, kind.String())
		require.Nil(t, got.Vote)
	}

	restore := SetChallengeChecker(types.ChallengeKind_CHALLENGE_KIND_EMPTY_CHUNK, func(*types.InferenceRecord, *types.VerifyChallengeEvidence, func(string) bool, int) (types.ChallengeFault, error) {
		return types.ChallengeFault_CHALLENGE_FAULT_NONE, nil
	})
	defer restore()
	store := &recordingVotes{}
	got, err := DecideChallenge("escrow-1", 7, finishedRec(), false, types.ChallengeKind_CHALLENGE_KIND_EMPTY_CHUNK, nil, nil, nil, signer, 0, store, nil, 0)
	require.NoError(t, err)
	require.Equal(t, ChallengeStatusVote, got.Status)
	require.NotEqual(t, ChallengeCauseKindNotReady, got.Cause)
	require.Equal(t, types.ChallengeFault_CHALLENGE_FAULT_NONE, got.Vote.GetFault())
	require.Len(t, store.votes, 1)

	still, err := DecideChallenge("escrow-1", 7, finishedRec(), false, types.ChallengeKind_CHALLENGE_KIND_CONTEXT_LIMIT, nil, nil, nil, signer, 0, store, nil, 0)
	require.NoError(t, err)
	require.Equal(t, ChallengeStatusReject, still.Status)
	require.Nil(t, still.Vote)
	require.Len(t, store.votes, 1)
}

func TestVerifyChallenge_OversizeEvidenceRejected(t *testing.T) {
	signer := testutil.MustGenerateKey(t)
	ev := &types.VerifyChallengeEvidence{Evidence: &types.VerifyChallengeEvidence_Span{Span: &types.ChatFrameSpanEvidence{
		SpanBytes: bytes.Repeat([]byte{1}, MaxSpanEvidenceBytes+1),
	}}}
	got, err := DecideChallenge("escrow-1", 1, finishedRec(), false, types.ChallengeKind_CHALLENGE_KIND_EMPTY_CHUNK, ev, nil, nil, signer, 0, nil, nil, 0)
	require.NoError(t, err)
	require.Equal(t, ChallengeCauseOversizeEvidence, got.Cause)
	require.Nil(t, got.Vote)

	request := &types.VerifyChallengeEvidence{Evidence: &types.VerifyChallengeEvidence_Request{Request: &types.RequestEvidence{
		Request: []byte("body"),
	}}}
	got, err = DecideChallenge("escrow-1", 1, finishedRec(), false, types.ChallengeKind_CHALLENGE_KIND_TOKEN_COUNT, request, nil, nil, signer, 0, nil, nil, 0)
	require.NoError(t, err)
	require.Equal(t, ChallengeCauseRequestNotAllowed, got.Cause)

	allowed, err := DecideChallenge("escrow-1", 1, finishedRec(), false, types.ChallengeKind_CHALLENGE_KIND_CONTEXT_LIMIT, request, nil, nil, signer, 0, nil, nil, 0)
	require.NoError(t, err)
	require.Equal(t, ChallengeCauseHashMismatch, allowed.Cause)
	require.NotEqual(t, ChallengeCauseRequestNotAllowed, allowed.Cause)
}

type stubFinishVerifier struct{ err error }

func (s stubFinishVerifier) VerifyFinishProposerSig(*types.MsgFinishInference) error { return s.err }

func TestVerifyChallenge_SealedFinishedCopyIsRejected(t *testing.T) {
	signer := testutil.MustGenerateKey(t)
	store := &recordingVotes{}
	called := false
	restore := SetChallengeChecker(types.ChallengeKind_CHALLENGE_KIND_EMPTY_CHUNK, func(*types.InferenceRecord, *types.VerifyChallengeEvidence, func(string) bool, int) (types.ChallengeFault, error) {
		called = true
		return types.ChallengeFault_CHALLENGE_FAULT_STRIKE, nil
	})
	defer restore()

	got, err := DecideChallenge("escrow-1", 1, finishedRec(), true, types.ChallengeKind_CHALLENGE_KIND_EMPTY_CHUNK, nil, nil, nil, signer, 0, store, nil, 0)
	require.NoError(t, err)
	require.Equal(t, ChallengeStatusReject, got.Status)
	require.Equal(t, ChallengeCauseSealed, got.Cause)
	require.Nil(t, got.Vote)
	require.False(t, called)
	require.Empty(t, store.votes)
}

func TestVerifyChallenge_StartedSignsSuppliedFinish(t *testing.T) {
	signer := testutil.MustGenerateKey(t)
	rec := &types.InferenceRecord{Status: types.StatusStarted, ExecutorSlot: 0}
	finish := &types.MsgFinishInference{
		InferenceId: 1, EscrowId: "escrow-1", ExecutorSlot: 0,
		ResponseHash: testutil.TestResponseHash,
	}
	restore := SetChallengeChecker(types.ChallengeKind_CHALLENGE_KIND_EMPTY_CHUNK, func(*types.InferenceRecord, *types.VerifyChallengeEvidence, func(string) bool, int) (types.ChallengeFault, error) {
		return types.ChallengeFault_CHALLENGE_FAULT_STRIKE, nil
	})
	defer restore()

	got, err := DecideChallenge("escrow-1", 1, rec, false, types.ChallengeKind_CHALLENGE_KIND_EMPTY_CHUNK, nil, finish, stubFinishVerifier{}, signer, 0, nil, nil, 0)
	require.NoError(t, err)
	require.Equal(t, ChallengeStatusVote, got.Status)
	require.Equal(t, types.StatusStarted, rec.Status)
	require.Empty(t, rec.ResponseHash)
	content := &types.ChallengeVoteContent{
		EscrowId: "escrow-1", InferenceId: 1,
		Kind: types.ChallengeKind_CHALLENGE_KIND_EMPTY_CHUNK, Fault: types.ChallengeFault_CHALLENGE_FAULT_STRIKE,
		ResponseHash: testutil.TestResponseHash,
	}
	data, err := types.CanonicalSignedBytes(content)
	require.NoError(t, err)
	recovered, err := signing.NewSecp256k1Verifier().RecoverAddress(data, got.Vote.Signature)
	require.NoError(t, err)
	require.Equal(t, signer.Address(), recovered)

	store := &recordingVotes{}
	bad, err := DecideChallenge("escrow-1", 1, rec, false, types.ChallengeKind_CHALLENGE_KIND_EMPTY_CHUNK, nil, finish, stubFinishVerifier{err: errors.New("no")}, signer, 0, store, nil, 0)
	require.NoError(t, err)
	require.Equal(t, ChallengeCauseFinishSig, bad.Cause)
	require.Nil(t, bad.Vote)
	require.Empty(t, store.votes)
}

func TestHostVerifyChallenge_TokenCount(t *testing.T) {
	executor := testutil.MustGenerateKey(t)
	voter := testutil.MustGenerateKey(t)
	tail := hostSignedTail(t, executor, "escrow-1", 1, 10)
	rec := finishedRec()
	rec.OutputTokens = 12
	store := &recordingVotes{}
	allowed := func(addr string) bool { return addr == executor.Address() }
	ev := &types.VerifyChallengeEvidence{Evidence: &types.VerifyChallengeEvidence_ChatFrame{ChatFrame: tail}}
	got, err := DecideChallenge("escrow-1", 1, rec, false, types.ChallengeKind_CHALLENGE_KIND_TOKEN_COUNT, ev, nil, nil, voter, 0, store, allowed, 0)
	require.NoError(t, err)
	require.Equal(t, ChallengeStatusVote, got.Status)
	require.Equal(t, types.ChallengeFault_CHALLENGE_FAULT_STRIKE, got.Vote.GetFault())
	require.Len(t, store.votes, 1)

	tail.Sig[0] ^= 0xff
	rejected, err := DecideChallenge("escrow-1", 1, rec, false, types.ChallengeKind_CHALLENGE_KIND_TOKEN_COUNT,
		&types.VerifyChallengeEvidence{Evidence: &types.VerifyChallengeEvidence_ChatFrame{ChatFrame: tail}},
		nil, nil, voter, 0, store, allowed, 0)
	require.NoError(t, err)
	require.Equal(t, ChallengeStatusReject, rejected.Status)
	require.Equal(t, ChallengeCauseHashMismatch, rejected.Cause)
	require.Nil(t, rejected.Vote)
	require.Len(t, store.votes, 1)
}

func hostSignedTail(t *testing.T, signer signing.Signer, escrow string, inferenceID, tokenCount uint64) *types.ChatFrameEvidence {
	t.Helper()
	sum := bytes.Repeat([]byte{0x11}, 32)
	preimage, err := types.CanonicalSignedBytes(&types.ChatFrameSignatureContent{
		EscrowId: escrow, InferenceId: inferenceID, ContentHash: sum, TokenCount: tokenCount, EndOfStream: true,
	})
	require.NoError(t, err)
	full, err := signer.Sign(preimage)
	require.NoError(t, err)
	sig, err := signing.CompactSignature(full)
	require.NoError(t, err)
	return &types.ChatFrameEvidence{
		EscrowId: escrow, InferenceId: inferenceID, ContentHash: sum, TokenCount: tokenCount, EndOfStream: true, Sig: sig,
	}
}

func TestHostVerifyChallenge_SignedCountMismatch(t *testing.T) {
	executor := testutil.MustGenerateKey(t)
	voter := testutil.MustGenerateKey(t)
	prompt := []byte("prompt")
	span := hostSignedCountSpan(t, executor, "escrow-1", 1, prompt, `data: {"choices":[{"delta":{"content":"a"}}]}`+"\n\n", 2)
	rec := finishedRec()
	rec.PromptHash = prompt
	store := &recordingVotes{}
	allowed := func(addr string) bool { return addr == executor.Address() }
	got, err := DecideChallenge("escrow-1", 1, rec, false, types.ChallengeKind_CHALLENGE_KIND_SIGNED_COUNT_MISMATCH,
		&types.VerifyChallengeEvidence{Evidence: &types.VerifyChallengeEvidence_Span{Span: span}},
		nil, nil, voter, 0, store, allowed, 0)
	require.NoError(t, err)
	require.Equal(t, ChallengeStatusVote, got.Status)
	require.Equal(t, types.ChallengeFault_CHALLENGE_FAULT_STRIKE, got.Vote.GetFault())
	require.Len(t, store.votes, 1)

	span.Cur.Sig[0] ^= 0xff
	rejected, err := DecideChallenge("escrow-1", 1, rec, false, types.ChallengeKind_CHALLENGE_KIND_SIGNED_COUNT_MISMATCH,
		&types.VerifyChallengeEvidence{Evidence: &types.VerifyChallengeEvidence_Span{Span: span}},
		nil, nil, voter, 0, store, allowed, 0)
	require.NoError(t, err)
	require.Equal(t, ChallengeStatusReject, rejected.Status)
	require.Equal(t, ChallengeCauseHashMismatch, rejected.Cause)
	require.Nil(t, rejected.Vote)
	require.Len(t, store.votes, 1)
}

func hostSignedCountSpan(t *testing.T, signer signing.Signer, escrow string, inferenceID uint64, prompt []byte, line string, tokenCount uint64) *types.ChatFrameSpanEvidence {
	t.Helper()
	chunk := []byte(line)
	sum := types.ChatFrameCombine(types.ChatFrameSeed(escrow, inferenceID, prompt), [][]byte{types.ChatFrameChunkHash(chunk, 1)})
	preimage, err := types.CanonicalSignedBytes(&types.ChatFrameSignatureContent{
		EscrowId: escrow, InferenceId: inferenceID, ContentHash: sum, TokenCount: tokenCount,
	})
	require.NoError(t, err)
	full, err := signer.Sign(preimage)
	require.NoError(t, err)
	sig, err := signing.CompactSignature(full)
	require.NoError(t, err)
	return &types.ChatFrameSpanEvidence{
		SpanBytes:            chunk,
		ChunkHashes:          [][]byte{types.ChatFrameChunkHash(chunk, 1)},
		ChunkLengths:         []uint32{uint32(len(chunk))},
		ChunkTimestampUnixMs: []int64{1},
		Cur: &types.ChatFrameEvidence{
			EscrowId: escrow, InferenceId: inferenceID, ContentHash: sum, TokenCount: tokenCount, Sig: sig,
		},
	}
}

func TestVerifyChallenge_NoFinishIsPending(t *testing.T) {
	signer := signing.Signer(testutil.MustGenerateKey(t))
	got, err := DecideChallenge("escrow-1", 1, &types.InferenceRecord{Status: types.StatusStarted}, false, types.ChallengeKind_CHALLENGE_KIND_EMPTY_CHUNK, nil, nil, nil, signer, 0, nil, nil, 0)
	require.NoError(t, err)
	require.Equal(t, ChallengeStatusPending, got.Status)
	require.Nil(t, got.Vote)
}
