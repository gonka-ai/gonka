package host

import (
	"context"
	"crypto/sha256"
	"errors"
	"testing"

	"github.com/stretchr/testify/require"

	"devshard/internal/testutil"
	"devshard/signing"
	"devshard/types"
)

func validationRec(request []byte, output, maxTokens uint64) *types.InferenceRecord {
	sum := sha256.Sum256(request)
	return &types.InferenceRecord{
		Status:       types.StatusFinished,
		Model:        "llama",
		PromptHash:   sum[:],
		InputTokens:  80,
		OutputTokens: output,
		MaxTokens:    maxTokens,
		ResponseHash: []byte("response"),
	}
}

func validationEvidence(request, response []byte, epoch uint64) *types.VerifyChallengeEvidence {
	return &types.VerifyChallengeEvidence{Evidence: &types.VerifyChallengeEvidence_Validation{Validation: &types.ValidationEvidence{
		InferenceId: 1,
		Response:    response,
		Request:     request,
		Epoch:       epoch,
	}}}
}

func TestVerifyChallenge_ValidationKind_AckNotVote(t *testing.T) {
	body := []byte("data: {\"choices\":[{\"delta\":{\"content\":\"hi\"}}]}\n\n")
	rec := validationRec(nil, 1, 64)
	var calls int
	restore := SetValidationRunner(func(*types.InferenceRecord) error {
		calls++
		return nil
	})
	defer restore()
	got, err := DecideChallenge("escrow-1", 1, rec, false, types.ChallengeKind_CHALLENGE_KIND_VALIDATION,
		validationEvidence(nil, body, 0), nil, nil, testutilSigner(t), 0, &recordingVotes{}, nil, 0)
	require.NoError(t, err)
	require.Equal(t, ChallengeStatusAccepted, got.Status)
	require.Nil(t, got.Vote)
	require.Equal(t, 0, calls)
}

func TestVerifyChallenge_ValidationKind_RunsValidate(t *testing.T) {
	body := []byte("data: {\"choices\":[{\"delta\":{\"content\":\"hi\"}}]}\n\n")
	rec := validationRec(nil, 1, 64)
	var saw *types.InferenceRecord
	restore := SetValidationRunner(func(got *types.InferenceRecord) error {
		saw = got
		return nil
	})
	defer restore()
	got, err := DecideChallenge("escrow-1", 1, rec, false, types.ChallengeKind_CHALLENGE_KIND_VALIDATION,
		validationEvidence(nil, body, 0), nil, nil, testutilSigner(t), 0, nil, nil, 0)
	require.NoError(t, err)
	require.Equal(t, ChallengeStatusAccepted, got.Status)
	require.Nil(t, got.Vote)
	require.Nil(t, saw)
}

func TestVerifyChallenge_Validation_ReusesLeaseRules(t *testing.T) {
	empty := []byte("data: {\"error\":{\"message\":\"boom\"}}\n\n")
	rec := validationRec(nil, 0, 64)
	var calls int
	restore := SetValidationRunner(func(*types.InferenceRecord) error {
		calls++
		return nil
	})
	defer restore()
	got, err := DecideChallenge("escrow-1", 1, rec, false, types.ChallengeKind_CHALLENGE_KIND_VALIDATION,
		validationEvidence(nil, empty, 0), nil, nil, testutilSigner(t), 0, nil, nil, 0)
	require.NoError(t, err)
	require.Equal(t, ChallengeCauseEmptyResponse, got.Cause)
	require.Equal(t, 0, calls)

	tokens := []byte("data: {\"choices\":[{\"delta\":{\"content\":\"hi\"}}]}\n\n")
	rec.OutputTokens = 1
	_, err = DecideChallenge("escrow-1", 1, rec, false, types.ChallengeKind_CHALLENGE_KIND_VALIDATION,
		validationEvidence(nil, tokens, 0), nil, nil, testutilSigner(t), 0, nil, nil, 0)
	require.NoError(t, err)
	require.Equal(t, 0, calls)
}

func TestVerifyChallenge_ZeroTokenError_ReusesStep12Render(t *testing.T) {
	request := []byte(`{"model":"llama","messages":[]}`)
	renderer := &scriptRenderer{n: 10}
	installLimit(t, 40, "200", renderer)
	rec := validationRec(request, 0, 64)
	body := []byte("data: {\"error\":{\"message\":\"nope\"}}\n\n")
	var calls int
	restore := SetValidationRunner(func(*types.InferenceRecord) error {
		calls++
		return nil
	})
	defer restore()
	got, err := DecideChallenge("escrow-1", 1, rec, false, types.ChallengeKind_CHALLENGE_KIND_VALIDATION,
		validationEvidence(request, body, 40), nil, nil, testutilSigner(t), 0, nil, nil, 0)
	require.NoError(t, err)
	require.Equal(t, 1, renderer.hits)
	require.Equal(t, request, renderer.body)
	require.Equal(t, 0, calls)
	require.Equal(t, ChallengeStatusAccepted, got.Status)
	require.Equal(t, ChallengeCauseEmptyResponse, got.Cause)
	require.Nil(t, got.Vote)
}

func TestVerifyChallenge_ZeroTokenError_LegalStops(t *testing.T) {
	request := []byte(`{"model":"llama","messages":[{"role":"user","content":"long"}]}`)
	installLimit(t, 41, "100", &scriptRenderer{n: 200})
	rec := validationRec(request, 0, 64)
	body := []byte("data: {\"error\":{\"message\":\"context length exceeded\"}}\n\n")
	got, err := DecideChallenge("escrow-1", 1, rec, false, types.ChallengeKind_CHALLENGE_KIND_VALIDATION,
		validationEvidence(request, body, 41), nil, nil, testutilSigner(t), 0, nil, nil, 0)
	require.NoError(t, err)
	require.Equal(t, ChallengeStatusReject, got.Status)
	require.Equal(t, ChallengeCauseLegalRefusal, got.Cause)
	require.Nil(t, got.Vote)
}

func TestVerifyChallenge_ZeroTokenError_FitsCancels(t *testing.T) {
	request := []byte(`{"model":"llama","messages":[]}`)
	installLimit(t, 42, "200", &scriptRenderer{n: 10})
	rec := validationRec(request, 0, 64)
	body := []byte("data: {\"error\":{\"message\":\"crash\"}}\n\n")
	got, err := DecideChallenge("escrow-1", 1, rec, false, types.ChallengeKind_CHALLENGE_KIND_VALIDATION,
		validationEvidence(request, body, 42), nil, nil, testutilSigner(t), 0, nil, nil, 0)
	require.NoError(t, err)
	require.Equal(t, ChallengeStatusAccepted, got.Status)
	require.Equal(t, ChallengeCauseEmptyResponse, got.Cause)
	require.Nil(t, got.Vote)
}

func TestVerifyChallenge_ZeroTokenError_OutputClaimIsNotLegal(t *testing.T) {
	request := []byte(`{"model":"llama","messages":[{"role":"user","content":"long"}]}`)
	installLimit(t, 43, "100", &scriptRenderer{n: 200})
	rec := validationRec(request, 8, 64)
	body := []byte("data: {\"error\":{\"message\":\"context length exceeded\"}}\n\n")
	got, err := DecideChallenge("escrow-1", 1, rec, false, types.ChallengeKind_CHALLENGE_KIND_VALIDATION,
		validationEvidence(request, body, 43), nil, nil, testutilSigner(t), 0, nil, nil, 0)
	require.NoError(t, err)
	require.Equal(t, ChallengeCauseEmptyResponse, got.Cause)
	require.Nil(t, got.Vote)
}

func TestVerifyChallenge_ZeroTokenError_UnknownModelNearLimitAbstains(t *testing.T) {
	request := []byte(`{"model":"llama","messages":[]}`)
	installLimit(t, 44, "200", &scriptRenderer{n: 120})
	rec := validationRec(request, 0, 64)
	body := []byte("data: {\"error\":{\"message\":\"context length exceeded\"}}\n\n")
	got, err := DecideChallenge("escrow-1", 1, rec, false, types.ChallengeKind_CHALLENGE_KIND_VALIDATION,
		validationEvidence(request, body, 44), nil, nil, testutilSigner(t), 0, nil, nil, 0)
	require.NoError(t, err)
	require.Equal(t, ChallengeCauseContextLimitAbstain, got.Cause)
	require.Nil(t, got.Vote)
}

func TestVerifyChallenge_ZeroTokenError_RenderErrorStops(t *testing.T) {
	request := []byte(`{"model":"llama","messages":[]}`)
	installLimit(t, 45, "200", &scriptRenderer{err: errors.New("404")})
	rec := validationRec(request, 0, 64)
	body := []byte("data: {\"error\":{\"message\":\"nope\"}}\n\n")
	got, err := DecideChallenge("escrow-1", 1, rec, false, types.ChallengeKind_CHALLENGE_KIND_VALIDATION,
		validationEvidence(request, body, 45), nil, nil, testutilSigner(t), 0, nil, nil, 0)
	require.NoError(t, err)
	require.Equal(t, ChallengeCauseRenderError, got.Cause)
	require.Nil(t, got.Vote)
}

func TestVerifyChallenge_ZeroTokenError_UsesRecordMaxTokens(t *testing.T) {
	request := []byte(`{"model":"llama","messages":[]}`)
	installLimit(t, 46, "50", &scriptRenderer{n: 10})
	rec := validationRec(request, 0, 64)
	body := []byte("data: {\"error\":{\"message\":\"nope\"}}\n\n")
	got, err := DecideChallenge("escrow-1", 1, rec, false, types.ChallengeKind_CHALLENGE_KIND_VALIDATION,
		validationEvidence(request, body, 46), nil, nil, testutilSigner(t), 0, nil, nil, 0)
	require.NoError(t, err)
	require.Equal(t, ChallengeCauseLegalRefusal, got.Cause)
}

func TestVerifyChallenge_Empty200_FetchesPayloadNoML(t *testing.T) {
	body := []byte("data: [DONE]\n\n")
	rec := validationRec(nil, 0, 64)
	var calls int
	restore := SetValidationRunner(func(*types.InferenceRecord) error {
		calls++
		return nil
	})
	defer restore()
	got, err := DecideChallenge("escrow-1", 1, rec, false, types.ChallengeKind_CHALLENGE_KIND_VALIDATION,
		validationEvidence(nil, body, 0), nil, nil, testutilSigner(t), 0, nil, nil, 0)
	require.NoError(t, err)
	require.Equal(t, 0, calls)
	require.Equal(t, ChallengeCauseEmptyResponse, got.Cause)
	require.Nil(t, got.Vote)
}

func TestEnqueueValidationAck_QueuesOneJob(t *testing.T) {
	hosts := []*signing.Secp256k1Signer{testutil.MustGenerateKey(t), testutil.MustGenerateKey(t), testutil.MustGenerateKey(t)}
	user := testutil.MustGenerateKey(t)
	h := newTestHost(t, 0, hosts, user, 10000, 10)
	diff := testutil.SignDiff(t, user, "escrow-1", 1, []*types.DevshardTx{testutil.StartTx(1)})
	_, err := h.HandleRequest(context.Background(), HostRequest{Diffs: []types.Diff{diff}})
	require.NoError(t, err)
	h.validationQueue = make(chan validateJob, 1)

	h.NoteValidationAck(types.ChallengeKind_CHALLENGE_KIND_VALIDATION, ChallengeStatusAccepted, ChallengeCauseEmptyResponse, 1)
	require.Len(t, h.validationQueue, 0)

	h.NoteValidationAck(types.ChallengeKind_CHALLENGE_KIND_VALIDATION, ChallengeStatusAccepted, "", 1)
	job := <-h.validationQueue
	require.Equal(t, uint64(1), job.inferenceID)
}
