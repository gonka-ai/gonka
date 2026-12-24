package metrics

import (
	"testing"

	"devshard/types"
)

// Test flow:
//  1. Translate the terminal error reason.
//  2. Check its exported label.
func TestUsageChallengeTerminalErrorReasonLabel(t *testing.T) {
	t.Parallel()
	if got := UsageChallengeVoteReasonLabel(types.UsageChallengeInconclusiveReason_USAGE_CHALLENGE_INCONCLUSIVE_REASON_TERMINAL_ERROR); got != "terminal_error" {
		t.Fatalf("terminal error label = %q, want terminal_error", got)
	}
}
