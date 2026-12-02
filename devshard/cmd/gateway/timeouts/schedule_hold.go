package timeouts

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

func (s *Schedule) reconcileHold(l *lane) {
	s.mu.Lock()
	l.reconcileQueued = false
	want := l.holding > 0 && !l.closed && l.release == nil
	hold := l.hooks.Hold
	s.mu.Unlock()
	if want && hold != nil {
		release, ok := hold()
		if !ok || release == nil {
			return
		}
		if !s.keepHold(l, release) {
			release()
		}
		return
	}
	s.mu.Lock()
	if l.holding > 0 && !l.closed {
		s.mu.Unlock()
		return
	}
	release := l.release
	l.release = nil
	s.mu.Unlock()
	if release != nil {
		release()
	}
}

// EnsureHold takes the lane hold once the escrow is published.
func (s *Schedule) EnsureHold(escrowID string) {
	s.mu.Lock()
	l, open := s.lanes[escrowID]
	if !open || l.closed || l.holding == 0 || l.release != nil || l.hooks.Hold == nil {
		s.mu.Unlock()
		return
	}
	hold := l.hooks.Hold
	s.mu.Unlock()
	release, ok := hold()
	if !ok || release == nil {
		return
	}
	if !s.keepHold(l, release) {
		release()
	}
}

func (s *Schedule) keepHold(l *lane, release func()) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if l.release != nil || l.closed || l.holding == 0 {
		return false
	}
	l.release = release
	return true
}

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
