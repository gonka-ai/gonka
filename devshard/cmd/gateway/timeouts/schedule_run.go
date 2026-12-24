package timeouts

import (
	"context"
	"time"

	"devshard/cmd/gateway/internal/logkey"
	"devshard/logging"
)

const (
	escrowShareDivisor = 2
	minVotesPerEscrow  = 1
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
	s.broadcastLocked()
	flushCtx := context.WithValue(ctx, flushingKey{}, true)
	ran := make(map[*entry]struct{})
	for ctx.Err() == nil && !l.closed && (limit <= noPostLimit || due < limit) {
		if len(l.runningNonces) > 0 {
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
		l.runningNonces[e.action.Nonce] = true
		runCtx := s.runContextLocked(e, flushCtx)
		s.mu.Unlock()
		result := invokeAction(runCtx, e.action)
		s.mu.Lock()
		delete(l.runningNonces, e.action.Nonce)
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

// Stop posts every vote that can run now, drops the rest and every usage challenge poll, and waits for running votes and callbacks.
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
			case e.action.Kind == UsageChallenge:
				s.dropWithDetailLocked(e, DetailGatewayStopped)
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
	if e.action.MarkMs > unknownMarkMs && l.floorMs < e.action.MarkMs {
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

func (s *Schedule) dropLocked(e *entry) {
	s.dropWithDetailLocked(e, noCancellationDetail)
}

func (s *Schedule) dropWithDetailLocked(e *entry, detail string) {
	if e.cancelled {
		return
	}
	if e.cancelRun != nil {
		e.cancelRun()
	}
	s.syncHoldLocked(e, false)
	s.triedLocked(e)
	s.callLocked(e.settled...)
	e.settled = nil
	if finished := e.finished; finished != nil {
		e.finished = nil
		s.callLocked(func() { finished(detail) })
	}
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
	if e.cancelRun != nil {
		e.cancelRun()
		e.cancelRun = nil
	}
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
	if result.Next != nil {
		if result.Outcome != Wait {
			s.triedLocked(e)
		}
		next := *result.Next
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
		if e.action.MarkMs > unknownMarkMs && e.action.MarkMs <= e.lane.floorMs {
			e.action.MarkMs = e.lane.floorMs + 1
		}
		if e.action.MarkMs == unknownMarkMs {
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
		s.dropWithDetailLocked(e, result.Detail)
	}
}

func (s *Schedule) pumpLocked() {
	limit := s.cfg.Limit()
	laneLimit := max(minVotesPerEscrow, limit/escrowShareDivisor)
	var held []*entry
	for s.ready.len() > 0 && (limit <= noPostLimit || s.running < limit) {
		e := s.ready.pop()
		if s.claimedLocked(e) && !s.stopping {
			s.parkLocked(e)
			continue
		}
		if e.lane.flushing > 0 || e.lane.runningNonces[e.action.Nonce] {
			held = append(held, e)
			continue
		}
		if limit > noPostLimit && len(e.lane.runningNonces) >= laneLimit {
			held = append(held, e)
			continue
		}
		e.place = placeRunning
		s.running++
		e.lane.runningNonces[e.action.Nonce] = true
		ctx := s.runContextLocked(e, context.Background())
		go s.run(ctx, e)
	}
	for _, e := range held {
		s.ready.push(e)
	}
}

func (s *Schedule) runContextLocked(e *entry, ctx context.Context) context.Context {
	if e.action.Kind == UsageChallenge {
		ctx, e.cancelRun = context.WithCancel(ctx)
	}
	return ctx
}

func invokeAction(ctx context.Context, action Action) (result Result) {
	if action.Kind == UsageChallenge {
		defer func() {
			if panicked := recover(); panicked != nil {
				logging.Error("usage challenge poll panicked", logkey.Escrow, action.EscrowID, logkey.Nonce, action.Nonce, logkey.Error, panicked)
				result = Result{Detail: DetailPanic}
			}
		}()
	}
	return action.Run(ctx)
}

func (s *Schedule) run(ctx context.Context, e *entry) {
	result := invokeAction(ctx, e.action)
	s.mu.Lock()
	defer s.mu.Unlock()
	s.running--
	delete(e.lane.runningNonces, e.action.Nonce)
	s.finishLocked(e, result)
	s.laneDriveLocked(e.lane)
	s.pumpLocked()
	s.rearmLocked()
	s.broadcastLocked()
}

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

func (s *Schedule) laneDriveLocked(l *lane) {
	s.drives.remove(l)
	l.driveAt = time.Time{}
	if l.closed || s.stopping || l.driving || l.hooks.Drive == nil || l.floorMs <= unknownFloorMs {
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
