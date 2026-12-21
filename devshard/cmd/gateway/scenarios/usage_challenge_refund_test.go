package scenarios

import (
	"fmt"
	"testing"
	"time"

	"devshard/types"
)

// Test flow:
//  1. Pay the executor from escrow for a signed Finish that differs from the stream.
//  2. Script signed malformed-payload votes from the other hosts.
//  3. Check the executor loses the payment, gains one Invalid and the payer recovers the price less nonce fees.
func TestUsageChallengeReturnsThePaymentForAnAnswerTheGatewayDidNotGet(t *testing.T) {
	usage := &usageScenario{}
	spec := usageChallengeSpec(usage)
	var executor uint32
	var charged types.HostStats
	var balance, fees, nonce, price uint64
	spec.steps = append(spec.steps,
		expectThat{label: "the escrow pays the signed Finish in full", verify: func(h *gatewayHarness) error {
			machine, _ := h.fleet.userMachine(h.seededIDs[0])
			rec, live := machine.Inference(usage.streamedNonce())
			if !live || rec.Status != types.StatusFinished || rec.ActualCost == 0 {
				return fmt.Errorf("streamed inference = %+v, live = %v, want a Finish with a positive cost", rec, live)
			}
			executor, charged = rec.ExecutorSlot, *slotStats(h, h.seededIDs[0])[rec.ExecutorSlot]
			snapshot := machine.ExportState()
			balance, fees, nonce = snapshot.Balance, snapshot.Fees, snapshot.LatestNonce
			price = min((rec.InputTokens+rec.OutputTokens)*snapshot.Config.TokenPrice, rec.ReservedCost)
			if rec.ActualCost != price || charged.Cost < price {
				return fmt.Errorf("Finish cost = %d, executor paid %d, want price %d", rec.ActualCost, charged.Cost, price)
			}
			charged.Cost -= price
			charged.Invalid++
			usage.answerChecks(usageCheckViolation, "")
			return nil
		}},
		advance{by: 12 * time.Minute},
		expectThat{label: "the executor is not paid for an answer the gateway did not get", verify: func(h *gatewayHarness) error {
			machine, _ := h.fleet.userMachine(h.seededIDs[0])
			snapshot := machine.ExportState()
			if err := checkUsageRefund(snapshot, balance, fees, nonce, price); err != nil {
				return err
			}
			if got := *slotStats(h, h.seededIDs[0])[executor]; got.Cost != charged.Cost || got.Invalid != charged.Invalid {
				return fmt.Errorf("slot %d: paid %d with %d invalid, want %d with %d", executor, got.Cost, got.Invalid, charged.Cost, charged.Invalid)
			}
			return nil
		}},
	)
	runSteps(t, spec)
}

func checkUsageRefund(snapshot *types.EscrowState, balance, fees, nonce, price uint64) error {
	addedFees := (snapshot.LatestNonce - nonce) * snapshot.Config.FeePerNonce
	if snapshot.Fees != fees+addedFees || snapshot.Balance+addedFees != balance+price {
		return fmt.Errorf("payer balance = %d, fees = %d, want %d and %d", snapshot.Balance, snapshot.Fees, balance+price-addedFees, fees+addedFees)
	}
	return nil
}
