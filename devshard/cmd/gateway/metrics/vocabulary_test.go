package metrics

import (
	"testing"

	"devshard/types"
)

func TestUsageChallengeTerminalErrorReasonLabel(t *testing.T) {
	if got := UsageChallengeVoteReasonLabel(types.UsageChallengeInconclusiveReason_USAGE_CHALLENGE_INCONCLUSIVE_REASON_TERMINAL_ERROR); got != "terminal_error" {
		t.Fatalf("terminal error label = %q, want terminal_error", got)
	}
}
