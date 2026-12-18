package warmup

import (
	"context"
	"errors"
	"testing"
	"time"

	"devshard/cmd/gateway/engine"
	"devshard/cmd/gateway/registry"
	"devshard/user"
)

// spyOwedVotes is the owed-vote book as the warmup writes it.
type spyOwedVotes struct {
	owed []engine.OwedVote
	paid []uint64
}

func (s *spyOwedVotes) Owe(vote engine.OwedVote) { s.owed = append(s.owed, vote) }

func (s *spyOwedVotes) Paid(_ string, nonce uint64) { s.paid = append(s.paid, nonce) }

// Test flow:
//  1. Warm an escrow whose probe reads the book right after committing its nonce.
//  2. Assert the vote was already owed there with the probe's escrow, nonce and prompt, so a process that dies during the send keeps it.
func TestAProbeVoteIsOwedFromTheMomentItsNonceIsCommitted(t *testing.T) {
	book := &spyOwedVotes{}
	warmup, _, _ := newWarmupUnderTest(stubSession{}, nil)
	warmup.owed = book
	var owedAtCommit []engine.OwedVote
	warmup.probe = func(_ context.Context, _ registry.EscrowSession, _ user.InferenceParams, nonceCommitted func(uint64)) (uint64, bool, error) {
		nonceCommitted(7)
		owedAtCommit = append(owedAtCommit, book.owed...)
		return 7, true, nil
	}

	warmup.warm("escrow-1", "model-a")

	if len(owedAtCommit) != 1 {
		t.Fatalf("owed at commit = %d, want 1", len(owedAtCommit))
	}
	vote := owedAtCommit[0]
	params, isInference := vote.Params.(user.InferenceParams)
	if vote.EscrowID != "escrow-1" || vote.Nonce != 7 || !isInference || len(params.Prompt) == 0 {
		t.Errorf("owed vote = %+v, want escrow-1 nonce 7 with the probe's prompt", vote)
	}
}

// Test flow:
//  1. Refuse a probe and stop the gateway while its vote is waiting.
//  2. Assert the vote is still owed in the book, so the next process posts it.
func TestAProbeVoteCutByTheShutdownStaysOwedForTheNextProcess(t *testing.T) {
	stop := make(chan struct{})
	book := &spyOwedVotes{}
	poster := &contextPoster{onSettle: func(ctx context.Context) {
		close(stop)
		select {
		case <-ctx.Done():
		case <-time.After(stopWaitLimit):
		}
	}}
	warmup, _, _ := newWarmupUnderTest(stubSession{}, errors.New("host refused"))
	warmup.owed = book
	warmup.posters = func(string, any) (engine.TimeoutPoster, bool) { return poster, true }
	warmup.timeouts = &spyTimeouts{}
	warmup.stop = stop

	warmup.warm("escrow-1", "model-a")

	if len(book.owed) != 1 || len(book.paid) != 0 {
		t.Errorf("owed = %d, paid = %v, want 1 owed and none paid", len(book.owed), book.paid)
	}
}

// Test flow:
//  1. Serve a probe, then cancel the warmup while its catch-up is still running.
//  2. Assert the probe's vote is paid out of the book, so the next process does not replay a probe the host already served.
func TestAServedProbeIsPaidWhenShutdownCutsTheCatchUp(t *testing.T) {
	stop := make(chan struct{})
	book := &spyOwedVotes{}
	warmup, _, _ := newWarmupUnderTest(stubSession{}, nil)
	warmup.owed = book
	warmup.stop = stop
	warmup.probe = func(_ context.Context, _ registry.EscrowSession, _ user.InferenceParams, nonceCommitted func(uint64)) (uint64, bool, error) {
		nonceCommitted(7)
		return 7, true, nil
	}
	warmup.catchUp = func(ctx context.Context, _ registry.EscrowSession) error {
		close(stop)
		<-ctx.Done()
		return ctx.Err()
	}

	warmup.warm("escrow-1", "model-a")

	if len(book.paid) != 1 || book.paid[0] != 7 {
		t.Fatalf("paid = %v, want the served probe's nonce", book.paid)
	}
}

// Test flow:
//  1. Warm one escrow whose probe is served, and one whose probe is refused and then voted.
//  2. Assert each probe's vote was paid out of the book, so no later process replays it.
func TestAServedOrVotedProbeIsPaidOutOfTheBook(t *testing.T) {
	for _, testCase := range []struct {
		name     string
		probeErr error
	}{
		{name: "served"},
		{name: "refused and voted", probeErr: errors.New("host refused")},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			book := &spyOwedVotes{}
			warmup, _, _ := newWarmupUnderTest(stubSession{}, testCase.probeErr)
			warmup.owed = book
			warmup.posters = func(string, any) (engine.TimeoutPoster, bool) {
				return &contextPoster{onSettle: func(context.Context) {}}, true
			}
			warmup.timeouts = &spyTimeouts{}

			warmup.warm("escrow-1", "model-a")

			if len(book.paid) != 1 || book.paid[0] != 1 {
				t.Errorf("paid = %v, want [1]", book.paid)
			}
		})
	}
}
