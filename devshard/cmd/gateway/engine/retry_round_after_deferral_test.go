package engine

import (
	"context"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

type alternatingPoster struct {
	mu    sync.Mutex
	posts int
}

func (p *alternatingPoster) VoteDeadline(uint64, time.Time) time.Time { return time.Time{} }

func (p *alternatingPoster) Voteable(uint64) bool { return true }

func (p *alternatingPoster) SettleTimeout(context.Context, TimeoutStep) (TimeoutVote, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.posts++
	if p.posts%2 == 0 {
		return TimeoutVote{Deferred: true}, nil
	}
	return TimeoutVote{}, errVoteCause
}

func (p *alternatingPoster) postCount() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.posts
}

// Test flow:
//  1. Settle one unsettled attempt through a poster whose posts alternate between a refusal and a deferral, so every retry comes back deferred and every deferred post comes back refused.
//  2. Fire each timer as it is scheduled, up to three times the retry budget.
//  3. Assert the engine gave up on the vote within that many timers and paid it in the book, because a deferral does not reset the count of retry rounds already spent.
func TestADeferralDoesNotRestartTheRetryRounds(t *testing.T) {
	const timerBudget = 3 * (refusedVoteRetries + 1)
	var posts atomic.Int32
	poster := &clockedPoster{voteFn: func() (TimeoutVote, error) {
		if posts.Add(1)%2 == 0 {
			return TimeoutVote{Deferred: true}, nil
		}
		return TimeoutVote{}, fmt.Errorf("collect timeout votes: %w", errVoteCause)
	}}
	races, clock := startClocked(t, poster, "escrow-1")
	book := &recordingVoteBook{}
	races.deps.OwedVotes = book
	attempt := unsettledAttempt()

	races.settle(race(attempt), nil, races.admit())
	for position := range timerBudget {
		require.Eventually(t, func() bool {
			_, paid := book.snapshot()
			return len(paid) > 0 || len(clock.snapshot()) > position
		}, 2*time.Second, time.Millisecond, "timer %d was neither scheduled nor was the vote given up", position)
		if _, paid := book.snapshot(); len(paid) > 0 {
			break
		}
		delays := clock.snapshot()
		clock.advance(delays[len(delays)-1])
		clock.fire()
	}
	awaitPaid(t, book, []uint64{attempt.Nonce})
}
