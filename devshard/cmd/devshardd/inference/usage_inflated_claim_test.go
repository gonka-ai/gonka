//go:build devshard_test

package inference

import (
	"context"
	"testing"

	devshardpkg "devshard"
	"devshard/types"

	"github.com/stretchr/testify/require"
)

// Test flow:
//  1. Store one signed position and vary the claim by three and four tokens.
//  2. Check that only the larger excess produces a violation.
func TestUsageChallengeFindsAClaimAboveTheTokensOnRecord(t *testing.T) {
	const prompt = `{"messages":[]}`
	body := challengeStream(t, `{"choices":[{"index":0,"logprobs":{"content":[{"token":"text"}]}}]}`)
	for _, testCase := range []struct {
		name  string
		claim uint64
		want  types.UsageChallengeOutcome
	}{
		{name: "three above the record", claim: 4, want: types.UsageChallengeOutcome_USAGE_CHALLENGE_OUTCOME_VALID},
		{name: "four above the record", claim: 5, want: types.UsageChallengeOutcome_USAGE_CHALLENGE_OUTCOME_VIOLATION},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			request := validateRequestFor(t, []byte(prompt), []byte(body))
			request.EpochID, request.OutputTokens = 10, testCase.claim
			verifier := newFaultTestValidator(10, true, func(context.Context, devshardpkg.ValidateRequest, string, uint64) ([]byte, []byte, error) {
				return []byte(prompt), []byte(body), nil
			}, nil, nil)
			got, err := verifier.CheckUsageChallenge(t.Context(), request)
			require.NoError(t, err)
			require.Equal(t, testCase.want, got.Outcome, "claim of %d output tokens", testCase.claim)
		})
	}
}
