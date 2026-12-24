package state

import (
	"testing"

	"github.com/stretchr/testify/require"

	"devshard/types"
)

// Test flow:
//  1. Open a dispute and collect enough signed violations to exceed the group threshold.
//  2. Admit the group with the first violation and enter finalization.
//  3. Require an ordinary batch to be rejected without refunding the executor charge.
func TestUsageChallengeFinalizingRefusesOrdinaryRefund(t *testing.T) {
	driver := usageVoteDriver(t, false)
	id, record := openUsageVote(t, driver)
	require.Positive(t, record.ActualCost)
	var votes []*types.UsageChallengeVote
	for _, address := range record.UsageChallengeQueue {
		slot := usageVoteSlot(t, driver, address)
		votes = append(votes, signedUsageVote(t, driver, id, record, slot, cpuViolation))
	}
	require.True(t, driver.sm.UsageChallengeViolationReached(votes))
	driver.applyStore(usageVoteTx(id, votes[0]))
	driver.applyStore(txFinalize())
	before := driver.sm.ExportState()
	require.Equal(t, types.PhaseFinalizing, before.Phase)
	err := driver.apply(usageVotesTx(id, false, votes...))
	after := driver.sm.ExportState()
	require.Equal(t, before.Balance, after.Balance)
	require.Error(t, err)
	require.Equal(t, before, after)
}

// Test flow:
//  1. Save a prefix before the inference and advance the floor before opening a dispute.
//  2. Open a dispute and submit a second verifier vote with the first verifier's pre-inference report.
//  3. Require the first verifier to keep its full window.
func TestUsageChallengeFailureBeforeInferenceCannotAccelerateVote(t *testing.T) {
	driver := usageVoteDriver(t, false)
	prefix := driver.next()
	id := startUsageChallengeInference(t, driver, driver.applyStore)
	driver.applyStore(usageChallengeFinish(t, driver, id))
	const nextFloorHash = 0xab
	raiseUsageVoteFloor(driver, usageChallengeFloorHeight+1, []byte{nextFloorHash}, usageChallengeFloorTimeMs+1)
	driver.applyStore(usageChallengeTx(id, streamUnbound))
	record, found := driver.sm.Inference(id)
	require.True(t, found)
	point, known := driver.sm.HeightSyncFloorPointAsOf(prefix)
	require.True(t, known)
	require.Less(t, point.TimeMs, record.UsageChallengeOpenedAtMs)
	failure := usageRPCFailure(record.UsageChallengeQueue[0], prefix, point.TimeMs)
	second := usageVoteSlot(t, driver, record.UsageChallengeQueue[1])
	vote := signedUsageVote(t, driver, id, record, second, cpuValid)
	require.ErrorIs(t, driver.apply(usageVoteTx(id, vote, failure)), types.ErrInvalidTransition)
}

// Test flow:
//  1. Sign a pending verifier answer while the dispute is active.
//  2. Enter finalization before the answer is submitted.
//  3. Require both a fresh verification request and the delayed individual vote to be refused.
func TestUsageChallengeFinalizingRefusesIndividualChecksAndVotes(t *testing.T) {
	driver := usageVoteDriver(t, false)
	id, record := openUsageVote(t, driver)
	first := record.UsageChallengeQueue[0]
	require.NoError(t, driver.sm.CanVerifyUsageChallenge(id, first, nil))
	vote := signedUsageVote(t, driver, id, record, usageVoteSlot(t, driver, first), cpuViolation)
	driver.applyStore(txFinalize())
	checkError := driver.sm.CanVerifyUsageChallenge(id, first, nil)
	voteError := driver.apply(usageVoteTx(id, vote))
	require.Error(t, checkError)
	require.Error(t, voteError)
}

// Test flow:
//  1. Mix each ordinary CPU transaction with finalization in both orders.
//  2. Require atomic rejection and check that local composition retains only finalization.
//  3. Apply the vote alone and record history after an ML closure during finalization.
func TestUsageChallengeRequiresSeparateActiveNonce(t *testing.T) {
	driver := usageVoteDriver(t, false)
	id := startUsageChallengeInference(t, driver, driver.applyStore)
	driver.applyStore(usageChallengeFinish(t, driver, id))
	checkMixed := func(transaction *types.DevshardTx) {
		t.Helper()
		finalize := txFinalize()
		before := driver.sm.ExportState()
		for _, mixed := range [][]*types.DevshardTx{{transaction, finalize}, {finalize, transaction}} {
			require.ErrorIs(t, driver.apply(mixed...), types.ErrSessionFinalizing)
			preview, err := driver.sm.PreviewLocalBestEffort(driver.next(), mixed)
			require.NoError(t, err)
			require.Equal(t, []*types.DevshardTx{finalize}, preview.Applied)
			require.Equal(t, before, driver.sm.ExportState())
		}
	}
	opening := usageChallengeTx(id, streamUnbound)
	checkMixed(opening)
	driver.applyStore(opening)
	record, found := driver.sm.Inference(id)
	require.True(t, found)
	first := usageVoteSlot(t, driver, record.UsageChallengeQueue[0])
	vote := signedUsageVote(t, driver, id, record, first, cpuViolation)
	individual := usageVoteTx(id, vote)
	checkMixed(individual)
	driver.applyStore(individual)
	checkMixed(usageVotesTx(id, false, vote))
	driver.applyStore(validationTx(t, driver.hosts, "escrow-1", id, first, true), txFinalize())
	before := driver.sm.ExportState()
	driver.applyStore(usageVotesTx(id, true, vote))
	after := driver.sm.ExportState()
	require.Equal(t, closedHistory, after.Inferences[id].UsageChallengeClosure)
	require.Equal(t, before.Balance, after.Balance)
	require.Equal(t, before.Fees, after.Fees)
	require.Equal(t, before.HostStats, after.HostStats)
}

// Test flow:
//  1. Anchor a second verifier failure to the applied opening before that verifier's turn.
//  2. Wait one floor window and require the third verifier to remain ineligible.
//  3. Admit the same vote with a failure at the second verifier's mark.
func TestUsageChallengeFailureCannotPrecedeVerifierTurn(t *testing.T) {
	driver := usageVoteDriver(t, false)
	id, record := openUsageVote(t, driver)
	second, third := record.UsageChallengeQueue[1], record.UsageChallengeQueue[2]
	failure := driver.sm.UsageChallengeFailure(second, unimplemented)
	require.Equal(t, record.UsageChallengeOpenedAtNonce+1, failure.FloorAsOfNonce)
	const nextFloorHash = 0xab
	raiseUsageVoteFloor(driver, usageChallengeFloorHeight+1, []byte{nextFloorHash}, usageChallengeFloorTimeMs+UsageChallengeWindow.Milliseconds())
	vote := signedUsageVote(t, driver, id, record, usageVoteSlot(t, driver, third), cpuValid)
	require.ErrorIs(t, driver.sm.CanVerifyUsageChallenge(id, third, []*types.UsageChallengeRPCFailure{failure}), types.ErrInvalidTransition)
	require.ErrorIs(t, driver.apply(usageVoteTx(id, vote, failure)), types.ErrInvalidTransition)
	failure = driver.sm.UsageChallengeFailure(second, unimplemented)
	require.NoError(t, driver.sm.CanVerifyUsageChallenge(id, third, []*types.UsageChallengeRPCFailure{failure}))
	driver.applyStore(usageVoteTx(id, vote, failure))
}
