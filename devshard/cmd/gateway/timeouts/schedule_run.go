package timeouts

import (
	"context"
	"time"
)

// Flush posts one escrow's due votes on the caller's goroutine, up to limit, ignoring retry delays and claims.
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

// Stop posts every vote that can run now, drops the rest, and waits for running votes and callbacks.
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
