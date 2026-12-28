package store

import (
	"context"
	"maps"
	"slices"
	"sync"
	"sync/atomic"
	"time"
)

type owedVoteKey struct {
	escrowID string
	nonce    uint64
}

// OwedVotes writes from one goroutine and sheds a save rather than block: a race owes its votes on the response path.
type OwedVotes struct {
	rows  OwedVoteRows
	saves chan OwedVote
	done  chan struct{}

	filesMayHoldPaidPrompts bool

	mu     sync.Mutex
	closed bool
	paid   map[owedVoteKey]struct{}

	dropped     atomic.Int64
	failed      atomic.Int64
	pruneFailed atomic.Int64
}

func newOwedVotes(rows OwedVoteRows) *OwedVotes {
	return &OwedVotes{
		rows:                    rows,
		saves:                   make(chan OwedVote, owedVoteQueueDepth),
		done:                    make(chan struct{}),
		filesMayHoldPaidPrompts: true,
		paid:                    map[owedVoteKey]struct{}{},
	}
}

// Owe queues the vote's row; a prompt over the bound, a full queue or a closed writer leaves the vote in memory only.
func (o *OwedVotes) Owe(vote OwedVote) {
	if len(vote.Prompt) > maxOwedVotePromptBytes {
		return
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.closed {
		o.dropped.Add(1)
		return
	}
	select {
	case o.saves <- vote:
	default:
		o.dropped.Add(1)
	}
}

// Paid marks a vote's row for the next prune. After the drain the row stays, and the next boot replays and drops it.
func (o *OwedVotes) Paid(escrowID string, nonce uint64) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.closed {
		o.dropped.Add(1)
		return
	}
	o.paid[owedVoteKey{escrowID: escrowID, nonce: nonce}] = struct{}{}
}

// Stats returns the counters of what the writer has shed or lost so far.
func (o *OwedVotes) Stats() OwedVoteStats {
	return OwedVoteStats{Dropped: o.dropped.Load(), Failed: o.failed.Load(), PruneFailed: o.pruneFailed.Load()}
}

// Load returns every vote a previous process owed and did not post, ordered by (escrow_id, nonce).
func (o *OwedVotes) Load(ctx context.Context) ([]OwedVote, error) {
	return o.rows.LoadOwedVotes(ctx)
}

func (o *OwedVotes) drain() {
	o.mu.Lock()
	alreadyClosed := o.closed
	o.closed = true
	o.mu.Unlock()
	if alreadyClosed {
		return
	}
	close(o.saves)
	<-o.done
}

func (o *OwedVotes) isClosed() bool {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.closed
}

func (o *OwedVotes) run() {
	defer close(o.done)
	pruneTicks := time.NewTicker(owedVotePruneInterval)
	defer pruneTicks.Stop()
	for {
		select {
		case vote, open := <-o.saves:
			if !open {
				o.prune()
				return
			}
			o.save(vote)
		case <-pruneTicks.C:
			o.prune()
		}
	}
}

func (o *OwedVotes) save(vote OwedVote) {
	if err := o.rows.SaveOwedVote(context.Background(), vote); err != nil {
		o.failed.Add(1)
	}
}

func (o *OwedVotes) prune() {
	paid := o.paidVotes()
	for range len(o.saves) {
		o.save(<-o.saves)
	}
	for _, vote := range paid {
		if err := o.rows.DeleteOwedVote(context.Background(), vote.escrowID, vote.nonce); err != nil {
			o.pruneFailed.Add(1)
			break
		}
		o.filesMayHoldPaidPrompts = true
		o.forget(vote)
	}
	if !o.filesMayHoldPaidPrompts {
		return
	}
	if err := o.rows.EraseDeletedOwedVotes(context.Background()); err != nil {
		o.pruneFailed.Add(1)
		return
	}
	o.filesMayHoldPaidPrompts = false
}

func (o *OwedVotes) paidVotes() []owedVoteKey {
	o.mu.Lock()
	defer o.mu.Unlock()
	return slices.Collect(maps.Keys(o.paid))
}

func (o *OwedVotes) forget(vote owedVoteKey) {
	o.mu.Lock()
	defer o.mu.Unlock()
	delete(o.paid, vote)
}
