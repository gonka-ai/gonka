package engine

import (
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

type recordingVoteBook struct {
	mu   sync.Mutex
	owed []uint64
	paid []uint64
}

func (b *recordingVoteBook) Owe(vote OwedVote) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.owed = append(b.owed, vote.Nonce)
}

func (b *recordingVoteBook) Paid(_ string, nonce uint64) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.paid = append(b.paid, nonce)
}

func (b *recordingVoteBook) snapshot() (owed, paid []uint64) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return slices.Clone(b.owed), slices.Clone(b.paid)
}

type heldEscrows struct {
	mu       sync.Mutex
	open     map[string]bool
	holds    int
	releases int
}

func (h *heldEscrows) Target(escrowID string) (DispatchTarget, func(), bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if !h.open[escrowID] {
		return nil, nil, false
	}
	h.holds++
	return nil, func() {
		h.mu.Lock()
		defer h.mu.Unlock()
		h.releases++
	}, true
}

func (h *heldEscrows) counts() (holds, releases int) {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.holds, h.releases
}

func bookedEngine(t *testing.T, poster TimeoutPoster, targets escrowTargets) (*Engine, *queueHarness, *recordingVoteBook) {
	t.Helper()
	deps := completeEngineDeps(t)
	deps.Timeouts = func(string, any) (TimeoutPoster, bool) { return poster, poster != nil }
	book := &recordingVoteBook{}
	deps.OwedVotes = book
	if targets != nil {
		deps.Targets = targets
	}
	races, err := NewEngine(deps)
	require.NoError(t, err)
	harness := newQueueHarness()
	races.settles = harness.queue
	return races, harness, book
}

func awaitPaid(t *testing.T, book *recordingVoteBook, want []uint64) {
	t.Helper()
	require.Eventually(t, func() bool {
		_, paid := book.snapshot()
		return slices.Equal(paid, want)
	}, 2*time.Second, time.Millisecond, "the book's paid nonces must become %v", want)
}

// Test flow:
//  1. Settle a refused attempt whose Run waits, and assert the book owes its nonce before the vote lands.
//  2. Let the vote land and assert the book was paid that nonce.
func TestAPostedRefusalVoteIsPaidInTheBook(t *testing.T) {
	poster := &clockedPoster{gate: make(chan struct{})}
	races, _ := startClocked(t, poster, "escrow-1")
	t.Cleanup(func() {
		select {
		case <-poster.gate:
		default:
			close(poster.gate)
		}
	})
	book := &recordingVoteBook{}
	races.deps.OwedVotes = book
	attempt := unsettledAttempt()

	races.settle(race(attempt), nil, races.admit())
	awaitPosts(t, &poster.failingPoster, 0)
	owed, paid := book.snapshot()
	require.Equal(t, []uint64{attempt.Nonce}, owed, "the refusal is owed in the book when the race ends")
	require.Empty(t, paid)

	close(poster.gate)
	awaitPosts(t, &poster.failingPoster, 1)
	awaitPaid(t, book, []uint64{attempt.Nonce})
}

// Test flow:
//  1. Settle a refused attempt through a poster that always fails, and wait for its retry to be armed.
//  2. Stop the engine, which posts the waiting retry at once and arms no more.
//  3. Assert the book was never paid the nonce: a vote still owed at a stop stays in the book for the next boot.
func TestAVoteStillOwedAtStopStaysInTheBook(t *testing.T) {
	poster := &clockedPoster{failingPoster: failingPoster{failures: alwaysFailing(10)}}
	races, clock := startClocked(t, poster, "escrow-1")
	book := &recordingVoteBook{}
	races.deps.OwedVotes = book

	races.settle(race(unsettledAttempt()), nil, races.admit())
	awaitPosts(t, &poster.failingPoster, 1)
	awaitDelay(t, clock, 1)
	races.Stop()

	require.Equal(t, 2, poster.postCount(), "the waiting retry is posted once at Stop")
	_, paid := book.snapshot()
	require.Empty(t, paid, "a vote still owed at Stop is not paid")
}

// Test flow:
//  1. Settle a refused attempt through a poster that always fails and let the schedule run the first post and four retries.
//  2. Assert the book was paid the nonce after the last round: a vote the engine gave up on is not replayed.
func TestAVoteGivenUpOnIsPaidInTheBook(t *testing.T) {
	poster := &clockedPoster{failingPoster: failingPoster{failures: alwaysFailing(10)}}
	races, clock := startClocked(t, poster, "escrow-1")
	book := &recordingVoteBook{}
	races.deps.OwedVotes = book
	attempt := unsettledAttempt()

	races.settle(race(attempt), nil, races.admit())
	for round := range refusedVoteRetries {
		awaitPosts(t, &poster.failingPoster, round+1)
		delays := awaitDelay(t, clock, round+1)
		clock.advance(delays[round])
		clock.fire()
	}
	awaitPosts(t, &poster.failingPoster, refusedVoteRetries+1)
	awaitPaid(t, book, []uint64{attempt.Nonce})
}

// Test flow:
//  1. Replay two owed votes, one on an open escrow and one on an escrow that is not open. The open vote's Run waits.
//  2. Assert the vote on the closed escrow was paid at once and only the open escrow is held.
//  3. Let the replayed vote post and assert it was paid and its escrow hold released.
func TestAReplayedVoteHoldsItsEscrowUntilPosted(t *testing.T) {
	poster := &clockedPoster{gate: make(chan struct{})}
	targets := &heldEscrows{open: map[string]bool{"open-escrow": true}}
	races, _ := startClocked(t, poster, "open-escrow")
	t.Cleanup(func() {
		select {
		case <-poster.gate:
		default:
			close(poster.gate)
		}
	})
	book := &recordingVoteBook{}
	races.deps.OwedVotes = book
	races.deps.Targets = targets

	races.ReplayOwedVotes([]OwedVote{
		{EscrowID: "open-escrow", Nonce: 4, StartedAt: testEpoch},
		{EscrowID: "closed-escrow", Nonce: 9, StartedAt: testEpoch},
	})
	_, paid := book.snapshot()
	require.Equal(t, []uint64{9}, paid, "a vote whose escrow is not open is dropped from the book")
	holds, releases := targets.counts()
	require.Equal(t, 1, holds)
	require.Zero(t, releases, "the open escrow stays held until its vote posts")

	close(poster.gate)
	awaitPosts(t, &poster.failingPoster, 1)
	awaitPaid(t, book, []uint64{9, 4})
	require.Eventually(t, func() bool { _, released := targets.counts(); return released == 1 }, 2*time.Second, time.Millisecond, "the escrow hold must be released after the replayed vote posts")
}
