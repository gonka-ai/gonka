// Package timeouts posts the gateway's timeout votes and usage challenge polls from one process-wide schedule. See ../docs/gateway-timeouts.md.
package timeouts

import (
	"context"
	"sync"
	"time"
)

// Kind identifies scheduled work independently of the wire timeout reasons.
type Kind uint8

const (
	Refused Kind = iota + 1
	Execution
	UsageChallenge
)

// Why the schedule itself ended an action.
const (
	DetailSessionClosed  = "session_closed"
	DetailGatewayStopped = "gateway_stopped"
	DetailPanic          = "panic"
)

// IsScheduleDetail reports a word the schedule itself ends an action with.
func IsScheduleDetail(detail string) bool {
	switch detail {
	case DetailSessionClosed, DetailGatewayStopped, DetailPanic:
		return true
	default:
		return false
	}
}

// Outcome is what a Run asks the schedule to do with its action.
type Outcome uint8

const (
	Done Outcome = iota
	Retry
	Wait
)

// Result is one Run's answer. Applied counts the vote for Flush. Next chains a successor action in this entry's place, so a Run that gives up before its floor can hand the vote to one that waits for it.
type Result struct {
	Outcome Outcome
	Applied bool
	RetryAt time.Time
	Next    *Action
	Detail  string
}

// Action is one nonce's timeout vote or usage challenge step, run once its mark and NotBefore have passed.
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
	Finished    func(detail string)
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

const (
	indexNone      = -1
	unknownFloorMs = int64(0)
	unknownMarkMs  = int64(0)
	noPostLimit    = 0
)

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
	cancelRun context.CancelFunc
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

func (e *entry) wakeAt() time.Time {
	if e.retryAt.After(e.action.NotBefore) {
		return e.retryAt
	}
	return e.action.NotBefore
}

func (e *entry) orderMs() int64 {
	if e.action.MarkMs > unknownMarkMs {
		return e.action.MarkMs
	}
	if e.action.NotBefore.IsZero() {
		return unknownMarkMs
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
	flushing   int
	holding    int
	closed     bool

	runningNonces   map[uint64]bool
	reconcileQueued bool
	release         func()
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
		cfg.Limit = func() int { return noPostLimit }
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

// FloorMs is the block time the lane's floor has reached, or unknownFloorMs when no floor has arrived.
func (s *Schedule) FloorMs(escrowID string) int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	if l, open := s.lanes[escrowID]; open {
		return l.floorMs
	}
	return unknownFloorMs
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

// Open starts or updates one escrow's lane.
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
		driveIndex: indexNone,

		runningNonces: make(map[uint64]bool),
	}
}

// Close drops every action of one escrow and lets go of its hold.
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
		s.dropWithDetailLocked(e, DetailSessionClosed)
	}
	s.drives.remove(l)
	l.driveAt = time.Time{}
	s.reconcileLaterLocked(l)
}

// Register adds or replaces the action with the same escrow, nonce, and kind.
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

// RegisterIfAbsent keeps a known action, its retry state, and its callbacks.
// A false return leaves ownership of the supplied callbacks with the caller.
func (s *Schedule) RegisterIfAbsent(action Action) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	l, ok := s.openLaneLocked(action.EscrowID)
	if !ok {
		return false
	}
	if _, known := l.entries[key{nonce: action.Nonce, kind: action.Kind}]; known {
		return false
	}
	s.registerLocked(l, action, nil, nil)
	return true
}

// Handoff replaces the escrow's action of kind from on that nonce with to.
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
		e = &entry{action: action, lane: l, index: indexNone}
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

// Cancel drops that action.
func (s *Schedule) Cancel(escrowID string, nonce uint64, kind Kind) {
	s.CancelWithDetail(escrowID, nonce, kind, "")
}

// CancelWithDetail records why the action was removed before its Run finished.
func (s *Schedule) CancelWithDetail(escrowID string, nonce uint64, kind Kind, detail string) {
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
	s.dropWithDetailLocked(e, detail)
	s.laneDriveLocked(l)
	s.rearmLocked()
}

// FloorMoved records the block time an escrow's floor has reached.
func (s *Schedule) FloorMoved(escrowID string, floorMs int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	l, open := s.lanes[escrowID]
	if !open {
		return
	}
	if floorMs <= unknownFloorMs {
		l.floorMs = unknownFloorMs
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
