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

func (r *recordingVotes) Get(context.Context, string, uint64, types.ChallengeKind) (*types.ChallengeVote, bool, error) {
	return nil, false, nil
}

func (r *recordingVotes) PutIfAbsent(_ context.Context, _ string, _ uint64, _ types.ChallengeKind, vote *types.ChallengeVote) (*types.ChallengeVote, error) {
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
		got, err := DecideChallenge("escrow-1", 1, finishedRec(), false, kind, nil, nil, nil, signer, 0, store)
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
		types.ChallengeKind_CHALLENGE_KIND_SIGNED_COUNT_MISMATCH,
		types.ChallengeKind_CHALLENGE_KIND_TOKEN_COUNT,
		types.ChallengeKind_CHALLENGE_KIND_CONTEXT_LIMIT,
		types.ChallengeKind_CHALLENGE_KIND_VALIDATION,
	}
	for _, kind := range unimplemented {
		got, err := DecideChallenge("escrow-1", 1, finishedRec(), false, kind, nil, nil, nil, signer, 0, nil)
		require.NoError(t, err)
		require.Equal(t, ChallengeCauseKindNotReady, got.Cause, kind.String())
		require.Nil(t, got.Vote)
	}

	restore := SetChallengeChecker(types.ChallengeKind_CHALLENGE_KIND_EMPTY_CHUNK, func(*types.InferenceRecord, *types.VerifyChallengeEvidence) (types.ChallengeFault, error) {
		return types.ChallengeFault_CHALLENGE_FAULT_NONE, nil
	})
	defer restore()
	store := &recordingVotes{}
	got, err := DecideChallenge("escrow-1", 7, finishedRec(), false, types.ChallengeKind_CHALLENGE_KIND_EMPTY_CHUNK, nil, nil, nil, signer, 0, store)
	require.NoError(t, err)
	require.Equal(t, ChallengeStatusVote, got.Status)
	require.NotEqual(t, ChallengeCauseKindNotReady, got.Cause)
	require.Equal(t, types.ChallengeFault_CHALLENGE_FAULT_NONE, got.Vote.GetFault())
	require.Len(t, store.votes, 1)

	still, err := DecideChallenge("escrow-1", 7, finishedRec(), false, types.ChallengeKind_CHALLENGE_KIND_TOKEN_COUNT, nil, nil, nil, signer, 0, store)
	require.NoError(t, err)
	require.Equal(t, ChallengeCauseKindNotReady, still.Cause)
	require.Len(t, store.votes, 1)
}

func TestVerifyChallenge_OversizeEvidenceRejected(t *testing.T) {
	signer := testutil.MustGenerateKey(t)
	ev := &types.VerifyChallengeEvidence{Evidence: &types.VerifyChallengeEvidence_Span{Span: &types.ChatFrameSpanEvidence{
		SpanBytes: bytes.Repeat([]byte{1}, MaxSpanEvidenceBytes+1),
	}}}
	got, err := DecideChallenge("escrow-1", 1, finishedRec(), false, types.ChallengeKind_CHALLENGE_KIND_EMPTY_CHUNK, ev, nil, nil, signer, 0, nil)
	require.NoError(t, err)
	require.Equal(t, ChallengeCauseOversizeEvidence, got.Cause)
	require.Nil(t, got.Vote)

	request := &types.VerifyChallengeEvidence{Evidence: &types.VerifyChallengeEvidence_Request{Request: &types.RequestEvidence{
		Request: []byte("body"),
	}}}
	got, err = DecideChallenge("escrow-1", 1, finishedRec(), false, types.ChallengeKind_CHALLENGE_KIND_TOKEN_COUNT, request, nil, nil, signer, 0, nil)
	require.NoError(t, err)
	require.Equal(t, ChallengeCauseRequestNotAllowed, got.Cause)

	allowed, err := DecideChallenge("escrow-1", 1, finishedRec(), false, types.ChallengeKind_CHALLENGE_KIND_CONTEXT_LIMIT, request, nil, nil, signer, 0, nil)
	require.NoError(t, err)
	require.Equal(t, ChallengeCauseKindNotReady, allowed.Cause)
}

type stubFinishVerifier struct{ err error }

func (s stubFinishVerifier) VerifyFinishProposerSig(*types.MsgFinishInference) error { return s.err }

func TestVerifyChallenge_SealedFinishedCopyIsRejected(t *testing.T) {
	signer := testutil.MustGenerateKey(t)
	store := &recordingVotes{}
	called := false
	restore := SetChallengeChecker(types.ChallengeKind_CHALLENGE_KIND_EMPTY_CHUNK, func(*types.InferenceRecord, *types.VerifyChallengeEvidence) (types.ChallengeFault, error) {
		called = true
		return types.ChallengeFault_CHALLENGE_FAULT_STRIKE, nil
	})
	defer restore()

	got, err := DecideChallenge("escrow-1", 1, finishedRec(), true, types.ChallengeKind_CHALLENGE_KIND_EMPTY_CHUNK, nil, nil, nil, signer, 0, store)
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
	restore := SetChallengeChecker(types.ChallengeKind_CHALLENGE_KIND_EMPTY_CHUNK, func(*types.InferenceRecord, *types.VerifyChallengeEvidence) (types.ChallengeFault, error) {
		return types.ChallengeFault_CHALLENGE_FAULT_STRIKE, nil
	})
	defer restore()

	got, err := DecideChallenge("escrow-1", 1, rec, false, types.ChallengeKind_CHALLENGE_KIND_EMPTY_CHUNK, nil, finish, stubFinishVerifier{}, signer, 0, nil)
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
	bad, err := DecideChallenge("escrow-1", 1, rec, false, types.ChallengeKind_CHALLENGE_KIND_EMPTY_CHUNK, nil, finish, stubFinishVerifier{err: errors.New("no")}, signer, 0, store)
	require.NoError(t, err)
	require.Equal(t, ChallengeCauseFinishSig, bad.Cause)
	require.Nil(t, bad.Vote)
	require.Empty(t, store.votes)
}

func TestVerifyChallenge_NoFinishIsPending(t *testing.T) {
	signer := signing.Signer(testutil.MustGenerateKey(t))
	got, err := DecideChallenge("escrow-1", 1, &types.InferenceRecord{Status: types.StatusStarted}, false, types.ChallengeKind_CHALLENGE_KIND_EMPTY_CHUNK, nil, nil, nil, signer, 0, nil)
	require.NoError(t, err)
	require.Equal(t, ChallengeStatusPending, got.Status)
	require.Nil(t, got.Vote)
}
