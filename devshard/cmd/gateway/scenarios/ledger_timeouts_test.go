package scenarios

import (
	"fmt"
	"testing"
	"time"

	"devshard/cmd/gateway/accounting"
	"devshard/types"
)

// ledgerTimeoutTotals sums an escrow's in-flight nonces, unfinished executions and applied timeouts across its ledger rows.
func ledgerTimeoutTotals(harness *gatewayHarness, escrowID string) (inFlight, unfinishedExecution, applied uint64, known bool) {
	running := harness.currentGateway()
	if running == nil || running.Nonces() == nil {
		return 0, 0, 0, false
	}
	for _, record := range running.Nonces().Book().Query(accounting.QueryFilter{EscrowIDs: []string{escrowID}}) {
		known = true
		inFlight += record.InFlight
		unfinishedExecution += record.Dispositions[accounting.DispositionUnfinishedExecution]
		applied += record.TimeoutOutcomes[accounting.TimeoutApplied]
	}
	return inFlight, unfinishedExecution, applied, known
}

// Test flow:
//  1. Boot with the warm-up probe armed and a guarantee of one, make every participant stall after its receipt, and send one request.
//  2. Advance forty-one minutes, past the execution timeout the schedule posts for the stalled attempts.
//  3. Assert no record is left Started, and the ledger holds none of the escrow's nonces in flight: each timed-out attempt is an unfinished execution with the applied outcome, although no engine event reported the vote the schedule posted.
func TestAScheduledExecutionTimeoutLeavesNoNonceInFlightInTheLedger(t *testing.T) {
	spec := plannerSpec()
	spec.model.fullContextSlots = 1
	spec.armedFloor = true
	spec.steps = []harnessStep{
		changeParticipants{change: func(behaviour *participantBehaviour) { behaviour.stall = true }},
		sendRequests{promptBytes: 200, maxTokens: 64, count: 1},
		advance{by: 41 * time.Minute},
		expectThat{label: "the timed-out attempts are settled in the ledger", verify: func(harness *gatewayHarness) error {
			escrowID := harness.seededIDs[0]
			if hasRecord(harness, escrowID, types.StatusStarted) {
				return fmt.Errorf("hasRecord(%s, Started) = true, want the execution timeout applied", escrowID)
			}
			inFlight, unfinished, applied, known := ledgerTimeoutTotals(harness, escrowID)
			if !known || inFlight != 0 || unfinished == 0 || applied < unfinished {
				return fmt.Errorf("ledger of %s: in_flight %d, unfinished_execution %d, applied %d, known %v; want none in flight and every unfinished execution applied", escrowID, inFlight, unfinished, applied, known)
			}
			return nil
		}},
	}
	runSteps(t, spec)
}

// ledgerFailedVotes sums an escrow's timeout votes the ledger saw fail, for want of votes or of a collection.
func ledgerFailedVotes(harness *gatewayHarness, escrowID string) uint64 {
	running := harness.currentGateway()
	if running == nil || running.Nonces() == nil {
		return 0
	}
	var failed uint64
	for _, record := range running.Nonces().Book().Query(accounting.QueryFilter{EscrowIDs: []string{escrowID}}) {
		failed += record.TimeoutOutcomes[accounting.TimeoutInsufficientVotes] + record.TimeoutOutcomes[accounting.TimeoutVoteCollectionFailed]
	}
	return failed
}

const gaveUpLine = "timeout vote gave up after its last round"

// gaveUpLines counts the error lines this scenario's gateway wrote for a vote that used every round.
func gaveUpLines(harness *gatewayHarness) int {
	count := 0
	for _, entry := range harness.logged.All()[harness.logStart:] {
		if entry.Level == "error" && entry.Msg == gaveUpLine {
			count++
		}
	}
	return count
}

// noQuorumSettled is the expectation that no timeout applied and the ledger counted every stalled attempt as a failed vote, none left in flight.
func noQuorumSettled(label string) expectThat {
	return expectThat{label: label, verify: func(harness *gatewayHarness) error {
		escrowID := harness.seededIDs[0]
		if !hasRecord(harness, escrowID, types.StatusStarted) {
			return fmt.Errorf("hasRecord(%s, Started) = false, want the stalled records kept: no quorum voted", escrowID)
		}
		inFlight, _, _, known := ledgerTimeoutTotals(harness, escrowID)
		failed := ledgerFailedVotes(harness, escrowID)
		if !known || inFlight != 0 || failed == 0 {
			return fmt.Errorf("ledger of %s: in_flight %d, failed votes %d, known %v; want none in flight and the failed votes counted", escrowID, inFlight, failed, known)
		}
		if lines := gaveUpLines(harness); lines == 0 {
			return fmt.Errorf("gave-up error lines = 0, want one per vote that used every round")
		}
		return nil
	}}
}

// noQuorumSteps stalls every participant after its receipt and silences the timeout votes of silenced, or of everyone when it is nil, then sends one request.
func noQuorumSteps(silenced []int) []harnessStep {
	return []harnessStep{
		changeParticipants{change: func(behaviour *participantBehaviour) { behaviour.stall = true }},
		changeParticipants{indexes: silenced, change: func(behaviour *participantBehaviour) { behaviour.votesOffline = true }},
		sendRequests{promptBytes: 200, maxTokens: 64, count: 1},
	}
}

func noQuorumSpec() testSpec {
	spec := plannerSpec()
	spec.model.fullContextSlots = 1
	spec.armedFloor = true
	return spec
}

// Test flow:
//  1. Boot with the warm-up probe armed and a guarantee of one, make every participant stall after its receipt, and leave either no participant or only participant 0 answering timeout votes, too few for the threshold of four slots.
//  2. Send one request and advance forty-one minutes, past the execution timeout the schedule posts and through its three rounds.
//  3. Assert the stalled records are still Started: with no quorum no timeout applies.
//  4. Assert the ledger counts each stalled attempt as a failed vote, none left in flight, and the gateway logged an error for the vote that used every round.
func TestAScheduledTimeoutWithoutAQuorumIsNotApplied(t *testing.T) {
	for _, testCase := range []struct {
		name     string
		silenced []int
	}{
		{name: "nobody answers", silenced: nil},
		{name: "one participant answers", silenced: []int{1, 2, 3}},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			spec := noQuorumSpec()
			spec.steps = append(noQuorumSteps(testCase.silenced), advance{by: 41 * time.Minute}, noQuorumSettled("no quorum ends as failed votes"))
			runSteps(t, spec)
		})
	}
}

// Test flow:
//  1. Boot with every participant stalling after its receipt and answering no timeout vote, and send one request.
//  2. Advance thirty-three minutes, past the execution timeout, so the first round has failed, and restart the gateway.
//  3. Advance ten more minutes and assert no timeout applied, the ledger counts the failed votes with none in flight, and the gave-up error was logged: the restart neither lost the vote nor left it in flight; the invariants assert every nonce is counted once.
func TestARestartDuringTheRoundsStillEndsTheVoteInTheLedger(t *testing.T) {
	spec := noQuorumSpec()
	spec.steps = append(noQuorumSteps(nil),
		advance{by: 33 * time.Minute},
		restartGateway{},
		advance{by: 10 * time.Minute},
		noQuorumSettled("the restarted gateway ends the vote"),
	)
	runSteps(t, spec)
}

// Test flow:
//  1. Boot with every participant stalling after its receipt, and send one request.
//  2. Advance forty-one minutes so the schedule's execution timeout applies, then restart the gateway and advance one more minute.
//  3. Assert the ledger still shows the timed-out attempts as applied unfinished executions, none in flight.
func TestAnAppliedTimeoutStaysSettledInTheLedgerAcrossARestart(t *testing.T) {
	spec := noQuorumSpec()
	spec.steps = []harnessStep{
		changeParticipants{change: func(behaviour *participantBehaviour) { behaviour.stall = true }},
		sendRequests{promptBytes: 200, maxTokens: 64, count: 1},
		advance{by: 41 * time.Minute},
		restartGateway{},
		advance{by: time.Minute},
		expectThat{label: "the applied timeouts survive the restart", verify: func(harness *gatewayHarness) error {
			escrowID := harness.seededIDs[0]
			inFlight, unfinished, applied, known := ledgerTimeoutTotals(harness, escrowID)
			if !known || inFlight != 0 || unfinished == 0 || applied < unfinished {
				return fmt.Errorf("ledger of %s after a restart: in_flight %d, unfinished_execution %d, applied %d; want none in flight and every unfinished execution applied", escrowID, inFlight, unfinished, applied)
			}
			return nil
		}},
	}
	runSteps(t, spec)
}
