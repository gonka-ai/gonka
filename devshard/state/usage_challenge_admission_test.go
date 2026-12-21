package state

import (
	"testing"

	"github.com/stretchr/testify/require"

	"devshard/types"
)

// Test flow:
//  1. Open a dispute and advance the floor through the queue.
//  2. Compare eligibility in assigned and group windows.
func TestCanVerifyUsageChallengeAcrossAssignedAndGroupAdmission(t *testing.T) {
	d := usageVoteDriver(t, false)
	id, rec := openUsageVote(t, d)
	first, second := rec.UsageChallengeQueue[0], rec.UsageChallengeQueue[1]
	executor := d.hosts[rec.ExecutorSlot].Address()
	can := func(address string, failures ...*types.UsageChallengeRPCFailure) error {
		return d.sm.CanVerifyUsageChallenge(id, address, failures)
	}

	require.NoError(t, can(first))
	require.ErrorIs(t, can(second), types.ErrInvalidTransition)
	require.ErrorIs(t, can(executor), types.ErrSelfValidation)
	require.ErrorIs(t, can("foreign"), types.ErrSlotNotInGroup)
	failure := usageRPCFailure(first, d.next(), usageChallengeFloorTimeMs)
	before := d.sm.ExportState()
	require.NoError(t, can(second, failure))
	require.Equal(t, before, d.sm.ExportState())
	failure.FloorTimeMs++
	require.ErrorIs(t, can(second, failure), types.ErrInvalidTransition)
	failure.FloorTimeMs--
	require.Error(t, can(first, failure))

	vote := signedUsageVote(t, d, id, rec, usageVoteSlot(t, d, first), cpuVerifier)
	d.applyStore(usageVoteTx(id, vote))
	require.ErrorIs(t, can(first), types.ErrInvalidTransition)
	require.NoError(t, can(second))

	raiseUsageVoteFloor(d, usageChallengeFloorHeight+1, []byte{0xab}, usageChallengeFloorTimeMs+539_999)
	require.ErrorIs(t, can(first), types.ErrInvalidTransition)
	raiseUsageVoteFloor(d, usageChallengeFloorHeight+2, []byte{0xac}, usageChallengeFloorTimeMs+540_000)
	require.NoError(t, can(first), "an earlier inconclusive answer is allowed in the group")
	require.NoError(t, can(rec.UsageChallengeQueue[3]))
	require.ErrorIs(t, can(executor), types.ErrSelfValidation)
	require.ErrorIs(t, can("foreign"), types.ErrSlotNotInGroup)
	d.applyStore(usageVotesTx(id, false, vote))
	require.ErrorIs(t, can(first), types.ErrInvalidTransition)
	require.ErrorIs(t, d.sm.CanVerifyUsageChallenge(id+100, first, nil), types.ErrInferenceNotFound)
}
