package host

import (
	"bytes"
	"context"
	"crypto/sha256"
	"testing"

	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	"devshard/internal/testutil"
	"devshard/signing"
	"devshard/state"
	"devshard/types"
)

type scriptRenderer struct {
	n    int
	err  error
	body []byte
	hits int
}

func (s *scriptRenderer) CountPrompt(_ context.Context, body []byte) (int, error) {
	s.hits++
	s.body = append([]byte(nil), body...)
	return s.n, s.err
}

func contextRec(request []byte, input, maxTokens uint64) *types.InferenceRecord {
	sum := sha256.Sum256(request)
	return &types.InferenceRecord{
		Status:      types.StatusFinished,
		Model:       "llama",
		PromptHash:  sum[:],
		InputTokens: input,
		MaxTokens:   maxTokens,
	}
}

func installLimit(t *testing.T, epoch uint64, limit string, renderer PromptRenderer) {
	t.Helper()
	restoreArgs := SetContextLimitArgs(func(gotEpoch uint64, _ string) []string {
		if gotEpoch == epoch {
			return []string{"--max-model-len", limit}
		}
		return nil
	})
	restoreRender := SetContextLimitRenderer(renderer)
	t.Cleanup(restoreArgs)
	t.Cleanup(restoreRender)
}

func TestContextLimitRecount_MatchesFinishIsNone(t *testing.T) {
	request := []byte(`{"model":"llama","messages":[{"role":"user","content":"hi"}]}`)
	installLimit(t, 12, "100", &scriptRenderer{n: 80})
	rec := contextRec(request, 80, 64)
	ev := &types.VerifyChallengeEvidence{Evidence: &types.VerifyChallengeEvidence_Request{Request: &types.RequestEvidence{
		Request: request, Model: "llama", Epoch: 12,
	}}}
	got, err := DecideChallenge("escrow-1", 1, rec, false, types.ChallengeKind_CHALLENGE_KIND_CONTEXT_LIMIT, ev, nil, nil, testutilSigner(t), 0, nil, nil, 0)
	require.NoError(t, err)
	require.Equal(t, types.ChallengeFault_CHALLENGE_FAULT_NONE, got.Vote.GetFault())
}

func TestContextLimitRecount_FinishInflatedIsStrike(t *testing.T) {
	request := []byte(`{"model":"llama","messages":[{"role":"user","content":"hi"}]}`)
	installLimit(t, 13, "100", &scriptRenderer{n: 10})
	rec := contextRec(request, 80, 64)
	ev := &types.VerifyChallengeEvidence{Evidence: &types.VerifyChallengeEvidence_Request{Request: &types.RequestEvidence{
		Request: request, Model: "llama", Epoch: 13,
	}}}
	got, err := DecideChallenge("escrow-1", 1, rec, false, types.ChallengeKind_CHALLENGE_KIND_CONTEXT_LIMIT, ev, nil, nil, testutilSigner(t), 0, nil, nil, 0)
	require.NoError(t, err)
	require.Equal(t, types.ChallengeFault_CHALLENGE_FAULT_STRIKE, got.Vote.GetFault())
}

func TestContextLimitRecount_FinishLowWarnsNoChallenge(t *testing.T) {
	request := []byte(`{"model":"llama","messages":[]}`)
	installLimit(t, 14, "100", &scriptRenderer{n: 90})
	rec := contextRec(request, 80, 64)
	ev := &types.VerifyChallengeEvidence{Evidence: &types.VerifyChallengeEvidence_Request{Request: &types.RequestEvidence{
		Request: request, Model: "llama", Epoch: 14,
	}}}
	got, err := DecideChallenge("escrow-1", 1, rec, false, types.ChallengeKind_CHALLENGE_KIND_CONTEXT_LIMIT, ev, nil, nil, testutilSigner(t), 0, nil, nil, 0)
	require.NoError(t, err)
	require.Equal(t, types.ChallengeFault_CHALLENGE_FAULT_NONE, got.Vote.GetFault())
	require.True(t, rec.InputTokens < 90)
}

func TestContextLimitRecount_RequestMustMatchPromptHash(t *testing.T) {
	request := []byte(`{"model":"llama"}`)
	installLimit(t, 15, "100", &scriptRenderer{n: 10})
	rec := contextRec(request, 80, 64)
	rec.PromptHash = bytes.Repeat([]byte{9}, 32)
	ev := &types.VerifyChallengeEvidence{Evidence: &types.VerifyChallengeEvidence_Request{Request: &types.RequestEvidence{
		Request: request, Model: "llama", Epoch: 15,
	}}}
	got, err := DecideChallenge("escrow-1", 1, rec, false, types.ChallengeKind_CHALLENGE_KIND_CONTEXT_LIMIT, ev, nil, nil, testutilSigner(t), 0, nil, nil, 0)
	require.NoError(t, err)
	require.Equal(t, ChallengeStatusReject, got.Status)
	require.Equal(t, ChallengeCauseHashMismatch, got.Cause)
	require.Nil(t, got.Vote)
}

func TestContextLimit_BranchSelectedByChainValues(t *testing.T) {
	request := []byte(`{"model":"llama","messages":[{"role":"user","content":"x"}]}`)
	installLimit(t, 16, "100", &scriptRenderer{n: 10})
	rec := contextRec(request, 80, 64)
	line := []byte("data: {\"error\":{\"message\":\"maximum context length is 100 tokens\"}}\n\n")
	ev := &types.VerifyChallengeEvidence{Evidence: &types.VerifyChallengeEvidence_ContextError{ContextError: &types.ContextErrorEvidence{
		Span: &types.ChatFrameSpanEvidence{SpanBytes: line}, Request: request, Model: "llama", Epoch: 16,
		InputTokens: 80, MaxTokens: 64,
	}}}
	got, err := DecideChallenge("escrow-1", 1, rec, false, types.ChallengeKind_CHALLENGE_KIND_CONTEXT_LIMIT, ev, nil, nil, testutilSigner(t), 0, nil, nil, 0)
	require.NoError(t, err)
	require.Equal(t, ChallengeStatusReject, got.Status)
	require.Nil(t, got.Vote)
}

func TestContextLimitRecount_RenderErrorSignsNothing(t *testing.T) {
	request := []byte(`{"model":"llama"}`)
	installLimit(t, 17, "100", &scriptRenderer{err: context.Canceled})
	rec := contextRec(request, 80, 64)
	ev := &types.VerifyChallengeEvidence{Evidence: &types.VerifyChallengeEvidence_Request{Request: &types.RequestEvidence{
		Request: request, Model: "llama", Epoch: 17,
	}}}
	store := &recordingVotes{}
	got, err := DecideChallenge("escrow-1", 1, rec, false, types.ChallengeKind_CHALLENGE_KIND_CONTEXT_LIMIT, ev, nil, nil, testutilSigner(t), 0, store, nil, 0)
	require.NoError(t, err)
	require.Equal(t, ChallengeCauseRenderError, got.Cause)
	require.Nil(t, got.Vote)
	require.Empty(t, store.votes)
}

func TestContextLimitRecount_NoExecutorDial_NoRetention(t *testing.T) {
	request := []byte(`{"model":"llama","secret":"prompt-body-not-stored"}`)
	renderer := &scriptRenderer{n: 10}
	installLimit(t, 18, "100", renderer)
	rec := contextRec(request, 80, 64)
	ev := &types.VerifyChallengeEvidence{Evidence: &types.VerifyChallengeEvidence_Request{Request: &types.RequestEvidence{
		Request: request, Model: "llama", Epoch: 18,
	}}}
	store := &recordingVotes{}
	got, err := DecideChallenge("escrow-1", 1, rec, false, types.ChallengeKind_CHALLENGE_KIND_CONTEXT_LIMIT, ev, nil, nil, testutilSigner(t), 0, store, nil, 0)
	require.NoError(t, err)
	require.Equal(t, types.ChallengeFault_CHALLENGE_FAULT_STRIKE, got.Vote.GetFault())
	require.Equal(t, 1, renderer.hits)
	raw, err := proto.Marshal(got.Vote)
	require.NoError(t, err)
	require.NotContains(t, string(raw), "prompt-body-not-stored")
}

func TestContextLimitRecount_DisabledForPrivateSession(t *testing.T) {
	require.False(t, ContextLimitFanoutAllowed(true))
	require.True(t, ContextLimitFanoutAllowed(false))
}

func TestContextLimitRecount_RequestSizeCap(t *testing.T) {
	body := bytes.Repeat([]byte("a"), MaxRequestEvidenceBytes+1)
	ev := &types.VerifyChallengeEvidence{Evidence: &types.VerifyChallengeEvidence_Request{Request: &types.RequestEvidence{
		Request: body, Model: "llama",
	}}}
	got, err := DecideChallenge("escrow-1", 1, contextRec([]byte("x"), 80, 64), false, types.ChallengeKind_CHALLENGE_KIND_CONTEXT_LIMIT, ev, nil, nil, testutilSigner(t), 0, nil, nil, 0)
	require.NoError(t, err)
	require.Equal(t, ChallengeCauseOversizeEvidence, got.Cause)
	require.Nil(t, got.Vote)
}

func TestContextLimitError_RenderedFitsIsStrike(t *testing.T) {
	request := []byte(`{"model":"llama"}`)
	installLimit(t, 19, "200", &scriptRenderer{n: 10})
	rec := contextRec(request, 80, 64)
	line := []byte("data: {\"error\":{\"message\":\"context length exceeded\"}}\n\n")
	ev := contextErrorEv(request, line, 19)
	got, err := DecideChallenge("escrow-1", 1, rec, false, types.ChallengeKind_CHALLENGE_KIND_CONTEXT_LIMIT, ev, nil, nil, testutilSigner(t), 0, nil, nil, 0)
	require.NoError(t, err)
	require.Equal(t, types.ChallengeFault_CHALLENGE_FAULT_STRIKE, got.Vote.GetFault())
}

func TestContextLimitError_RenderedOverLimitIsNone(t *testing.T) {
	request := []byte(`{"model":"llama"}`)
	installLimit(t, 20, "200", &scriptRenderer{n: 150})
	rec := contextRec(request, 80, 64)
	line := []byte("data: {\"error\":{\"message\":\"context length exceeded\"}}\n\n")
	got, err := DecideChallenge("escrow-1", 1, rec, false, types.ChallengeKind_CHALLENGE_KIND_CONTEXT_LIMIT, contextErrorEv(request, line, 20), nil, nil, testutilSigner(t), 0, nil, nil, 0)
	require.NoError(t, err)
	require.Equal(t, types.ChallengeFault_CHALLENGE_FAULT_NONE, got.Vote.GetFault())
}

func TestContextLimitError_AttachedValuesMustMatchChain(t *testing.T) {
	request := []byte(`{"model":"llama"}`)
	installLimit(t, 21, "200", &scriptRenderer{n: 10})
	rec := contextRec(request, 80, 64)
	line := []byte("data: {\"error\":{\"message\":\"context length exceeded\"}}\n\n")
	ev := contextErrorEv(request, line, 21)
	ev.GetContextError().InputTokens = 1
	got, err := DecideChallenge("escrow-1", 1, rec, false, types.ChallengeKind_CHALLENGE_KIND_CONTEXT_LIMIT, ev, nil, nil, testutilSigner(t), 0, nil, nil, 0)
	require.NoError(t, err)
	require.Equal(t, ChallengeStatusReject, got.Status)
	require.Nil(t, got.Vote)
}

func TestContextLimit_UsesRecordMaxTokensNotClientOmit(t *testing.T) {
	request := []byte(`{"model":"llama","messages":[{"role":"user","content":"hi"}]}`)
	require.NotContains(t, string(request), "max_tokens")
	installLimit(t, 22, "100", &scriptRenderer{n: 1})
	rec := contextRec(request, 80, 64)
	ev := &types.VerifyChallengeEvidence{Evidence: &types.VerifyChallengeEvidence_Request{Request: &types.RequestEvidence{
		Request: request, Model: "llama", Epoch: 22,
	}}}
	got, err := DecideChallenge("escrow-1", 1, rec, false, types.ChallengeKind_CHALLENGE_KIND_CONTEXT_LIMIT, ev, nil, nil, testutilSigner(t), 0, nil, nil, 0)
	require.NoError(t, err)
	require.Equal(t, types.ChallengeFault_CHALLENGE_FAULT_STRIKE, got.Vote.GetFault())
}

func TestContextLimitError_UnsignedGoesToCase3(t *testing.T) {
	branch, ok := state.SelectContextLimitBranch(false, 80, 64, 200, true)
	require.False(t, ok)
	require.Equal(t, types.ContextLimitBranch_CONTEXT_LIMIT_BRANCH_UNSPECIFIED, branch)
}

func TestContextLimitError_RenderMatchesCase3(t *testing.T) {
	request := []byte(`{"model":"llama"}`)
	line := []byte("data: {\"error\":{\"message\":\"context length exceeded\"}}\n\n")
	installLimit(t, 23, "200", &scriptRenderer{n: 10})
	rec := contextRec(request, 80, 64)
	strike, err := DecideChallenge("escrow-1", 1, rec, false, types.ChallengeKind_CHALLENGE_KIND_CONTEXT_LIMIT, contextErrorEv(request, line, 23), nil, nil, testutilSigner(t), 0, nil, nil, 0)
	require.NoError(t, err)
	require.Equal(t, types.ChallengeFault_CHALLENGE_FAULT_STRIKE, strike.Vote.GetFault())

	installLimit(t, 24, "200", &scriptRenderer{n: 150})
	none, err := DecideChallenge("escrow-1", 1, rec, false, types.ChallengeKind_CHALLENGE_KIND_CONTEXT_LIMIT, contextErrorEv(request, line, 24), nil, nil, testutilSigner(t), 0, nil, nil, 0)
	require.NoError(t, err)
	require.Equal(t, types.ChallengeFault_CHALLENGE_FAULT_NONE, none.Vote.GetFault())
}

func TestContextLimitRecount_SpreadAllowsHonestBuild(t *testing.T) {
	model := types.DeepSeekV4FlashModelID
	request := []byte(`{"model":"deepseek","messages":[]}`)
	installLimit(t, 25, "100", &scriptRenderer{n: 10})
	rec := contextRec(request, 80, 64)
	rec.Model = model
	ev := &types.VerifyChallengeEvidence{Evidence: &types.VerifyChallengeEvidence_Request{Request: &types.RequestEvidence{
		Request: request, Model: model, Epoch: 25,
	}}}
	got, err := DecideChallenge("escrow-1", 1, rec, false, types.ChallengeKind_CHALLENGE_KIND_CONTEXT_LIMIT, ev, nil, nil, testutilSigner(t), 0, nil, nil, 0)
	require.NoError(t, err)
	require.Equal(t, types.ChallengeFault_CHALLENGE_FAULT_NONE, got.Vote.GetFault())
}

func TestContextLimitRecount_BeyondSpreadIsStrike(t *testing.T) {
	model := types.DeepSeekV4FlashModelID
	request := []byte(`{"model":"deepseek","messages":[]}`)
	installLimit(t, 26, "100", &scriptRenderer{n: 10})
	rec := contextRec(request, 200, 64)
	rec.Model = model
	ev := &types.VerifyChallengeEvidence{Evidence: &types.VerifyChallengeEvidence_Request{Request: &types.RequestEvidence{
		Request: request, Model: model, Epoch: 26,
	}}}
	got, err := DecideChallenge("escrow-1", 1, rec, false, types.ChallengeKind_CHALLENGE_KIND_CONTEXT_LIMIT, ev, nil, nil, testutilSigner(t), 0, nil, nil, 0)
	require.NoError(t, err)
	require.Equal(t, types.ChallengeFault_CHALLENGE_FAULT_STRIKE, got.Vote.GetFault())
}

func TestContextLimitError_SpreadMakesNearLimitLegal(t *testing.T) {
	model := types.DeepSeekV4FlashModelID
	request := []byte(`{"model":"deepseek"}`)
	installLimit(t, 27, "200", &scriptRenderer{n: 120})
	rec := contextRec(request, 80, 64)
	rec.Model = model
	line := []byte("data: {\"error\":{\"message\":\"context length exceeded\"}}\n\n")
	ev := contextErrorEv(request, line, 27)
	ev.GetContextError().Model = model
	got, err := DecideChallenge("escrow-1", 1, rec, false, types.ChallengeKind_CHALLENGE_KIND_CONTEXT_LIMIT, ev, nil, nil, testutilSigner(t), 0, nil, nil, 0)
	require.NoError(t, err)
	require.Equal(t, types.ChallengeFault_CHALLENGE_FAULT_NONE, got.Vote.GetFault())
}

func TestContextLimitError_UnknownModelNearLimitAbstains(t *testing.T) {
	request := []byte(`{"model":"llama"}`)
	installLimit(t, 28, "200", &scriptRenderer{n: 120})
	rec := contextRec(request, 80, 64)
	line := []byte("data: {\"error\":{\"message\":\"context length exceeded\"}}\n\n")
	store := &recordingVotes{}
	got, err := DecideChallenge("escrow-1", 1, rec, false, types.ChallengeKind_CHALLENGE_KIND_CONTEXT_LIMIT, contextErrorEv(request, line, 28), nil, nil, testutilSigner(t), 0, store, nil, 0)
	require.NoError(t, err)
	require.Equal(t, ChallengeCauseContextLimitAbstain, got.Cause)
	require.Nil(t, got.Vote)
	require.Empty(t, store.votes)
}

func contextErrorEv(request, line []byte, epoch uint64) *types.VerifyChallengeEvidence {
	return &types.VerifyChallengeEvidence{Evidence: &types.VerifyChallengeEvidence_ContextError{ContextError: &types.ContextErrorEvidence{
		Span: &types.ChatFrameSpanEvidence{SpanBytes: line}, Request: request, Model: "llama", Epoch: epoch,
		InputTokens: 80, MaxTokens: 64,
	}}}
}

func selectUnsigned([]byte) (types.ContextLimitBranch, bool) {
	return 0, false
}

func testutilSigner(t *testing.T) *signing.Secp256k1Signer {
	t.Helper()
	return testutil.MustGenerateKey(t)
}
