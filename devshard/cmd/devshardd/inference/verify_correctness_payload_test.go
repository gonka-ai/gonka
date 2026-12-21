//go:build devshard_test

package inference

import (
	"context"
	"testing"
	"testing/synctest"

	"github.com/stretchr/testify/require"

	"devshard"
	"devshard/types"
)

// Test flow:
//  1. Supply identical malformed streamed event bytes with zero and positive declared output.
//  2. Verify each host signature and require the terminal-error exception only for zero usage.
func TestMalformedEventUsesTerminalPredicateOnlyWithoutDeclaredTokens(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const noTokens, claimedTokens = 0, 1
		body := []byte(challengeStream(t, `{"choices":`))
		fetch := func(context.Context, devshard.ValidateRequest, string, uint64) ([]byte, []byte, error) {
			return []byte(`{"messages":[]}`), body, nil
		}
		empty := verifyPayloadAnswer(t, body, noTokens, fetch)
		require.Equal(t, types.UsageChallengeOutcome_USAGE_CHALLENGE_OUTCOME_INCONCLUSIVE_RECORD, empty.Outcome)
		require.Equal(t, types.UsageChallengeInconclusiveReason_USAGE_CHALLENGE_INCONCLUSIVE_REASON_TERMINAL_ERROR, empty.Reason)
		claimed := verifyPayloadAnswer(t, body, claimedTokens, fetch)
		require.Equal(t, types.UsageChallengeOutcome_USAGE_CHALLENGE_OUTCOME_VIOLATION, claimed.Outcome)
		require.Equal(t, types.UsageChallengeFault_USAGE_CHALLENGE_FAULT_MALFORMED_PAYLOAD, claimed.Fault)
	})
}
