// Package timeouts is the gateway's one waiter for timeout votes. See
// docs/gateway-timeouts.md.
//
// Sessions push facts in: the floor block time a vote may run from
// (Register), and the block time their floor has reached (FloorMoved). The
// schedule's lock is a leaf: it calls nothing while it holds it, so a session
// may call it under the session's own lock. Run and Drive run on goroutines
// the schedule starts, or on the Flush caller's. Tried, Settled, and a lane's
// Hold run in order on one callback goroutine, never on the caller's stack.
//
// No goroutine waits per nonce. One wall timer covers wall gates and floor
// pushes. A goroutine exists only for a vote that is running, up to the
// posting limit, for one floor push per escrow, and for the callbacks.
package timeouts

import (
	"context"
	"math"
	"sync"
	"time"

	"devshard/types"
)

// Kind is the timeout a registered action votes.
type Kind = types.TimeoutReason

// Outcome is what a Run asks the schedule to do with its action.
type Outcome uint8

const (
	// Done drops the action: the vote applied, the nonce closed, or the
	// caller gave up.
	Done Outcome = iota
	// Retry runs the action again at Result.RetryAt.
	Retry
	// Wait keeps the action as not yet tried. With a RetryAt it runs again
	// then; without one it runs once the escrow's floor moves past the block
	// time the schedule last saw.
	Wait
)

// Result is one Run's answer. Applied counts the vote for Flush. A Retry,
// or a Wait with a RetryAt, whose RetryAt is not in the future waits
// DriveEvery.
type Result struct {
	Outcome Outcome
	Applied bool
	RetryAt time.Time
}

// Action is one nonce's vote. MarkMs is the floor block time from which the
// vote may run; zero is no floor gate. NotBefore is a wall instant before
// which it does not run; zero is none.
//
// The escrow is held while the action waits for its first try, and with
// HoldRetries until it leaves. Tried is called once, after the first Run that
// does not Wait, or when the action leaves before one. Settled is called once,
// when the action leaves. A Register that replaces an action keeps the
// callbacks of the one it replaced; a Handoff carries them to another kind.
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

// Lane is what one escrow's session gives the schedule when it opens.
// Drive pushes that escrow's floor when a mark is due by the wall clock and
// the floor has not arrived. Hold makes the escrow busy to settlement while
// it owes a vote. Either may be nil. Neither may take that escrow's finalize
// lock, because Flush waits for the callbacks while its caller holds it.
type Lane struct {
	Drive func(ctx context.Context)
	Hold  func() (release func(), ok bool)
}

// Config is the schedule's clock and limits. Limit is read before each start,
// so a live config change applies to the next vote; zero or less is no limit.
// DriveEvery is the least time between two pushes of one escrow's floor, and
// the wait after a Retry with no time of its own. DriveSlack is how long past
// the wall instant a mark should have been reached the floor gets to arrive
// on its own before it is pushed.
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

// Flushing reports whether Run was called by Flush. Flush's caller holds the
// escrow's finalize lock, so a Run that would take that lock must not.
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

// Claim keeps every action of that escrow and nonce from starting until
// release is called: a race that is still deciding the nonce owns its vote.
// A crossed action waits, still holding its escrow, and starts on release.
// Claims nest, release is idempotent, and Flush and Stop ignore claims.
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

// Flush runs one escrow's actions whose mark the floor has reached and whose
// NotBefore has passed, ignoring retry delays and claims, one at a time on the caller's
// goroutine, at most limit of them (zero or less is no limit), each at most
// once. It waits for a Run of that escrow already started, and for the
// callbacks its Runs caused. due counts the Runs, applied those that reported
// Applied, failed those that asked to Retry.
func (s *Schedule) Flush(ctx context.Context, escrowID string, limit int) (due, applied, failed int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	l, open := s.lanes[escrowID]
	if !open {
		return 0, 0, 0
	}
	l.flushing++
	flushCtx := context.WithValue(ctx, flushingKey{}, true)
	ran := make(map[*entry]struct{})
	for ctx.Err() == nil && !l.closed && (limit <= 0 || due < limit) {
		if l.running > 0 {
			s.waitLocked(ctx)
			continue
		}
		e := s.flushPickLocked(l, ran)
		if e == nil {
			break
		}
		ran[e] = struct{}{}
		s.takeLocked(e)
		e.place = placeRunning
		l.running++
		s.mu.Unlock()
		result := e.action.Run(flushCtx)
		s.mu.Lock()
		l.running--
		due++
		if result.Applied {
			applied++
		}
		if result.Outcome == Retry {
			failed++
		}
		s.finishLocked(e, result)
		s.broadcastLocked()
	}
	l.flushing--
	s.laneDriveLocked(l)
	s.pumpLocked()
	s.rearmLocked()
	for ctx.Err() == nil && s.callingBack {
		s.waitLocked(ctx)
	}
	return due, applied, failed
}

// Stop runs every action that can run now, ignoring retry delays and claims
// and never retrying, waits for running votes and floor pushes, drops the
// rest, and
// waits for the callbacks. An execution vote left is rebuilt from its Started
// record by the next session open; a refusal is in the owed-vote book.
// Register returns false from here.
func (s *Schedule) Stop(ctx context.Context) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.stopping = true
	s.stopTimerLocked()
	now := s.cfg.Now()
	for _, l := range s.lanes {
		s.drives.remove(l)
		l.driveAt = time.Time{}
		for _, e := range l.entries {
			switch {
			case e.place == placeReady || e.place == placeRunning:
			case (e.place == placeWall || e.place == placeParked) && !e.action.NotBefore.After(now):
				s.takeLocked(e)
				e.retryAt = time.Time{}
				e.place = placeReady
				s.ready.push(e)
			default:
				s.dropLocked(e)
			}
		}
	}
	s.pumpLocked()
	for ctx.Err() == nil && (s.running > 0 || s.driving > 0 || s.ready.len() > 0 || s.flushingLocked()) {
		s.waitLocked(ctx)
	}
	for _, l := range s.lanes {
		s.closeLaneLocked(l)
	}
	for ctx.Err() == nil && s.callingBack {
		s.waitLocked(ctx)
	}
}

// waitLocked sleeps until the schedule changes or ctx ends.
func (s *Schedule) waitLocked(ctx context.Context) {
	changed := s.changed
	s.mu.Unlock()
	select {
	case <-ctx.Done():
	case <-changed:
	}
	s.mu.Lock()
}

func (s *Schedule) flushingLocked() bool {
	for _, l := range s.lanes {
		if l.flushing > 0 {
			return true
		}
	}
	return false
}

func (s *Schedule) placeLocked(e *entry) {
	l := e.lane
	if e.action.MarkMs > 0 && l.floorMs < e.action.MarkMs {
		e.crossed = false
		e.place = placeFloor
		l.waiting.push(e)
		s.laneDriveLocked(l)
		return
	}
	e.crossed = true
	s.queueLocked(e)
}

func (s *Schedule) queueLocked(e *entry) {
	if s.claimedLocked(e) && !s.stopping {
		s.parkLocked(e)
		return
	}
	if e.wakeAt().After(s.cfg.Now()) {
		e.place = placeWall
		s.wall.push(e)
		return
	}
	e.place = placeReady
	s.ready.push(e)
}

func (s *Schedule) takeLocked(e *entry) {
	switch e.place {
	case placeFloor:
		e.lane.waiting.remove(e)
	case placeWall:
		s.wall.remove(e)
	case placeReady:
		s.ready.remove(e)
	case placeParked:
		s.unparkLocked(e)
	}
	e.place = placeNone
}

func (s *Schedule) resetLocked(e *entry, action Action) {
	s.takeLocked(e)
	e.action = action
	e.addCallbacks(action)
	e.crossed = false
	e.retry = false
	e.retryAt = time.Time{}
	e.attempted = false
}

// dropLocked forgets the action and calls its callbacks. A running one stays
// known until its Run returns, so a Register meanwhile queues behind it
// instead of running beside it.
func (s *Schedule) dropLocked(e *entry) {
	if e.cancelled {
		return
	}
	s.syncHoldLocked(e, false)
	s.triedLocked(e)
	s.callLocked(e.settled...)
	e.settled = nil
	if e.place == placeRunning {
		e.cancelled = true
		e.next = nil
		return
	}
	s.takeLocked(e)
	s.forgetLocked(e)
}

func (s *Schedule) forgetLocked(e *entry) {
	if current, known := e.lane.entries[e.key()]; known && current == e {
		delete(e.lane.entries, e.key())
	}
}

func (s *Schedule) triedLocked(e *entry) {
	e.attempted = true
	s.callLocked(e.tried...)
	e.tried = nil
}

func (s *Schedule) finishLocked(e *entry, result Result) {
	e.place = placeNone
	if e.cancelled {
		s.forgetLocked(e)
		return
	}
	if e.next != nil {
		if result.Outcome != Wait {
			s.triedLocked(e)
		}
		next := *e.next
		e.next = nil
		s.resetLocked(e, next)
		s.placeLocked(e)
		s.syncHoldLocked(e, true)
		return
	}
	now := s.cfg.Now()
	switch result.Outcome {
	case Wait:
		if s.stopping {
			s.dropLocked(e)
			return
		}
		if !result.RetryAt.IsZero() {
			e.retryAt = result.RetryAt
			if !e.retryAt.After(now) {
				e.retryAt = now.Add(s.cfg.DriveEvery)
			}
			s.queueLocked(e)
			return
		}
		if e.action.MarkMs > 0 && e.action.MarkMs <= e.lane.floorMs {
			e.action.MarkMs = e.lane.floorMs + 1
		}
		if e.action.MarkMs == 0 {
			e.retryAt = now.Add(s.cfg.DriveEvery)
		}
		s.placeLocked(e)
	case Retry:
		s.triedLocked(e)
		if s.stopping {
			s.dropLocked(e)
			return
		}
		e.retry = true
		e.retryAt = result.RetryAt
		if !e.retryAt.After(now) {
			e.retryAt = now.Add(s.cfg.DriveEvery)
		}
		s.queueLocked(e)
		s.syncHoldLocked(e, true)
	default:
		s.dropLocked(e)
	}
}

func (s *Schedule) pumpLocked() {
	limit := s.cfg.Limit()
	var held []*entry
	for s.ready.len() > 0 && (limit <= 0 || s.running < limit) {
		e := s.ready.pop()
		if s.claimedLocked(e) && !s.stopping {
			s.parkLocked(e)
			continue
		}
		if e.lane.flushing > 0 {
			held = append(held, e)
			continue
		}
		e.place = placeRunning
		s.running++
		e.lane.running++
		go s.run(e)
	}
	for _, e := range held {
		s.ready.push(e)
	}
}

func (s *Schedule) run(e *entry) {
	result := e.action.Run(context.Background())
	s.mu.Lock()
	defer s.mu.Unlock()
	s.running--
	e.lane.running--
	s.finishLocked(e, result)
	s.laneDriveLocked(e.lane)
	s.pumpLocked()
	s.rearmLocked()
	s.broadcastLocked()
}

// flushPickLocked is the lane's oldest action that can run now and has not
// run in this Flush. It scans the lane, which is one escrow's open nonces.
func (s *Schedule) flushPickLocked(l *lane, ran map[*entry]struct{}) *entry {
	now := s.cfg.Now()
	var best *entry
	for _, e := range l.entries {
		if _, done := ran[e]; done {
			continue
		}
		if !e.crossed || (e.place != placeWall && e.place != placeReady && e.place != placeParked) || e.action.NotBefore.After(now) {
			continue
		}
		if best == nil || readyBefore(e, best) {
			best = e
		}
	}
	return best
}

// laneDriveLocked sets when the lane's floor is pushed next: DriveSlack after
// the wall clock reaches its earliest mark, and no sooner than DriveEvery
// after the last push.
func (s *Schedule) laneDriveLocked(l *lane) {
	s.drives.remove(l)
	l.driveAt = time.Time{}
	if l.closed || s.stopping || l.driving || l.hooks.Drive == nil || l.floorMs <= 0 {
		return
	}
	top, any := l.waiting.peek()
	if !any {
		return
	}
	gap := millis(top.action.MarkMs - l.floorMs)
	at := l.observedAt.Add(gap).Add(s.cfg.DriveSlack)
	if !l.driveFrom.IsZero() {
		if spaced := l.driveFrom.Add(max(gap, s.cfg.DriveEvery)); spaced.After(at) {
			at = spaced
		}
	}
	l.driveAt = at
	s.drives.push(l)
}

func (s *Schedule) startDriveLocked(l *lane) {
	s.drives.remove(l)
	l.driveAt = time.Time{}
	l.driving = true
	s.driving++
	drive := l.hooks.Drive
	go func() {
		drive(context.Background())
		s.mu.Lock()
		defer s.mu.Unlock()
		l.driving = false
		s.driving--
		l.driveFrom = s.cfg.Now()
		s.laneDriveLocked(l)
		s.rearmLocked()
		s.broadcastLocked()
	}()
}

func (s *Schedule) fire(generation uint64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if generation != s.generation || s.stopping {
		return
	}
	s.timer = nil
	s.timerAt = time.Time{}
	now := s.cfg.Now()
	for {
		e, any := s.wall.peek()
		if !any || e.wakeAt().After(now) {
			break
		}
		s.wall.pop()
		e.place = placeReady
		s.ready.push(e)
	}
	for {
		l, any := s.drives.peek()
		if !any || l.driveAt.After(now) {
			break
		}
		s.startDriveLocked(l)
	}
	s.pumpLocked()
	s.rearmLocked()
}

func (s *Schedule) rearmLocked() {
	if s.stopping {
		s.stopTimerLocked()
		return
	}
	var next time.Time
	if e, any := s.wall.peek(); any {
		next = e.wakeAt()
	}
	if l, any := s.drives.peek(); any && (next.IsZero() || l.driveAt.Before(next)) {
		next = l.driveAt
	}
	if next.IsZero() {
		s.stopTimerLocked()
		return
	}
	if s.timer != nil && next.Equal(s.timerAt) {
		return
	}
	s.stopTimerLocked()
	generation := s.generation
	s.timerAt = next
	s.timer = s.cfg.After(max(next.Sub(s.cfg.Now()), 0), func() { s.fire(generation) })
}

func (s *Schedule) stopTimerLocked() {
	s.generation++
	if s.timer != nil {
		s.timer.Stop()
		s.timer = nil
	}
	s.timerAt = time.Time{}
}

func (s *Schedule) broadcastLocked() {
	close(s.changed)
	s.changed = make(chan struct{})
}

// syncHoldLocked counts the action toward its lane's hold while it waits for
// a first try, or with HoldRetries while it is registered at all.
func (s *Schedule) syncHoldLocked(e *entry, live bool) {
	want := live && (!e.attempted || e.next != nil || e.action.HoldRetries)
	if want == e.holding {
		return
	}
	e.holding = want
	if want {
		e.lane.holding++
	} else {
		e.lane.holding--
	}
	s.reconcileLaterLocked(e.lane)
}

func (s *Schedule) reconcileLaterLocked(l *lane) {
	if l.reconcileQueued {
		return
	}
	l.reconcileQueued = true
	s.callLocked(func() { s.reconcileHold(l) })
}

// reconcileHold takes or gives back the lane's hold so it matches whether the
// escrow still owes a vote. It runs on the callback goroutine.
func (s *Schedule) reconcileHold(l *lane) {
	s.mu.Lock()
	l.reconcileQueued = false
	want := l.holding > 0 && !l.closed
	hold := l.hooks.Hold
	s.mu.Unlock()
	switch {
	case want && l.release == nil && hold != nil:
		if release, ok := hold(); ok {
			l.release = release
		}
	case !want && l.release != nil:
		l.release()
		l.release = nil
	}
}

// callLocked queues callbacks for the callback goroutine, which runs them in
// the order they were queued.
func (s *Schedule) callLocked(callbacks ...func()) {
	if len(callbacks) == 0 {
		return
	}
	s.callbacks = append(s.callbacks, callbacks...)
	if !s.callingBack {
		s.callingBack = true
		go s.callBack()
	}
}

func (s *Schedule) callBack() {
	for {
		s.mu.Lock()
		batch := s.callbacks
		s.callbacks = nil
		if len(batch) == 0 {
			s.callingBack = false
			s.broadcastLocked()
			s.mu.Unlock()
			return
		}
		s.mu.Unlock()
		for _, callback := range batch {
			callback()
		}
	}
}

func readyBefore(a, b *entry) bool {
	if a.retry != b.retry {
		return !a.retry
	}
	if oa, ob := a.orderMs(), b.orderMs(); oa != ob {
		return oa < ob
	}
	if a.action.Nonce != b.action.Nonce {
		return a.action.Nonce < b.action.Nonce
	}
	if a.action.EscrowID != b.action.EscrowID {
		return a.action.EscrowID < b.action.EscrowID
	}
	return a.action.Kind < b.action.Kind
}

func floorBefore(a, b *entry) bool {
	if a.action.MarkMs != b.action.MarkMs {
		return a.action.MarkMs < b.action.MarkMs
	}
	if a.action.Nonce != b.action.Nonce {
		return a.action.Nonce < b.action.Nonce
	}
	return a.action.Kind < b.action.Kind
}

func entryIndex(e *entry) *int { return &e.index }

func millis(ms int64) time.Duration {
	if ms <= 0 {
		return 0
	}
	if ms > int64(time.Duration(math.MaxInt64)/time.Millisecond) {
		return time.Duration(math.MaxInt64)
	}
	return time.Duration(ms) * time.Millisecond
}
