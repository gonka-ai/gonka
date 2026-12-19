package scenarios

import (
	"fmt"
	"net/http"
	"testing"
	"time"

	"devshard/cmd/gateway/internal/logcapture"
	"devshard/cmd/gateway/internal/logkey"
	"devshard/cmd/gateway/scheduler"
	"devshard/types"
)

const (
	pastTheRefusalProof = 8 * time.Minute
	observerRefresh     = 30 * time.Second
	settlementAllowance = 10 * time.Minute
	bridgeLeadBlocks    = 200
	offlineParticipant  = 1
	firstDiffNonce      = 1
	burnLine            = "nonce burned for nobody"
)

func retireTheSeededEscrow() []harnessStep {
	return []harnessStep{
		moveChain{move: func(blockchain *fakeChain) {
			blockchain.moveToHeight(blockchain.snapshotEpoch().setNewValidators - bridgeLeadBlocks)
		}},
		advance{by: settlementAllowance},
		seededEscrowSettled("the escrow settled"),
	}
}

func sendSequentialRequests(count int) sendRequests {
	const (
		promptBytes = 200
		maxTokens   = 64
	)
	return sendRequests{promptBytes: promptBytes, maxTokens: maxTokens, count: count, sequential: true}
}

func measureBurns(reason string, indexes ...int) (expectThat, expectThat) {
	baselines := make(map[string]float64)
	before := expectThat{label: "record burn counts before requests", verify: func(harness *gatewayHarness) error {
		for _, index := range indexes {
			participant := harness.fleet.order[index]
			count, err := countBurnedNonces(harness, harness.seededIDs[0], participant, reason)
			if err != nil {
				return err
			}
			baselines[participant] = count
		}
		return nil
	}}
	after := expectThat{label: "each excluded participant had nonces skipped", verify: func(harness *gatewayHarness) error {
		escrowID := harness.seededIDs[0]
		for _, index := range indexes {
			participant := harness.fleet.order[index]
			count, err := countBurnedNonces(harness, escrowID, participant, reason)
			if err != nil {
				return err
			}
			if count <= baselines[participant] {
				return fmt.Errorf("countBurnedNonces(%s, %s, %s) = %v, want more than %v", escrowID, participant, reason, count, baselines[participant])
			}
		}
		return nil
	}}
	return before, after
}

func verifyHostMisses(harness *gatewayHarness) error {
	escrowID := harness.seededIDs[0]
	machine, built := harness.fleet.userMachine(escrowID)
	if !built {
		return fmt.Errorf("userMachine(%s) = missing, want the settled session", escrowID)
	}
	escrow, err := harness.fleet.escrowFor(escrowID)
	if err != nil {
		return fmt.Errorf("reading escrow %s: %w", escrowID, err)
	}
	diffs, err := escrow.store.GetDiffs(escrowID, firstDiffNonce, machine.LatestNonce())
	if err != nil {
		return fmt.Errorf("reading applied diffs for %s: %w", escrowID, err)
	}
	starts := make(map[uint64]bool)
	refusals := make(map[uint64]bool)
	for _, diff := range diffs {
		for _, transaction := range diff.Txs {
			if start := transaction.GetStartInference(); start != nil {
				starts[start.InferenceId] = true
			}
			if timeout := transaction.GetTimeoutInference(); timeout != nil && timeout.Reason == types.TimeoutReason_TIMEOUT_REASON_REFUSED {
				refusals[timeout.InferenceId] = true
			}
		}
	}
	skipped := make(map[uint64]bool)
	for _, entry := range harness.loggedEntries() {
		if entry.Msg != burnLine || logcapture.Field(entry, logkey.Escrow) != escrowID {
			continue
		}
		nonce, found := logcapture.Field(entry, logkey.Nonce).(uint64)
		if !found || !starts[nonce] || refusals[nonce] {
			return fmt.Errorf("burn(%s, %v) = nonce %d started %t refused %t, want a committed nonce without a refusal", escrowID, logcapture.Field(entry, logkey.Host), nonce, starts[nonce], refusals[nonce])
		}
		skipped[nonce] = true
	}
	if len(skipped) == 0 {
		return fmt.Errorf("burns(%s) = %d, want at least 1 skipped nonce", escrowID, len(skipped))
	}
	stats := slotStats(harness, escrowID)
	for _, slot := range escrow.group {
		address := slot.ValidatorAddress
		failed := harness.fleet.collectFailedNonces(escrow, address)
		for nonce := range failed {
			if !refusals[nonce] {
				return fmt.Errorf("refusal(%s, %s, %d) = missing, want an applied refusal timeout", escrowID, address, nonce)
			}
			delete(refusals, nonce)
		}
		if stats[slot.SlotID] == nil {
			return fmt.Errorf("slotStats(%s, %s, %d) = nil, want host statistics", escrowID, address, slot.SlotID)
		}
		if missed := stats[slot.SlotID].Missed; int(missed) != len(failed) {
			return fmt.Errorf("slotStats(%s, %s, %d).Missed = %d, want %d", escrowID, address, slot.SlotID, missed, len(failed))
		}
	}
	if len(refusals) != 0 {
		return fmt.Errorf("unmatchedRefusals(%s) = %v, want none", escrowID, refusals)
	}
	return nil
}

// Test flow:
//  1. Run a confirmation PoC that keeps only participant 0 serving, and send twenty requests: the gateway skips the nonces of the other three.
//  2. End the PoC, send twenty more and let the escrow outlive the refusal proof window.
//  3. Retire the escrow and assert it settled with no miss on any host: no request failed on any of them.
func TestAHostTakenForPoCIsNotChargedForSkippedNonces(t *testing.T) {
	const (
		preservedParticipant = 0
		requestsPerPhase     = 20
	)
	spec := defaultSpec()
	excludedParticipants := make([]int, 0, spec.participants)
	for index := range spec.participants {
		if index != preservedParticipant {
			excludedParticipants = append(excludedParticipants, index)
		}
	}
	before, after := measureBurns(scheduler.GhostReasonPoCUnavailable, excludedParticipants...)
	spec.armedFloor = true
	spec.steps = append([]harnessStep{
		moveChain{move: func(blockchain *fakeChain) { blockchain.startConfirmationPoC(preservedParticipant) }},
		advance{by: observerRefresh},
		before,
		sendSequentialRequests(requestsPerPhase),
		after,
		expectThat{label: "clients served during PoC", verify: everyAnswer(requestsPerPhase, http.StatusOK)},
		moveChain{move: func(blockchain *fakeChain) { blockchain.setConfirmationPoC(false) }},
		advance{by: observerRefresh},
		sendSequentialRequests(requestsPerPhase),
		expectThat{label: "clients served after PoC", verify: everyAnswer(requestsPerPhase+requestsPerPhase, http.StatusOK)},
		advance{by: pastTheRefusalProof},
	}, retireTheSeededEscrow()...)
	spec.steps = append(spec.steps, expectThat{label: "only refused inferences incurred misses", verify: verifyHostMisses})
	runSteps(t, spec)
}

// Test flow:
//  1. Take participant 1 offline and send forty requests one after another: its cut-off opens and the gateway skips its nonces.
//  2. Keep the host offline through the refusal proof window, bring it back and verify a new request succeeds.
//  3. Retire the escrow and match each refusal timeout and each slot's misses to the failed inferences.
func TestARecoveredHostIsNotChargedForSkippedNonces(t *testing.T) {
	const (
		warmupAllowance  = time.Minute
		outageRequests   = 40
		recoveryRequests = 1
	)
	spec := defaultSpec()
	spec.armedFloor = true
	before, after := measureBurns(scheduler.GhostReasonCutOff, offlineParticipant)
	spec.steps = append([]harnessStep{
		advance{by: warmupAllowance},
		changeParticipants{indexes: []int{offlineParticipant}, change: func(behaviour *participantBehaviour) { behaviour.offline = true }},
		before,
		sendSequentialRequests(outageRequests),
		after,
		expectThat{label: "the offline participant refused an inference", verify: func(harness *gatewayHarness) error {
			escrowID, address := harness.seededIDs[0], harness.fleet.order[offlineParticipant]
			escrow, err := harness.fleet.escrowFor(escrowID)
			if err != nil {
				return fmt.Errorf("reading escrow %s: %w", escrowID, err)
			}
			if failed := harness.fleet.collectFailedNonces(escrow, address); len(failed) == 0 {
				return fmt.Errorf("collectFailedNonces(%s, %s) = %d, want at least 1", escrowID, address, len(failed))
			}
			return nil
		}},
		advance{by: pastTheRefusalProof},
		changeParticipants{indexes: []int{offlineParticipant}, change: func(behaviour *participantBehaviour) { behaviour.offline = false }},
		sendSequentialRequests(recoveryRequests),
		expectThat{label: "clients served after recovery", verify: everyAnswer(outageRequests+recoveryRequests, http.StatusOK)},
	}, retireTheSeededEscrow()...)
	spec.steps = append(spec.steps, expectThat{label: "only refused inferences incurred misses", verify: verifyHostMisses})
	runSteps(t, spec)
}
