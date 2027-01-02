package shadow

import (
	"context"
	"errors"
	"io"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"devshard/cmd/gateway/engine"
	"devshard/cmd/gateway/internal/leakcheck"
	"devshard/cmd/gateway/registry"
	"devshard/host"
	"devshard/user"
)

// spyOwedVotes is the owed-vote book as the runner writes it.
type spyOwedVotes struct {
	mu   sync.Mutex
	owed []engine.OwedVote
	paid []uint64
}

func (s *spyOwedVotes) Owe(vote engine.OwedVote) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.owed = append(s.owed, vote)
}

func (s *spyOwedVotes) Paid(_ string, nonce uint64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.paid = append(s.paid, nonce)
}

func (s *spyOwedVotes) counts() (int, int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.owed), len(s.paid)
}

func fixtureWithBook(t *testing.T, send sendFunc) (*probeFixture, *spyOwedVotes) {
	t.Helper()
	fixture := newFixture(t, send)
	book := &spyOwedVotes{}
	fixture.runner.binding.Owed = book
	return fixture, book
}

func sendUntilCancelled(sent chan<- struct{}) sendFunc {
	return func(ctx context.Context, _ registry.EscrowSession, _ *user.PreparedInference, _ io.Writer, _ func()) (*host.HostResponse, error) {
		close(sent)
		select {
		case <-ctx.Done():
		case <-time.After(awaitBudget):
		}
		return nil, context.Canceled
	}
}

// Test flow:
//  1. Probe a committed nonce whose send is still running.
//  2. Stop the runner.
//  3. Assert the probe was recorded by the time Stop returned, and its vote is owed in the book with the probe's prompt.
func TestStoppingTheRunnerWaitsForTheProbeInFlightAndKeepsItsVote(t *testing.T) {
	defer leakcheck.VerifyNoneStarted(t)()
	sent := make(chan struct{})
	fixture, book := fixtureWithBook(t, sendUntilCancelled(sent))
	fixture.runner.Probe(fixture.request())
	<-sent

	fixture.runner.Stop()

	if len(fixture.probes.attempts) != 1 {
		t.Fatalf("Stop() left %d probes recorded, want 1", len(fixture.probes.attempts))
	}
	if owed, paid := book.counts(); owed != 1 || paid != 0 {
		t.Fatalf("owed = %d, paid = %d, want 1 and 0", owed, paid)
	}
	params, isInference := book.owed[0].Params.(user.InferenceParams)
	if book.owed[0].EscrowID != probeEscrow || !isInference || len(params.Prompt) == 0 {
		t.Errorf("owed vote = %+v, want %s with the probe's prompt", book.owed[0], probeEscrow)
	}
}

// Test flow:
//  1. Stop the runner, then offer it a probe.
//  2. Assert it refuses the probe and leaves the escrow hold with the caller.
func TestAStoppedRunnerRefusesAProbe(t *testing.T) {
	fixture, _ := fixtureWithBook(t, servedAnswer())
	fixture.runner.Stop()

	if fixture.runner.Probe(fixture.request()) {
		t.Fatal("Probe = true on a stopped runner, want false")
	}
	if fixture.held.Load() != 0 {
		t.Errorf("assignment holds released = %d, want the caller to keep it", fixture.held.Load())
	}
}

// Test flow:
//  1. Probe a nonce that is served, and on a second runner one that is refused and voted.
//  2. Assert the served probe never entered the book and the voted one was owed and then paid.
func TestOnlyAFailedProbeEntersTheBookAndItsPostedVoteIsPaid(t *testing.T) {
	for _, testCase := range []struct {
		name  string
		send  sendFunc
		wants int
	}{
		{name: "served", send: servedAnswer(), wants: 0},
		{name: "refused and voted", wants: 1, send: func(context.Context, registry.EscrowSession, *user.PreparedInference, io.Writer, func()) (*host.HostResponse, error) {
			return nil, errors.New("connection refused")
		}},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			fixture, book := fixtureWithBook(t, testCase.send)

			fixture.runner.Probe(fixture.request())
			fixture.await(t)

			if owed, paid := book.counts(); owed != testCase.wants || paid != testCase.wants {
				t.Errorf("owed = %d, paid = %d, want %d and %d", owed, paid, testCase.wants, testCase.wants)
			}
		})
	}
}

type finishGate struct {
	*spyTimeouts
	open <-chan struct{}
}

func (g finishGate) RecordTimeout(event engine.TimeoutEvent) {
	g.spyTimeouts.RecordTimeout(event)
	if event.Action != engine.TimeoutActionStarted {
		<-g.open
	}
}

type bookReadingPoster struct {
	*farPoster
	book        *spyOwedVotes
	paidAtRound atomic.Int64
}

func (p *bookReadingPoster) SettleTimeout(ctx context.Context, step engine.TimeoutStep) (engine.TimeoutVote, error) {
	_, paid := p.book.counts()
	p.paidAtRound.Store(int64(paid))
	return p.farPoster.SettleTimeout(ctx, step)
}

// Test flow:
//  1. In a time bubble, fail a probe whose vote is due in an hour, and assert the book shows it owed and unpaid.
//  2. Stop the runner while the recording of the vote's outcome is blocked, and assert Stop has not returned.
//  3. Unblock it, and assert the vote ended on the context error with no round, its hold was released and it is still unpaid.
func TestStopWaitsForAQueuedVoteAndLeavesItUnpaid(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		fixture := newBacklogFixture(t, failingSend, nil, 0)
		book := &spyOwedVotes{}
		open := make(chan struct{})
		fixture.runner.binding.Owed = book
		fixture.runner.binding.Voter.Timeouts = finishGate{spyTimeouts: fixture.timeouts, open: open}
		fixture.probeFailures(t, clientBody, 1)
		if owed, paid := book.counts(); owed != 1 || paid != 0 {
			t.Errorf("owed = %d, paid = %d while the vote is queued, want 1 and 0", owed, paid)
		}
		stopped := make(chan struct{})

		go func() {
			fixture.runner.Stop()
			close(stopped)
		}()
		synctest.Wait()

		select {
		case <-stopped:
			t.Error("Stop returned while the queued vote was still finishing")
		default:
		}
		close(open)
		<-stopped
		last := fixture.timeouts.events[len(fixture.timeouts.events)-1]
		if last.Action != engine.TimeoutActionFailed || last.Reason != engine.TimeoutReasonCollectionError || fixture.poster.rounds.Load() != 0 {
			t.Errorf("vote ended %s/%s after %d rounds, want the context error and no round", last.Action, last.Reason, fixture.poster.rounds.Load())
		}
		if _, paid := book.counts(); paid != 0 || fixture.escrows.settled.Load() != 1 {
			t.Errorf("paid = %d, vote holds released = %d after Stop, want 0 and 1", paid, fixture.escrows.settled.Load())
		}
	})
}

// Test flow:
//  1. In a time bubble, fail a probe whose vote is due in an hour, with a poster that reads the book during its round.
//  2. Let the deadline pass.
//  3. Assert one round was posted, the vote was unpaid during it and was paid exactly once.
func TestAQueuedVoteIsPaidOnceAndOnlyAfterItsRound(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		book := &spyOwedVotes{}
		poster := &bookReadingPoster{farPoster: newFarPoster(backlogFarWait), book: book}
		posters := func(string, any) (engine.TimeoutPoster, bool) { return poster, true }
		fixture := newBacklogFixture(t, failingSend, posters, 0)
		fixture.runner.binding.Owed = book
		fixture.probeFailures(t, clientBody, 1)

		time.Sleep(backlogFarWait)
		synctest.Wait()

		if _, paid := book.counts(); poster.rounds.Load() != 1 || poster.paidAtRound.Load() != 0 || paid != 1 {
			t.Errorf("rounds = %d, paid during the round = %d, paid = %d, want 1, 0 and 1", poster.rounds.Load(), poster.paidAtRound.Load(), paid)
		}
	})
}
