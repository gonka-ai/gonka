package engine

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"devshard/cmd/gateway/timeouts"
	"devshard/types"
)

// schedulingPoster is the registry's poster as the race sees it: execution
// steps are registered on the schedule, and the settle queue is not used.
// marks supplies MarkMs per nonce; an absent nonce has no floor gate.
// vote replaces the run that applies at once.
type schedulingPoster struct {
	schedule *timeouts.Schedule
	marks    map[uint64]int64
	vote     func(nonce uint64, ctx context.Context) timeouts.Result
	nonces   []uint64
	runs     atomic.Int32
}

func (p *schedulingPoster) VoteDeadline(uint64, time.Time) time.Time { return time.Time{} }

func (p *schedulingPoster) Voteable(uint64) bool { return true }

// unvoteableSchedulingPoster registers nothing for the nonces it calls unvoteable.
type unvoteableSchedulingPoster struct {
	schedulingPoster
	blocked map[uint64]bool
}

func (p *unvoteableSchedulingPoster) Voteable(nonce uint64) bool { return !p.blocked[nonce] }

func (p *schedulingPoster) SettleTimeout(context.Context, TimeoutStep) (TimeoutVote, error) {
	return TimeoutVote{}, nil
}

func (p *schedulingPoster) VoteKind(step TimeoutStep) ScheduledVote {
	if step.Post && step.Kind == SettleByVote && step.Event.Kind == TimeoutKindExecution {
		return ScheduleExecution
	}
	return ScheduleMiss
}

func (p *schedulingPoster) ScheduleVote(step TimeoutStep, _ bool, tried, release, _ func()) bool {
	p.nonces = append(p.nonces, step.Nonce)
	vote := p.vote
	return p.schedule.Register(timeouts.Action{
		EscrowID: step.Event.EscrowID,
		Nonce:    step.Nonce,
		Kind:     types.TimeoutReason_TIMEOUT_REASON_EXECUTION,
		MarkMs:   p.marks[step.Nonce],
		Run: func(ctx context.Context) timeouts.Result {
			p.runs.Add(1)
			if vote != nil {
				return vote(step.Nonce, ctx)
			}
			return timeouts.Result{Outcome: timeouts.Done, Applied: true}
		},
		Tried: func() {
			call(tried)
			call(release)
		},
	})
}

func executionLoser(nonce uint64) AttemptOutcome {
	attempt := unsettledAttempt()
	attempt.Nonce = nonce
	attempt.ReceiptTime = time.Unix(1_700_000_000, 0)
	return attempt
}

func engineWithSchedule(t *testing.T, poster TimeoutPoster) (*Engine, *timeouts.Schedule, *queueHarness) {
	t.Helper()
	races, harness := retryEngine(t, poster)
	schedule := timeouts.New(timeouts.Config{Limit: func() int { return 64 }})
	races.deps.Schedule = schedule
	t.Cleanup(races.Stop)
	return races, schedule, harness
}

// Test flow:
//  1. Settle a race of two unfinished losers through a poster that registers each execution vote on the schedule.
//  2. Assert both nonces were registered, the settle queue took no task, and each vote runs.
//  3. Hold a winner for each nonce before the votes are tried, and assert both are decided once the votes have been tried.
func TestTwoUnfinishedLosersRegisterExecutionVotesAndNoQueueTask(t *testing.T) {
	poster := &schedulingPoster{}
	races, schedule, harness := engineWithSchedule(t, poster)
	poster.schedule = schedule
	schedule.Open("escrow-1", timeouts.Lane{})

	first := executionLoser(11)
	second := executionLoser(12)
	outcome := race(first)
	outcome.Attempts = []AttemptOutcome{first, second}
	for _, nonce := range []uint64{11, 12} {
		races.heldFinishes.hold(heldFinishKey{escrowID: outcome.EscrowID, nonce: nonce}, heldFinish{outcome: outcome})
	}
	registration := races.admit()

	races.settle(outcome, nil, registration)

	require.Equal(t, []uint64{11, 12}, poster.nonces)
	require.Zero(t, races.OwedTimeoutVotes(), "an execution vote is not a settle-queue task")
	require.Empty(t, harness.scheduledDelays())
	awaitReleased(t, registration)
	require.Equal(t, int32(2), poster.runs.Load())
	for _, nonce := range []uint64{11, 12} {
		_, held := races.heldFinishes.take(heldFinishKey{escrowID: outcome.EscrowID, nonce: nonce})
		require.False(t, held, "nonce %d's held winner is decided when its vote is tried", nonce)
	}
}

// Test flow:
//  1. Settle an unfinished loser through a poster that calls its nonce unvoteable, with the schedule open.
//  2. Assert the nonce was not registered, the settle queue took no task, and the race was released.
//  3. Assert the one reported event is a skip with the reason `TimeoutReasonUnvoteable`.
func TestAnUnvoteableVoteIsNotRegistered(t *testing.T) {
	poster := &unvoteableSchedulingPoster{blocked: map[uint64]bool{11: true}}
	races, schedule, harness := engineWithSchedule(t, poster)
	poster.schedule = schedule
	schedule.Open("escrow-1", timeouts.Lane{})
	sink := &timeoutEvents{}
	races.deps.Metrics = sink
	registration := races.admit()

	races.settle(race(executionLoser(11)), nil, registration)

	require.Empty(t, poster.nonces, "an unvoteable nonce is not registered")
	require.Empty(t, harness.scheduledDelays())
	awaitReleased(t, registration)
	require.Len(t, sink.events, 1)
	require.Equal(t, uint64(11), sink.events[0].Nonce)
	require.Equal(t, TimeoutActionSkipped, sink.events[0].Action)
	require.Equal(t, TimeoutReasonUnvoteable, sink.events[0].Reason)
}

// closedPoster refuses every step the way the registry's poster refuses a vote whose
// record closed between the race's plan and its settle: VoteKind is a miss, so the
// schedule never sees the step.
type closedPoster struct{ schedulingPoster }

func (p *closedPoster) VoteKind(TimeoutStep) ScheduledVote { return ScheduleMiss }

// timeoutEvents is the metrics sink as the settle sees it, keeping only the timeout events.
type timeoutEvents struct {
	events []TimeoutEvent
}

func (m *timeoutEvents) RecordRace(RaceOutcome)                          {}
func (m *timeoutEvents) RecordAwaitedFinish(RaceOutcome, AttemptOutcome) {}
func (m *timeoutEvents) RecordClassifyOverflow(string, string)           {}
func (m *timeoutEvents) RecordTimeout(event TimeoutEvent)                { m.events = append(m.events, event) }

// Test flow:
//  1. Settle an unfinished loser through a poster whose VoteKind is a miss, as it is when the record closed between the plan and the settle.
//  2. Assert nothing was registered, and the drop is reported as a skip with the nonce-finished reason, as the settle queue's skip was.
func TestAVoteTheScheduleRefusesIsReportedAsSkipped(t *testing.T) {
	poster := &closedPoster{}
	races, schedule, _ := engineWithSchedule(t, poster)
	poster.schedule = schedule
	schedule.Open("escrow-1", timeouts.Lane{})
	sink := &timeoutEvents{}
	races.deps.Metrics = sink
	registration := races.admit()

	races.settle(race(executionLoser(11)), nil, registration)

	require.Empty(t, poster.nonces, "a refused step is not registered")
	awaitReleased(t, registration)
	require.Len(t, sink.events, 1)
	require.Equal(t, uint64(11), sink.events[0].Nonce)
	require.Equal(t, TimeoutKindExecution, sink.events[0].Kind)
	require.Equal(t, TimeoutActionSkipped, sink.events[0].Action)
	require.Equal(t, TimeoutReasonNonceFinished, sink.events[0].Reason)
}

// Test flow:
//  1. Claim a nonce the way launch does, and register the execution vote its session would owe.
//  2. Assert the vote does not run while the claim is held.
//  3. Release the race the way a panic does, and assert the claim goes with it and the vote runs.
func TestAPanickingRaceReleasesItsClaims(t *testing.T) {
	races, schedule, _ := engineWithSchedule(t, &schedulingPoster{})
	schedule.Open("escrow-1", timeouts.Lane{})
	registration := races.admit()
	registration.keepClaim(7, schedule.Claim("escrow-1", 7))
	var ran atomic.Bool
	require.True(t, schedule.Register(timeouts.Action{
		EscrowID: "escrow-1",
		Nonce:    7,
		Kind:     types.TimeoutReason_TIMEOUT_REASON_EXECUTION,
		Run: func(context.Context) timeouts.Result {
			ran.Store(true)
			return timeouts.Result{Outcome: timeouts.Done}
		},
	}))

	require.Never(t, ran.Load, 50*time.Millisecond, 5*time.Millisecond, "a claimed nonce is not posted")
	registration.release()
	require.Eventually(t, ran.Load, 2*time.Second, time.Millisecond, "releasing the race releases its claim")
}
