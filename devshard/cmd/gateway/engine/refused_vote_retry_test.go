package engine

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"devshard/cmd/gateway/timeouts"
	"devshard/host"
	"devshard/internal/statetest"
	"devshard/internal/testutil"
	"devshard/signing"
	"devshard/types"
	"devshard/user"
)

// voteClock is the schedule's wall clock. After records the callback and does not run it; fire does.
type voteClock struct {
	mu     sync.Mutex
	now    time.Time
	delays []time.Duration
	fn     func()
}

func newVoteClock() *voteClock { return &voteClock{now: time.Unix(1_700_000_000, 0)} }

func (c *voteClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *voteClock) After(delay time.Duration, fn func()) *time.Timer {
	c.mu.Lock()
	if delay > 0 {
		c.delays = append(c.delays, delay)
	}
	c.fn = fn
	c.mu.Unlock()
	return time.NewTimer(time.Hour)
}

func (c *voteClock) advance(by time.Duration) {
	c.mu.Lock()
	c.now = c.now.Add(by)
	c.mu.Unlock()
}

func (c *voteClock) fire() {
	c.mu.Lock()
	fn := c.fn
	c.mu.Unlock()
	if fn != nil {
		fn()
	}
}

func (c *voteClock) snapshot() []time.Duration {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]time.Duration(nil), c.delays...)
}

// clockedPoster posts refusals and executions on the schedule. A refusal Run retries with the same
// delays the registry uses; an execution Run does not retry, which is the sweep's job.
type clockedPoster struct {
	failingPoster
	schedule *timeouts.Schedule
	clock    *voteClock
	unjudged bool
	gate     chan struct{}
	rounds   int
	voteFn   func() (TimeoutVote, error)
}

func (p *clockedPoster) VoteKind(step TimeoutStep) ScheduledVote {
	if !step.Post || step.Kind != SettleByVote {
		return ScheduleMiss
	}
	switch step.Event.Kind {
	case TimeoutKindRefused:
		return ScheduleRefusal
	case TimeoutKindExecution:
		return ScheduleExecution
	default:
		return ScheduleMiss
	}
}

func (p *clockedPoster) ScheduleVote(step TimeoutStep, escrowMissing bool, tried, release, pay func()) bool {
	kind := p.VoteKind(step)
	if kind == ScheduleMiss || p.schedule == nil {
		return false
	}
	refusal := kind == ScheduleRefusal
	reason := types.TimeoutReason_TIMEOUT_REASON_EXECUTION
	if refusal {
		reason = types.TimeoutReason_TIMEOUT_REASON_REFUSED
	}
	return p.schedule.Register(timeouts.Action{
		EscrowID:    step.Event.EscrowID,
		Nonce:       step.Nonce,
		Kind:        reason,
		HoldRetries: refusal,
		Run: func(ctx context.Context) timeouts.Result {
			if p.gate != nil {
				<-p.gate
			}
			return p.outcome(ctx, step, escrowMissing, refusal, pay)
		},
		Tried: func() {
			call(tried)
			if !refusal {
				call(release)
			}
		},
		Settled: func() {
			if refusal {
				call(release)
			}
		},
	})
}

func (p *clockedPoster) outcome(ctx context.Context, step TimeoutStep, escrowMissing, refusal bool, pay func()) timeouts.Result {
	var vote TimeoutVote
	var err error
	switch {
	case p.unjudged:
		p.unjudged = false
		p.mu.Lock()
		p.posts++
		p.mu.Unlock()
		vote = TimeoutVote{Kind: TimeoutKindRefused, Unjudged: true}
		err = fmt.Errorf("inference 7: %w: insufficient votes", user.ErrTimeoutNotApplied)
	case p.voteFn != nil:
		p.mu.Lock()
		p.posts++
		p.mu.Unlock()
		vote, err = p.voteFn()
	default:
		vote, err = p.SettleTimeout(ctx, step)
	}
	if vote.Deferred && refusal {
		return timeouts.Result{Outcome: timeouts.Wait, RetryAt: p.clock.Now().Add(refusedVoteFirstRetryDelay)}
	}
	if !refusal {
		return timeouts.Result{Outcome: timeouts.Done}
	}
	action, _ := TimeoutOutcome(vote, err, escrowMissing)
	postedKind := timeoutVoteKind(vote.Kind, step.Event.Kind)
	if step.Event.Kind == TimeoutKindRefused && postedKind == TimeoutKindRefused &&
		action == TimeoutActionFailed && !escrowMissing && (vote.Unjudged || !errors.Is(err, user.ErrTimeoutNotApplied)) {
		p.mu.Lock()
		p.rounds++
		round := p.rounds
		p.mu.Unlock()
		if round >= refusedVoteRetries+1 {
			if ctx.Err() == nil {
				call(pay)
			}
			return timeouts.Result{Outcome: timeouts.Done}
		}
		delay := refusedVoteFirstRetryDelay << (round - 1)
		return timeouts.Result{Outcome: timeouts.Retry, RetryAt: p.clock.Now().Add(delay)}
	}
	if ctx.Err() == nil {
		call(pay)
	}
	return timeouts.Result{Outcome: timeouts.Done}
}

func startClocked(t *testing.T, poster *clockedPoster, escrows ...string) (*Engine, *voteClock) {
	t.Helper()
	clock := newVoteClock()
	races, harness := retryEngine(t, poster)
	schedule := timeouts.New(timeouts.Config{Limit: func() int { return 64 }, Now: clock.Now, After: clock.After})
	races.deps.Schedule = schedule
	poster.schedule = schedule
	poster.clock = clock
	for _, escrowID := range escrows {
		schedule.Open(escrowID, timeouts.Lane{})
	}
	t.Cleanup(races.Stop)
	_ = harness
	return races, clock
}

func awaitDelay(t *testing.T, clock *voteClock, n int) []time.Duration {
	t.Helper()
	var delays []time.Duration
	require.Eventually(t, func() bool {
		delays = clock.snapshot()
		return len(delays) >= n
	}, 2*time.Second, time.Millisecond)
	return delays
}

type failingPoster struct {
	mu       sync.Mutex
	failures []error
	posts    int
}

func (p *failingPoster) VoteDeadline(uint64, time.Time) time.Time { return time.Time{} }

func (p *failingPoster) Voteable(uint64) bool { return true }

func (p *failingPoster) SettleTimeout(context.Context, TimeoutStep) (TimeoutVote, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.posts++
	if len(p.failures) == 0 {
		return TimeoutVote{Kind: TimeoutKindRefused}, nil
	}
	failure := p.failures[0]
	p.failures = p.failures[1:]
	return TimeoutVote{}, failure
}

func (p *failingPoster) postCount() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.posts
}

func alwaysFailing(count int) []error {
	failures := make([]error, count)
	for position := range failures {
		failures[position] = fmt.Errorf("send timeout diff: %w", errVoteCause)
	}
	return failures
}

func retryEngine(t *testing.T, poster TimeoutPoster) (*Engine, *queueHarness) {
	t.Helper()
	deps := completeEngineDeps(t)
	deps.Timeouts = func(string, any) (TimeoutPoster, bool) { return poster, true }
	races, err := NewEngine(deps)
	require.NoError(t, err)
	harness := newQueueHarness()
	races.settles = harness.queue
	return races, harness
}

func awaitPosts(t *testing.T, poster *failingPoster, want int) {
	t.Helper()
	require.Eventually(t, func() bool { return poster.postCount() == want }, 2*time.Second, time.Millisecond)
}

func awaitReleased(t *testing.T, registration *raceRegistration) {
	t.Helper()
	require.Eventually(t, registration.released.Load, 2*time.Second, time.Millisecond,
		"the race's registration must be released after its last post")
}

// Test flow:
//  1. Settle an unsettled attempt through a poster that fails its first post on the schedule.
//  2. Assert one post landed, the retry is armed 30 seconds out, and the race's registration stays held.
//  3. Advance the schedule clock past the retry and fire it.
//  4. Assert the second post lands, the registration is released, and no further retry is armed.
func TestAFailedRefusedVoteIsPostedAgainAfterTheFirstDelay(t *testing.T) {
	poster := &clockedPoster{failingPoster: failingPoster{failures: alwaysFailing(1)}}
	races, clock := startClocked(t, poster, "escrow-1")
	registration := races.admit()

	races.settle(race(unsettledAttempt()), nil, registration)
	awaitPosts(t, &poster.failingPoster, 1)
	require.Equal(t, []time.Duration{refusedVoteFirstRetryDelay}, awaitDelay(t, clock, 1), "the first retry waits the first delay")
	require.False(t, registration.released.Load(), "a race with a retry still owed keeps its registration")

	clock.advance(refusedVoteFirstRetryDelay)
	clock.fire()
	awaitPosts(t, &poster.failingPoster, 2)
	awaitReleased(t, registration)
	require.Equal(t, []time.Duration{refusedVoteFirstRetryDelay}, clock.snapshot(), "a vote that landed is not retried")
	require.Zero(t, races.OwedTimeoutVotes())
}

// Test flow:
//  1. For each table case's failure (the group judged the vote, the hosts dropped the escrow, an execution vote the race does not retry), settle an outcome through a poster that fails with that error once.
//  2. Assert one post landed, the registration was released, and the schedule armed no retry.
func TestAVoteARetryCannotChangeIsNotRetried(t *testing.T) {
	executionAttempt := unsettledAttempt()
	executionAttempt.ReceiptTime = testEpoch.Add(200 * time.Millisecond)
	cases := []struct {
		name          string
		attempt       AttemptOutcome
		escrowMissing bool
		failure       error
	}{
		{name: "the group judged the vote", attempt: unsettledAttempt(),
			failure: fmt.Errorf("inference 7: %w: insufficient votes", user.ErrTimeoutNotApplied)},
		{name: "the hosts dropped the escrow", attempt: unsettledAttempt(), escrowMissing: true,
			failure: fmt.Errorf("collect timeout votes: %w", errVoteCause)},
		{name: "an execution vote is the sweep's", attempt: executionAttempt,
			failure: fmt.Errorf("collect timeout votes: %w", errVoteCause)},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			poster := &clockedPoster{failingPoster: failingPoster{failures: []error{testCase.failure}}}
			races, clock := startClocked(t, poster, "escrow-1")
			registration := races.admit()
			outcome := race(testCase.attempt)
			outcome.Lifecycle.EscrowMissing = testCase.escrowMissing

			races.settle(outcome, nil, registration)
			awaitPosts(t, &poster.failingPoster, 1)
			awaitReleased(t, registration)

			require.Empty(t, clock.snapshot(), "nothing is armed for a vote a retry cannot change")
			require.Zero(t, races.OwedTimeoutVotes())
		})
	}
}

// Test flow:
//  1. Settle an unsettled attempt through a poster that always fails, and advance the schedule clock through four retry rounds.
//  2. Assert each round still owes a retry and holds the registration.
//  3. Advance and fire a fifth time.
//  4. Assert the fifth post lands, the registration releases, the four retry delays doubled from 30s to 240s, and releasing the registration again is a no-op.
func TestARefusedVoteIsRetriedFourTimesAtMost(t *testing.T) {
	poster := &clockedPoster{failingPoster: failingPoster{failures: alwaysFailing(10)}}
	races, clock := startClocked(t, poster, "escrow-1")
	registration := races.admit()

	races.settle(race(unsettledAttempt()), nil, registration)
	for round := range refusedVoteRetries {
		awaitPosts(t, &poster.failingPoster, round+1)
		delays := awaitDelay(t, clock, round+1)
		require.Equal(t, refusedVoteFirstRetryDelay<<round, delays[round], "round %d", round)
		require.False(t, registration.released.Load(), "round %d still owes a retry", round)
		clock.advance(delays[round])
		clock.fire()
	}
	awaitPosts(t, &poster.failingPoster, refusedVoteRetries+1)
	awaitReleased(t, registration)

	require.Equal(t, []time.Duration{30 * time.Second, 60 * time.Second, 120 * time.Second, 240 * time.Second}, clock.snapshot())
	require.Zero(t, races.OwedTimeoutVotes())
	require.NotPanics(t, registration.release, "a second release must be a no-op")
}

// Test flow:
//  1. Settle an unsettled attempt through a poster that always fails, and wait for the retry to be armed.
//  2. Call `Stop` on the engine and assert it returns promptly without waiting on the retry's timer.
//  3. Assert the waiting retry was posted immediately at `Stop`, no further retry was armed, and the registration was released.
func TestStopPostsAWaitingRetryAtOnceAndSchedulesNoMore(t *testing.T) {
	poster := &clockedPoster{failingPoster: failingPoster{failures: alwaysFailing(10)}}
	races, clock := startClocked(t, poster, "escrow-1")
	registration := races.admit()

	races.settle(race(unsettledAttempt()), nil, registration)
	awaitPosts(t, &poster.failingPoster, 1)
	require.Equal(t, []time.Duration{refusedVoteFirstRetryDelay}, awaitDelay(t, clock, 1))

	stopped := make(chan struct{})
	go func() { races.Stop(); close(stopped) }()
	select {
	case <-stopped:
	case <-time.After(2 * time.Second):
		t.Fatal("Stop waited on a retry's timer")
	}

	require.Equal(t, 2, poster.postCount(), "the waiting retry is posted once at Stop")
	require.Equal(t, []time.Duration{refusedVoteFirstRetryDelay}, clock.snapshot(), "a stopped engine arms no further retry")
	require.True(t, registration.released.Load())
}

// Test flow:
//  1. Post the timeout plan for an unsettled attempt through a poster that fails once, collecting emitted events.
//  2. Assert the failed vote is handed back as one retry for the next round.
//  3. Assert exactly a started event followed by a failed event were reported.
func TestARetryRoundReportsItsOwnStartedAndFinishedEvents(t *testing.T) {
	poster := &failingPoster{failures: alwaysFailing(1)}
	steps := race(unsettledAttempt()).TimeoutPlan()
	var events []TimeoutEvent

	pass := postTimeouts(context.Background(), poster, steps, false, func(event TimeoutEvent) { events = append(events, event) })

	require.Len(t, pass.retries, 1, "a failed refused vote is handed back for the next round")
	require.Len(t, events, 2)
	require.Equal(t, TimeoutActionStarted, events[0].Action)
	require.Equal(t, TimeoutActionFailed, events[1].Action)
}

// Test flow:
//  1. Settle an unsettled attempt through a poster whose first vote came back unjudged — the verifiers erred, so the group never weighed it.
//  2. Assert a retry is armed the first delay out: an unjudged vote is not the group's answer, however the session wrapped it.
func TestAnUnjudgedRefusedVoteIsPostedAgain(t *testing.T) {
	poster := &clockedPoster{unjudged: true}
	races, clock := startClocked(t, poster, "escrow-1")

	races.settle(race(unsettledAttempt()), nil, races.admit())
	awaitPosts(t, &poster.failingPoster, 1)

	require.Equal(t, []time.Duration{refusedVoteFirstRetryDelay}, awaitDelay(t, clock, 1), "the retry waits the first delay")
}

type outcomeHandler struct {
	outcome string
	detail  string
}

func (outcomeHandler) HandleErrorMissWithSibling(context.Context, uint64, []byte, []byte, uint64) (user.TimeoutResult, error) {
	return user.TimeoutResult{}, nil
}

func (outcomeHandler) ServedSibling(uint64, uint64) bool { return false }

func (outcomeHandler) FinishTxFor(uint64) []byte { return nil }

func (outcomeHandler) IsNonceCanonicalFinished(uint64) bool { return false }

func (outcomeHandler) WaitTimeoutDeadline(context.Context, uint64, time.Time) (types.TimeoutReason, bool, user.TimeoutResult, error) {
	return types.TimeoutReason_TIMEOUT_REASON_REFUSED, true, user.TimeoutResult{}, nil
}

func (h outcomeHandler) VoteTimeout(context.Context, uint64, time.Time, *host.InferencePayload, types.TimeoutReason) (user.TimeoutResult, bool, error) {
	return user.TimeoutResult{Reason: string(TimeoutKindRefused), Outcome: h.outcome, DetailReason: h.detail}, false, fmt.Errorf("inference 7: %w", user.ErrTimeoutNotApplied)
}

func (outcomeHandler) TimeoutDeadline(uint64, time.Time) (string, time.Time) { return "", time.Time{} }

// Test flow:
//  1. Settle a vote through session timeouts whose handler ended it as a failed vote collection, a diff that landed without the timeout, then a weighed but short vote.
//  2. Assert only the failed collection reads as unjudged: the other two are the group's answer.
func TestSessionTimeoutsMarkAVoteTheGroupNeverWeighedAsUnjudged(t *testing.T) {
	for _, testCase := range []struct {
		outcome      string
		detail       string
		wantUnjudged bool
	}{
		{user.TimeoutOutcomeVoteCollectionFailed, "deadline_exceeded", true},
		{user.TimeoutOutcomeDiffSendFailed, user.TimeoutDetailNotApplied, false},
		{user.TimeoutOutcomeInsufficientVotes, user.TimeoutDetailVoteWeightShort, false},
	} {
		t.Run(testCase.outcome, func(t *testing.T) {
			timeouts := &SessionTimeouts{handler: outcomeHandler{outcome: testCase.outcome, detail: testCase.detail}}

			vote, _ := timeouts.SettleTimeout(context.Background(), TimeoutStep{Nonce: 7})

			if vote.Unjudged != testCase.wantUnjudged {
				t.Fatalf("Unjudged = %v, want %v", vote.Unjudged, testCase.wantUnjudged)
			}
		})
	}
}

// Test flow:
//  1. Build one machine on each clock mode and settle a vote that came back weighed but short through both.
//  2. Assert the wall-clock machine reads the short vote as the group's answer, while the header-clock
//     machine reads it as unjudged — verifier feeds may still be behind — so the refusal is retried.
func TestAShortVoteIsUnjudgedOnlyOnTheHeaderClock(t *testing.T) {
	for _, testCase := range []struct {
		name         string
		headerClock  bool
		wantUnjudged bool
	}{
		{"wall clock", false, false},
		{"header clock", true, true},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			signer := testutil.MustGenerateKey(t)
			group := testutil.MakeMultiSlotGroup([]*signing.Secp256k1Signer{signer}, []int{1})
			config := testutil.DefaultConfig(len(group))
			config.HeightsyncTimeoutClock = testCase.headerClock
			machine := statetest.MustStateMachine(t, "escrow-1", config, group, 1_000_000, testutil.MustGenerateKey(t).Address(), signing.NewSecp256k1Verifier())
			timeouts := &SessionTimeouts{
				handler: outcomeHandler{outcome: user.TimeoutOutcomeInsufficientVotes, detail: user.TimeoutDetailVoteWeightShort},
				machine: machine,
			}

			vote, _ := timeouts.SettleTimeout(context.Background(), TimeoutStep{Nonce: 7})

			require.Equal(t, testCase.wantUnjudged, vote.Unjudged)
		})
	}
}
