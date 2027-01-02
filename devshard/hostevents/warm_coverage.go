package hostevents

import (
	"bytes"
	"sync"

	"devshard/bridge"
)

// OfferDAPI checks the shape of the page synchronously but verifies commits
// asynchronously. Keep only the grant changes and closing hashes while waiting.
// A missing header must not allow an unbounded queue or a gap in coverage.
const maxPendingWarmEvents = 32768

type warmCoverageEvent struct {
	event bridge.WarmKeyFeedEvent
	hash  [32]byte
}

type warmCoverageQueue struct {
	mu         sync.Mutex
	generation uint64
	pending    []warmCoverageEvent
}

func (p *Poller) disconnectWarmCoverage() {
	if p.Warm == nil || !p.TrustWarmFeed {
		return
	}
	q := &p.warmCoverage
	q.mu.Lock()
	defer q.mu.Unlock()
	p.dropWarmCoverageLocked()
}

func (p *Poller) dropWarmCoverageLocked() {
	p.warmCoverage.pending = nil
	p.Warm.DisconnectWarmKeyFeed()
}

func (p *Poller) resetWarmCoverage() {
	q := &p.warmCoverage
	q.mu.Lock()
	defer q.mu.Unlock()
	q.pending = nil
	p.Warm.Reset()
}

func (p *Poller) queueWarmCoverage(generation uint64, after int64, page []warmCoverageEvent) {
	q := &p.warmCoverage
	q.mu.Lock()
	defer q.mu.Unlock()
	// A rejection callback may race the return from OfferDAPI. Serialize this
	// check and publication with the callback's invalidation, never with the RPC.
	if p.blocksSuppressed() {
		return
	}
	if len(q.pending)+len(page) > maxPendingWarmEvents {
		p.dropWarmCoverageLocked()
		return
	}
	q.generation = generation
	if len(q.pending) == 0 {
		q.pending = page
	} else {
		q.pending = append(q.pending, page...)
	}
	p.flushWarmCoverageLocked(after)
}

// Source.Watch calls this after storing a header, outside the header map lock.
func (p *Poller) flushWarmCoverage() {
	q := &p.warmCoverage
	q.mu.Lock()
	defer q.mu.Unlock()
	if len(q.pending) > 0 && !p.blocksSuppressed() {
		p.flushWarmCoverageLocked(0)
	}
}

func (p *Poller) flushWarmCoverageLocked(after int64) {
	q := &p.warmCoverage
	var ready []bridge.WarmKeyFeedEvent
	for _, item := range q.pending {
		if item.event.Entry == nil && !p.BlocksVerified && p.Verify != nil {
			height := uint64(item.event.Height)
			if p.Source == nil || height < p.Source.Floor() {
				// A pruned marker can no longer be verified from this feed.
				p.dropWarmCoverageLocked()
				return
			}
			header, ok := p.Source.StoredAt(height)
			if !ok || !header.Verified {
				break
			}
			if !bytes.Equal(header.Hash, item.hash[:]) {
				p.dropWarmCoverageLocked()
				return
			}
		}
		ready = append(ready, item.event)
	}
	// Preserve the initial after_height boundary even when the first marker is
	// still pending. The bridge keeps changes tentative until their marker arrives.
	if len(ready) > 0 || after > 0 {
		p.Warm.ApplyWarmKeyFeedPage(q.generation, after, ready)
		clear(q.pending[:len(ready)])
		q.pending = q.pending[len(ready):]
		if len(q.pending) == 0 {
			q.pending = nil
		}
	}
}
