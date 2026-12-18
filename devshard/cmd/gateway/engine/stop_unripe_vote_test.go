package engine

import (
	"context"
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"devshard/cmd/gateway/timeouts"
)

const stoppedGuardWindow = 100 * time.Millisecond

func stopWithin(t *testing.T, races *Engine, what string) {
	t.Helper()
	stopped := make(chan struct{})
	go func() { races.Stop(); close(stopped) }()
	select {
	case <-stopped:
	case <-time.After(2 * time.Second):
		t.Fatalf("Stop did not return within 2s: %s", what)
	}
}

// Test flow:
//  1. Settle an execution vote whose mark the floor has not reached.
//  2. Stop the engine and assert it returns within two seconds.
//  3. Assert the vote was not run and the registration was released. A mark the floor never reaches does not hold Stop.
func TestStopReturnsWhenAQueuedVotesDeadlineKeepsSliding(t *testing.T) {
	poster := &schedulingPoster{marks: map[uint64]int64{7: 3_600_000}}
	races, schedule, _ := engineWithSchedule(t, poster)
	poster.schedule = schedule
	schedule.Open("escrow-1", timeouts.Lane{})
	registration := races.admit()

	races.settle(race(executionLoser(7)), nil, registration)
	stopWithin(t, races, "a vote whose mark the floor has not reached was waited on")

	require.Zero(t, poster.runs.Load(), "a vote that is not due is not posted at Stop")
	awaitReleased(t, registration)
	require.Zero(t, races.OwedTimeoutVotes())
}

// Test flow:
//  1. For a race whose escrow is present and for one marked escrow-missing, settle an execution vote whose mark the floor has not reached.
//  2. Stop the engine.
//  3. Assert Stop returns within two seconds, the vote was not run, and the registration is released.
func TestStopCancelsAPostWaitingOnAFrozenFloor(t *testing.T) {
	for _, escrowMissing := range []bool{false, true} {
		t.Run(fmt.Sprintf("escrow missing %t", escrowMissing), func(t *testing.T) {
			poster := &schedulingPoster{marks: map[uint64]int64{7: 3_600_000}}
			races, schedule, _ := engineWithSchedule(t, poster)
			poster.schedule = schedule
			schedule.Open("escrow-1", timeouts.Lane{})
			registration := races.admit()
			outcome := race(executionLoser(7))
			outcome.Lifecycle.EscrowMissing = escrowMissing

			races.settle(outcome, nil, registration)
			stopWithin(t, races, "a vote waiting on a frozen floor was waited on")

			require.Zero(t, poster.runs.Load(), "a vote the floor has not reached is dropped")
			awaitReleased(t, registration)
		})
	}
}

// Test flow:
//  1. Settle a due execution vote whose run waits, and wait until the run has started.
//  2. Stop the engine and assert it stays blocked while the run is in flight.
//  3. Let the run return and assert Stop returns, and the run's context was not cancelled.
func TestStopDoesNotCancelAVoteThatIsDue(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	var cancelled atomic.Bool
	poster := &schedulingPoster{vote: func(_ uint64, ctx context.Context) timeouts.Result {
		close(started)
		select {
		case <-release:
		case <-ctx.Done():
			cancelled.Store(true)
		}
		return timeouts.Result{Outcome: timeouts.Done, Applied: true}
	}}
	races, schedule, _ := engineWithSchedule(t, poster)
	poster.schedule = schedule
	schedule.Open("escrow-1", timeouts.Lane{})

	races.settle(race(executionLoser(7)), nil, races.admit())
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("the due vote's run never started")
	}
	stopped := make(chan struct{})
	go func() { races.Stop(); close(stopped) }()
	require.Eventually(t, func() bool { return races.stopping.Err() != nil }, 2*time.Second, time.Millisecond, "Stop never began")
	require.Never(t, func() bool {
		select {
		case <-stopped:
			return true
		default:
			return false
		}
	}, stoppedGuardWindow, time.Millisecond, "Stop returned while a due vote was still being posted")
	close(release)
	select {
	case <-stopped:
	case <-time.After(2 * time.Second):
		t.Fatal("Stop did not return after the due vote's run returned")
	}

	require.False(t, cancelled.Load(), "a vote that is due is posted on a live context")
}
