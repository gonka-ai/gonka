package shadow

import "sync"

// Backlog is satisfied by the adapter that writes the owed-vote count and the refusals at the cap to the shadow metrics.
type Backlog interface {
	ShadowVotesOwed(model string, owed int64)
	ShadowVoteBacklogRefused(model string)
}

type owedCounter struct {
	mu   sync.Mutex
	owed map[string]int64
}

func (c *owedCounter) add(model string, change int64, publish func(model string, owed int64)) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.owed == nil {
		c.owed = make(map[string]int64)
	}
	c.owed[model] += change
	publish(model, c.owed[model])
}

func (c *owedCounter) count(model string) int64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.owed[model]
}

func (r *Runner) takeOwed(model string) {
	r.owedVotes.add(model, 1, r.publishOwed)
}

func (r *Runner) releaseOwed(model string) {
	r.owedVotes.add(model, -1, r.publishOwed)
}

func (r *Runner) publishOwed(model string, owed int64) {
	if r.binding.Backlog != nil {
		r.binding.Backlog.ShadowVotesOwed(model, owed)
	}
}

func (r *Runner) atBacklogCap(model string) bool {
	if r.binding.MaxOwedVotes == nil {
		return false
	}
	limit := r.binding.MaxOwedVotes(model)
	if limit <= 0 || r.owedVotes.count(model) < limit {
		return false
	}
	if r.binding.Backlog != nil {
		r.binding.Backlog.ShadowVoteBacklogRefused(model)
	}
	return true
}
