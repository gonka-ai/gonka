package shadow

import (
	"context"
	"errors"
	"io"
	"sync"
	"testing"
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
