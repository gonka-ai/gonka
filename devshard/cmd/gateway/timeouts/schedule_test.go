package timeouts

import (
	"context"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"

	"devshard/types"
)

const (
	execution = types.TimeoutReason_TIMEOUT_REASON_EXECUTION
	refusal   = types.TimeoutReason_TIMEOUT_REASON_REFUSED
	wait      = 2 * time.Second
)

var start = time.Unix(1_700_000_000, 0)

type fakeClock struct {
	mu    sync.Mutex
	now   time.Time
	arms  int
	delay time.Duration
	fn    func()
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *fakeClock) After(delay time.Duration, fn func()) *time.Timer {
	c.mu.Lock()
	c.arms++
	c.delay = delay
	c.fn = fn
	c.mu.Unlock()
	return time.NewTimer(time.Hour)
}

func (c *fakeClock) advance(by time.Duration) {
	c.mu.Lock()
	c.now = c.now.Add(by)
	c.mu.Unlock()
}

// fire runs the last armed timer as if it went off.
func (c *fakeClock) fire() {
	c.mu.Lock()
	fn := c.fn
	c.mu.Unlock()
	if fn != nil {
		fn()
	}
}

func (c *fakeClock) Arms() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.arms
}

func (c *fakeClock) Delay() time.Duration {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.delay
}

func newTestSchedule(t testing.TB, limit int) (*Schedule, *fakeClock) {
	clock := &fakeClock{now: start}
	var live atomic.Int64
	live.Store(int64(limit))
	schedule := New(Config{
		Limit:      func() int { return int(live.Load()) },
		DriveEvery: 5 * time.Second,
		Now:        clock.Now,
		After:      clock.After,
	})
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), wait)
		defer cancel()
		schedule.Stop(ctx)
	})
	return schedule, clock
}

// runs records every Run and lets the test decide when each returns.
type runs struct {
	started chan uint64

	mu      sync.Mutex
	results map[uint64]chan Result
	active  int
	peak    int
	flushed []bool
}

func newRuns() *runs {
	return &runs{started: make(chan uint64, 1024), results: make(map[uint64]chan Result)}
}

// result is where the test sends what that nonce's blocking Run returns.
func (r *runs) result(nonce uint64) chan Result {
	r.mu.Lock()
	defer r.mu.Unlock()
	ch, ok := r.results[nonce]
	if !ok {
		ch = make(chan Result, 16)
		r.results[nonce] = ch
	}
	return ch
}

// blocking returns a Run that reports its nonce and waits for a result.
func (r *runs) blocking(nonce uint64) func(context.Context) Result {
	return func(ctx context.Context) Result {
		r.mu.Lock()
		r.active++
		r.peak = max(r.peak, r.active)
		r.flushed = append(r.flushed, Flushing(ctx))
		r.mu.Unlock()
		r.started <- nonce
		result := <-r.result(nonce)
		r.mu.Lock()
		r.active--
		r.mu.Unlock()
		return result
	}
}

// done returns a Run that reports its nonce and applies at once.
func (r *runs) done(nonce uint64) func(context.Context) Result {
	return func(ctx context.Context) Result {
		r.mu.Lock()
		r.flushed = append(r.flushed, Flushing(ctx))
		r.mu.Unlock()
		r.started <- nonce
		return Result{Outcome: Done, Applied: true}
	}
}

func (r *runs) next(t *testing.T) uint64 {
	t.Helper()
	select {
	case nonce := <-r.started:
		return nonce
	case <-time.After(wait):
		t.Fatal("no Run started")
		return 0
	}
}

func (r *runs) none(t *testing.T) {
	t.Helper()
	select {
	case nonce := <-r.started:
		t.Fatalf("nonce %d ran", nonce)
	case <-time.After(50 * time.Millisecond):
	}
}

func (r *runs) Peak() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.peak
}

func (r *runs) Flushed() []bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]bool(nil), r.flushed...)
}

func driveCount(s *Schedule) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.drives.len()
}

// idle waits until no vote runs and no callback is queued.
func idle(s *Schedule) {
	ctx, cancel := context.WithTimeout(context.Background(), wait)
	defer cancel()
	s.mu.Lock()
	for ctx.Err() == nil && (s.running > 0 || s.callingBack || s.driving > 0) {
		changed := s.changed
		s.mu.Unlock()
		select {
		case <-ctx.Done():
		case <-changed:
		}
		s.mu.Lock()
	}
	s.mu.Unlock()
}

func known(s *Schedule, escrowID string, nonce uint64, kind Kind) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	l, open := s.lanes[escrowID]
	if !open {
		return false
	}
	_, ok := l.entries[key{nonce: nonce, kind: kind}]
	return ok
}

func gated(escrowID string, nonce uint64, kind Kind, markMs int64, run func(context.Context) Result) Action {
	return Action{EscrowID: escrowID, Nonce: nonce, Kind: kind, MarkMs: markMs, Run: run}
}

// Test flow:
//  1. Open one escrow whose floor is known, and register a thousand actions its floor has not reached.
//  2. Count goroutines, timer arms, and floor-push entries.
//  3. Assert nothing grew with the nonce count: one push entry for the escrow, one timer, no goroutine.
func TestRegisterDoesNotStartAGoroutinePerNonce(t *testing.T) {
	before := runtime.NumGoroutine()
	schedule, clock := newTestSchedule(t, 64)
	schedule.Open("escrow", Lane{Drive: func(context.Context) {}})
	schedule.FloorMoved("escrow", 1_000)

	for nonce := range 1000 {
		require.True(t, schedule.Register(gated("escrow", uint64(nonce), execution, int64(10_000+nonce), nil)))
	}
	runtime.Gosched()

	require.Equal(t, 1, clock.Arms(), "a later mark must not arm another timer")
	require.Equal(t, 1, driveCount(schedule), "one floor push per escrow, not per nonce")
	require.LessOrEqual(t, runtime.NumGoroutine()-before, 1, "goroutines grew with the nonce count")
}

// Test flow:
//  1. Register three gated actions on one escrow and one on another, with a posting limit of one.
//  2. Move the first escrow's floor past two of the marks.
//  3. Assert those two run oldest first, the third waits, and the other escrow is untouched.
func TestFloorMovedReleasesOneEscrowOldestFirst(t *testing.T) {
	schedule, _ := newTestSchedule(t, 1)
	r := newRuns()
	schedule.Open("a", Lane{})
	schedule.Open("b", Lane{})
	schedule.FloorMoved("a", 50)
	schedule.FloorMoved("b", 50)
	schedule.Register(gated("a", 3, execution, 300, r.blocking(3)))
	schedule.Register(gated("a", 1, execution, 100, r.blocking(1)))
	schedule.Register(gated("a", 2, refusal, 200, r.blocking(2)))
	schedule.Register(gated("b", 9, execution, 100, r.blocking(9)))
	r.none(t)

	schedule.FloorMoved("a", 250)

	require.Equal(t, uint64(1), r.next(t))
	r.none(t)
	r.result(1) <- Result{Outcome: Done}
	require.Equal(t, uint64(2), r.next(t))
	r.result(2) <- Result{Outcome: Done}
	r.none(t)
	require.True(t, known(schedule, "a", 3, execution))
	require.True(t, known(schedule, "b", 9, execution))
	require.False(t, known(schedule, "a", 1, execution))
}

// Test flow:
//  1. Register a gated action on an escrow whose floor time is unknown.
//  2. Report an unknown floor again.
//  3. Assert nothing runs and no floor push is scheduled, then a known floor past the mark runs it.
func TestAnUnknownFloorRunsNothing(t *testing.T) {
	schedule, _ := newTestSchedule(t, 8)
	r := newRuns()
	var drives atomic.Int64
	schedule.Open("escrow", Lane{Drive: func(context.Context) { drives.Add(1) }})
	schedule.Register(gated("escrow", 1, execution, 100, r.done(1)))
	schedule.FloorMoved("escrow", unknownFloorMs)

	r.none(t)
	require.Zero(t, driveCount(schedule))

	schedule.FloorMoved("escrow", 100)
	require.Equal(t, uint64(1), r.next(t))
	require.Zero(t, drives.Load())
}

// Test flow:
//  1. Register an action whose mark the floor already covers, and one gated only by a wall instant.
//  2. Advance the clock to that instant and fire the timer.
//  3. Assert the first ran on Register and the second ran on the timer, not before.
func TestRegisterRunsWhatIsAlreadyDueAndTheTimerRunsTheWallGate(t *testing.T) {
	schedule, clock := newTestSchedule(t, 8)
	r := newRuns()
	schedule.Open("escrow", Lane{})
	schedule.FloorMoved("escrow", 500)

	schedule.Register(gated("escrow", 1, execution, 100, r.done(1)))
	require.Equal(t, uint64(1), r.next(t))

	schedule.Register(Action{EscrowID: "escrow", Nonce: 2, Kind: refusal, NotBefore: start.Add(10 * time.Second), Run: r.done(2)})
	require.Equal(t, 10*time.Second, clock.Delay())
	r.none(t)

	clock.advance(10 * time.Second)
	clock.fire()
	require.Equal(t, uint64(2), r.next(t))
}

// Test flow:
//  1. Register an action, then replace it with the same escrow, nonce, and kind.
//  2. Register a second action and cancel it, then register on an escrow that is not open.
//  3. Assert only the replacement runs, the cancelled one never runs, and the unopened Register reports false.
func TestRegisterReplacesAndCancelDrops(t *testing.T) {
	schedule, _ := newTestSchedule(t, 8)
	var ran []string
	var mu sync.Mutex
	record := func(name string) func(context.Context) Result {
		return func(context.Context) Result {
			mu.Lock()
			ran = append(ran, name)
			mu.Unlock()
			return Result{Outcome: Done}
		}
	}
	schedule.Open("escrow", Lane{})
	schedule.FloorMoved("escrow", 50)
	schedule.Register(gated("escrow", 7, refusal, 100, record("old")))
	schedule.Register(gated("escrow", 7, refusal, 100, record("new")))
	schedule.Register(gated("escrow", 8, execution, 100, record("cancelled")))
	schedule.Cancel("escrow", 8, execution)

	schedule.FloorMoved("escrow", 100)
	idle(schedule)

	mu.Lock()
	require.Equal(t, []string{"new"}, ran)
	mu.Unlock()
	require.False(t, schedule.Register(gated("closed", 1, execution, 1, record("closed"))))
}

// Test flow:
//  1. Queue three blocking votes on one escrow and a later vote on another.
//  2. Check which votes start before release at even, odd, unlimited and single-vote limits.
//  3. Release the votes and verify that the schedule runs every held vote.
func TestEachEscrowGetsAtMostHalfThePostingLimit(t *testing.T) {
	t.Parallel()

	const firstVotes = 3
	for _, testCase := range []struct {
		name       string
		limit      int
		wantFirst  int
		wantSecond int
	}{
		{name: "one slot each", limit: 2, wantFirst: 1, wantSecond: 1},
		{name: "even", limit: 4, wantFirst: 2, wantSecond: 1},
		{name: "odd", limit: 5, wantFirst: 2, wantSecond: 1},
		{name: "unlimited", limit: noPostLimit, wantFirst: firstVotes, wantSecond: 1},
		{name: "single", limit: 1, wantFirst: 1, wantSecond: 0},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				schedule, _ := newTestSchedule(t, testCase.limit)
				first, second := newRuns(), newRuns()
				schedule.Open("first", Lane{})
				schedule.Open("second", Lane{})
				for nonce := uint64(1); nonce <= firstVotes; nonce++ {
					schedule.Register(gated("first", nonce, execution, unknownMarkMs, first.blocking(nonce)))
				}
				const secondNonce = firstVotes + 1
				schedule.Register(gated("second", secondNonce, execution, unknownMarkMs, second.blocking(secondNonce)))
				synctest.Wait()
				startedFirst, startedSecond := len(first.started), len(second.started)

				for nonce := uint64(1); nonce <= firstVotes; nonce++ {
					first.result(nonce) <- Result{Outcome: Done}
				}
				second.result(secondNonce) <- Result{Outcome: Done}
				synctest.Wait()
				require.Equal(t, testCase.wantFirst, startedFirst)
				require.Equal(t, testCase.wantSecond, startedSecond)
				require.Len(t, first.started, firstVotes)
				require.Len(t, second.started, 1)
			})
		})
	}
}

// Test flow:
//  1. Register five due actions of one escrow with a posting limit of four, which gives the escrow two.
//  2. Raise the limit to eight while two run, then let one return.
//  3. Assert two ran at first, four ran after the change, and a limit of zero is no limit.
func TestThePostingLimitIsLive(t *testing.T) {
	clock := &fakeClock{now: start}
	var limit atomic.Int64
	limit.Store(4)
	schedule := New(Config{Limit: func() int { return int(limit.Load()) }, Now: clock.Now, After: clock.After})
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), wait)
		defer cancel()
		schedule.Stop(ctx)
	})
	r := newRuns()
	schedule.Open("escrow", Lane{})
	schedule.FloorMoved("escrow", 1_000)
	for nonce := uint64(1); nonce <= 5; nonce++ {
		schedule.Register(gated("escrow", nonce, execution, int64(nonce), r.blocking(nonce)))
	}
	require.ElementsMatch(t, []uint64{1, 2}, []uint64{r.next(t), r.next(t)}, "the oldest two")
	r.none(t)

	limit.Store(8)
	r.result(1) <- Result{Outcome: Done}
	require.ElementsMatch(t, []uint64{3, 4, 5}, []uint64{r.next(t), r.next(t), r.next(t)})
	require.Equal(t, 4, r.Peak())

	for nonce := uint64(2); nonce <= 5; nonce++ {
		r.result(nonce) <- Result{Outcome: Done}
	}
	idle(schedule)

	limit.Store(noPostLimit)
	for nonce := uint64(10); nonce < 20; nonce++ {
		schedule.Register(gated("escrow", nonce, execution, 1, r.blocking(nonce)))
	}
	for range 10 {
		r.next(t)
	}
	require.Equal(t, 10, r.Peak(), "a limit of zero is no limit")
	for nonce := uint64(10); nonce < 20; nonce++ {
		r.result(nonce) <- Result{Outcome: Done}
	}
	idle(schedule)
}

// Test flow:
//  1. Run an action that asks to Retry in one second, with a posting limit of one.
//  2. Register a first attempt that becomes runnable at the same instant, with a later mark.
//  3. Assert the first attempt runs before the older retry.
func TestFirstAttemptsRunBeforeRetries(t *testing.T) {
	schedule, clock := newTestSchedule(t, 1)
	r := newRuns()
	schedule.Open("escrow", Lane{})
	schedule.FloorMoved("escrow", 1_000)
	schedule.Register(gated("escrow", 1, execution, 100, r.blocking(1)))
	require.Equal(t, uint64(1), r.next(t))
	r.result(1) <- Result{Outcome: Retry, RetryAt: start.Add(time.Second)}
	idle(schedule)

	schedule.Register(Action{EscrowID: "escrow", Nonce: 2, Kind: execution, MarkMs: 900, NotBefore: start.Add(time.Second), Run: r.blocking(2)})
	clock.advance(time.Second)
	clock.fire()

	require.Equal(t, uint64(2), r.next(t))
	r.none(t)
	r.result(2) <- Result{Outcome: Done}
	require.Equal(t, uint64(1), r.next(t))
	r.result(1) <- Result{Outcome: Done}
}

// Test flow:
//  1. Run an action that asks to Retry with no time of its own, then one that asks to Wait.
//  2. Fire the timer, then report the same floor, then a later one.
//  3. Assert the retry waits DriveEvery, the waiting action does not run again on the same floor, and runs on the next.
func TestRetryAndWaitOutcomes(t *testing.T) {
	schedule, clock := newTestSchedule(t, 8)
	r := newRuns()
	schedule.Open("escrow", Lane{})
	schedule.FloorMoved("escrow", 1_000)

	schedule.Register(gated("escrow", 1, execution, 100, r.blocking(1)))
	require.Equal(t, uint64(1), r.next(t))
	r.result(1) <- Result{Outcome: Retry}
	idle(schedule)
	require.Equal(t, 5*time.Second, clock.Delay())
	r.none(t)
	clock.advance(5 * time.Second)
	clock.fire()
	require.Equal(t, uint64(1), r.next(t))
	r.result(1) <- Result{Outcome: Done}
	idle(schedule)

	schedule.Register(gated("escrow", 2, execution, 100, r.blocking(2)))
	require.Equal(t, uint64(2), r.next(t))
	r.result(2) <- Result{Outcome: Wait}
	idle(schedule)
	schedule.FloorMoved("escrow", 1_000)
	r.none(t)
	schedule.FloorMoved("escrow", 1_001)
	require.Equal(t, uint64(2), r.next(t))
	r.result(2) <- Result{Outcome: Done}
	idle(schedule)

	schedule.Register(gated("escrow", 3, execution, 100, r.blocking(3)))
	require.Equal(t, uint64(3), r.next(t))
	r.result(3) <- Result{Outcome: Wait, RetryAt: clock.Now().Add(7 * time.Second)}
	idle(schedule)
	require.Equal(t, 7*time.Second, clock.Delay(), "a Wait with a time runs again then, not on the floor")
	schedule.FloorMoved("escrow", 2_000)
	r.none(t)
	clock.advance(7 * time.Second)
	clock.fire()
	require.Equal(t, uint64(3), r.next(t))
	r.result(3) <- Result{Outcome: Done}
}

// Test flow:
//  1. Register an action, let it Wait with a time, and let a second one Wait for the floor.
//  2. Read the hold.
//  3. Assert neither gave the hold back, because neither vote was tried.
func TestAWaitKeepsTheHold(t *testing.T) {
	schedule, _ := newTestSchedule(t, 8)
	var holds, releases atomic.Int64
	schedule.Open("escrow", Lane{Hold: func() (func(), bool) {
		holds.Add(1)
		return func() { releases.Add(1) }, true
	}})
	schedule.FloorMoved("escrow", 1_000)
	r := newRuns()
	schedule.Register(gated("escrow", 1, execution, 100, r.blocking(1)))
	schedule.Register(gated("escrow", 2, refusal, 100, r.blocking(2)))
	r.next(t)
	r.next(t)
	r.result(1) <- Result{Outcome: Wait, RetryAt: start.Add(time.Minute)}
	r.result(2) <- Result{Outcome: Wait}
	idle(schedule)

	require.Equal(t, int64(1), holds.Load())
	require.Zero(t, releases.Load())
	r.result(1) <- Result{Outcome: Done}
	r.result(2) <- Result{Outcome: Done}
}

// Test flow:
//  1. Start a Run, cancel its action, and let it ask to Retry.
//  2. Start another, register a replacement while it runs, then cancel and register again.
//  3. Assert the cancelled result is ignored, and the replacement runs once after the first returns, never beside it.
func TestCancelAndRegisterWhileRunning(t *testing.T) {
	schedule, _ := newTestSchedule(t, 8)
	r := newRuns()
	schedule.Open("escrow", Lane{})
	schedule.FloorMoved("escrow", 1_000)

	schedule.Register(gated("escrow", 1, execution, 100, r.blocking(1)))
	r.next(t)
	schedule.Cancel("escrow", 1, execution)
	r.result(1) <- Result{Outcome: Retry}
	idle(schedule)
	require.False(t, known(schedule, "escrow", 1, execution))

	schedule.Register(gated("escrow", 2, execution, 100, r.blocking(2)))
	r.next(t)
	schedule.Register(gated("escrow", 2, execution, 100, r.blocking(2)))
	schedule.Cancel("escrow", 2, execution)
	schedule.Register(gated("escrow", 2, execution, 100, r.blocking(2)))
	r.none(t)
	r.result(2) <- Result{Outcome: Done}
	require.Equal(t, uint64(2), r.next(t))
	r.result(2) <- Result{Outcome: Done}
	idle(schedule)
	r.none(t)
	require.Equal(t, 1, r.Peak())
}

// Test flow:
//  1. Start two Runs for the escrow with a posting limit of four, which gives the escrow two, so a later due action waits; then Flush from another goroutine.
//  2. Release the running ones; the escrow also holds a retry, an action whose wall gate is ahead, and one its floor has not reached; another escrow holds one more.
//  3. Assert Flush waited, ran the due first attempt then the retry on its own context, honoured the gates, and counted the outcomes.
func TestFlushRunsOneEscrowAfterItsRunningVotes(t *testing.T) {
	schedule, _ := newTestSchedule(t, 4)
	r := newRuns()
	schedule.Open("a", Lane{})
	schedule.Open("b", Lane{})
	schedule.FloorMoved("a", 1_000)
	schedule.FloorMoved("b", 50)

	schedule.Register(gated("a", 2, execution, 200, r.blocking(2)))
	r.next(t)
	r.result(2) <- Result{Outcome: Retry, RetryAt: start.Add(time.Hour)}
	idle(schedule)
	schedule.Register(gated("a", 1, execution, 100, r.blocking(1)))
	schedule.Register(gated("a", 3, refusal, 300, r.blocking(3)))
	r.next(t)
	r.next(t)
	schedule.Register(Action{EscrowID: "a", Nonce: 4, Kind: execution, MarkMs: 100, NotBefore: start.Add(time.Hour), Run: r.done(4)})
	schedule.Register(gated("a", 5, execution, 5_000, r.done(5)))
	schedule.Register(gated("a", 6, execution, 400, r.done(6)))
	schedule.Register(gated("b", 9, execution, 100, r.done(9)))
	r.none(t)

	type counts struct{ due, applied, failed int }
	flushed := make(chan counts, 1)
	go func() {
		due, applied, failed := schedule.Flush(context.Background(), "a", noPostLimit)
		flushed <- counts{due, applied, failed}
	}()
	when(t, schedule, func() bool { return schedule.lanes["a"].flushing == 1 })
	r.none(t)
	r.result(1) <- Result{Outcome: Done, Applied: true}
	r.result(3) <- Result{Outcome: Done, Applied: true}

	require.Equal(t, uint64(6), r.next(t), "the first attempt goes first")
	require.Equal(t, uint64(2), r.next(t), "then the retry, ignoring its delay")
	r.result(2) <- Result{Outcome: Retry}
	select {
	case c := <-flushed:
		require.Equal(t, counts{due: 2, applied: 1, failed: 1}, c)
	case <-time.After(wait):
		t.Fatal("Flush did not return")
	}
	require.Equal(t, []bool{false, false, false, true, true}, r.Flushed())
	require.True(t, known(schedule, "a", 4, execution), "the wall gate holds in Flush")
	require.True(t, known(schedule, "a", 5, execution), "the floor gate holds in Flush")
	require.True(t, known(schedule, "b", 9, execution))
	r.result(2) <- Result{Outcome: Done}
}

// Test flow:
//  1. Register three actions that ask to Retry in an hour unless Flush runs them.
//  2. Flush with a limit of two, then with a context that is already cancelled, then from a Run that cancels it.
//  3. Assert the limit and the context stop the Flush without starting the next Run.
func TestFlushStopsAtItsLimitAndItsContext(t *testing.T) {
	schedule, _ := newTestSchedule(t, 8)
	r := newRuns()
	var flushCtx context.Context
	var cancelFlush context.CancelFunc
	retryOutsideFlush := func(nonce uint64) func(context.Context) Result {
		return func(ctx context.Context) Result {
			r.started <- nonce
			if !Flushing(ctx) {
				return Result{Outcome: Retry, RetryAt: start.Add(time.Hour)}
			}
			if nonce == 3 {
				cancelFlush()
			}
			return Result{Outcome: Done, Applied: true}
		}
	}
	schedule.Open("a", Lane{})
	schedule.FloorMoved("a", 1_000)
	for nonce := uint64(1); nonce <= 4; nonce++ {
		schedule.Register(gated("a", nonce, execution, int64(nonce), retryOutsideFlush(nonce)))
		r.next(t)
	}
	idle(schedule)

	due, applied, failed := schedule.Flush(context.Background(), "a", 2)
	require.Equal(t, []int{2, 2, 0}, []int{due, applied, failed})
	require.Equal(t, uint64(1), r.next(t))
	require.Equal(t, uint64(2), r.next(t))

	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	due, _, _ = schedule.Flush(cancelled, "a", noPostLimit)
	require.Zero(t, due)
	r.none(t)

	flushCtx, cancelFlush = context.WithCancel(context.Background())
	defer cancelFlush()
	due, _, _ = schedule.Flush(flushCtx, "a", noPostLimit)
	require.Equal(t, 1, due)
	require.Equal(t, uint64(3), r.next(t))
	r.none(t)
	require.True(t, known(schedule, "a", 4, execution))
}

// Test flow:
//  1. Register a mark ten seconds of block time ahead of the floor, on an escrow with a Drive.
//  2. Fire the timer when the wall clock reaches the mark, with the floor still behind.
//  3. Assert one push, the next no sooner than the gap after it, and none once the floor crosses.
func TestTheFloorIsPushedWhenTheWallClockReachesTheMark(t *testing.T) {
	schedule, clock := newTestSchedule(t, 8)
	pushes := make(chan struct{}, 8)
	schedule.Open("escrow", Lane{Drive: func(context.Context) { pushes <- struct{}{} }})
	schedule.FloorMoved("escrow", 1_000)
	r := newRuns()
	schedule.Register(gated("escrow", 1, execution, 11_000, r.done(1)))
	require.Equal(t, 10*time.Second, clock.Delay())

	clock.advance(10 * time.Second)
	clock.fire()
	idle(schedule)
	select {
	case <-pushes:
	default:
		t.Fatal("the floor was not pushed")
	}
	require.Equal(t, 1, driveCount(schedule))
	require.Equal(t, 10*time.Second, clock.Delay(), "the next push waits the gap after the last")

	schedule.FloorMoved("escrow", 11_000)
	require.Equal(t, uint64(1), r.next(t))
	require.Zero(t, driveCount(schedule))

	slackClock := &fakeClock{now: start}
	slack := New(Config{DriveSlack: 5 * time.Second, Now: slackClock.Now, After: slackClock.After})
	t.Cleanup(func() { slack.Stop(context.Background()) })
	slack.Open("escrow", Lane{Drive: func(context.Context) {}})
	slack.FloorMoved("escrow", 1_000)
	slack.Register(gated("escrow", 1, execution, 11_000, nil))
	require.Equal(t, 15*time.Second, slackClock.Delay(), "the floor gets DriveSlack to arrive on its own")
}

// Test flow:
//  1. Register an action on an escrow with a Hold, let it Wait, then Retry.
//  2. Register another, then Close the escrow.
//  3. Assert the hold is taken while a first attempt waits, kept through Wait, given back on Retry, and given back on Close.
func TestTheHoldCoversFirstAttemptsOnly(t *testing.T) {
	schedule, _ := newTestSchedule(t, 8)
	var holds, releases atomic.Int64
	schedule.Open("escrow", Lane{Hold: func() (func(), bool) {
		holds.Add(1)
		return func() { releases.Add(1) }, true
	}})
	schedule.FloorMoved("escrow", 1_000)
	r := newRuns()

	schedule.Register(gated("escrow", 1, execution, 100, r.blocking(1)))
	r.next(t)
	when(t, schedule, func() bool { return !schedule.callingBack })
	require.Equal(t, int64(1), holds.Load())
	r.result(1) <- Result{Outcome: Wait}
	idle(schedule)
	require.Zero(t, releases.Load(), "a vote that waits for the floor has not been tried")

	schedule.FloorMoved("escrow", 1_001)
	r.next(t)
	r.result(1) <- Result{Outcome: Retry, RetryAt: start.Add(time.Hour)}
	idle(schedule)
	require.Equal(t, int64(1), releases.Load())

	schedule.Register(gated("escrow", 2, execution, 5_000, r.done(2)))
	idle(schedule)
	require.Equal(t, int64(2), holds.Load())
	schedule.Close("escrow")
	idle(schedule)
	require.Equal(t, int64(2), releases.Load())
	require.False(t, known(schedule, "escrow", 1, execution))
}

// Test flow:
//  1. Register an action with HoldRetries on a held escrow, and let it ask to Retry twice.
//  2. Let it apply.
//  3. Assert the hold is kept through both retries and given back only when the action leaves.
func TestHoldRetriesKeepsTheHoldUntilTheActionLeaves(t *testing.T) {
	schedule, clock := newTestSchedule(t, 8)
	var holds, releases atomic.Int64
	schedule.Open("escrow", Lane{Hold: func() (func(), bool) {
		holds.Add(1)
		return func() { releases.Add(1) }, true
	}})
	schedule.FloorMoved("escrow", 1_000)
	r := newRuns()
	action := gated("escrow", 1, refusal, 100, r.blocking(1))
	action.HoldRetries = true
	schedule.Register(action)

	for range 2 {
		r.next(t)
		r.result(1) <- Result{Outcome: Retry, RetryAt: clock.Now().Add(time.Second)}
		idle(schedule)
		require.Zero(t, releases.Load(), "a refusal still being retried keeps its escrow")
		clock.advance(time.Second)
		clock.fire()
	}
	r.next(t)
	r.result(1) <- Result{Outcome: Done, Applied: true}
	idle(schedule)

	require.Equal(t, int64(1), holds.Load())
	require.Equal(t, int64(1), releases.Load())
}

type callLog struct {
	mu    sync.Mutex
	calls []string
}

func (c *callLog) add(name string) func() {
	return func() {
		c.mu.Lock()
		c.calls = append(c.calls, name)
		c.mu.Unlock()
	}
}

func (c *callLog) Calls() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]string(nil), c.calls...)
}

// Test flow:
//  1. Register an action with Tried and Settled, and let it Wait, then Retry, then apply.
//  2. Register a second one, replace it with another that has its own callbacks, and cancel it; register a third on an escrow that is not open.
//  3. Assert Tried comes after the first try and before Settled, each once; a replacement keeps the callbacks it replaced; a refused Register calls nothing.
func TestTriedAndSettledAreCalledOnce(t *testing.T) {
	schedule, clock := newTestSchedule(t, 8)
	schedule.Open("escrow", Lane{})
	schedule.FloorMoved("escrow", 1_000)
	r := newRuns()
	log := &callLog{}

	action := gated("escrow", 1, execution, 100, r.blocking(1))
	action.Tried, action.Settled = log.add("tried"), log.add("settled")
	schedule.Register(action)
	r.next(t)
	r.result(1) <- Result{Outcome: Wait, RetryAt: clock.Now().Add(time.Second)}
	idle(schedule)
	require.Empty(t, log.Calls(), "a Wait is not a try")

	clock.advance(time.Second)
	clock.fire()
	r.next(t)
	r.result(1) <- Result{Outcome: Retry, RetryAt: clock.Now().Add(time.Second)}
	idle(schedule)
	require.Equal(t, []string{"tried"}, log.Calls())

	clock.advance(time.Second)
	clock.fire()
	r.next(t)
	r.result(1) <- Result{Outcome: Done, Applied: true}
	idle(schedule)
	require.Equal(t, []string{"tried", "settled"}, log.Calls())

	replaced := &callLog{}
	first := gated("escrow", 2, execution, 5_000, nil)
	first.Tried, first.Settled = replaced.add("old tried"), replaced.add("old settled")
	second := gated("escrow", 2, execution, 6_000, nil)
	second.Tried, second.Settled = replaced.add("new tried"), replaced.add("new settled")
	schedule.Register(first)
	schedule.Register(second)
	schedule.Cancel("escrow", 2, execution)
	idle(schedule)
	require.Equal(t, []string{"old tried", "new tried", "old settled", "new settled"}, replaced.Calls())

	refused := &callLog{}
	closed := gated("closed", 3, execution, 1, nil)
	closed.Tried, closed.Settled = refused.add("tried"), refused.add("settled")
	require.False(t, schedule.Register(closed))
	idle(schedule)
	require.Empty(t, refused.Calls())
}

// Test flow:
//  1. Register a refusal with callbacks on a held escrow, then hand it off to an execution action with none.
//  2. Let the execution vote apply.
//  3. Assert the refusal is gone, the hold never lapsed, and the refusal's callbacks ran once, after the execution try.
func TestHandoffCarriesTheVoteOwedToTheNextKind(t *testing.T) {
	schedule, _ := newTestSchedule(t, 8)
	var holds, releases atomic.Int64
	schedule.Open("escrow", Lane{Hold: func() (func(), bool) {
		holds.Add(1)
		return func() { releases.Add(1) }, true
	}})
	schedule.FloorMoved("escrow", 1_000)
	r := newRuns()
	log := &callLog{}
	owed := gated("escrow", 1, refusal, 5_000, nil)
	owed.Tried, owed.Settled = log.add("tried"), log.add("settled")
	schedule.Register(owed)

	require.True(t, schedule.Handoff(refusal, gated("escrow", 1, execution, 2_000, r.blocking(1))))
	idle(schedule)
	require.False(t, known(schedule, "escrow", 1, refusal))
	require.True(t, known(schedule, "escrow", 1, execution))
	require.Empty(t, log.Calls(), "the vote is still owed")

	schedule.FloorMoved("escrow", 2_000)
	r.next(t)
	r.result(1) <- Result{Outcome: Done, Applied: true}
	idle(schedule)

	require.Equal(t, []string{"tried", "settled"}, log.Calls())
	require.Equal(t, int64(1), holds.Load(), "the hold did not lapse at the hand-off")
	require.Equal(t, int64(1), releases.Load())
}

// Test flow:
//  1. Register a refusal with a NoLongerOwed callback on its own schedule, and end it in each way an action can leave a running schedule.
//  2. Assert NoLongerOwed is called once, and only when the action has left: not after a try that waits, retries or chains a successor.
func TestNoLongerOwedIsCalledOnceHoweverTheActionLeaves(t *testing.T) {
	for _, testCase := range []struct {
		name     string
		outcomes []Outcome
		chained  bool
		leave    func(schedule *Schedule)
	}{
		{name: "its vote is done", outcomes: []Outcome{Done}},
		{name: "its last retry is done", outcomes: []Outcome{Wait, Retry, Done}},
		{name: "its successor is done", outcomes: []Outcome{Done, Done}, chained: true},
		{name: "the nonce is closed", leave: func(schedule *Schedule) { schedule.Cancel("escrow", 1, refusal) }},
		{name: "the escrow is closed", leave: func(schedule *Schedule) { schedule.Close("escrow") }},
		{name: "the nonce is started", leave: func(schedule *Schedule) {
			schedule.Handoff(refusal, gated("escrow", 1, execution, 9_000, nil))
		}},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			schedule, clock := newTestSchedule(t, 8)
			schedule.Open("escrow", Lane{})
			schedule.FloorMoved("escrow", 1_000)
			r := newRuns()
			log := &callLog{}
			owed := gated("escrow", 1, refusal, 5_000, r.blocking(1))
			owed.NoLongerOwed = log.add("no longer owed")
			require.True(t, schedule.Register(owed))

			if testCase.leave != nil {
				testCase.leave(schedule)
			} else {
				schedule.FloorMoved("escrow", 5_000)
			}
			for index, outcome := range testCase.outcomes {
				r.next(t)
				require.Empty(t, log.Calls(), "the action is still owed")
				result := Result{Outcome: outcome, RetryAt: clock.Now().Add(time.Second)}
				if testCase.chained && index == 0 {
					successor := gated("escrow", 1, refusal, 6_000, r.blocking(1))
					result.Next = &successor
				}
				r.result(1) <- result
				idle(schedule)
				schedule.FloorMoved("escrow", 6_000)
				clock.advance(time.Second)
				clock.fire()
			}
			idle(schedule)

			require.Equal(t, []string{"no longer owed"}, log.Calls())
		})
	}
}

// Test flow:
//  1. Register three actions that run and one its floor has not reached.
//  2. Stop the schedule, close the first nonce as an applied vote does before its run returns, and let the running votes return: applied, given up, and failed with a retry due.
//  3. Assert only the applied and the given-up votes are no longer owed: the next process still owes the other two.
func TestStopLeavesOnlyUnansweredVotesOwed(t *testing.T) {
	schedule, _ := newTestSchedule(t, 8)
	schedule.Open("escrow", Lane{})
	schedule.FloorMoved("escrow", 1_000)
	r := newRuns()
	log := &callLog{}
	for nonce, name := range map[uint64]string{1: "applied", 2: "given up", 3: "failed", 4: "not due"} {
		action := gated("escrow", nonce, refusal, 100, r.blocking(nonce))
		if nonce == 4 {
			action.MarkMs = 5_000
		}
		action.NoLongerOwed = log.add(name)
		require.True(t, schedule.Register(action))
	}
	r.next(t)
	r.next(t)
	r.next(t)

	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		schedule.Stop(context.Background())
	}()
	when(t, schedule, func() bool { return schedule.stopping })
	schedule.Cancel("escrow", 1, refusal)
	r.result(1) <- Result{Outcome: Done, Applied: true}
	r.result(2) <- Result{Outcome: Done}
	r.result(3) <- Result{Outcome: Retry}
	<-stopped

	require.ElementsMatch(t, []string{"applied", "given up"}, log.Calls())
}

// Test flow:
//  1. Claim a nonce twice, register an action for it whose mark is crossed, and one for another nonce.
//  2. Release one claim, then the other, then release again.
//  3. Assert the claimed action waits with its hold until the last release, the other one runs at once, and a second release changes nothing.
func TestAClaimedNonceWaitsForItsRace(t *testing.T) {
	schedule, _ := newTestSchedule(t, 8)
	var holds atomic.Int64
	schedule.Open("escrow", Lane{Hold: func() (func(), bool) {
		holds.Add(1)
		return func() {}, true
	}})
	schedule.FloorMoved("escrow", 1_000)
	r := newRuns()
	first := schedule.Claim("escrow", 1)
	second := schedule.Claim("escrow", 1)

	schedule.Register(gated("escrow", 1, execution, 100, r.done(1)))
	schedule.Register(gated("escrow", 2, execution, 100, r.done(2)))
	require.Equal(t, uint64(2), r.next(t), "another nonce is not claimed")
	r.none(t)
	idle(schedule)
	require.Equal(t, int64(1), holds.Load(), "the claimed vote still holds its escrow")

	first()
	r.none(t)
	second()
	require.Equal(t, uint64(1), r.next(t))
	second()
	first()
	r.none(t)
}

// Test flow:
//  1. Claim a nonce, register a crossed action for it, and also one gated by a wall instant.
//  2. Flush the escrow, then register again and Stop.
//  3. Assert Flush and Stop post the claimed vote, and the wall gate still holds in Flush.
func TestFlushAndStopIgnoreClaims(t *testing.T) {
	schedule, clock := newTestSchedule(t, 8)
	schedule.Open("escrow", Lane{})
	schedule.FloorMoved("escrow", 1_000)
	r := newRuns()
	release := schedule.Claim("escrow", 1)
	defer release()
	schedule.Claim("escrow", 2)
	schedule.Register(gated("escrow", 1, execution, 100, r.done(1)))
	schedule.Register(Action{EscrowID: "escrow", Nonce: 2, Kind: refusal, MarkMs: 100, NotBefore: clock.Now().Add(time.Hour), Run: r.done(2)})
	r.none(t)

	due, applied, _ := schedule.Flush(context.Background(), "escrow", noPostLimit)
	require.Equal(t, []int{1, 1}, []int{due, applied})
	require.Equal(t, uint64(1), r.next(t))
	require.True(t, known(schedule, "escrow", 2, refusal), "the wall gate holds in Flush")

	schedule.Register(gated("escrow", 1, execution, 100, r.done(1)))
	r.none(t)
	ctx, cancel := context.WithTimeout(context.Background(), wait)
	defer cancel()
	schedule.Stop(ctx)
	require.Equal(t, uint64(1), r.next(t))
	r.none(t)
}

// Test flow:
//  1. Register an action whose Tried takes a lock the test holds.
//  2. Cancel it while the test still holds that lock.
//  3. Assert Cancel returns, and Tried runs once the lock is free.
func TestCallbacksRunOffTheCallersStack(t *testing.T) {
	schedule, _ := newTestSchedule(t, 8)
	var sessionMu sync.Mutex
	var tried atomic.Bool
	schedule.Open("escrow", Lane{Hold: func() (func(), bool) {
		sessionMu.Lock()
		defer sessionMu.Unlock()
		return func() {}, true
	}})
	action := gated("escrow", 1, execution, 5_000, nil)
	action.Tried = func() {
		sessionMu.Lock()
		defer sessionMu.Unlock()
		tried.Store(true)
	}

	sessionMu.Lock()
	schedule.Register(action)
	schedule.Cancel("escrow", 1, execution)
	require.False(t, tried.Load())
	sessionMu.Unlock()
	when(t, schedule, func() bool { return !schedule.callingBack })
	require.True(t, tried.Load())
}

// Test flow:
//  1. Register a retry whose delay is an hour, one whose floor is behind, and one whose wall gate is ahead, on a held escrow.
//  2. Stop the schedule; the retry asks to Retry again.
//  3. Assert the retry ran once despite its delay, the rest were dropped, every hold was given back, and Register reports false afterwards.
func TestStopPostsWhatIsDueOnce(t *testing.T) {
	schedule, _ := newTestSchedule(t, 8)
	var holds, releases atomic.Int64
	schedule.Open("escrow", Lane{Hold: func() (func(), bool) {
		holds.Add(1)
		return func() { releases.Add(1) }, true
	}})
	schedule.FloorMoved("escrow", 1_000)
	r := newRuns()
	schedule.Register(gated("escrow", 1, execution, 100, r.blocking(1)))
	r.next(t)
	when(t, schedule, func() bool { return !schedule.callingBack })
	require.Equal(t, int64(1), holds.Load())
	r.result(1) <- Result{Outcome: Retry, RetryAt: start.Add(time.Hour)}
	idle(schedule)
	schedule.Register(Action{EscrowID: "escrow", Nonce: 2, Kind: execution, MarkMs: 5_000, Run: r.done(2)})
	schedule.Register(Action{EscrowID: "escrow", Nonce: 3, Kind: refusal, NotBefore: start.Add(time.Hour), Run: r.done(3)})
	r.result(1) <- Result{Outcome: Retry}
	idle(schedule)
	require.Equal(t, int64(2), holds.Load())

	ctx, cancel := context.WithTimeout(context.Background(), wait)
	defer cancel()
	schedule.Stop(ctx)

	require.Equal(t, uint64(1), r.next(t))
	r.none(t)
	require.Equal(t, holds.Load(), releases.Load(), "every hold is given back")
	require.False(t, schedule.Register(gated("escrow", 4, execution, 1, r.done(4))))
	schedule.mu.Lock()
	require.Nil(t, schedule.timer, "the stopped schedule arms no timer")
	schedule.mu.Unlock()
}

func when(t *testing.T, s *Schedule, ready func() bool) {
	t.Helper()
	timer := time.NewTimer(wait)
	defer timer.Stop()
	s.mu.Lock()
	defer s.mu.Unlock()
	for !ready() {
		changed := s.changed
		s.mu.Unlock()
		select {
		case <-changed:
		case <-timer.C:
			s.mu.Lock()
			t.Fatal("condition not reached")
		}
		s.mu.Lock()
	}
}

// Test flow:
//  1. Register an action whose Run returns Done with a Next parked at a higher mark.
//  2. Move the floor past the first mark and assert the first Run fires and the successor parks.
//  3. Move the floor past the successor's mark and assert the successor fires and the entry drops.
func TestResultNextChainsASuccessorAtItsMark(t *testing.T) {
	schedule, _ := newTestSchedule(t, 8)
	schedule.Open("escrow", Lane{})
	schedule.FloorMoved("escrow", 100)

	var first, second atomic.Bool
	schedule.Register(Action{
		EscrowID: "escrow",
		Nonce:    7,
		Kind:     refusal,
		MarkMs:   200,
		Run: func(context.Context) Result {
			first.Store(true)
			return Result{Outcome: Done, Next: &Action{
				EscrowID: "escrow",
				Nonce:    7,
				Kind:     refusal,
				MarkMs:   500,
				Run: func(context.Context) Result {
					second.Store(true)
					return Result{Outcome: Done}
				},
			}}
		},
	})

	schedule.FloorMoved("escrow", 250)
	require.Eventually(t, first.Load, 2*time.Second, time.Millisecond, "the first Run fires when the floor reaches its mark")
	require.Never(t, second.Load, 100*time.Millisecond, 5*time.Millisecond, "the successor stays parked at its mark")
	require.True(t, known(schedule, "escrow", 7, refusal), "the successor entry stays registered")

	schedule.FloorMoved("escrow", 500)
	require.Eventually(t, second.Load, 2*time.Second, time.Millisecond, "the successor fires when the floor reaches its mark")
	require.False(t, known(schedule, "escrow", 7, refusal), "the successor entry drops after it completes")
}

// Test flow:
//  1. Register an action whose Run returns Done with a Next parked at a higher mark, with a hold.
//  2. Move the floor past the first mark and assert the hold survives the chain.
//  3. Move the floor past the successor's mark and assert the hold releases once the successor completes.
func TestResultNextKeepsTheHoldUntilTheSuccessorSettles(t *testing.T) {
	schedule, _ := newTestSchedule(t, 8)
	var holds, releases atomic.Int64
	schedule.Open("escrow", Lane{Hold: func() (func(), bool) {
		holds.Add(1)
		return func() { releases.Add(1) }, true
	}})
	schedule.FloorMoved("escrow", 100)

	schedule.Register(Action{
		EscrowID:    "escrow",
		Nonce:       7,
		Kind:        refusal,
		MarkMs:      200,
		HoldRetries: true,
		Run: func(context.Context) Result {
			return Result{Outcome: Done, Next: &Action{
				EscrowID:    "escrow",
				Nonce:       7,
				Kind:        refusal,
				MarkMs:      500,
				HoldRetries: true,
				Run: func(context.Context) Result {
					return Result{Outcome: Done}
				},
			}}
		},
	})

	schedule.FloorMoved("escrow", 250)
	require.Eventually(t, func() bool { return holds.Load() >= 1 }, 2*time.Second, time.Millisecond, "the hold is taken")
	require.Equal(t, int64(0), releases.Load(), "the hold survives the chain to the successor")
	require.True(t, known(schedule, "escrow", 7, refusal), "the successor entry stays registered")

	schedule.FloorMoved("escrow", 500)
	require.Eventually(t, func() bool { return releases.Load() >= 1 }, 2*time.Second, time.Millisecond, "the hold releases once the successor settles")
	require.False(t, known(schedule, "escrow", 7, refusal), "the successor entry drops after it settles")
}

func BenchmarkRegisterCancel(b *testing.B) {
	schedule, _ := newTestSchedule(b, 64)
	schedule.Open("escrow", Lane{Drive: func(context.Context) {}})
	schedule.FloorMoved("escrow", 1)
	b.ReportAllocs()
	for i := 0; b.Loop(); i++ {
		nonce := uint64(i)
		schedule.Register(gated("escrow", nonce, execution, int64(1_000+i), nil))
		schedule.Cancel("escrow", nonce, execution)
	}
}

func BenchmarkFloorMovedWithManyRegistered(b *testing.B) {
	const registered, crossing = 100_000, 8
	schedule, _ := newTestSchedule(b, noPostLimit)
	schedule.Open("escrow", Lane{})
	schedule.FloorMoved("escrow", 1)
	done := func(context.Context) Result { return Result{Outcome: Done} }
	for nonce := range registered {
		schedule.Register(gated("escrow", uint64(nonce), execution, int64(10+nonce), done))
	}
	floor := int64(9)
	next := uint64(registered)
	b.ReportAllocs()
	for b.Loop() {
		floor += crossing
		schedule.FloorMoved("escrow", floor)
		for range crossing {
			schedule.Register(gated("escrow", next, execution, int64(10+next), done))
			next++
		}
	}
}
