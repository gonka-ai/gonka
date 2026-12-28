package scheduler

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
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
