package registry

import (
	"context"
	"io"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"devshard/cmd/gateway/timeouts"
	"devshard/internal/testutil"
	"devshard/user"
)

// Test flow:
//  1. Send one inference whose wall refusal deadline is ahead and take its reply, so its confirm and finish are queued.
//  2. Run each vote of that nonce, as the schedule does once it is registered.
//  3. Assert both ask to wait and neither composed a diff: the queued transactions stay for the next request.
func TestAVoteRunBeforeItsDeadlinePublishesNothing(t *testing.T) {
	escrow, _ := scheduledVotingEscrow(t, func(voter acceptingVoter) user.HostClient { return voter })
	prepared, err := escrow.session.PrepareInferenceFn(func(user.HostBinding) (user.InferenceParams, bool, context.Context, error) {
		return user.InferenceParams{Model: "llama", Prompt: testutil.TestPrompt, InputLength: 100, MaxTokens: testutil.TestMaxTokens, StartedAt: time.Now().Unix() + 60}, false, nil, nil
	})
	require.NoError(t, err)
	response, err := escrow.session.SendOnly(context.Background(), prepared, io.Discard, nil)
	require.NoError(t, err)
	require.NoError(t, escrow.session.ProcessResponse(prepared.HostIdx(), response, prepared.Nonce()))
	require.NotEmpty(t, escrow.session.PendingTxs(), "the reply's transactions are queued")
	composed := escrow.session.Nonce()

	for name, run := range map[string]func(context.Context) timeouts.Result{
		"refusal":   escrow.registry.RefusalRun(longResponseEscrowID, prepared.Nonce(), nil, false, unknownMarkMs),
		"execution": escrow.registry.ExecutionRun(longResponseEscrowID, prepared.Nonce(), nil),
	} {
		result := run(context.Background())

		require.Equal(t, timeouts.Wait, result.Outcome, name)
		require.Equal(t, composed, escrow.session.Nonce(), "%s composed a diff before its deadline", name)
	}
}
