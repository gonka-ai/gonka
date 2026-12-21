package host

import (
	"context"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	"devshard"
	"devshard/state"
	"devshard/types"
)

// Test flow:
//  1. Wait for the verification deadline and return a completed verdict during the reply reserve.
//  2. Require the caller to receive that verdict before its own deadline.
//  3. Read the stored vote and verify the signature against the inference.
func TestVerifyUsageChallengePersistsCompletedVoteAtCutoff(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const inferenceID = 1
		var cutoffError error
		fixture := newUsageTestFixture(t, inferenceID, func(check context.Context, _ devshard.ValidateRequest) (devshard.UsageChallengeResult, error) {
			<-check.Done()
			cutoffError = check.Err()
			return devshard.UsageChallengeResult{
				Outcome: types.UsageChallengeOutcome_USAGE_CHALLENGE_OUTCOME_VIOLATION,
				Fault:   types.UsageChallengeFault_USAGE_CHALLENGE_FAULT_PAYLOAD_UNAVAILABLE,
			}, nil
		})
		deadline := time.Now().Add(state.UsageChallengeWindow)
		caller, cancel := context.WithDeadline(t.Context(), deadline)
		defer cancel()
		vote, err := fixture.host.VerifyUsageChallenge(caller, inferenceID, nil, nil)
		require.NoError(t, err)
		require.ErrorIs(t, cutoffError, context.DeadlineExceeded)
		require.NoError(t, caller.Err())
		require.Equal(t, usageChallengeReplyReserve, time.Until(deadline))
		require.Equal(t, types.UsageChallengeOutcome_USAGE_CHALLENGE_OUTCOME_VIOLATION, vote.Outcome)
		require.Equal(t, types.UsageChallengeFault_USAGE_CHALLENGE_FAULT_PAYLOAD_UNAVAILABLE, vote.Fault)

		data, err := fixture.store.LoadUsageChallengeVote(caller, usageTestEscrow, inferenceID)
		require.NoError(t, err)
		stored := new(types.UsageChallengeVote)
		require.NoError(t, proto.Unmarshal(data, stored))
		require.True(t, proto.Equal(vote, stored))
		address, err := fixture.host.sm.VerifyUsageChallengeVote(inferenceID, stored)
		require.NoError(t, err)
		require.Equal(t, fixture.host.sm.SlotAddress(fixture.host.PrimarySlot()), address)
	})
}

// Test flow:
//  1. Observe the requested retry pause and delay its wakeup until two cooldowns have passed.
//  2. Require the host to sign a verifier failure without starting a second check.
func TestVerifyUsageChallengeLateRetryWakeup(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const (
			inferenceID = 1
			budget      = 2 * validationCooldown
		)
		requested := make(chan time.Duration, 1)
		var calls int
		fixture := newUsageTestFixture(t, inferenceID, func(context.Context, devshard.ValidateRequest) (devshard.UsageChallengeResult, error) {
			calls++
			return devshard.UsageChallengeResult{}, context.DeadlineExceeded
		})
		fixture.host.answerAfter = func(duration time.Duration) <-chan time.Time {
			requested <- duration
			return time.After(budget)
		}
		caller, cancel := context.WithTimeout(t.Context(), budget+usageChallengeReplyReserve)
		defer cancel()
		start := time.Now()
		reply := callUsageTestHost(fixture.host, caller, inferenceID)
		require.Equal(t, validationCooldown, <-requested)
		result := <-reply
		require.NoError(t, result.err)
		require.Equal(t, budget, time.Since(start))
		require.Equal(t, 1, calls)
		require.Equal(t, types.UsageChallengeOutcome_USAGE_CHALLENGE_OUTCOME_INCONCLUSIVE_VERIFIER, result.vote.Outcome)
		require.Equal(t, types.UsageChallengeInconclusiveReason_USAGE_CHALLENGE_INCONCLUSIVE_REASON_VERIFIER_FETCH, result.vote.Reason)
	})
}

// Test flow:
//  1. Deliver a completed violation one nanosecond after the verification deadline.
//  2. Check the stored signature and the remaining time on the caller's deadline.
func TestVerifyUsageChallengeCompletedVerdictAfterCutoff(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const inferenceID = 1
		fixture := newUsageTestFixture(t, inferenceID, func(check context.Context, _ devshard.ValidateRequest) (devshard.UsageChallengeResult, error) {
			<-check.Done()
			<-time.After(time.Nanosecond)
			return devshard.UsageChallengeResult{
				Outcome: types.UsageChallengeOutcome_USAGE_CHALLENGE_OUTCOME_VIOLATION,
				Fault:   types.UsageChallengeFault_USAGE_CHALLENGE_FAULT_PAYLOAD_UNAVAILABLE,
			}, nil
		})
		deadline := time.Now().Add(state.UsageChallengeWindow)
		caller, cancel := context.WithDeadline(t.Context(), deadline)
		defer cancel()
		vote, err := fixture.host.VerifyUsageChallenge(caller, inferenceID, nil, nil)
		require.NoError(t, err)
		require.NoError(t, caller.Err())
		require.Equal(t, usageChallengeReplyReserve-time.Nanosecond, time.Until(deadline))
		require.Equal(t, types.UsageChallengeOutcome_USAGE_CHALLENGE_OUTCOME_VIOLATION, vote.Outcome)
		require.Equal(t, types.UsageChallengeFault_USAGE_CHALLENGE_FAULT_PAYLOAD_UNAVAILABLE, vote.Fault)
		data, err := fixture.store.LoadUsageChallengeVote(caller, usageTestEscrow, inferenceID)
		require.NoError(t, err)
		stored := new(types.UsageChallengeVote)
		require.NoError(t, proto.Unmarshal(data, stored))
		require.True(t, proto.Equal(vote, stored))
		address, err := fixture.host.sm.VerifyUsageChallengeVote(inferenceID, stored)
		require.NoError(t, err)
		require.Equal(t, fixture.host.sm.SlotAddress(fixture.host.PrimarySlot()), address)
	})
}
