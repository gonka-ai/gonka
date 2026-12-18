package warmup

import (
	"context"
	"errors"
	"testing"
)

// unopenedSession is a session whose floor never opens.
type unopenedSession struct{ stubSession }

func (unopenedSession) AwaitWarmupFloor(context.Context) error { return errors.New("floor not open") }

// Test flow:
//  1. Warm an escrow whose floor does not open.
//  2. Assert no probe was sent and nothing was recorded for it.
func TestAnEscrowWhoseFloorDoesNotOpenIsNotProbed(t *testing.T) {
	warmup, ledger, caughtUp := newWarmupUnderTest(unopenedSession{}, nil)

	warmup.warm("escrow-1", "model-a")

	if *caughtUp != 0 {
		t.Fatalf("catch-ups = %d, want 0 because no probe was sent", *caughtUp)
	}
	if len(ledger.opened) != 0 {
		t.Fatalf("ledger opened %d escrows, want 0", len(ledger.opened))
	}
}
