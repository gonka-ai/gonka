// Package timeouts posts the gateway's timeout votes from one process-wide schedule. See docs/gateway-timeouts.md.
package timeouts

import (
	"context"
	"sync"
	"time"

	"devshard/types"
)

// Kind is the timeout a registered action votes.
type Kind = types.TimeoutReason

// Outcome is what a Run asks the schedule to do with its action.
type Outcome uint8

const (
	Done Outcome = iota
	Retry
	Wait
)

// Result is one Run's answer. Applied counts the vote for Flush.
type Result struct {
	Outcome Outcome
	Applied bool
	RetryAt time.Time
}

// Action is one nonce's timeout vote, run once its mark and NotBefore have passed.
type Action struct {
	EscrowID    string
	Nonce       uint64
	Kind        Kind
	MarkMs      int64
	NotBefore   time.Time
	Run         func(ctx context.Context) Result
	HoldRetries bool
	Tried       func()
	Settled     func()
}

// Lane is the escrow callbacks the schedule uses to push the floor and hold the escrow.
type Lane struct {
	Drive func(ctx context.Context)
	Hold  func() (release func(), ok bool)
}

// Config is the schedule's clock, posting limit, and floor-push timing.
type Config struct {
	Limit      func() int
	DriveEvery time.Duration
	DriveSlack time.Duration
	Now        func() time.Time
	After      func(time.Duration, func()) *time.Timer
}

// RetryFloor is the DriveEvery a zero Config gets.
const RetryFloor = 5 * time.Second

type flushingKey struct{}

// Flushing reports that Run was called by Flush, whose caller already holds the finalize lock.
func Flushing(ctx context.Context) bool {
	flushing, _ := ctx.Value(flushingKey{}).(bool)
	return flushing
}

type place uint8

const (
	placeNone place = iota
	placeFloor
	placeWall
	placeReady
	placeParked
	placeRunning
)

type key struct {
	nonce uint64
	kind  Kind
}

type entry struct {
	action    Action
	lane      *lane
	place     place
	index     int
	crossed   bool
	retry     bool
	retryAt   time.Time
	attempted bool
	holding   bool
	cancelled bool
	next      *Action
	tried     []func()
	settled   []func()
}

func (e *entry) key() key { return key{nonce: e.action.Nonce, kind: e.action.Kind} }

func (e *entry) addCallbacks(action Action) {
	if action.Tried != nil {
		e.tried = append(e.tried, action.Tried)
	}
	if action.Settled != nil {
		e.settled = append(e.settled, action.Settled)
	}
}

// wakeAt is when a crossed action may run off the timer.
func (e *entry) wakeAt() time.Time {
	if e.retryAt.After(e.action.NotBefore) {
		return e.retryAt
	}
	return e.action.NotBefore
}

func (e *entry) orderMs() int64 {
	if e.action.MarkMs > 0 {
		return e.action.MarkMs
	}
	if e.action.NotBefore.IsZero() {
		return 0
	}
	return e.action.NotBefore.UnixMilli()
}

type lane struct {
	id         string
	hooks      Lane
	entries    map[key]*entry
	waiting    *queue[*entry]
	floorMs    int64
	observedAt time.Time
	driveAt    time.Time
	driveIndex int
	driveFrom  time.Time
	driving    bool
	running    int
	flushing   int
	holding    int
	closed     bool

	reconcileQueued bool
	// release is touched only on the callback goroutine.
	release func()
}

// Schedule holds every registered timeout vote of the process.
type Schedule struct {
	cfg Config

	mu          sync.Mutex
	lanes       map[string]*lane
	wall        *queue[*entry]
	ready       *queue[*entry]
	drives      *queue[*lane]
	running     int
	driving     int
	timer       *time.Timer
	timerAt     time.Time
	generation  uint64
	stopping    bool
	changed     chan struct{}
	callbacks   []func()
	callingBack bool
	claims      map[claimKey]int
	parked      map[claimKey]map[*entry]struct{}
}

type claimKey struct {
	escrowID string
	nonce    uint64
}

// New returns an empty schedule. A nil Now or After uses the wall clock.
func New(cfg Config) *Schedule {
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if cfg.After == nil {
		cfg.After = time.AfterFunc
	}
	if cfg.Limit == nil {
		cfg.Limit = func() int { return 0 }
	}
	if cfg.DriveEvery <= 0 {
		cfg.DriveEvery = RetryFloor
	}
	return &Schedule{
		cfg:   cfg,
		lanes: make(map[string]*lane),
		wall: newQueue(func(a, b *entry) bool {
			if wa, wb := a.wakeAt(), b.wakeAt(); !wa.Equal(wb) {
				return wa.Before(wb)
			}
			return readyBefore(a, b)
		}, entryIndex),
		ready: newQueue(readyBefore, entryIndex),
		drives: newQueue(func(a, b *lane) bool {
			if !a.driveAt.Equal(b.driveAt) {
				return a.driveAt.Before(b.driveAt)
			}
			return a.id < b.id
		}, func(l *lane) *int { return &l.driveIndex }),
		changed: make(chan struct{}),
		claims:  make(map[claimKey]int),
		parked:  make(map[claimKey]map[*entry]struct{}),
	}
}

// Now is the clock Register, Flush, and a vote's RetryAt share.
func (s *Schedule) Now() time.Time {
	if s == nil || s.cfg.Now == nil {
		return time.Now()
	}
	return s.cfg.Now()
}

// Claim keeps one escrow's nonce from starting until release. Flush and Stop ignore claims.
func (s *Schedule) Claim(escrowID string, nonce uint64) (release func()) {
	k := claimKey{escrowID: escrowID, nonce: nonce}
	s.mu.Lock()
	s.claims[k]++
	s.mu.Unlock()
	var once sync.Once
	return func() {
		once.Do(func() {
			s.mu.Lock()
			defer s.mu.Unlock()
			if s.claims[k]--; s.claims[k] > 0 {
				return
			}
			delete(s.claims, k)
			parked := s.parked[k]
			delete(s.parked, k)
			for e := range parked {
				e.place = placeNone
				s.queueLocked(e)
			}
			s.pumpLocked()
			s.rearmLocked()
		})
	}
}

func (s *Schedule) claimedLocked(e *entry) bool {
	return s.claims[claimKey{escrowID: e.action.EscrowID, nonce: e.action.Nonce}] > 0
}

func (s *Schedule) parkLocked(e *entry) {
	k := claimKey{escrowID: e.action.EscrowID, nonce: e.action.Nonce}
	set, ok := s.parked[k]
	if !ok {
		set = make(map[*entry]struct{})
		s.parked[k] = set
	}
	set[e] = struct{}{}
	e.place = placeParked
}

func (s *Schedule) unparkLocked(e *entry) {
	k := claimKey{escrowID: e.action.EscrowID, nonce: e.action.Nonce}
	delete(s.parked[k], e)
	if len(s.parked[k]) == 0 {
		delete(s.parked, k)
	}
}

// Open starts or updates one escrow's lane. Register drops an action for an
// escrow that is not open.
func (s *Schedule) Open(escrowID string, hooks Lane) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.stopping {
		return
	}
	if l, open := s.lanes[escrowID]; open {
		l.hooks = hooks
		s.laneDriveLocked(l)
		s.reconcileLaterLocked(l)
		s.rearmLocked()
		return
	}
	s.lanes[escrowID] = &lane{
		id:         escrowID,
		hooks:      hooks,
		entries:    make(map[key]*entry),
		waiting:    newQueue(floorBefore, entryIndex),
		driveIndex: -1,
	}
}

// Close drops every action of one escrow and lets go of its hold. A Run
// already started for it returns, and its result is ignored.
func (s *Schedule) Close(escrowID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	l, open := s.lanes[escrowID]
	if !open {
		return
	}
	delete(s.lanes, escrowID)
	s.closeLaneLocked(l)
	s.rearmLocked()
}

func (s *Schedule) closeLaneLocked(l *lane) {
	l.closed = true
	for _, e := range l.entries {
		s.dropLocked(e)
	}
	s.drives.remove(l)
	l.driveAt = time.Time{}
	s.reconcileLaterLocked(l)
}

// Register adds or replaces the action with the same escrow, nonce, and kind.
// A replacement for a running action waits for that Run to return. It starts
// a goroutine only when the action can run now. It reports false when the
// escrow is not open or the schedule is stopping; the action's callbacks are
// not called then.
func (s *Schedule) Register(action Action) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	l, ok := s.openLaneLocked(action.EscrowID)
	if !ok {
		return false
	}
	s.registerLocked(l, action, nil, nil)
	return true
}

// Handoff replaces the escrow's action of kind from on that nonce with to,
// and carries the callbacks from has not called yet over to to. It is a
// refusal becoming an execution: the vote owed for the nonce changes kind,
// and whoever waits on it keeps waiting. With no action of kind from it is
// Register.
func (s *Schedule) Handoff(from Kind, to Action) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	l, ok := s.openLaneLocked(to.EscrowID)
	if !ok {
		return false
	}
	var tried, settled []func()
	if old, known := l.entries[key{nonce: to.Nonce, kind: from}]; known && from != to.Kind {
		tried, settled = old.tried, old.settled
		old.tried, old.settled = nil, nil
		s.dropLocked(old)
	}
	s.registerLocked(l, to, tried, settled)
	return true
}

func (s *Schedule) openLaneLocked(escrowID string) (*lane, bool) {
	if s.stopping {
		return nil, false
	}
	l, open := s.lanes[escrowID]
	return l, open
}

func (s *Schedule) registerLocked(l *lane, action Action, tried, settled []func()) {
	k := key{nonce: action.Nonce, kind: action.Kind}
	e, known := l.entries[k]
	switch {
	case known && e.place == placeRunning:
		next := action
		e.next = &next
		e.cancelled = false
	case known:
		s.resetLocked(e, action)
		s.placeLocked(e)
	default:
		e = &entry{action: action, lane: l, index: -1}
		e.addCallbacks(action)
		l.entries[k] = e
		s.placeLocked(e)
	}
	e.tried = append(e.tried, tried...)
	e.settled = append(e.settled, settled...)
	s.syncHoldLocked(e, true)
	s.pumpLocked()
	s.rearmLocked()
}

// Cancel drops that action. A Run already started returns, and its result is
// ignored.
func (s *Schedule) Cancel(escrowID string, nonce uint64, kind Kind) {
	s.mu.Lock()
	defer s.mu.Unlock()
	l, open := s.lanes[escrowID]
	if !open {
		return
	}
	e, known := l.entries[key{nonce: nonce, kind: kind}]
	if !known {
		return
	}
	s.dropLocked(e)
	s.laneDriveLocked(l)
	s.rearmLocked()
}

// FloorMoved records the block time an escrow's floor has reached and
// releases the actions whose mark it covers, oldest first. Zero or less is an
// unknown floor time: nothing crosses until a known one arrives.
func (s *Schedule) FloorMoved(escrowID string, floorMs int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	l, open := s.lanes[escrowID]
	if !open {
		return
	}
	if floorMs <= 0 {
		l.floorMs = 0
		s.laneDriveLocked(l)
		s.rearmLocked()
		return
	}
	l.floorMs = floorMs
	l.observedAt = s.cfg.Now()
	for {
		e, any := l.waiting.peek()
		if !any || e.action.MarkMs > floorMs {
			break
		}
		l.waiting.pop()
		e.place = placeNone
		e.crossed = true
		s.queueLocked(e)
	}
	s.laneDriveLocked(l)
	s.pumpLocked()
	s.rearmLocked()
}
