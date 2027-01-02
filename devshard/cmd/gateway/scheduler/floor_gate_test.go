package scheduler

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"devshard/cmd/gateway/affinity"
	"devshard/cmd/gateway/chain"
)

const (
	floorWait     = 10 * time.Second
	goroutineWait = 2 * time.Second
)

// floorSession is a scripted session whose chat floor the test opens.
type floorSession struct {
	*scriptedSession
	open    atomic.Bool
	awaited atomic.Int32
	refusal error
}

func (s *floorSession) ChatFloorOpen() bool { return s.open.Load() }

func (s *floorSession) AwaitChatFloor(context.Context) error {
	s.awaited.Add(1)
	if s.refusal != nil {
		return s.refusal
	}
	s.open.Store(true)
	return nil
}

// gateFloor puts a floor on one escrow's session before the first pick builds its dispatcher.
func gateFloor(t *testing.T, harness *schedulerHarness, escrowID string, open bool) *floorSession {
	t.Helper()
	gated := &floorSession{scriptedSession: harness.session(t, escrowID)}
	gated.open.Store(open)
	for index, candidate := range harness.escrows.byModel[modelA] {
		if candidate.ID == escrowID {
			harness.escrows.byModel[modelA][index].Session = gated
		}
	}
	return gated
}

// Test flow:
//  1. Publish two equal escrows and close the floor of the first.
//  2. Pick four requests.
//  3. Assert every one is served by the open escrow and the closed one is never waited on.
func TestAnEscrowWithAnOpenFloorIsPickedBeforeOneStillClosed(t *testing.T) {
	harness := newSchedulerHarness(t, schedulerConfig{escrows: []string{"escrow-closed", "escrow-open"}})
	closed := gateFloor(t, harness, "escrow-closed", false)
	gateFloor(t, harness, "escrow-open", true)

	for range 4 {
		assignment, err := harness.scheduler.Pick(t.Context(), RequestProfile{Model: modelA})
		if err != nil || assignment.Escrow != "escrow-open" {
			t.Fatalf("Pick() = %q, %v, want escrow-open", assignment.Escrow, err)
		}
	}
	if awaited := closed.awaited.Load(); awaited != 0 {
		t.Fatalf("closed floor waited on %d times, want 0", awaited)
	}
}

// Test flow:
//  1. Publish one escrow with a closed floor.
//  2. Pick a request.
//  3. Assert the pick waited for the floor once and then served the request.
func TestAPickWaitsForTheFloorWhenNoEscrowIsOpen(t *testing.T) {
	harness := newSchedulerHarness(t, schedulerConfig{})
	gated := gateFloor(t, harness, escrowA, false)

	assignment, err := harness.scheduler.Pick(t.Context(), RequestProfile{Model: modelA})

	if err != nil || assignment.Escrow != escrowA {
		t.Fatalf("Pick() = %q, %v, want %s", assignment.Escrow, err, escrowA)
	}
	if awaited := gated.awaited.Load(); awaited != 1 {
		t.Fatalf("floor waited on %d times, want 1", awaited)
	}
}

// Test flow:
//  1. Publish one escrow whose floor does not open.
//  2. Pick a request.
//  3. Assert the floor's own refusal comes back and no nonce was offered.
func TestAFloorThatDoesNotOpenRefusesThePickWithoutSpendingANonce(t *testing.T) {
	harness := newSchedulerHarness(t, schedulerConfig{})
	gated := gateFloor(t, harness, escrowA, false)
	refusal := errors.New("floor not open")
	gated.refusal = refusal

	_, err := harness.scheduler.Pick(t.Context(), RequestProfile{Model: modelA})

	if !errors.Is(err, refusal) {
		t.Fatalf("Pick() = %v, want %v", err, refusal)
	}
	if gated.advances != 0 {
		t.Fatalf("advances = %d, want 0", gated.advances)
	}
}

// Test flow:
//  1. Publish one escrow with a closed floor and pin a request to it.
//  2. Pick the request.
//  3. Assert the pinned pick waited for the floor too.
func TestAPinnedPickWaitsForItsEscrowsFloor(t *testing.T) {
	harness := newSchedulerHarness(t, schedulerConfig{})
	gated := gateFloor(t, harness, escrowA, false)

	if _, err := harness.scheduler.Pick(t.Context(), RequestProfile{Model: modelA, Escrow: escrowA}); err != nil {
		t.Fatalf("Pick() = %v, want nil", err)
	}
	if awaited := gated.awaited.Load(); awaited != 1 {
		t.Fatalf("floor waited on %d times, want 1", awaited)
	}
}

// Test flow:
//  1. Publish one escrow with a closed floor and bind a request to its second host.
//  2. Pick the request, which waits for the floor.
//  3. Stop the scheduler, which waits for its dispatchers to finish reporting.
//  4. Assert the request still landed on the host it is bound for, counted as a hit with no exception.
func TestAPickBoundForAHostKeepsItsTargetAcrossTheFloorWait(t *testing.T) {
	harness := newSchedulerHarness(t, schedulerConfig{})
	gated := gateFloor(t, harness, escrowA, false)

	assignment, err := harness.scheduler.Pick(t.Context(), RequestProfile{Model: modelA, Target: hostB})

	if err != nil || assignment.Host != hostB {
		t.Fatalf("Pick() = %q, %v, want host %s", assignment.Host, err, hostB)
	}
	if awaited := gated.awaited.Load(); awaited != 1 {
		t.Fatalf("floor waited on %d times, want 1", awaited)
	}
	harness.scheduler.Stop()
	if landed, exceptions := harness.observer.affinity(); landed != 1 || len(exceptions) != 0 {
		t.Fatalf("affinity = %d hits, exceptions %v, want 1 hit and none", landed, exceptions)
	}
}

type closedFloorSession struct{ *fakeSession }

func (closedFloorSession) ChatFloorOpen() bool { return false }

func (closedFloorSession) AwaitChatFloor(context.Context) error { return nil }

func closeFloor(t *testing.T, escrows *fakeEscrows, escrowID string) {
	t.Helper()
	for index, entry := range escrows.byModel[modelA] {
		if entry.ID == escrowID {
			escrows.byModel[modelA][index].Session = closedFloorSession{entry.Session.(*fakeSession)}
			return
		}
	}
	t.Fatalf("no escrow %q to close", escrowID)
}

type clockFloorSession struct {
	*floorSession
	clock *testClock
}

func (s *clockFloorSession) AwaitChatFloor(ctx context.Context) error {
	s.clock.advance(floorWait)
	return s.floorSession.AwaitChatFloor(ctx)
}

func parkFullQueue(t *testing.T, harness *schedulerHarness, escrowID string) {
	t.Helper()
	escrow := harness.escrow(t, escrowID)
	for parked := range 2 {
		_, err := harness.scheduler.claimAndSubmit(escrow, newWaiter(RequestProfile{Model: modelA}, harness.clock.Now()))
		require.NoError(t, err, "parking request %d on %s", parked, escrowID)
		if parked == 0 {
			select {
			case <-harness.session(t, escrowID).entered:
			case <-time.After(goroutineWait):
				t.Fatalf("escrow %q never reached its session within %s", escrowID, goroutineWait)
			}
		}
	}
}

func pickInBackground(harness *schedulerHarness, profile RequestProfile) <-chan pickResult {
	results := make(chan pickResult, 1)
	go func() {
		assignment, err := harness.scheduler.Pick(context.Background(), profile)
		results <- pickResult{assignment: assignment, err: err}
	}()
	return results
}

// Test flow:
//  1. Publish a closed escrow and an open one, both idle; the closed one's group holds host B and the open one's does not.
//  2. Pick a request bound for host B.
//  3. Assert the open escrow serves it with no floor wait.
func TestABoundPickTakesAnOpenEscrowOverAClosedOneThatReachesItsHost(t *testing.T) {
	harness := newSchedulerHarness(t, schedulerConfig{
		escrows:       []string{"escrow-closed", "escrow-open"},
		slotsByEscrow: map[string][]string{"escrow-closed": {hostA, hostB}, "escrow-open": {hostA, "host-c"}},
	})
	closed := gateFloor(t, harness, "escrow-closed", false)
	closed.refusal = errors.New("floor missed")

	assignment, err := harness.scheduler.Pick(t.Context(), RequestProfile{Model: modelA, Target: hostB})

	require.NoError(t, err)
	require.Equal(t, "escrow-open", assignment.Escrow)
	require.Zero(t, closed.awaited.Load(), "the closed floor was waited on")
}

// Test flow:
//  1. Publish a closed escrow and an open one whose groups both hold host B, the closed one nearer to it.
//  2. Pick a request bound for host B.
//  3. Assert the open escrow serves it with no floor wait.
func TestABoundPickTakesAnOpenEscrowReachingItsHostOverACloserClosedOne(t *testing.T) {
	harness := newSchedulerHarness(t, schedulerConfig{
		escrows:       []string{"escrow-closed", "escrow-open"},
		slotsByEscrow: map[string][]string{"escrow-closed": {hostA, hostB}, "escrow-open": {hostB, hostA}},
	})
	closed := gateFloor(t, harness, "escrow-closed", false)
	closed.refusal = errors.New("floor missed")

	assignment, err := harness.scheduler.Pick(t.Context(), RequestProfile{Model: modelA, Target: hostB})

	require.NoError(t, err)
	require.Equal(t, "escrow-open", assignment.Escrow)
	require.Zero(t, closed.awaited.Load(), "the closed floor was waited on")
}

// Test flow:
//  1. Publish a full open escrow and a closed one that both reach host B, and an idle open one that does not.
//  2. Fill the first escrow's submit queue, then pick a request bound for host B.
//  3. Assert the walk past the full queue passes the closed escrow and reaches the idle open one.
func TestAWalkPastAFullQueuePassesAClosedEscrowThatReachesTheHost(t *testing.T) {
	gate := make(chan struct{})
	harness := newSchedulerHarness(t, schedulerConfig{
		escrows: []string{"escrow-full", "escrow-closed", "escrow-idle"},
		slotsByEscrow: map[string][]string{
			"escrow-full":   {hostA, hostB},
			"escrow-closed": {hostB, hostA},
			"escrow-idle":   {hostA, "host-c"},
		},
		submitBuffer: 1,
		gate:         gate,
	})
	t.Cleanup(func() { close(gate) })
	closed := gateFloor(t, harness, "escrow-closed", false)
	parkFullQueue(t, harness, "escrow-full")
	closedSession := harness.session(t, "escrow-closed")

	results := pickInBackground(harness, RequestProfile{Model: modelA, Target: hostB})

	select {
	case <-harness.session(t, "escrow-idle").entered:
	case early := <-results:
		t.Fatalf("Pick() = %v with the closed floor awaited %d times, want the request walked onto escrow-idle", early.err, closed.awaited.Load())
	case <-closedSession.entered:
		t.Fatal("the walk claimed escrow-closed instead of walking on to escrow-idle")
	case <-time.After(goroutineWait):
		t.Fatalf("the request reached neither an answer nor escrow-idle within %s", goroutineWait)
	}
}

// Test flow:
//  1. Publish an open escrow whose group lacks host B beside a closed one whose group holds it.
//  2. Pick a request bound for host B.
//  3. Assert the open escrow is chosen and the waiter records `not_in_group` instead of a target.
func TestABoundPickOnAnOpenEscrowLackingTheHostIsNotHomedToIt(t *testing.T) {
	scheduler, escrows, _ := newScheduler(
		candidate{id: "open", weight: 10, slots: []string{"h0", "h1", "h3"}},
		candidate{id: "closed", weight: 10, slots: affinityHosts},
	)
	closeFloor(t, escrows, "closed")

	picked, queued, err := pickBound(scheduler, RequestProfile{Model: modelA, Target: "h2"})

	require.NoError(t, err)
	require.Equal(t, "open", picked.ID)
	require.Equal(t, NoTarget, queued.target)
	require.Equal(t, affinity.ExceptionNotInGroup, queued.exception)
}

// Test flow:
//  1. Publish two closed escrows, the lighter loaded one lacking host h2 and the heavier one reaching it.
//  2. Pick a request bound for h2.
//  3. Assert the escrow that reaches h2 is chosen and the waiter is bound to h2.
func TestAClosedEscrowReachingTheHostIsPickedBeforeOtherClosedOnes(t *testing.T) {
	scheduler, escrows, _ := newScheduler(
		candidate{id: "lacking", weight: 10, activeUsers: 0, slots: []string{"h0", "h1", "h3"}},
		candidate{id: "reaching", weight: 10, activeUsers: 5, slots: affinityHosts},
	)
	closeFloor(t, escrows, "lacking")
	closeFloor(t, escrows, "reaching")

	picked, queued, err := pickBound(scheduler, RequestProfile{Model: modelA, Target: "h2"})

	require.NoError(t, err)
	require.Equal(t, "reaching", picked.ID)
	require.Equal(t, "h2", queued.target)
	require.Equal(t, "h2", queued.homedTo)
}

// Test flow:
//  1. Publish a closed escrow with a floor wait that moves the clock by ten seconds.
//  2. Pick a request.
//  3. Stop the scheduler, which waits for its dispatchers to finish reporting.
//  4. Assert the one recorded queue wait does not include the floor wait.
func TestTheQueueWaitStartsOnceTheFloorOpens(t *testing.T) {
	harness := newSchedulerHarness(t, schedulerConfig{})
	gated := gateFloor(t, harness, escrowA, false)
	harness.escrows.byModel[modelA][0].Session = &clockFloorSession{floorSession: gated, clock: harness.clock}

	_, err := harness.scheduler.Pick(t.Context(), RequestProfile{Model: modelA, Target: hostB})

	require.NoError(t, err)
	harness.scheduler.Stop()
	waits := harness.observer.waits()
	require.Len(t, waits, 1)
	require.Less(t, waits[0], floorWait, "the queue wait still counts the floor wait")
}

// Test flow:
//  1. Publish an open escrow and a closed one, then fill the open escrow's submit queue.
//  2. Pick an unbound request.
//  3. Assert the walk past the full queue stops with `ErrEscrowBusy` and never claims the closed escrow.
func TestAWalkPastAFullQueueNeverMovesOntoAClosedEscrow(t *testing.T) {
	gate := make(chan struct{})
	harness := newSchedulerHarness(t, schedulerConfig{
		escrows:      []string{"escrow-open", "escrow-closed"},
		submitBuffer: 1,
		gate:         gate,
	})
	t.Cleanup(func() { close(gate) })
	gateFloor(t, harness, "escrow-closed", false)
	parkFullQueue(t, harness, "escrow-open")
	closedSession := harness.session(t, "escrow-closed")

	results := pickInBackground(harness, RequestProfile{Model: modelA})

	select {
	case answer := <-results:
		require.ErrorIs(t, answer.err, ErrEscrowBusy)
	case <-closedSession.entered:
		t.Fatal("the walk claimed escrow-closed instead of stopping with ErrEscrowBusy")
	case <-time.After(goroutineWait):
		t.Fatalf("the walk gave no answer within %s", goroutineWait)
	}
}

// Test flow:
//  1. Publish an open escrow that affords one attempt and a closed funded one.
//  2. Pick an unbound request.
//  3. Assert the open thin escrow is chosen.
func TestAnOpenThinEscrowServesBeforeAClosedFundedOne(t *testing.T) {
	scheduler, escrows, _ := newScheduler(
		candidate{id: "thin", weight: 10, balance: 300, tokenPrice: 1},
		candidate{id: "closed", weight: 10},
	)
	closeFloor(t, escrows, "closed")

	picked, err := pickWith(scheduler, RequestProfile{Model: modelA, InputBytes: 100, OutputTokens: 100}, chain.PhaseSnapshot{})

	require.NoError(t, err)
	require.Equal(t, "thin", picked.ID)
}

// Test flow:
//  1. Publish two closed escrows that both reach h2, a thin one at once and a funded one three steps away.
//  2. Pick a request bound for h2.
//  3. Assert the funded escrow serves it.
//  4. Publish the thin escrow beside a closed escrow that lacks h2, and pick again.
//  5. Assert the thin escrow serves it and the waiter is bound to h2.
func TestAClosedThinEscrowReachesTheTargetOnlyWhenNoClosedFundedOneDoes(t *testing.T) {
	thin := candidate{id: "thin", weight: 10, activeUsers: 5, latestNonce: 1, balance: 300, tokenPrice: 1, slots: affinityHosts}
	funded := candidate{id: "funded", weight: 10, latestNonce: 2, slots: affinityHosts}
	lacking := candidate{id: "lacking", weight: 10, slots: []string{"h0", "h1", "h3"}}
	profile := RequestProfile{Model: modelA, Target: "h2", InputBytes: 100, OutputTokens: 100}

	both, escrows, _ := newScheduler(thin, funded)
	closeFloor(t, escrows, "thin")
	closeFloor(t, escrows, "funded")
	picked, _, err := pickBound(both, profile)
	require.NoError(t, err)
	require.Equal(t, "funded", picked.ID, "a closed thin escrow serves a bound request only when no closed funded one reaches its host")

	withLacking, escrows, _ := newScheduler(thin, lacking)
	closeFloor(t, escrows, "thin")
	closeFloor(t, escrows, "lacking")
	picked, queued, err := pickBound(withLacking, profile)
	require.NoError(t, err)
	require.Equal(t, "thin", picked.ID)
	require.Equal(t, "h2", queued.homedTo)
}

// Test flow:
//  1. Publish an open escrow lacking h2 beside a closed one that reaches it three steps away.
//  2. Pick a request bound for h2 under a burn cap the closed escrow's reach exceeds, then under one it fits.
//  3. Assert the open escrow serves both and each waiter records `not_in_group`.
func TestTheExceptionOfAnOpenPickLackingTheHostIgnoresAClosedEscrowsReach(t *testing.T) {
	for name, burns := range map[string]int64{"over the cap": 1, "within the cap": 8} {
		t.Run(name, func(t *testing.T) {
			scheduler, escrows, _ := newScheduler(
				candidate{id: "open", weight: 10, slots: []string{"h0", "h1", "h3"}},
				candidate{id: "closed", weight: 10, latestNonce: 2, slots: affinityHosts},
			)
			closeFloor(t, escrows, "closed")
			scheduler.affinityBurnBudget = func() int64 { return burns }

			picked, queued, err := pickBound(scheduler, RequestProfile{Model: modelA, Target: "h2"})

			require.NoError(t, err)
			require.Equal(t, "open", picked.ID)
			require.Equal(t, affinity.ExceptionNotInGroup, queued.exception)
		})
	}
}

// Test flow:
//  1. Publish one closed escrow that reaches h2 three steps away.
//  2. Pick a request bound for h2 under a burn cap of one.
//  3. Assert the closed escrow serves it and the waiter records `max_burns`.
func TestAPickOnAClosedEscrowRecordsItsOwnOverCapReach(t *testing.T) {
	scheduler, escrows, _ := newScheduler(candidate{id: "closed", weight: 10, latestNonce: 2, slots: affinityHosts})
	closeFloor(t, escrows, "closed")
	scheduler.affinityBurnBudget = func() int64 { return 1 }

	picked, queued, err := pickBound(scheduler, RequestProfile{Model: modelA, Target: "h2"})

	require.NoError(t, err)
	require.Equal(t, "closed", picked.ID)
	require.Equal(t, affinity.ExceptionMaxBurns, queued.exception)
}
