package scenarios

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"devshard/cmd/gateway/chain"
	"devshard/types"
)

// refusalDeadlinePassed is long enough after an answer for its refusal vote's deadline to open and the vote to run.
const refusalDeadlinePassed = 2 * time.Minute

// escrowIdle is the expectation that nothing holds the seeded escrow any more, which is what a drain and a finalize wait for.
func escrowIdle(label string) expectThat {
	return expectThat{label: label, verify: func(harness *gatewayHarness) error {
		escrowID := harness.seededIDs[0]
		if harness.currentGateway().Escrows().IsBusy(escrowID) {
			return fmt.Errorf("IsBusy(%s) = true, want no request, vote or sweep hold left on it", escrowID)
		}
		return nil
	}}
}

// escrowHeld is the expectation that something still holds the seeded escrow, which is what a drain and a finalize wait for.
func escrowHeld(label string) expectThat {
	return expectThat{label: label, verify: func(harness *gatewayHarness) error {
		escrowID := harness.seededIDs[0]
		if !harness.currentGateway().Escrows().IsBusy(escrowID) {
			return fmt.Errorf("IsBusy(%s) = false, want the queued answer's refusal vote holding it", escrowID)
		}
		return nil
	}}
}

// Test flow:
//  1. Boot with the warm-up probe armed and a guarantee of one, send one request, and advance a minute so it is answered.
//  2. Deactivate the seeded escrow and advance thirty seconds.
//  3. Assert nothing holds the escrow, so its drain can finish and an operator can activate it again.
func TestADeactivatedEscrowIsNotHeldAfterItsLastRequest(t *testing.T) {
	spec := plannerSpec()
	spec.model.fullContextSlots = 1
	spec.armedFloor = true
	spec.steps = []harnessStep{
		sendRequests{promptBytes: 200, maxTokens: 64, count: 1},
		advance{by: time.Minute},
		operatorDeactivates{escrowID: seededID(0)},
		advance{by: 30 * time.Second},
		escrowIdle("the drained escrow holds nothing"),
	}
	runSteps(t, spec)
}

// Test flow:
//  1. Boot with the warm-up probe armed and a guarantee of one, and send one request one after another, as the e2e stand does, so its confirm and finish are still queued and its refusal vote is registered.
//  2. Deactivate the seeded escrow the moment the request is answered, advance ten seconds and assert the refusal vote still holds the escrow, because a vote does not run before its deadline.
//  3. Advance two minutes, past the refusal deadline, and assert nothing holds the escrow any more.
func TestAnEscrowDeactivatedRightAfterAnAnswerIsFreedOnceItsRefusalDeadlineOpens(t *testing.T) {
	spec := plannerSpec()
	spec.model.fullContextSlots = 1
	spec.armedFloor = true
	spec.steps = []harnessStep{
		sendRequests{promptBytes: 200, maxTokens: 64, count: 1, sequential: true},
		operatorDeactivates{escrowID: seededID(0)},
		advance{by: 10 * time.Second},
		escrowHeld("the answer's refusal vote holds the escrow before its deadline"),
		advance{by: refusalDeadlinePassed},
		escrowIdle("the escrow holds nothing once the refusal deadline opened"),
	}
	runSteps(t, spec)
}

// Test flow:
//  1. Boot with the warm-up probe armed and a guarantee of one, and send one request one after another, as the e2e stand does.
//  2. Advance ten seconds and assert an operator settle without force is refused as busy, because the answer's refusal vote waits for its deadline.
//  3. Advance three minutes, past the refusal deadline, and assert the chain holds the escrow settled, because the manager kept the busy settle and finished it once the hold went.
func TestAnEscrowSettledRightAfterAnAnswerIsBusyUntilItsRefusalDeadlineOpens(t *testing.T) {
	spec := plannerSpec()
	spec.model.fullContextSlots = 1
	spec.armedFloor = true
	spec.steps = []harnessStep{
		sendRequests{promptBytes: 200, maxTokens: 64, count: 1, sequential: true},
		advance{by: 10 * time.Second},
		expectThat{label: "the settle before the refusal deadline is busy", verify: func(harness *gatewayHarness) error {
			escrowID := harness.seededIDs[0]
			if _, err := harness.currentGateway().Settle(context.Background(), escrowID, false); !errors.Is(err, chain.ErrDevshardBusy) {
				return fmt.Errorf("Settle(%s, force false) = %v, want %v", escrowID, err, chain.ErrDevshardBusy)
			}
			return nil
		}},
		advance{by: refusalDeadlinePassed + time.Minute},
		seededEscrowSettled("the busy settle finished after the refusal deadline"),
	}
	runSteps(t, spec)
}

// Test flow:
//  1. Boot with participant 0 offline, so its attempts are refused, and send eight requests one after another.
//  2. Advance five minutes, past the refusal timeout and its vote.
//  3. Assert no record is left Pending, and nothing holds the escrow, so a finalize is not refused as busy.
func TestAnEscrowIsNotHeldOnceItsRefusalVotesApplied(t *testing.T) {
	spec := plannerSpec()
	spec.model.fullContextSlots = 1
	spec.armedFloor = true
	spec.behaviours = map[int]participantBehaviour{0: {offline: true}}
	spec.steps = []harnessStep{
		sendRequests{promptBytes: 200, maxTokens: 64, count: 8, sequential: true},
		advance{by: 5 * time.Minute},
		expectThat{label: "the refused records were voted", verify: func(harness *gatewayHarness) error {
			if hasRecord(harness, harness.seededIDs[0], types.StatusPending) {
				return fmt.Errorf("hasRecord(%s, Pending) = true, want every refusal voted", harness.seededIDs[0])
			}
			return nil
		}},
		escrowIdle("the escrow holds nothing once its votes applied"),
	}
	runSteps(t, spec)
}
