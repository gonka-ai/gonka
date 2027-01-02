package host

import (
	"context"
	"sync"
	"sync/atomic"
)

const coldCatchUpAttempts = 2

const coldWalkLongNonces = 256

// See docs/host-timeout-verification.md, "Cold walks".
type ColdWalks struct {
	mu    sync.Mutex
	execs map[string]*coldWalkExec
}

type coldWalkExec struct {
	running  bool
	done     chan struct{}
	sent     uint64
	attempts int
	tip      uint64
	bound    bool
	reached  bool
}

type walkHead struct {
	cold       bool
	matchedTip uint64
	long       bool
}

type coldJoin int

const (
	coldPass coldJoin = iota
	coldLead
	coldRetry
	coldPayloadOnly
)

type coldWalkCtx struct {
	gate *ColdWalks
	key  string
}

type coldWalkKey struct{}

type coldWalkLead struct {
	gate     *ColdWalks
	key      string
	request  context.Context
	once     sync.Once
	released atomic.Bool
}

type coldLeadKey struct{}

var testBeforeColdWait func()

func WithColdWalk(ctx context.Context, g *ColdWalks, executor string) context.Context {
	if g == nil {
		return ctx
	}
	return context.WithValue(ctx, coldWalkKey{}, &coldWalkCtx{gate: g, key: executor})
}

func coldWalkFrom(ctx context.Context) *coldWalkCtx {
	c, _ := ctx.Value(coldWalkKey{}).(*coldWalkCtx)
	return c
}

func coldLeadFrom(ctx context.Context) *coldWalkLead {
	l, _ := ctx.Value(coldLeadKey{}).(*coldWalkLead)
	if l == nil || l.released.Load() {
		return nil
	}
	return l
}

func NewColdWalks() *ColdWalks {
	return &ColdWalks{execs: make(map[string]*coldWalkExec)}
}

func (g *ColdWalks) exec(key string) *coldWalkExec {
	st := g.execs[key]
	if st == nil {
		st = &coldWalkExec{}
		g.execs[key] = st
	}
	return st
}

func (g *ColdWalks) Join(ctx context.Context, key string, h walkHead, latest uint64) (join coldJoin, resume uint64, err error) {
	g.mu.Lock()
	st := g.exec(key)
	progress := h.matchedTip > st.tip
	if progress {
		st.tip = h.matchedTip
		st.sent = 0
		st.attempts = 0
		if st.running {
			st.bound = true
		}
	}
	if !h.cold && !h.long {
		g.mu.Unlock()
		return coldPass, 0, nil
	}
	if !progress && (st.sent > latest || st.attempts >= coldCatchUpAttempts) {
		g.mu.Unlock()
		return coldPayloadOnly, 0, nil
	}
	if st.running {
		done := st.done
		g.mu.Unlock()
		if testBeforeColdWait != nil {
			testBeforeColdWait()
		}
		select {
		case <-done:
			return coldRetry, 0, nil
		case <-ctx.Done():
			return coldPass, 0, ctx.Err()
		}
	}
	st.running = true
	st.done = make(chan struct{})
	st.bound = progress
	st.reached = false
	resume = st.sent
	g.mu.Unlock()
	return coldLead, resume, nil
}

func (g *ColdWalks) Note(key string, cursor uint64) {
	g.mu.Lock()
	st := g.exec(key)
	if cursor > st.sent {
		st.sent = cursor
	}
	g.mu.Unlock()
}

func (g *ColdWalks) Bind(key string, nonce uint64) {
	g.mu.Lock()
	st := g.exec(key)
	if nonce > st.tip {
		st.tip = nonce
		st.bound = true
	}
	g.mu.Unlock()
}

// See docs/host-timeout-verification.md, "Cold walks".
func (g *ColdWalks) Finish(key string, requestCanceled bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	st := g.exec(key)
	if !st.running {
		return
	}
	switch {
	case st.bound:
		st.sent = 0
		st.attempts = 0
	case !requestCanceled && st.reached:
		st.attempts++
	}
	st.bound = false
	st.reached = false
	st.running = false
	close(st.done)
	st.done = nil
}

func (g *ColdWalks) pageAnswered(key string) {
	g.mu.Lock()
	st := g.exec(key)
	if st.running {
		st.reached = true
	}
	g.mu.Unlock()
}

func (l *coldWalkLead) release() {
	l.once.Do(func() {
		l.released.Store(true)
		l.gate.Finish(l.key, l.request.Err() != nil)
	})
}

func releaseColdWalk(ctx context.Context) {
	if l := coldLeadFrom(ctx); l != nil {
		l.release()
	}
}

func noteColdCursor(ctx context.Context, cursor uint64) {
	if l := coldLeadFrom(ctx); l != nil && cursor > 0 {
		l.gate.Note(l.key, cursor)
	}
}

func noteColdPageAnswered(ctx context.Context) {
	if l := coldLeadFrom(ctx); l != nil {
		l.gate.pageAnswered(l.key)
	}
}

func noteColdBound(ctx context.Context, nonce uint64) {
	if l := coldLeadFrom(ctx); l != nil && nonce > 0 {
		l.gate.Bind(l.key, nonce)
	}
}
