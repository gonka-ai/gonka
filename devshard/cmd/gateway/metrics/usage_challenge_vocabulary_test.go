package metrics

import (
	"testing"

	"github.com/stretchr/testify/require"

	"devshard/types"
	"devshard/user"
)

// Test flow:
//  1. Record each supported user refusal.
//  2. Gather the registry and check that each detail has exactly one series.
func TestUsageChallengePollRecognizesEveryUserDetail(t *testing.T) {
	t.Parallel()
	telemetry := New()
	recorder := NewUsageChallengeRecorder(telemetry)
	details := []user.UsageChallengeDetail{
		user.UsageChallengeDetailSessionNotActive,
		user.UsageChallengeDetailSessionClosed,
		user.UsageChallengeDetailNonceCapReached,
		user.UsageChallengeDetailInsufficientFee,
		user.UsageChallengeDetailInferenceSealed,
		user.UsageChallengeDetailInferenceNotFinished,
		user.UsageChallengeDetailAlreadyOpened,
		user.UsageChallengeDetailMLVoteApplied,
		user.UsageChallengeDetailNoVerifier,
		user.UsageChallengeDetailHoldUnavailable,
		user.UsageChallengeDetailScheduleUnavailable,
		user.UsageChallengeDetailOpeningRejected,
		user.UsageChallengeDetailPoCUnknown,
		user.UsageChallengeDetailPoCStopped,
		user.UsageChallengeDetailPoCExplainsEmptyStream,
		user.UsageChallengeDetailFloorUnknown,
		user.UsageChallengeDetailSessionBusy,
		user.UsageChallengeDetailMLHistoryPending,
		user.UsageChallengeDetailRPCCanceled,
		user.UsageChallengeDetailChallengeClosed,
		user.UsageChallengeDetailCPUClosed,
		user.UsageChallengeDetailMLClosed,
		user.UsageChallengeDetailVoteRejected,
		user.UsageChallengeDetailNoSignedVotes,
		user.UsageChallengeDetailBelowThreshold,
		user.UsageChallengeDetailInvalidated,
		user.UsageChallengeDetailHistoryApplied,
		user.UsageChallengeDetailHistoryRejected,
		user.UsageChallengeDetailRPCInvalidArgument,
		user.UsageChallengeDetailRPCUnimplemented,
	}
	for _, detail := range details {
		recorder.PollObserved(user.UsageChallengeEvent{
			Stage: user.UsageChallengeRefused, Detail: detail,
			Reason: types.UsageChallengeReason_USAGE_CHALLENGE_REASON_EMPTY_STREAM,
		})
	}
	const counter = "devshard_gateway_usage_challenge_poll_events_total"
	for _, detail := range details {
		expectCounter(t, telemetry, counter, labels{
			"reason": "empty_stream", "stage": "refused", "outcome": string(detail), "vote_reason": "",
		}, 1)
	}
	require.Len(t, family(t, telemetry, counter).GetMetric(), len(details))
}

// Test flow:
//  1. Combine a verdict with refusal and scheduling details.
//  2. Check verdict precedence and the fallback for unfamiliar details.
func TestUsageChallengePollLabelsVotesAndScheduleDetails(t *testing.T) {
	t.Parallel()
	const valid = types.UsageChallengeOutcome_USAGE_CHALLENGE_OUTCOME_VALID
	require.Equal(t, "valid", usageChallengePollOutcomeLabel(user.UsageChallengeAnswered, valid, "schedule_unavailable"))
	require.Equal(t, "schedule_unavailable", usageChallengePollOutcomeLabel(user.UsageChallengeRefused, valid, "schedule_unavailable"))
	for _, detail := range []string{"session_closed", "gateway_stopped", "panic"} {
		require.Equal(t, detail, usageChallengePollOutcomeLabel(user.UsageChallengeFinished, types.UsageChallengeOutcome_USAGE_CHALLENGE_OUTCOME_UNSPECIFIED, user.UsageChallengeDetail(detail)))
	}
	require.Equal(t, "other", usageChallengePollOutcomeLabel(user.UsageChallengeFinished, 0, "unbounded detail"))
}
