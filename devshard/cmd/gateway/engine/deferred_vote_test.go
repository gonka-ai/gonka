package engine

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"devshard/cmd/gateway/timeouts"
)

// Test flow:
//  1. Settle an execution vote whose mark the floor has not reached, on a schedule with one posting place.
//  2. Settle a second execution vote the floor already covers, and assert it runs while the first is still waiting, so a vote inside its mark holds no place.
//  3. Move the floor past the first mark and assert that vote runs then.
func TestAVoteRefusedThenRecoveredFreesItsPlaceAndPostsAtTheExecutionDeadline(t *testing.T) {
	poster := &schedulingPoster{marks: map[uint64]int64{7: 5_000, 8: 100}}
	races, schedule, harness := engineWithSchedule(t, poster)
	poster.schedule = schedule
	races.deps.Schedule = schedule
	schedule.Open("escrow-1", timeouts.Lane{})
	schedule.FloorMoved("escrow-1", 1_000)
	waiting := races.admit()
	races.settle(race(executionLoser(7)), nil, waiting)
	require.Zero(t, poster.runs.Load(), "a vote inside its mark is not posted")
	require.False(t, waiting.released.Load())

	neighbour := races.admit()
	races.settle(race(executionLoser(8)), nil, neighbour)
	require.Eventually(t, func() bool { return poster.runs.Load() == 1 }, 2*time.Second, time.Millisecond, "the due vote took the free place")
	require.Zero(t, races.OwedTimeoutVotes())
	require.Empty(t, harness.scheduledDelays())

	schedule.FloorMoved("escrow-1", 5_000)
	require.Eventually(t, func() bool { return poster.runs.Load() == 2 }, 2*time.Second, time.Millisecond, "the waiting vote posts when the floor reaches its mark")
	awaitReleased(t, waiting)
	awaitReleased(t, neighbour)
}

// Test flow:
//  1. Settle 200 execution votes due at one mark, spread over four escrows because one escrow runs at most half the places, and one whose mark is still ahead, on a schedule with 64 places. Each due run holds its place until released.
//  2. Move the floor to the shared mark. Assert exactly 64 run, and the later mark has not.
//  3. Release the running votes. Assert the other due votes run, and the later mark still has not: a vote inside its mark holds no place.
//  4. Move the floor past the later mark and assert that vote runs.
func TestTwoHundredDeferredVotesStartOnTimeThroughSixtyFourPlaces(t *testing.T) {
	const votes, places, firstNonce, escrows = 200, 64, 100, 4
	const dueMark, laterMark int64 = 1_000, 5_000
	release := make(chan struct{})
	var startedMu sync.Mutex
	started := map[uint64]bool{}
	marks := map[uint64]int64{1: laterMark}
	for index := range votes {
		marks[uint64(firstNonce+index)] = dueMark
	}
	poster := &schedulingPoster{
		marks: marks,
		vote: func(nonce uint64, _ context.Context) timeouts.Result {
			startedMu.Lock()
			started[nonce] = true
			startedMu.Unlock()
			<-release
			return timeouts.Result{Outcome: timeouts.Done, Applied: true}
		},
	}
	count := func() int {
		startedMu.Lock()
		defer startedMu.Unlock()
		return len(started)
	}
	began := func(nonce uint64) bool {
		startedMu.Lock()
		defer startedMu.Unlock()
		return started[nonce]
	}
	races, schedule, _ := engineWithSchedule(t, poster)
	poster.schedule = schedule
	for escrow := range escrows {
		schedule.Open(fmt.Sprintf("escrow-%d", escrow+1), timeouts.Lane{})
	}
	for index := range votes {
		outcome := race(executionLoser(uint64(firstNonce + index)))
		outcome.EscrowID = fmt.Sprintf("escrow-%d", index%escrows+1)
		races.settle(outcome, nil, races.admit())
	}
	races.settle(race(executionLoser(1)), nil, races.admit())
	var unblock sync.Once
	letGo := func() { unblock.Do(func() { close(release) }) }
	defer letGo()

	for escrow := range escrows {
		schedule.FloorMoved(fmt.Sprintf("escrow-%d", escrow+1), dueMark)
	}
	require.Eventually(t, func() bool { return count() == places }, 2*time.Second, time.Millisecond, "the posting limit starts the first due votes")
	require.Never(t, func() bool { return count() > places }, 50*time.Millisecond, 5*time.Millisecond, "a due vote waits for a place")
	require.False(t, began(1), "a vote inside its mark holds no place")

	letGo()
	require.Eventually(t, func() bool { return count() == votes }, 2*time.Second, time.Millisecond, "the rest of the due votes run once a place is free")
	require.False(t, began(1))

	schedule.FloorMoved("escrow-1", laterMark)
	require.Eventually(t, func() bool { return began(1) }, 2*time.Second, time.Millisecond, "the later vote runs when its mark is reached")
}

// Test flow:
//  1. Settle one race of two execution votes whose marks the floor has not reached.
//  2. Move the floor past the earlier mark. Assert that vote runs and the race stays registered.
//  3. Move the floor past the later mark. Assert that vote runs and the registration is released then.
func TestARaceWithTwoDeferredVotesIsSettledOnlyAfterTheLastOne(t *testing.T) {
	poster := &schedulingPoster{marks: map[uint64]int64{11: 1_000, 12: 2_000}}
	races, schedule, harness := engineWithSchedule(t, poster)
	poster.schedule = schedule
	schedule.Open("escrow-1", timeouts.Lane{})
	earlier, later := executionLoser(11), executionLoser(12)
	outcome := race(earlier)
	outcome.Attempts = []AttemptOutcome{earlier, later}
	registration := races.admit()

	races.settle(outcome, nil, registration)

	require.False(t, registration.released.Load())
	require.Zero(t, poster.runs.Load())
	require.Empty(t, harness.scheduledDelays())
	schedule.FloorMoved("escrow-1", 1_000)
	require.Eventually(t, func() bool { return poster.runs.Load() == 1 }, 2*time.Second, time.Millisecond, "the earlier vote runs at its mark")
	require.False(t, registration.released.Load(), "the later vote is still owed")
	schedule.FloorMoved("escrow-1", 2_000)
	require.Eventually(t, func() bool { return poster.runs.Load() == 2 }, 2*time.Second, time.Millisecond, "the later vote runs at its mark")
	awaitReleased(t, registration)
}
