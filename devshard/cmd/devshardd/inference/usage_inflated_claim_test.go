//go:build devshard_test

package inference

import (
	"context"
	"testing"

	devshardpkg "devshard"
	"devshard/types"

	"github.com/stretchr/testify/require"
)

// The stored answer is whole and is the one the executor signed, so only its
// count can be wrong. It records one generated token. The claim may exceed the
// record by three, as in ML validation.
func TestUsageChallengeFindsAClaimAboveTheTokensOnRecord(t *testing.T) {
	const prompt = `{"messages":[]}`
	body := challengeStream(t, `{"choices":[{"index":0,"logprobs":{"content":[{"token":"text"}]}}]}`)
	for _, tt := range []struct {
		name  string
		claim uint64
		want  types.UsageChallengeOutcome
	}{
		{name: "three above the record", claim: 4, want: types.UsageChallengeOutcome_USAGE_CHALLENGE_OUTCOME_VALID},
		{name: "four above the record", claim: 5, want: types.UsageChallengeOutcome_USAGE_CHALLENGE_OUTCOME_VIOLATION},
	} {
		t.Run(tt.name, func(t *testing.T) {
			request := validateRequestFor(t, []byte(prompt), []byte(body))
			request.EpochID, request.OutputTokens = 10, tt.claim
			verifier := newFaultTestValidator(10, true, func(context.Context, devshardpkg.ValidateRequest, string, uint64) ([]byte, []byte, error) {
				return []byte(prompt), []byte(body), nil
			}, nil, nil)
			got, err := verifier.CheckUsageChallenge(t.Context(), request)
			require.NoError(t, err)
			require.Equal(t, tt.want, got.Outcome, "claim of %d output tokens", tt.claim)
		})
	}
}
