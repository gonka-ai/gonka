package user

import (
	"context"
	"sync"
	"time"
)

const (
	catchUpRefusalFirstBackoff = time.Second
	catchUpRefusalMaxBackoff   = 30 * time.Second
)

// See devshard/docs/user-catch-up-and-recovery.md, "Unreachable hosts and refusals".
type catchUpRefusal struct {
	mu      sync.Mutex
	refused error
	retryAt time.Time
	backoff time.Duration
}

func (r *catchUpRefusal) standing(now time.Time) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.refused == nil || !now.Before(r.retryAt) {
		return nil
	}
	return r.refused
}

func (r *catchUpRefusal) record(ctx context.Context, err error, now time.Time) {
	if ctx.Err() != nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if err == nil {
		r.refused, r.retryAt, r.backoff = nil, time.Time{}, 0
		return
	}
	r.backoff = min(max(2*r.backoff, catchUpRefusalFirstBackoff), catchUpRefusalMaxBackoff)
	r.refused, r.retryAt = err, now.Add(r.backoff)
}

func (s *Session) hostCatchUpRefusal(hostIdx int) *catchUpRefusal {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.catchUpRefusals == nil {
		s.catchUpRefusals = make(map[int]*catchUpRefusal)
	}
	refusal, ok := s.catchUpRefusals[hostIdx]
	if !ok {
		refusal = &catchUpRefusal{}
		s.catchUpRefusals[hostIdx] = refusal
	}
	return refusal
}
