//go:build devshard_test

package inference

import (
	"context"
	"os"
	"syscall"
	"testing"
	"testing/synctest"

	"github.com/stretchr/testify/require"

	"devshard"
	"devshard/internal/testutil"
	"devshard/types"
)

func verifyPayloadAnswer(t *testing.T, body []byte, outputTokens uint64, fetch payloadFetchFunc) *types.UsageChallengeVote {
	t.Helper()
	const (
		epoch     = 10
		inference = 1
	)
	owner := testutil.MustGenerateKey(t)
	verifier := testutil.MustGenerateKey(t)
	executor := testutil.MustGenerateKey(t)
	request := validateRequestFor(t, []byte(`{"messages":[]}`), body)
	request.EscrowID, request.InferenceID, request.EpochID = "escrow-1", inference, epoch
	request.Model, request.ExecutorAddress, request.OutputTokens = "model", executor.Address(), outputTokens
	validator := newFaultTestValidator(epoch, true, fetch, nil, nil)
	machine, vote := checkFinishedUsage(t, request, validator, owner, verifier, executor, types.UsageChallengeReason_USAGE_CHALLENGE_REASON_EMPTY_STREAM)
	address, err := machine.VerifyUsageChallengeVote(inference, vote)
	require.NoError(t, err)
	require.Equal(t, verifier.Address(), address)
	return vote
}

// Test flow:
//  1. Open a dispute and inject a wrapped local socket allocation failure during payload retrieval.
//  2. Repeat with the last attempt interrupted after an earlier rate limit.
//  3. Verify that the signed answer reports verifier failure without blaming the executor.
func TestUsageChallengeSignsVerifierFailureOnDescriptorExhaustion(t *testing.T) {
	const claimedTokens = 1
	for _, testCase := range []struct {
		name         string
		cause        syscall.Errno
		afterRefusal bool
	}{
		{"process limit", syscall.EMFILE, false},
		{"system limit", syscall.ENFILE, false},
		{"process limit after refusal", syscall.EMFILE, true},
		{"system limit after refusal", syscall.ENFILE, true},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				fetch := func(ctx context.Context, _ devshard.ValidateRequest, _ string, _ uint64) ([]byte, []byte, error) {
					failure := os.NewSyscallError("socket", testCase.cause)
					if testCase.afterRefusal {
						<-ctx.Done()
						failure = withPriorPayloadRefusal(ctx, failure, ErrPayloadRateLimited)
					}
					return nil, nil, classifyPayloadFetchError(ctx, failure)
				}
				vote := verifyPayloadAnswer(t, []byte(`{"choices":[]}`), claimedTokens, fetch)
				require.Equal(t, types.UsageChallengeOutcome_USAGE_CHALLENGE_OUTCOME_INCONCLUSIVE_VERIFIER, vote.Outcome)
				require.Equal(t, types.UsageChallengeInconclusiveReason_USAGE_CHALLENGE_INCONCLUSIVE_REASON_VERIFIER_FETCH, vote.Reason)
			})
		})
	}
}
