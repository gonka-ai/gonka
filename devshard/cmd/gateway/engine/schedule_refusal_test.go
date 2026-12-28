package engine

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"devshard/cmd/gateway/timeouts"
	"devshard/types"
	"devshard/user"
)

// refusalPoster schedules by the record status the test supplies. A pending
// nonce is a refusal even when the race already has a receipt. The refusal
// Run keeps the prompt; an execution Run does not.
type refusalPoster struct {
	schedule *timeouts.Schedule
	pending  map[uint64]bool
	prompt   []byte
	block    <-chan struct{}
	markMs   int64 // 0 is immediately ready; set past the floor to park the vote

	kinds   []ScheduledVote
	prompts [][]byte
	run     func(step TimeoutStep) timeouts.Result
}

func call(fn func()) {
	if fn != nil {
		fn()
	}
}

func (p *refusalPoster) VoteDeadline(uint64, time.Time) time.Time { return time.Time{} }

func (p *refusalPoster) Voteable(uint64) bool { return true }

type unvoteableRefusalPoster struct {
	refusalPoster
	blocked map[uint64]bool
}

func (p *unvoteableRefusalPoster) Voteable(nonce uint64) bool { return !p.blocked[nonce] }

func (p *refusalPoster) SettleTimeout(context.Context, TimeoutStep) (TimeoutVote, error) {
	return TimeoutVote{}, nil
}

func (p *refusalPoster) VoteKind(step TimeoutStep) ScheduledVote {
	if !step.Post || step.Kind != SettleByVote {
		return ScheduleMiss
	}
	if p.pending[step.Nonce] {
		return ScheduleRefusal
	}
	switch step.Event.Kind {
	case TimeoutKindExecution:
		return ScheduleExecution
	case TimeoutKindRefused:
		return ScheduleRefusal
	default:
		return ScheduleMiss
	}
}

func (p *refusalPoster) ScheduleVote(step TimeoutStep, _ bool, tried, release, pay func()) bool {
	kind := p.VoteKind(step)
	prompt := []byte(nil)
	actionKind := types.TimeoutReason_TIMEOUT_REASON_EXECUTION
	if kind == ScheduleRefusal {
		prompt = append([]byte(nil), p.prompt...)
		actionKind = types.TimeoutReason_TIMEOUT_REASON_REFUSED
	}
	p.kinds = append(p.kinds, kind)
	p.prompts = append(p.prompts, prompt)
	return p.schedule.Register(timeouts.Action{
		EscrowID:    step.Event.EscrowID,
		Nonce:       step.Nonce,
		Kind:        actionKind,
		MarkMs:      p.markMs,
		HoldRetries: kind == ScheduleRefusal,
		Run: func(context.Context) timeouts.Result {
			if p.run != nil {
				return p.run(step)
			}
			if p.block != nil {
				<-p.block
			}
			return timeouts.Result{Outcome: timeouts.Done}
		},
		Tried: func() {
			call(tried)
			if kind == ScheduleExecution {
				call(release)
			}
		},
		Settled: func() {
			if kind == ScheduleRefusal {
				call(release)
			}
		},
		NoLongerOwed: pay,
	})
}

// Test flow:
//  1. Settle a race whose nonce already has a receipt but whose record is still Pending, with a prompt.
//  2. Assert the nonce is registered as a refusal carrying that prompt, written to the book, and absent from the settle queue.
func TestAPendingNonceWithAReceiptIsARefusalInTheBook(t *testing.T) {
	// Park the refusal past the floor so the schedule does not run it and pay
	// the book before the assertions read it. Stop drops a floor-parked action.
	poster := &refusalPoster{pending: map[uint64]bool{7: true}, prompt: []byte("the prompt"), markMs: 5_000}
	races, schedule, harness := engineWithSchedule(t, poster)
	poster.schedule = schedule
	schedule.Open("escrow-1", timeouts.Lane{})
	book := &recordingVoteBook{}
	races.deps.OwedVotes = book
	attempt := unsettledAttempt()
	attempt.Nonce = 7
	attempt.ReceiptTime = time.Unix(1_700_000_000, 0)

	races.settle(race(attempt), user.InferenceParams{Prompt: poster.prompt}, races.admit())

	require.Equal(t, []ScheduledVote{ScheduleRefusal}, poster.kinds)
	require.Equal(t, [][]byte{[]byte("the prompt")}, poster.prompts)
	owed, paid := book.snapshot()
	require.Equal(t, []uint64{7}, owed)
	require.Empty(t, paid)
	require.Zero(t, races.OwedTimeoutVotes())
	require.Empty(t, harness.scheduledDelays())
}

// Test flow:
//  1. Settle one race with a Pending nonce and a Started nonce, and one prompt.
//  2. Assert the refusal Run receives the prompt and the execution Run receives none, on one schedule.
func TestARefusalRunReceivesThePromptAndAnExecutionRunReceivesNone(t *testing.T) {
	poster := &refusalPoster{pending: map[uint64]bool{7: true}, prompt: []byte("the prompt")}
	races, schedule, _ := engineWithSchedule(t, poster)
	poster.schedule = schedule
	schedule.Open("escrow-1", timeouts.Lane{})
	pending := unsettledAttempt()
	pending.Nonce = 7
	pending.ReceiptTime = time.Unix(1_700_000_000, 0)
	started := executionLoser(8)
	outcome := race(pending)
	outcome.Attempts = []AttemptOutcome{pending, started}

	races.settle(outcome, user.InferenceParams{Prompt: poster.prompt}, races.admit())

	require.Equal(t, []ScheduledVote{ScheduleRefusal, ScheduleExecution}, poster.kinds)
	require.Equal(t, [][]byte{[]byte("the prompt"), nil}, poster.prompts)
}

// Test flow:
//  1. Replay one owed refusal for an escrow the gateway holds and one for an escrow it does not.
//  2. Assert the missing escrow is paid and registers nothing, and the held escrow stays held until its action settles.
func TestAReplayedRefusalHoldsItsEscrowUntilTheActionSettles(t *testing.T) {
	block := make(chan struct{})
	var unblock sync.Once
	releaseBlock := func() { unblock.Do(func() { close(block) }) }
	defer releaseBlock()
	poster := &refusalPoster{pending: map[uint64]bool{4: true, 9: true}, block: block}
	targets := &heldEscrows{open: map[string]bool{"open-escrow": true}}
	races, schedule, _ := engineWithSchedule(t, poster)
	poster.schedule = schedule
	schedule.Open("open-escrow", timeouts.Lane{})
	book := &recordingVoteBook{}
	races.deps.OwedVotes = book
	races.deps.Targets = targets

	races.ReplayOwedVotes([]OwedVote{
		{EscrowID: "open-escrow", Nonce: 4, StartedAt: testEpoch},
		{EscrowID: "closed-escrow", Nonce: 9, StartedAt: testEpoch},
	})

	_, paid := book.snapshot()
	require.Equal(t, []uint64{9}, paid)
	require.Equal(t, []ScheduledVote{ScheduleRefusal}, poster.kinds)
	holds, releases := targets.counts()
	require.Equal(t, 1, holds)
	require.Zero(t, releases)
	releaseBlock()
	require.Eventually(t, func() bool {
		_, released := targets.counts()
		_, paid = book.snapshot()
		return released == 1 && len(paid) == 2
	}, 2*time.Second, time.Millisecond)
}

// Test flow:
//  1. Replay an owed refusal whose poster calls the nonce unvoteable, for an escrow the gateway holds.
//  2. Assert nothing was registered, the book was paid, and the escrow hold was released.
func TestAnUnvoteableReplayedRefusalIsPaidAndNotRegistered(t *testing.T) {
	poster := &unvoteableRefusalPoster{refusalPoster: refusalPoster{pending: map[uint64]bool{4: true}}, blocked: map[uint64]bool{4: true}}
	targets := &heldEscrows{open: map[string]bool{"open-escrow": true}}
	races, schedule, _ := engineWithSchedule(t, poster)
	poster.schedule = schedule
	schedule.Open("open-escrow", timeouts.Lane{})
	book := &recordingVoteBook{}
	races.deps.OwedVotes = book
	races.deps.Targets = targets
	sink := &timeoutEvents{}
	races.deps.Metrics = sink

	races.ReplayOwedVotes([]OwedVote{{EscrowID: "open-escrow", Nonce: 4, StartedAt: testEpoch}})

	_, paid := book.snapshot()
	require.Equal(t, []uint64{4}, paid)
	require.Empty(t, poster.kinds, "an unvoteable refusal is not registered")
	_, releases := targets.counts()
	require.Equal(t, 1, releases)
	require.Len(t, sink.events, 1)
	require.Equal(t, TimeoutReasonUnvoteable, sink.events[0].Reason)
}

type endingPoster struct {
	refusalPoster
	taken bool
}

func (p *endingPoster) ScheduleVote(_ TimeoutStep, _ bool, _, _, pay func()) bool {
	if p.taken {
		call(pay)
	}
	return p.taken
}

// Test flow:
//  1. Settle a pending nonce through a poster whose vote is over before ScheduleVote returns, and through one whose schedule does not take it.
//  2. Assert the book keeps nothing: a row written after its vote ended would never be deleted.
func TestARefusalThatIsOverWhenItIsScheduledLeavesNothingInTheBook(t *testing.T) {
	for name, taken := range map[string]bool{"the vote ended at once": true, "the schedule did not take it": false} {
		t.Run(name, func(t *testing.T) {
			races, _, _ := engineWithSchedule(t, &endingPoster{refusalPoster: refusalPoster{pending: map[uint64]bool{7: true}}, taken: taken})
			book := &recordingVoteBook{}
			races.deps.OwedVotes = book
			attempt := unsettledAttempt()
			attempt.Nonce = 7

			races.settle(race(attempt), user.InferenceParams{Prompt: []byte("the prompt")}, races.admit())

			require.Zero(t, book.keptCount())
		})
	}
}

// Test flow:
//  1. Register a refusal whose mark the floor has not reached, and write it to the book.
//  2. Stop the engine.
//  3. Assert the vote was not run and the book was not paid.
func TestStopDropsAnUnpostedRefusalAndLeavesTheBookOwed(t *testing.T) {
	poster := &refusalPoster{pending: map[uint64]bool{7: true}}
	races, schedule, _ := engineWithSchedule(t, poster)
	poster.schedule = schedule
	schedule.Open("escrow-1", timeouts.Lane{})
	book := &recordingVoteBook{}
	races.deps.OwedVotes = book
	var ran bool
	require.True(t, schedule.Register(timeouts.Action{
		EscrowID: "escrow-1",
		Nonce:    7,
		Kind:     types.TimeoutReason_TIMEOUT_REASON_REFUSED,
		MarkMs:   5_000,
		Run: func(context.Context) timeouts.Result {
			ran = true
			return timeouts.Result{Outcome: timeouts.Done}
		},
	}))
	book.Owe(OwedVote{EscrowID: "escrow-1", Nonce: 7})

	races.Stop()

	require.False(t, ran)
	_, paid := book.snapshot()
	require.Empty(t, paid)
}

// Test flow:
//  1. Settle a refusal whose Run publishes the queued confirm by handing the vote to an execution action.
//  2. Assert the execution Run sees the race still held, and the race's release fires once that Run has returned.
func TestARefusalWithAQueuedConfirmHandsOffAndItsCallbacksFireAfterTheExecutionTry(t *testing.T) {
	poster := &refusalPoster{pending: map[uint64]bool{7: true}}
	races, schedule, harness := engineWithSchedule(t, poster)
	poster.schedule = schedule
	schedule.Open("escrow-1", timeouts.Lane{})
	registration := races.admit()
	var executionRan atomic.Bool
	poster.run = func(step TimeoutStep) timeouts.Result {
		require.True(t, schedule.Handoff(types.TimeoutReason_TIMEOUT_REASON_REFUSED, timeouts.Action{
			EscrowID: "escrow-1",
			Nonce:    step.Nonce,
			Kind:     types.TimeoutReason_TIMEOUT_REASON_EXECUTION,
			Run: func(context.Context) timeouts.Result {
				require.False(t, registration.released.Load(), "the race's callbacks wait for the execution try")
				executionRan.Store(true)
				return timeouts.Result{Outcome: timeouts.Done}
			},
		}))
		return timeouts.Result{Outcome: timeouts.Done}
	}
	attempt := unsettledAttempt()
	attempt.Nonce = 7

	races.settle(race(attempt), nil, registration)

	require.Eventually(t, func() bool { return executionRan.Load() && registration.released.Load() }, 2*time.Second, time.Millisecond, "the callbacks fire after the execution try")
	require.Empty(t, harness.scheduledDelays())
}
