package engine

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"devshard/cmd/gateway/timeouts"
	"devshard/types"
)

const (
	refusalVoteDue   = 65 * time.Second
	executionVoteDue = 32 * time.Minute
	refusedNonce     = 1
	executedNonce    = 2
)

type deadlinePoster struct {
	failingPoster
	schedule  *timeouts.Schedule
	settledAt time.Time
	dueIn     map[uint64]time.Duration
}

func (p *deadlinePoster) VoteKind(step TimeoutStep) ScheduledVote {
	if step.Post && step.Kind == SettleByVote {
		return ScheduleRefusal
	}
	return ScheduleMiss
}

func (p *deadlinePoster) ScheduleVote(step TimeoutStep, _ bool, tried, release, pay func()) bool {
	if p.schedule == nil {
		return false
	}
	return p.schedule.Register(timeouts.Action{
		EscrowID:    step.Event.EscrowID,
		Nonce:       step.Nonce,
		Kind:        types.TimeoutReason_TIMEOUT_REASON_REFUSED,
		NotBefore:   p.VoteDeadline(step.Nonce, step.StartedAt),
		HoldRetries: true,
		Run: func(ctx context.Context) timeouts.Result {
			_, _ = p.SettleTimeout(ctx, step)
			return timeouts.Result{Outcome: timeouts.Done}
		},
		Tried:        func() { call(tried) },
		Settled:      func() { call(release) },
		NoLongerOwed: pay,
	})
}

func deadlineRace(t *testing.T, poster *deadlinePoster) (*Engine, *voteClock, *raceRegistration) {
	t.Helper()
	clock := newVoteClock()
	schedule := timeouts.New(timeouts.Config{Limit: func() int { return 64 }, Now: clock.Now, After: clock.After})
	schedule.Open("escrow-1", timeouts.Lane{})
	poster.schedule = schedule
	poster.settledAt = clock.Now()
	races, _ := retryEngine(t, poster)
	races.deps.Schedule = schedule
	t.Cleanup(races.Stop)
	return races, clock, races.admit()
}

func (p *deadlinePoster) VoteDeadline(nonce uint64, _ time.Time) time.Time {
	return p.settledAt.Add(p.dueIn[nonce])
}

func (p *deadlinePoster) Voteable(uint64) bool { return true }

func raceOwingTwoDeadlines() RaceOutcome {
	refused, executed := unsettledAttempt(), unsettledAttempt()
	refused.Nonce, executed.Nonce = refusedNonce, executedNonce
	outcome := race(refused)
	outcome.Attempts = append(outcome.Attempts, executed)
	return outcome
}

// Test flow:
//  1. Settle a race that owes a refusal vote due in 65 seconds and an execution vote due in 32 minutes.
//  2. Read the timers the vote queue armed.
//  3. Assert each vote waits on a timer of its own deadline: one task armed at the earliest would post the later vote early and hold a posting place until it falls due.
func TestEachVoteDeadlineOfARaceWaitsOnItsOwnTimer(t *testing.T) {
	poster := &deadlinePoster{dueIn: map[uint64]time.Duration{refusedNonce: refusalVoteDue, executedNonce: executionVoteDue}}
	races, clock, registration := deadlineRace(t, poster)

	races.settle(raceOwingTwoDeadlines(), nil, registration)

	require.Equal(t, []time.Duration{refusalVoteDue}, awaitDelay(t, clock, 1), "the earlier vote arms the timer; the later one does not post with it")
	require.Zero(t, poster.postCount())
}

// Test flow:
//  1. Settle a race that owes votes at two deadlines, and fire the earlier one's timer.
//  2. Assert only the refusal vote was posted and the race keeps its registration: its later vote is still owed.
//  3. Fire the later timer and assert the execution vote is posted and the registration released.
func TestARaceKeepsItsRegistrationUntilItsLastDeadlineIsPosted(t *testing.T) {
	poster := &deadlinePoster{dueIn: map[uint64]time.Duration{refusedNonce: refusalVoteDue, executedNonce: executionVoteDue}}
	races, clock, registration := deadlineRace(t, poster)

	races.settle(raceOwingTwoDeadlines(), nil, registration)
	require.Equal(t, []time.Duration{refusalVoteDue}, awaitDelay(t, clock, 1))
	clock.advance(refusalVoteDue)
	clock.fire()
	awaitPosts(t, &poster.failingPoster, 1)
	require.False(t, registration.released.Load(), "a race with a later vote still owed keeps its registration")

	rest := executionVoteDue - refusalVoteDue
	require.Equal(t, []time.Duration{refusalVoteDue, rest}, awaitDelay(t, clock, 2))
	clock.advance(rest)
	clock.fire()
	awaitPosts(t, &poster.failingPoster, 2)
	awaitReleased(t, registration)
}
