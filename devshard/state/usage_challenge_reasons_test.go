package state

import (
	"testing"

	"github.com/stretchr/testify/require"

	"devshard/types"
)

// Test flow:
//  1. Pair an unavailable allowance with every CPU outcome.
//  2. Check only a verifier-side inconclusive vote has a valid shape.
func TestUsageChallengeAllowanceUnavailableRequiresVerifierOutcome(t *testing.T) {
	for _, outcome := range []types.UsageChallengeOutcome{
		types.UsageChallengeOutcome_USAGE_CHALLENGE_OUTCOME_VALID,
		types.UsageChallengeOutcome_USAGE_CHALLENGE_OUTCOME_VIOLATION,
		types.UsageChallengeOutcome_USAGE_CHALLENGE_OUTCOME_INCONCLUSIVE_RECORD,
		types.UsageChallengeOutcome_USAGE_CHALLENGE_OUTCOME_INCONCLUSIVE_VERIFIER,
	} {
		t.Run(outcome.String(), func(t *testing.T) {
			vote := &types.UsageChallengeVote{
				Method:  types.UsageChallengeMethod_USAGE_CHALLENGE_METHOD_CPU,
				Outcome: outcome,
				Reason:  types.UsageChallengeInconclusiveReason_USAGE_CHALLENGE_INCONCLUSIVE_REASON_ALLOWANCE_UNAVAILABLE,
			}
			if outcome == types.UsageChallengeOutcome_USAGE_CHALLENGE_OUTCOME_VIOLATION {
				vote.Fault = types.UsageChallengeFault_USAGE_CHALLENGE_FAULT_USAGE_INFLATED
			}
			require.Equal(t, outcome == types.UsageChallengeOutcome_USAGE_CHALLENGE_OUTCOME_INCONCLUSIVE_VERIFIER, validUsageChallengeVoteShape(vote))
		})
	}
}

// Test flow:
//  1. Open a challenge against a signed finish using each byte reason and invalid controls.
//  2. Check valid openings preserve the charge and invalid openings leave the record unchanged.
func TestApplyDiffUsageChallengeByteReasons(t *testing.T) {
	for _, reason := range []types.UsageChallengeReason{
		types.UsageChallengeReason_USAGE_CHALLENGE_REASON_OUTPUT_ABOVE_BYTES,
		types.UsageChallengeReason_USAGE_CHALLENGE_REASON_INPUT_ABOVE_BYTES,
		types.UsageChallengeReason_USAGE_CHALLENGE_REASON_UNMEASURED,
		types.UsageChallengeReason_USAGE_CHALLENGE_REASON_UNSPECIFIED,
		types.UsageChallengeReason(999),
	} {
		t.Run(reason.String(), func(t *testing.T) {
			driver := usageVoteDriver(t, false)
			id := startUsageChallengeInference(t, driver, driver.applyStore)
			driver.applyStore(usageChallengeFinish(t, driver, id))
			before, live := driver.sm.Inference(id)
			require.True(t, live)
			require.Equal(t, types.StatusFinished, before.Status)
			err := driver.apply(usageChallengeTx(id, reason))
			if reason == types.UsageChallengeReason_USAGE_CHALLENGE_REASON_UNSPECIFIED || reason == 999 {
				require.ErrorIs(t, err, types.ErrInvalidTransition)
				require.ErrorContains(t, err, "unknown usage challenge reason")
				after, live := driver.sm.Inference(id)
				require.True(t, live)
				require.Equal(t, before, after)
				return
			}
			require.NoError(t, err, "signed diff must open the dispute for reason %d", reason)
			after, live := driver.sm.Inference(id)
			require.True(t, live)
			require.True(t, after.UsageChallenged)
			require.Equal(t, reason, after.UsageChallengeReason)
			require.Equal(t, types.StatusFinished, after.Status)
			require.Equal(t, before.ActualCost, after.ActualCost)
		})
	}
}

// Test flow:
//  1. Apply each byte opening and submit a valid or violation vote from the assigned verifier.
//  2. Check CPU closure or group admission followed by ML closure, preserving the original accounting.
func TestUsageChallengeByteReasonsKeepCPUAndMLTransitions(t *testing.T) {
	for _, reason := range []types.UsageChallengeReason{
		types.UsageChallengeReason_USAGE_CHALLENGE_REASON_OUTPUT_ABOVE_BYTES,
		types.UsageChallengeReason_USAGE_CHALLENGE_REASON_INPUT_ABOVE_BYTES,
		types.UsageChallengeReason_USAGE_CHALLENGE_REASON_UNMEASURED,
	} {
		t.Run(reason.String(), func(t *testing.T) {
			for _, testCase := range []struct {
				name    string
				outcome types.UsageChallengeOutcome
			}{
				{name: "assigned CPU valid", outcome: cpuValid},
				{name: "assigned CPU violation then first ML vote", outcome: cpuViolation},
			} {
				t.Run(testCase.name, func(t *testing.T) {
					driver := usageVoteDriver(t, false)
					id := startUsageChallengeInference(t, driver, driver.applyStore)
					driver.applyStore(usageChallengeFinish(t, driver, id))
					driver.applyStore(usageChallengeTx(id, reason))
					before, rec, live := driver.sm.SnapshotWithInference(id)
					require.True(t, live)
					require.NotEmpty(t, rec.UsageChallengeQueue)
					slot := usageVoteSlot(t, driver, rec.UsageChallengeQueue[0])
					vote := signedUsageVote(t, driver, id, rec, slot, testCase.outcome)
					driver.applyStore(usageVoteTx(id, vote))
					after, checked, live := driver.sm.SnapshotWithInference(id)
					require.True(t, live)
					require.Equal(t, before.Balance, after.Balance)
					require.Equal(t, before.HostStats, after.HostStats)
					require.Equal(t, rec.ActualCost, checked.ActualCost)
					require.Equal(t, types.StatusFinished, checked.Status)
					if testCase.outcome == cpuValid {
						require.Equal(t, closedCPU, checked.UsageChallengeClosure)
						return
					}
					require.Zero(t, checked.UsageChallengeClosure)
					require.Equal(t, usageChallengeFloorTimeMs, checked.UsageChallengeGroupAdmittedAtMs)
					driver.applyStore(validationTx(t, driver.hosts, "escrow-1", id, slot, true))
					closed, live := driver.sm.Inference(id)
					require.True(t, live)
					require.Equal(t, closedML, closed.UsageChallengeClosure)
				})
			}
		})
	}
}
