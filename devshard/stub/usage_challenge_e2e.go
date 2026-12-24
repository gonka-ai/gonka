package stub

import (
	"context"

	"devshard"
	"devshard/types"
)

// CheckUsageChallenge always finds the stored answer valid, as Validate does.
func (*ValidationEngine) CheckUsageChallenge(ctx context.Context, _ devshard.ValidateRequest) (devshard.UsageChallengeResult, error) {
	if err := ctx.Err(); err != nil {
		return devshard.UsageChallengeResult{}, err
	}
	return devshard.UsageChallengeResult{Outcome: types.UsageChallengeOutcome_USAGE_CHALLENGE_OUTCOME_VALID}, nil
}

var _ devshard.UsageChallengeEngine = (*ValidationEngine)(nil)
