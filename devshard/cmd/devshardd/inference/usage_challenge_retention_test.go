//go:build devshard_test

package inference

import (
	"testing"

	"github.com/stretchr/testify/require"

	commonvalidation "common/validation"
	"devshard"
	"devshard/types"
)

// Test flow:
//  1. Supply an escrow from epoch zero and a verifier two epochs later.
//  2. Return a missing payload with executor blame enabled.
//  3. Require an expired record without an executor fault.
func TestUsageChallengePreservesEscrowEpochZeroAfterRetention(t *testing.T) {
	const (
		escrowEpoch        = 0
		firstExpiredEpoch  = 2
		blameFetchFailures = true
	)
	validator := newFaultTestValidator(firstExpiredEpoch, blameFetchFailures, taggedFetch(commonvalidation.ErrPayloadGone), nil, nil)
	result, err := validator.CheckUsageChallenge(t.Context(), faultReq(escrowEpoch))
	require.NoError(t, err)
	require.Equal(t, devshard.UsageChallengeResult{
		Outcome: types.UsageChallengeOutcome_USAGE_CHALLENGE_OUTCOME_INCONCLUSIVE_RECORD,
		Reason:  types.UsageChallengeInconclusiveReason_USAGE_CHALLENGE_INCONCLUSIVE_REASON_PAYLOAD_EXPIRED,
	}, result)
}
