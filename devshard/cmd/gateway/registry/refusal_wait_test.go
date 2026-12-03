package registry

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"devshard/cmd/gateway/timeouts"
	"devshard/internal/testutil"
	"devshard/types"
	"devshard/user"
)

// Test flow:
//  1. Commit a nonce whose wall refusal deadline is a minute ahead.
//  2. Raise the floor past the refusal mark.
//  3. Run the refusal vote and assert it asks to wait for the deadline instead of finishing.
func TestARefusalWhoseWallDeadlineIsAheadWaitsInsteadOfFinishing(t *testing.T) {
	escrow, _ := scheduledVotingEscrow(t, func(voter acceptingVoter) user.HostClient { return voter })
	prepared, err := escrow.session.PrepareInferenceFn(func(user.HostBinding) (user.InferenceParams, bool, context.Context, error) {
		return user.InferenceParams{Model: "llama", Prompt: testutil.TestPrompt, InputLength: 100, MaxTokens: testutil.TestMaxTokens, StartedAt: time.Now().Unix() + 60}, false, nil, nil
	})
	require.NoError(t, err)
	nonce := prepared.Nonce()
	height, _, known := escrow.machine.HeightSyncFloorAsOf(escrow.machine.LatestNonce() + 1)
	require.True(t, known)
	raiseFloor(t, escrow, height+uint64(escrow.machine.Config().RefusalTimeout)+60)
	require.Equal(t, types.StatusPending, inferenceStatus(t, escrow, nonce))

	result := escrow.registry.RefusalRun(longResponseEscrowID, nonce, nil, false, unknownMarkMs)(context.Background())

	require.Equal(t, timeouts.Wait, result.Outcome, "a vote that is not due yet is still owed")
	require.Greater(t, result.RetryAt.Sub(fixedClock()()), 30*time.Second, "the retry waits for the wall deadline")
}
