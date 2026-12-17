package scenarios

import (
	"fmt"
	"testing"
	"time"

	"devshard/types"
)

// Test flow:
//  1. An executor streams one answer to the gateway, signs a Finish for another and is charged for it.
//  2. Let every other host of the escrow find the violation in the stored answer.
//  3. Assert the executor keeps none of that payment and gets one Invalid.
func TestUsageChallengeReturnsThePaymentForAnAnswerTheGatewayDidNotGet(t *testing.T) {
	usage := &usageScenario{}
	spec := usageChallengeSpec(usage)
	var executor uint32
	var charged types.HostStats
	spec.steps = append(spec.steps,
		expectThat{label: "the signed Finish is charged in full", verify: func(h *gatewayHarness) error {
			machine, _ := h.fleet.userMachine(h.seededIDs[0])
			rec, live := machine.Inference(usage.streamedNonce())
			if !live || rec.Status != types.StatusFinished || rec.ActualCost == 0 {
				return fmt.Errorf("streamed inference = %+v, live = %v, want a Finish with a positive cost", rec, live)
			}
			executor, charged = rec.ExecutorSlot, *slotStats(h, h.seededIDs[0])[rec.ExecutorSlot]
			charged.Cost -= rec.ActualCost
			charged.Invalid++
			usage.answerChecks(usageCheckViolation, "")
			return nil
		}},
		advance{by: 12 * time.Minute},
		expectThat{label: "the executor is not paid for an answer the gateway did not get", verify: func(h *gatewayHarness) error {
			if got := *slotStats(h, h.seededIDs[0])[executor]; got.Cost != charged.Cost || got.Invalid != charged.Invalid {
				return fmt.Errorf("slot %d: paid %d with %d invalid, want %d with %d", executor, got.Cost, got.Invalid, charged.Cost, charged.Invalid)
			}
			return nil
		}},
	)
	runSteps(t, spec)
}
