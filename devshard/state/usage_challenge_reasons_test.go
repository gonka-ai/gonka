package state

import (
	"testing"

	"github.com/stretchr/testify/require"

	"devshard/types"
)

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

func TestApplyDiffUsageChallengeByteReasons(t *testing.T) {
	for _, reason := range []types.UsageChallengeReason{
		streamUnbound,
		types.UsageChallengeReason_USAGE_CHALLENGE_REASON_OUTPUT_ABOVE_BYTES,
		types.UsageChallengeReason_USAGE_CHALLENGE_REASON_INPUT_ABOVE_BYTES,
		types.UsageChallengeReason_USAGE_CHALLENGE_REASON_UNMEASURED,
		types.UsageChallengeReason_USAGE_CHALLENGE_REASON_UNSPECIFIED,
		types.UsageChallengeReason(999),
	} {
		t.Run(reason.String(), func(t *testing.T) {
			d := usageVoteDriver(t, false)
			id := startUsageChallengeInference(t, d, d.applyStore)
			d.applyStore(usageChallengeFinish(t, d, id))
			before, live := d.sm.Inference(id)
			require.True(t, live)
			require.Equal(t, types.StatusFinished, before.Status)
			err := d.apply(usageChallengeTx(id, reason))
			if reason == 0 || reason == 999 {
				require.ErrorIs(t, err, types.ErrInvalidTransition)
				require.ErrorContains(t, err, "unknown usage challenge reason")
				after, live := d.sm.Inference(id)
				require.True(t, live)
				require.Equal(t, before, after)
				return
			}
			require.NoError(t, err, "signed diff must open the dispute for reason %d", reason)
			after, live := d.sm.Inference(id)
			require.True(t, live)
			require.True(t, after.UsageChallenged)
			require.Equal(t, reason, after.UsageChallengeReason)
			require.Equal(t, types.StatusFinished, after.Status)
			require.Equal(t, before.ActualCost, after.ActualCost)
		})
	}
}

func TestUsageChallengeByteReasonsKeepCPUAndMLTransitions(t *testing.T) {
	for _, reason := range []types.UsageChallengeReason{
		types.UsageChallengeReason_USAGE_CHALLENGE_REASON_OUTPUT_ABOVE_BYTES,
		types.UsageChallengeReason_USAGE_CHALLENGE_REASON_INPUT_ABOVE_BYTES,
		types.UsageChallengeReason_USAGE_CHALLENGE_REASON_UNMEASURED,
	} {
		t.Run(reason.String(), func(t *testing.T) {
			for _, tt := range []struct {
				name    string
				outcome types.UsageChallengeOutcome
			}{
				{name: "assigned CPU valid", outcome: cpuValid},
				{name: "assigned CPU violation then first ML vote", outcome: cpuViolation},
			} {
				t.Run(tt.name, func(t *testing.T) {
					d := usageVoteDriver(t, false)
					id := startUsageChallengeInference(t, d, d.applyStore)
					d.applyStore(usageChallengeFinish(t, d, id))
					d.applyStore(usageChallengeTx(id, reason))
					before, rec, live := d.sm.SnapshotWithInference(id)
					require.True(t, live)
					require.NotEmpty(t, rec.UsageChallengeQueue)
					slot := usageVoteSlot(t, d, rec.UsageChallengeQueue[0])
					vote := signedUsageVote(t, d, id, rec, slot, tt.outcome)
					d.applyStore(usageVoteTx(id, vote))
					after, checked, live := d.sm.SnapshotWithInference(id)
					require.True(t, live)
					require.Equal(t, before.Balance, after.Balance)
					require.Equal(t, before.HostStats, after.HostStats)
					require.Equal(t, rec.ActualCost, checked.ActualCost)
					require.Equal(t, types.StatusFinished, checked.Status)
					if tt.outcome == cpuValid {
						require.Equal(t, closedCPU, checked.UsageChallengeClosure)
						return
					}
					require.Zero(t, checked.UsageChallengeClosure)
					require.Equal(t, usageChallengeFloorTimeMs, checked.UsageChallengeGroupAdmittedAtMs)
					d.applyStore(validationTx(t, d.hosts, "escrow-1", id, slot, true))
					closed, live := d.sm.Inference(id)
					require.True(t, live)
					require.Equal(t, closedML, closed.UsageChallengeClosure)
				})
			}
		})
	}
}
