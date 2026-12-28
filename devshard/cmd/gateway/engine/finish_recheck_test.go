package engine

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"devshard/cmd/gateway/timeouts"
	"devshard/types"
)

// Test flow:
//  1. Settle an execution vote whose mark the floor has not reached.
//  2. Cancel it, as a finish that applies does.
//  3. Move the floor past the mark and assert Run was not called, and the registration was released by the cancel.
func TestAVoteWhoseFinishAppliesEarlyIsPostedAtTheNextRecheck(t *testing.T) {
	poster := &schedulingPoster{marks: map[uint64]int64{7: 5_000}}
	races, schedule, _ := engineWithSchedule(t, poster)
	poster.schedule = schedule
	schedule.Open("escrow-1", timeouts.Lane{})
	registration := races.admit()

	races.settle(race(executionLoser(7)), nil, registration)
	require.Zero(t, poster.runs.Load())
	schedule.Cancel("escrow-1", 7, types.TimeoutReason_TIMEOUT_REASON_EXECUTION)
	schedule.FloorMoved("escrow-1", 5_000)

	require.Never(t, func() bool { return poster.runs.Load() > 0 }, 50*time.Millisecond, 5*time.Millisecond, "a finish cancels the vote, so Run is not called")
	awaitReleased(t, registration)
}

// Test flow:
//  1. Claim an execution nonce and settle its vote due now, so the claim keeps it from running.
//  2. Stop the engine.
//  3. Assert Stop posts the due vote, the registration is released, and the settle queue holds nothing.
func TestAVoteWhoseFinishAppliedIsPostedAtStopNotLeftOwed(t *testing.T) {
	poster := &schedulingPoster{}
	races, schedule, harness := engineWithSchedule(t, poster)
	poster.schedule = schedule
	schedule.Open("escrow-1", timeouts.Lane{})
	registration := races.admit()
	schedule.Claim("escrow-1", 7)

	races.settle(race(executionLoser(7)), nil, registration)
	require.Zero(t, poster.runs.Load(), "the claim keeps the due vote from running")
	races.Stop()

	require.Equal(t, int32(1), poster.runs.Load(), "Stop posts a due vote instead of leaving it owed")
	awaitReleased(t, registration)
	require.Zero(t, races.OwedTimeoutVotes())
	require.Empty(t, harness.scheduledDelays())
}
