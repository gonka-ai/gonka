package api

import (
	"errors"
	"sync"
)

var (
	ErrResponseBufferFull  = errors.New("the gateway is holding as many buffered replies as it can")
	ErrRequestBodiesFull   = errors.New("the gateway is reading as many request bodies as it can")
	ErrCallerBodyShareFull = errors.New("this caller already has as many request bodies in flight as its share of the gateway's request-body budget holds")
	ErrNormalizationsFull  = errors.New("the gateway is normalizing as many requests as it can")
)

type BufferBudget struct {
	mu      sync.Mutex
	held    int64
	limit   int64
	callers map[string]int64
}

func NewBufferBudget(limit int64) *BufferBudget {
	if limit < 0 {
		limit = 0
	}
	return &BufferBudget{limit: limit}
}

func (b *BufferBudget) reserve(bytes int64) bool {
	if !b.accountsFor(bytes) {
		return true
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if !b.fitsLocked(bytes) {
		return false
	}
	b.held += bytes
	return true
}

func (b *BufferBudget) release(bytes int64) {
	if !b.accountsFor(bytes) {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	b.giveBackLocked(bytes)
}

func (b *BufferBudget) fitsLocked(bytes int64) bool {
	return b.limit <= 0 || b.held+bytes <= b.limit
}

func (b *BufferBudget) giveBackLocked(bytes int64) {
	b.held = max(b.held-bytes, 0)
}

type callerShare struct {
	budget   *BufferBudget
	caller   string
	limit    int64
	reserved int64
	admin    bool
	held     int64
}

func (b *BufferBudget) forCaller(caller string, limit int64) *callerShare {
	return &callerShare{budget: b, caller: caller, limit: limit}
}

// withReserve keeps the last reserved bytes of the budget for a request that is its caller's only body in flight, so callers already holding bodies cannot starve an idle caller.
func (s *callerShare) withReserve(reserved int64) *callerShare {
	s.reserved = reserved
	return s
}

// asAdmin lets the admin key's bodies past a full budget, so no set of callers can lock the operator out; its bytes are still charged, so other callers see them.
func (s *callerShare) asAdmin(admin bool) *callerShare {
	s.admin = admin
	return s
}

func (s *callerShare) reserve(bytes int64) error {
	if s == nil || !s.budget.accountsFor(bytes) {
		return nil
	}
	b := s.budget
	b.mu.Lock()
	defer b.mu.Unlock()
	if s.overShareLocked(bytes) {
		return ErrCallerBodyShareFull
	}
	if !s.admin && !b.fitsLocked(bytes+s.withheldLocked()) {
		return ErrRequestBodiesFull
	}
	if b.callers == nil {
		b.callers = make(map[string]int64)
	}
	b.held += bytes
	b.callers[s.caller] += bytes
	s.held += bytes
	return nil
}

// withheldLocked never leaves less than one share for callers already holding a body.
func (s *callerShare) withheldLocked() int64 {
	b := s.budget
	if b.callers[s.caller] == s.held {
		return 0
	}
	return min(s.reserved, max(b.limit-s.limit, 0))
}

func (s *callerShare) overShareLocked(bytes int64) bool {
	b := s.budget
	if s.limit <= 0 || (b.limit > 0 && s.limit >= b.limit) {
		return false
	}
	return b.callers[s.caller]+bytes > s.limit
}

func (s *callerShare) release(bytes int64) {
	if s == nil || !s.budget.accountsFor(bytes) {
		return
	}
	b := s.budget
	b.mu.Lock()
	defer b.mu.Unlock()
	b.giveBackLocked(bytes)
	s.held = max(s.held-bytes, 0)
	if remaining := b.callers[s.caller] - bytes; remaining > 0 {
		b.callers[s.caller] = remaining
	} else {
		delete(b.callers, s.caller)
	}
}

// accountsFor reports a non-nil budget and a positive amount to reserve or release.
func (b *BufferBudget) accountsFor(bytes int64) bool {
	return b != nil && bytes > 0
}

func (b *BufferBudget) Held() int64 {
	if b == nil {
		return 0
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.held
}

func (b *BufferBudget) Retune(limit int64) {
	if b == nil {
		return
	}
	if limit < 0 {
		limit = 0
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	b.limit = limit
}
