package warmup

import (
	"context"
	"testing"
	"time"

	"devshard/cmd/gateway/registry"
	"devshard/user"
)

func warmupWithAProbeInFlight() (*Prober, *spyLedger, *spyOwedVotes, <-chan struct{}) {
	warmup, ledger, _ := newWarmupUnderTest(stubSession{}, nil)
	book := &spyOwedVotes{}
	warmup.owed = book
	warmup.timeouts = &spyTimeouts{}
	sent := make(chan struct{})
	warmup.probe = func(ctx context.Context, _ registry.EscrowSession, _ user.InferenceParams, nonceCommitted func(uint64)) (uint64, bool, error) {
		nonceCommitted(7)
		close(sent)
		select {
		case <-ctx.Done():
		case <-time.After(stopWaitLimit):
		}
		return 7, false, context.Canceled
	}
	return warmup, ledger, book, sent
}

// Test flow:
//  1. Publish one escrow whose probe is still being sent.
//  2. Stop the warmup.
//  3. Assert the probe was recorded by the time Stop returned, and its vote is still owed in the book.
func TestStoppingTheWarmupWaitsForTheProbeInFlightToBeRecorded(t *testing.T) {
	warmup, ledger, book, sent := warmupWithAProbeInFlight()
	warmup.EscrowPublished("escrow-1", "model-a")
	<-sent

	warmup.Stop()

	if len(ledger.probes) != 1 {
		t.Fatalf("Stop() left %d probes recorded, want 1", len(ledger.probes))
	}
	if len(book.owed) != 1 || len(book.paid) != 0 {
		t.Errorf("owed = %d, paid = %v, want 1 owed and none paid", len(book.owed), book.paid)
	}
}

// Test flow:
//  1. Stop the warmup, then publish an escrow.
//  2. Assert no probe was sent.
func TestAStoppedWarmupProbesNoFurtherPublication(t *testing.T) {
	warmup, _, _, sent := warmupWithAProbeInFlight()
	warmup.Stop()

	warmup.EscrowPublished("escrow-1", "model-a")

	select {
	case <-sent:
		t.Fatal("a stopped warmup sent a probe")
	case <-time.After(100 * time.Millisecond):
	}
}
