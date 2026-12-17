package scenarios

import (
	"errors"
	"fmt"
	"testing"
	"time"
)

// pastTheRefusalProof outlasts the refusal deadline and the window in which a verifier still asks the executor.
const pastTheRefusalProof = 8 * time.Minute

// retireTheSeededEscrow moves the chain into the bridge window before PoC, so the escrow finalizes and settles.
func retireTheSeededEscrow() []harnessStep {
	return []harnessStep{
		moveChain{move: func(blockchain *fakeChain) { blockchain.moveToHeight(1900) }},
		advance{by: 10 * time.Minute},
		seededEscrowSettled("the escrow settled"),
	}
}

// theGatewaySkippedNonces is the precondition that the escrow holds nonces no host was sent.
func theGatewaySkippedNonces(harness *gatewayHarness) error {
	if burned := burnedNonces(harness, harness.seededIDs[0]); burned == 0 {
		return errors.New("no nonce skipped on the seeded escrow, want at least one")
	}
	return nil
}

// missesStayWithinFailedSends asserts no host carries more misses than the sends that failed on it.
func missesStayWithinFailedSends(harness *gatewayHarness) error {
	stats := slotStats(harness, harness.seededIDs[0])
	for index, address := range harness.fleet.order {
		slot, failed := stats[uint32(index)], harness.fleet.failedSendsTo(address)
		if slot == nil {
			return fmt.Errorf("participant %d has no stats", index)
		}
		if int(slot.Missed) > failed {
			return fmt.Errorf("participant %d: missed %d with %d failed sends, want no miss for a nonce it was never sent", index, slot.Missed, failed)
		}
	}
	return nil
}

// Test flow:
//  1. Run a confirmation PoC that keeps only participant 0 serving, and send twenty requests: the gateway skips the nonces of the other three.
//  2. End the PoC, send twenty more and let the escrow outlive the refusal proof window.
//  3. Retire the escrow and assert it settled with no miss on any host: no request failed on any of them.
func TestAHostTakenForPoCIsNotChargedForSkippedNonces(t *testing.T) {
	spec := defaultSpec()
	spec.armedFloor = true
	spec.steps = append([]harnessStep{
		moveChain{move: func(blockchain *fakeChain) { blockchain.confirmationPoCPreserving(0) }},
		advance{by: 30 * time.Second},
		sendRequests{promptBytes: 200, maxTokens: 64, count: 20, sequential: true},
		expectThat{label: "the gateway skipped nonces", verify: theGatewaySkippedNonces},
		moveChain{move: func(blockchain *fakeChain) { blockchain.setConfirmationPoC(false) }},
		advance{by: 30 * time.Second},
		sendRequests{promptBytes: 200, maxTokens: 64, count: 20, sequential: true},
		advance{by: pastTheRefusalProof},
	}, retireTheSeededEscrow()...)
	spec.steps = append(spec.steps, expectThat{label: "misses stay within failed sends", verify: missesStayWithinFailedSends})
	runSteps(t, spec)
}

// Test flow:
//  1. Take participant 1 offline and send forty requests one after another: its cut-off opens and the gateway skips its nonces.
//  2. Bring participant 1 back and let the escrow outlive the refusal proof window.
//  3. Retire the escrow and assert it settled with no more misses on participant 1 than the sends that failed on it.
func TestARecoveredHostIsNotChargedForSkippedNonces(t *testing.T) {
	spec := defaultSpec()
	spec.armedFloor = true
	spec.steps = append([]harnessStep{
		advance{by: time.Minute},
		changeParticipants{indexes: []int{1}, change: func(behaviour *participantBehaviour) { behaviour.offline = true }},
		sendRequests{promptBytes: 200, maxTokens: 64, count: 40, sequential: true},
		expectThat{label: "the gateway skipped nonces", verify: theGatewaySkippedNonces},
		changeParticipants{indexes: []int{1}, change: func(behaviour *participantBehaviour) { behaviour.offline = false }},
		advance{by: pastTheRefusalProof},
	}, retireTheSeededEscrow()...)
	spec.steps = append(spec.steps, expectThat{label: "misses stay within failed sends", verify: missesStayWithinFailedSends})
	runSteps(t, spec)
}

func burnedNonces(harness *gatewayHarness, escrowID string) float64 {
	families, err := harness.currentGateway().Telemetry().Registry().Gather()
	if err != nil {
		return 0
	}
	burned := 0.0
	for _, family := range families {
		if family.GetName() != "devshard_gateway_ghost_nonces_burned_total" {
			continue
		}
		for _, metric := range family.GetMetric() {
			for _, label := range metric.GetLabel() {
				if label.GetName() == "devshard_id" && label.GetValue() == escrowID {
					burned += metric.GetCounter().GetValue()
				}
			}
		}
	}
	return burned
}
