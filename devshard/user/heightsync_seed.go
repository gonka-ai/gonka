package user

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	"devshard/heightsync"
	"devshard/logging"
	"devshard/state"
	"devshard/transport"
	"devshard/types"
)

type heightSyncSeeder interface {
	SeedHeightSync(ctx context.Context) (ok bool, err error)
}

const (
	heightSeedGate               = 30 * time.Second
	heightSeedRetryInitial       = 50 * time.Millisecond
	heightSeedRetryMax           = 5 * time.Second
	heightSeedIncompleteLogEvery = 5 * time.Second
	WaitHeightSeedChatBudget     = 2 * time.Second
)

const (
	HeightSeedStateOK             = "ok"
	HeightSeedStatePending        = "pending"
	HeightSeedStateMissed         = "missed"
	HeightSeedStateCatalogPending = "catalog_pending"
)

const (
	seedPhaseIdle uint32 = iota
	seedPhaseCatalog
	seedPhasePending
	seedPhaseMissed
	seedPhaseOK
)

type seedVerdict int

const (
	seedAnchored seedVerdict = iota
	seedRetryLater
	seedDeclined
)

func (v seedVerdict) String() string {
	switch v {
	case seedAnchored:
		return "anchored"
	case seedRetryLater:
		return "retry_later"
	case seedDeclined:
		return "declined"
	default:
		return "unknown"
	}
}

type HeightSeedError struct {
	Code   string
	Seeded int
	Slots  int
}

func (e *HeightSeedError) Error() string {
	if e == nil {
		return ""
	}
	if e.Code == transport.DevshardErrorCatalogPending {
		return fmt.Sprintf("router catalog not admitted yet, retry: %d/%d hosts returned a height anchor", e.Seeded, e.Slots)
	}
	return fmt.Sprintf("not seeded yet, retry: %d/%d hosts returned a height anchor", e.Seeded, e.Slots)
}

func (e *HeightSeedError) Is(target error) bool {
	var other *HeightSeedError
	if !errors.As(target, &other) {
		return false
	}
	return e.Code == other.Code
}

type HeightSeedStatus struct {
	State        string               `json:"state"`
	Seeded       int                  `json:"seeded"`
	Slots        int                  `json:"slots"`
	SlotOutcomes []HeightSeedSlotView `json:"slot_outcomes,omitempty"`
}

type HeightSeedSlotView struct {
	Slot    int    `json:"slot"`
	Verdict string `json:"verdict"`
	Reason  string `json:"reason,omitempty"`
}

type seedSlotRecord struct {
	verdict seedVerdict
	reason  string
}

// See devshard/docs/height-sync-session.md, "The height seed RPC".
func (s *Session) SeedHeightSync(ctx context.Context) {
	if s == nil {
		return
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if s.requireHeightSeed {
		s.startHeightSeedLoop()
		_ = s.WaitHeightSeed(ctx)
		return
	}
	s.runHeightSeedForeground(ctx)
}

func (s *Session) HeightSeedMissed() bool {
	if s == nil {
		return false
	}
	return s.heightSeedPhase.Load() == seedPhaseMissed
}

func (s *Session) HeightSeedStatus() HeightSeedStatus {
	if s == nil {
		return HeightSeedStatus{State: HeightSeedStateOK}
	}
	return s.floorGateStatus()
}

func (s *Session) SeedRPCStatus() HeightSeedStatus {
	if s == nil {
		return HeightSeedStatus{State: HeightSeedStateOK}
	}
	s.heightSeedMu.Lock()
	defer s.heightSeedMu.Unlock()
	return s.heightSeedStatusLocked()
}

func (s *Session) MarkHeightSeedGate(until time.Time) {
	if s == nil {
		return
	}
	s.heightSeedCatalogAdmitted.Store(true)
	if until.IsZero() {
		s.heightSeedGateUntil.Store(0)
	} else {
		s.heightSeedGateUntil.Store(until.UnixNano())
	}
	s.floorGateNotify()
}

// See devshard/docs/height-sync-session.md, "The floor chat gate".
func (s *Session) WaitFloorChat(ctx context.Context) error {
	if s == nil {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if s.heightSeedGateUntil.Load() == 0 {
		if _, ok := ctx.Deadline(); !ok {
			var cancel context.CancelFunc
			ctx, cancel = context.WithTimeout(ctx, WaitHeightSeedChatBudget)
			defer cancel()
		}
	}
	refreshed := false
	for {
		st := s.floorGateStatus()
		switch st.State {
		case HeightSeedStateOK:
			return nil
		case HeightSeedStateMissed:
			return heightSeedErrorFromStatus(st)
		}
		if !refreshed && st.State == HeightSeedStatePending {
			refreshed = true
			if err := s.refreshFloorForChat(ctx); err != nil {
				return err
			}
			continue
		}
		ch := s.floorGateWatch()
		st = s.floorGateStatus()
		switch st.State {
		case HeightSeedStateOK:
			return nil
		case HeightSeedStateMissed:
			return heightSeedErrorFromStatus(st)
		}
		var timer *time.Timer
		var timerC <-chan time.Time
		if until := s.heightSeedGateUntil.Load(); until > 0 && !s.floorGateOpened.Load() {
			remain := time.Until(time.Unix(0, until))
			if remain < 0 {
				remain = 0
			}
			timer = time.NewTimer(remain)
			timerC = timer.C
		}
		s.floorGateWaiting.Add(1)
		select {
		case <-ctx.Done():
			s.floorGateWaiting.Add(-1)
			if timer != nil {
				timer.Stop()
			}
			st = s.floorGateStatus()
			if st.State == HeightSeedStateOK {
				return nil
			}
			return heightSeedErrorFromStatus(st)
		case <-ch:
			s.floorGateWaiting.Add(-1)
			if timer != nil {
				timer.Stop()
			}
		case <-timerC:
			s.floorGateWaiting.Add(-1)
		}
	}
}

func (s *Session) WaitFloorWarmup(ctx context.Context) error {
	if s == nil {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	for {
		err := s.WaitFloorChat(ctx)
		if err == nil || ctx.Err() != nil {
			return err
		}
		wait := s.floorGateWatch()
		if s.floorGateStatus().State == HeightSeedStateOK {
			return nil
		}
		select {
		case <-ctx.Done():
			if s.floorGateStatus().State == HeightSeedStateOK {
				return nil
			}
			return s.WaitFloorChat(ctx)
		case <-wait:
		}
	}
}

type floorGateSnap struct {
	seeded   int
	slots    int
	floor    uint64
	hash     []byte
	interval time.Duration
}

func (s *Session) publishFloorGateLocked() {
	if s == nil {
		return
	}
	var ackedSlots []uint32
	if s.sm != nil {
		ackedSlots = s.sm.HeightSyncBlockAckSlots()
	}
	acked, participants := blockAckParticipantCounts(s.group, ackedSlots)
	snap := &floorGateSnap{
		seeded:   acked,
		slots:    participants,
		interval: s.heartbeatIntervalLocked(),
	}
	if s.sm != nil {
		floor, hash, known := s.sm.HeightSyncFloorAsOf(s.nonce + 1)
		if known && floor > 0 && heightsync.StampPresent(hash) {
			snap.floor = floor
			snap.hash = append([]byte(nil), hash...)
		}
	}
	s.floorGate.Store(snap)
	s.floorGateNotify()
}

func (s *Session) floorGateStatus() HeightSeedStatus {
	snap := s.floorGate.Load()
	_, slots := blockAckParticipantCounts(s.group, nil)
	seeded := 0
	interval := heightsync.DefaultHeartbeatInterval
	var floor uint64
	var hash []byte
	if snap != nil {
		slots = snap.slots
		seeded = snap.seeded
		interval = snap.interval
		floor = snap.floor
		hash = snap.hash
	}
	st := HeightSeedStatus{Seeded: seeded, Slots: slots, State: HeightSeedStateOK}
	if s.firstInferenceStarted.Load() {
		return st
	}
	if !s.heightSeedCatalogAdmitted.Load() {
		st.State = HeightSeedStateCatalogPending
		return st
	}
	ms, ok := int64(0), false
	if floor > 0 && s.sm != nil {
		ms, ok = s.sm.LookupHeaderTimeMs(floor, hash)
	}
	quorum := heightSeedQuorum(seeded, slots)
	fresh := ok && ms > 0 && floorTimeFreshAt(s.gateNow(), ms, interval)
	if fresh && (quorum || s.floorGateOpened.Load()) {
		s.floorGateOpened.Store(true)
		return st
	}
	if ok && ms > 0 && quorum {
		s.floorGateOpened.Store(true)
	}
	if !s.floorGateOpened.Load() {
		if until := s.heightSeedGateUntil.Load(); until > 0 && !time.Now().Before(time.Unix(0, until)) {
			st.State = HeightSeedStateMissed
			return st
		}
	}
	st.State = HeightSeedStatePending
	return st
}

func (s *Session) gateNow() time.Time {
	if s == nil || s.clock == nil {
		return time.Now()
	}
	return s.clock()
}

func (s *Session) floorGateNotify() {
	if s == nil {
		return
	}
	s.floorGateMu.Lock()
	defer s.floorGateMu.Unlock()
	if s.floorGateWaiters != nil {
		close(s.floorGateWaiters)
	}
	s.floorGateWaiters = make(chan struct{})
}

func (s *Session) floorGateWatch() <-chan struct{} {
	s.floorGateMu.Lock()
	defer s.floorGateMu.Unlock()
	if s.floorGateWaiters == nil {
		s.floorGateWaiters = make(chan struct{})
	}
	return s.floorGateWaiters
}

func (s *Session) watchHeaderTimes(src state.HeaderTimeSource) {
	var cancel func()
	if w, ok := src.(state.HeaderTimeWatch); ok && w != nil {
		cancel = w.Watch(func() { s.floorGateNotify() })
	}
	s.floorGateMu.Lock()
	prev := s.headerWatchCancel
	s.headerWatchCancel = cancel
	s.floorGateMu.Unlock()
	if prev != nil {
		prev()
	}
}

// See devshard/docs/height-sync-session.md, "The floor chat gate".
func (s *Session) floorChatReadyLocked() bool {
	ready, _ := s.floorChatEvalLocked()
	return ready
}

type floorRefresh uint8

const (
	floorRefreshNone floorRefresh = iota
	floorRefreshBootstrap
	floorRefreshStale
)

// See devshard/docs/height-sync-session.md, "The floor chat gate".
func (s *Session) floorChatEvalLocked() (ready bool, refresh floorRefresh) {
	if s.sm == nil || len(s.group) == 0 {
		return false, floorRefreshNone
	}
	floor, hash, known := s.sm.HeightSyncFloorAsOf(s.nonce + 1)
	if !known || floor == 0 || !heightsync.StampPresent(hash) {
		return false, floorRefreshBootstrap
	}
	ms, ok := s.sm.LookupHeaderTimeMs(floor, hash)
	if !ok || ms <= 0 {
		return false, floorRefreshNone
	}
	if !s.floorTimeFreshLocked(ms) {
		return false, floorRefreshStale
	}
	acked, participants := blockAckParticipantCounts(s.group, s.sm.HeightSyncBlockAckSlots())
	if s.floorGateOpened.Load() || heightSeedQuorum(acked, participants) {
		return true, floorRefreshNone
	}
	return false, floorRefreshNone
}

const floorFreshIntervals = 2

func (s *Session) floorTimeFreshLocked(ms int64) bool {
	return floorTimeFreshAt(s.nowLocked(), ms, s.heartbeatIntervalLocked())
}

func floorTimeFreshAt(now time.Time, ms int64, interval time.Duration) bool {
	if interval <= 0 {
		interval = heightsync.DefaultHeartbeatInterval
	}
	age := now.Sub(time.UnixMilli(ms))
	return age <= time.Duration(floorFreshIntervals)*interval
}

func (s *Session) heightSeedStatusLocked() HeightSeedStatus {
	slots := s.heightSeedSlotCount
	seeded := len(s.heightSeedOK)
	st := HeightSeedStatus{Seeded: seeded, Slots: slots, State: s.heightSeedStateLabelLocked()}
	if len(s.heightSeedLast) > 0 {
		views := make([]HeightSeedSlotView, 0, len(s.heightSeedLast))
		for slot, rec := range s.heightSeedLast {
			views = append(views, HeightSeedSlotView{Slot: slot, Verdict: rec.verdict.String(), Reason: rec.reason})
		}
		st.SlotOutcomes = views
	}
	return st
}

func (s *Session) heightSeedStateLabelLocked() string {
	switch s.heightSeedPhase.Load() {
	case seedPhaseOK:
		return HeightSeedStateOK
	case seedPhaseMissed:
		return HeightSeedStateMissed
	case seedPhaseCatalog:
		return HeightSeedStateCatalogPending
	case seedPhasePending:
		return HeightSeedStatePending
	default:
		if !s.requireHeightSeed {
			return HeightSeedStateOK
		}
		if !s.heightSeedCatalogAdmitted.Load() {
			return HeightSeedStateCatalogPending
		}
		return HeightSeedStatePending
	}
}

func (s *Session) WaitHeightSeed(ctx context.Context) error {
	if s == nil || !s.requireHeightSeed {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	s.startHeightSeedLoop()
	for {
		s.heightSeedMu.Lock()
		st := s.heightSeedStatusLocked()
		wait := s.heightSeedWatchLocked()
		s.heightSeedMu.Unlock()
		switch st.State {
		case HeightSeedStateOK:
			return nil
		case HeightSeedStateMissed:
			return heightSeedErrorFromStatus(st)
		}
		select {
		case <-ctx.Done():
			s.heightSeedMu.Lock()
			st = s.heightSeedStatusLocked()
			s.heightSeedMu.Unlock()
			if st.State == HeightSeedStateOK {
				return nil
			}
			return heightSeedErrorFromStatus(st)
		case <-wait:
		}
	}
}

func (s *Session) WaitHeightSeedReady(ctx context.Context) error {
	if s == nil || !s.requireHeightSeed {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	s.startHeightSeedLoop()
	for {
		err := s.WaitHeightSeed(ctx)
		if err == nil {
			return nil
		}
		if ctx.Err() != nil {
			return err
		}
		var se *HeightSeedError
		if errors.As(err, &se) && se.Code == transport.DevshardErrorHeightSeedIncomplete {
			s.heightSeedMu.Lock()
			wait := s.heightSeedWatchLocked()
			s.heightSeedMu.Unlock()
			select {
			case <-ctx.Done():
				return s.WaitHeightSeed(ctx)
			case <-wait:
			}
			continue
		}
		s.heightSeedMu.Lock()
		wait := s.heightSeedWatchLocked()
		s.heightSeedMu.Unlock()
		select {
		case <-ctx.Done():
			return err
		case <-wait:
		}
	}
}

func heightSeedErrorFromStatus(st HeightSeedStatus) *HeightSeedError {
	code := transport.DevshardErrorHeightSeedIncomplete
	if st.State == HeightSeedStateCatalogPending {
		code = transport.DevshardErrorCatalogPending
	}
	return &HeightSeedError{Code: code, Seeded: st.Seeded, Slots: st.Slots}
}

func (s *Session) markHeightSeedAdmitted() {
	if s == nil {
		return
	}
	s.heightSeedCatalogAdmitted.Store(true)
	s.heightSeedGateUntil.CompareAndSwap(0, time.Now().Add(heightSeedGate).UnixNano())
}

func (s *Session) startHeightSeedLoop() {
	if s == nil {
		return
	}
	s.heightSeedLoopOnce.Do(func() {
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan struct{})
		go func() {
			defer close(done)
			s.runHeightSeedLoop(ctx)
		}()
		s.mu.Lock()
		if s.heightSeedClosed {
			s.mu.Unlock()
			cancel()
			<-done
			return
		}
		s.heightSeedStop = cancel
		s.heightSeedDoneCh = done
		s.mu.Unlock()
	})
}

func (s *Session) stopHeightSeedLoop() {
	if s == nil {
		return
	}
	s.mu.Lock()
	s.heightSeedClosed = true
	stop := s.heightSeedStop
	done := s.heightSeedDoneCh
	s.mu.Unlock()
	if stop != nil {
		stop()
	}
	if done != nil {
		<-done
	}
	s.heightSeedSweeps.Wait()
}

func (s *Session) runHeightSeedLoop(ctx context.Context) {
	s.setHeightSeedPhase(seedPhaseCatalog)
	if err := s.WaitRouterCatalog(ctx); err != nil {
		logging.Debug("heightsync: seed stopped before catalog",
			heightsync.LogFieldSubsystem, "heightsync",
			"escrow", s.escrowID, "error", err)
		return
	}
	s.markHeightSeedAdmitted()
	s.setHeightSeedPhase(seedPhasePending)
	s.runHeightSeedUntil(ctx, true)
}

func (s *Session) runHeightSeedForeground(ctx context.Context) {
	s.setHeightSeedPhase(seedPhasePending)
	s.runHeightSeedUntil(ctx, false)
}

func (s *Session) runHeightSeedUntil(ctx context.Context, forever bool) {
	s.mu.Lock()
	if s.observedHeight != nil {
		s.mu.Unlock()
		s.setHeightSeedPhase(seedPhaseOK)
		s.heightSeedMissed.Store(false)
		return
	}
	clients := append([]HostClient(nil), s.clients...)
	escrow := s.escrowID
	s.mu.Unlock()
	logCursor := func() (uint64, uint64) {
		s.mu.Lock()
		defer s.mu.Unlock()
		hLast := uint64(0)
		if s.turnTracker != nil {
			hLast = s.turnTracker.LastCompletedHeight()
		}
		return s.nonce, hLast
	}

	targets := uniqueSeedTargets(clients)
	s.heightSeedMu.Lock()
	s.heightSeedSlotCount = len(targets)
	if s.heightSeedOK == nil {
		s.heightSeedOK = make(map[int]struct{})
	}
	if s.heightSeedLast == nil {
		s.heightSeedLast = make(map[int]seedSlotRecord)
	}
	s.heightSeedMu.Unlock()

	if len(targets) == 0 {
		s.setHeightSeedPhase(seedPhaseOK)
		s.heightSeedMissed.Store(false)
		return
	}

	logMutation := func(nonceBefore, hLastBefore uint64) {
		nonceAfter, hLastAfter := logCursor()
		if nonceAfter != nonceBefore || hLastAfter != hLastBefore {
			logging.Warn("heightsync: seed mutated log state",
				heightsync.LogFieldSubsystem, "heightsync",
				"escrow", escrow,
				"nonce_before", nonceBefore,
				"nonce_after", nonceAfter,
				"h_last_before", hLastBefore,
				"h_last_after", hLastAfter)
		}
	}
	observedHeight := func() uint64 {
		s.mu.Lock()
		defer s.mu.Unlock()
		h, _, _ := s.observedHeightLocked()
		return h
	}

	delay := heightSeedRetryInitial
	var lastIncompleteLog time.Time
	for {
		if ctx.Err() != nil {
			return
		}
		s.heightSeedMu.Lock()
		if s.heightSeedPhase.Load() == seedPhaseOK {
			s.heightSeedMu.Unlock()
			return
		}
		pending := unseededHeightTargets(targets, s.heightSeedOK)
		s.heightSeedMu.Unlock()
		if len(pending) == 0 {
			s.finishHeightSeedOK(escrow, targets, observedHeight)
			return
		}

		s.heightSeedMu.Lock()
		alreadySeeded := len(s.heightSeedOK)
		s.heightSeedMu.Unlock()
		nonceBefore, hLastBefore := logCursor()
		attemptCtx, cancel := heightSeedAttemptContext(ctx)
		out := fanHeightSeedUntil(attemptCtx, pending, func(seededThisRound int) bool {
			return heightSeedQuorum(alreadySeeded+seededThisRound, len(targets))
		})
		cancel()

		s.heightSeedMu.Lock()
		applySeedOutcomes(escrow, s.heightSeedOK, s.heightSeedLast, out)
		counts := countSeedVerdicts(targets, s.heightSeedOK, s.heightSeedLast)
		seeded := len(s.heightSeedOK)
		slots := len(targets)
		feasible := heightSeedQuorum(counts.anchored+counts.retryLater, slots)
		quorum := heightSeedQuorum(seeded, slots)
		misses := seedMissSummary(s.heightSeedLast)
		s.heightSeedMu.Unlock()
		s.heightSeedNotify()
		logMutation(nonceBefore, hLastBefore)

		if quorum {
			s.finishHeightSeedOK(escrow, targets, observedHeight)
			s.mu.Lock()
			if s.heightSeedClosed {
				s.mu.Unlock()
				return
			}
			s.heightSeedSweeps.Add(1)
			s.mu.Unlock()
			go func() {
				defer s.heightSeedSweeps.Done()
				sweepBeforeNonce, sweepBeforeHeight := logCursor()
				sweepCtx, sweepCancel := heightSeedAttemptContext(ctx)
				defer sweepCancel()
				sweepOut := fanHeightSeed(sweepCtx, targets)
				s.heightSeedMu.Lock()
				applySeedOutcomes(escrow, s.heightSeedOK, s.heightSeedLast, sweepOut)
				s.heightSeedMu.Unlock()
				logMutation(sweepBeforeNonce, sweepBeforeHeight)
			}()
			return
		}

		now := time.Now()
		gateFlipped := false
		if s.requireHeightSeed {
			if until := s.heightSeedGateUntil.Load(); until > 0 && now.After(time.Unix(0, until)) {
				gateFlipped = true
			}
		}
		if !feasible || gateFlipped {
			s.markHeightSeedMissed(escrow, seeded, slots, misses, !feasible)
		}

		if !forever && !feasible {
			return
		}

		if s.heightSeedPhase.Load() == seedPhaseMissed {
			if lastIncompleteLog.IsZero() || now.Sub(lastIncompleteLog) >= heightSeedIncompleteLogEvery {
				logging.Error("heightsync: seed_incomplete",
					heightsync.LogFieldSubsystem, "heightsync",
					"escrow", escrow,
					"seeded", seeded,
					"slots", slots,
					"misses", misses,
					"elapsed", seedElapsed(s.heightSeedGateUntil.Load(), now),
				)
				lastIncompleteLog = now
			}
			delay = heightSeedRetryMax
		} else {
			logging.Debug("heightsync: seed retry",
				heightsync.LogFieldSubsystem, "heightsync",
				"escrow", escrow,
				"sleep", delay.String(),
				"seeded", seeded,
				"slots", slots,
				"pending", len(pending),
				"misses", misses,
			)
		}

		sleep := delay
		if sleep > heightSeedRetryMax {
			sleep = heightSeedRetryMax
		}
		timer := time.NewTimer(sleep)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
		if delay < heightSeedRetryMax {
			delay *= 2
			if delay > heightSeedRetryMax {
				delay = heightSeedRetryMax
			}
		}
	}
}

func seedElapsed(gateUntilNs int64, now time.Time) time.Duration {
	if gateUntilNs == 0 {
		return 0
	}
	start := time.Unix(0, gateUntilNs).Add(-heightSeedGate)
	if now.Before(start) {
		return 0
	}
	return now.Sub(start)
}

func (s *Session) finishHeightSeedOK(escrow string, targets []seedTarget, observedHeight func() uint64) {
	s.heightSeedMu.Lock()
	seeded := len(s.heightSeedOK)
	slots := len(targets)
	s.heightSeedMu.Unlock()
	s.heightSeedMissed.Store(false)
	s.setHeightSeedPhase(seedPhaseOK)
	logging.Info("heightsync: seed_ok",
		heightsync.LogFieldSubsystem, "heightsync",
		"escrow", escrow,
		"seeded", seeded,
		"slots", slots,
		heightsync.LogFieldHeight, observedHeight(),
	)
}

func (s *Session) markHeightSeedMissed(escrow string, seeded, slots int, misses string, unreachable bool) {
	for {
		was := s.heightSeedPhase.Load()
		if was == seedPhaseOK {
			return
		}
		if s.heightSeedPhase.CompareAndSwap(was, seedPhaseMissed) {
			s.heightSeedMissed.Store(true)
			if was != seedPhaseMissed {
				logging.Error("heightsync: seed_missed",
					heightsync.LogFieldSubsystem, "heightsync",
					"escrow", escrow,
					"seeded", seeded,
					"slots", slots,
					"misses", misses,
					"unreachable", unreachable,
				)
			}
			s.heightSeedNotify()
			return
		}
	}
}

func (s *Session) setHeightSeedPhase(phase uint32) {
	for {
		prev := s.heightSeedPhase.Load()
		if prev == seedPhaseOK && phase != seedPhaseOK {
			return
		}
		if s.heightSeedPhase.CompareAndSwap(prev, phase) {
			if prev != phase {
				s.heightSeedNotify()
			}
			return
		}
	}
}

func (s *Session) heightSeedNotify() {
	s.heightSeedMu.Lock()
	defer s.heightSeedMu.Unlock()
	s.heightSeedNotifyLocked()
}

func (s *Session) heightSeedNotifyLocked() {
	if s.heightSeedWaiters != nil {
		close(s.heightSeedWaiters)
	}
	s.heightSeedWaiters = make(chan struct{})
}

func (s *Session) heightSeedWatchLocked() <-chan struct{} {
	if s.heightSeedWaiters == nil {
		s.heightSeedWaiters = make(chan struct{})
	}
	return s.heightSeedWaiters
}

func blockAckParticipantCounts(group []types.SlotAssignment, ackedSlots []uint32) (acked, total int) {
	if len(group) == 0 {
		return 0, 0
	}
	roster := make(map[string]struct{}, len(group))
	for _, slot := range group {
		roster[slot.ValidatorAddress] = struct{}{}
	}
	hit := make(map[string]struct{}, len(ackedSlots))
	for _, id := range ackedSlots {
		if int(id) >= len(group) {
			continue
		}
		addr := group[id].ValidatorAddress
		if _, ok := roster[addr]; !ok {
			continue
		}
		hit[addr] = struct{}{}
	}
	return len(hit), len(roster)
}

func uniqueSeedTargets(clients []HostClient) []seedTarget {
	seen := make(map[heightSyncSeeder]struct{})
	var targets []seedTarget
	for i, c := range clients {
		seeder, ok := c.(heightSyncSeeder)
		if !ok || seeder == nil {
			continue
		}
		if _, dup := seen[seeder]; dup {
			continue
		}
		seen[seeder] = struct{}{}
		targets = append(targets, seedTarget{slot: i, seeder: seeder})
	}
	return targets
}

func heightSeedQuorum(seeded, slots int) bool {
	return slots > 0 && seeded*2 >= slots
}

func ChatGateParticipantQuorum(group []types.SlotAssignment, ackedSlots []uint32) (open bool, acked, participants int) {
	acked, participants = blockAckParticipantCounts(group, ackedSlots)
	return heightSeedQuorum(acked, participants), acked, participants
}

type seedTarget struct {
	slot   int
	seeder heightSyncSeeder
}

type seedOutcome struct {
	slot int
	ok   bool
	err  error
}

type seedRoundCounts struct {
	anchored   int
	retryLater int
	declined   int
}

func heightSeedAttemptTimeout(ctx context.Context) time.Duration {
	timeout := transport.DefaultHeightSeedTimeout
	if dl, ok := ctx.Deadline(); ok {
		left := time.Until(dl)
		if left <= 0 {
			return 0
		}
		if left < timeout {
			return left
		}
	}
	return timeout
}

func heightSeedAttemptContext(ctx context.Context) (context.Context, context.CancelFunc) {
	timeout := heightSeedAttemptTimeout(ctx)
	if timeout <= 0 {
		timeout = time.Nanosecond
	}
	return context.WithTimeout(ctx, timeout)
}

func fanHeightSeed(ctx context.Context, targets []seedTarget) []seedOutcome {
	return fanHeightSeedUntil(ctx, targets, func(int) bool { return false })
}

func fanHeightSeedUntil(ctx context.Context, targets []seedTarget, isEnough func(seeded int) bool) []seedOutcome {
	ctx, cancel := context.WithCancel(ctx)
	results := make(chan seedOutcome, len(targets))
	var calls sync.WaitGroup
	for _, target := range targets {
		calls.Go(func() {
			ok, err := target.seeder.SeedHeightSync(ctx)
			results <- seedOutcome{slot: target.slot, ok: ok, err: err}
		})
	}
	out := make([]seedOutcome, 0, len(targets))
	seeded := 0
	for range targets {
		outcome := <-results
		out = append(out, outcome)
		if outcome.ok {
			seeded++
		}
		if isEnough(seeded) {
			break
		}
	}
	cancel()
	calls.Wait()
	return out
}

func classifySeedVerdict(ok bool, err error) (seedVerdict, string) {
	if ok {
		return seedAnchored, "ok"
	}
	if err == nil {
		return seedRetryLater, "omit"
	}
	if errors.Is(err, transport.ErrHTTPSessionRetired) {
		return seedDeclined, err.Error()
	}
	if status, code, _, ok := transport.ConnectApplicationStatus(err); ok {
		if seedHostDeclined(status, code) {
			return seedDeclined, err.Error()
		}
	}
	var status *transport.UpstreamStatusError
	if errors.As(err, &status) {
		if seedHostDeclined(status.StatusCode, status.DevshardError) {
			return seedDeclined, status.Error()
		}
	}
	return seedRetryLater, err.Error()
}

func seedHostDeclined(status int, devshardError string) bool {
	return status == http.StatusNotFound ||
		status == http.StatusNotImplemented ||
		status == http.StatusGone ||
		strings.EqualFold(strings.TrimSpace(devshardError), transport.DevshardErrorNotImplemented) ||
		strings.EqualFold(strings.TrimSpace(devshardError), transport.DevshardErrorHTTPSessionRetired)
}

func applySeedOutcomes(escrow string, okSlots map[int]struct{}, last map[int]seedSlotRecord, out []seedOutcome) {
	for _, r := range out {
		verdict, reason := classifySeedVerdict(r.ok, r.err)
		last[r.slot] = seedSlotRecord{verdict: verdict, reason: reason}
		if verdict == seedAnchored {
			okSlots[r.slot] = struct{}{}
		}
		logging.Debug("heightsync: seed slot",
			heightsync.LogFieldSubsystem, "heightsync",
			"escrow", escrow,
			"slot", r.slot,
			"verdict", verdict.String(),
			"error", reason)
	}
}

func countSeedVerdicts(targets []seedTarget, okSlots map[int]struct{}, last map[int]seedSlotRecord) seedRoundCounts {
	var counts seedRoundCounts
	counts.anchored = len(okSlots)
	for _, t := range targets {
		if _, ok := okSlots[t.slot]; ok {
			continue
		}
		rec, known := last[t.slot]
		if known && rec.verdict == seedDeclined {
			counts.declined++
			continue
		}
		counts.retryLater++
	}
	return counts
}

func seedMissSummary(last map[int]seedSlotRecord) string {
	if len(last) == 0 {
		return ""
	}
	parts := make([]string, 0, len(last))
	for slot, rec := range last {
		if rec.verdict == seedAnchored {
			continue
		}
		parts = append(parts, fmt.Sprintf("%d=%s:%s", slot, rec.verdict.String(), strings.TrimSpace(rec.reason)))
	}
	return strings.Join(parts, ";")
}

func unseededHeightTargets(targets []seedTarget, okSlots map[int]struct{}) []seedTarget {
	var pending []seedTarget
	for _, t := range targets {
		if _, ok := okSlots[t.slot]; !ok {
			pending = append(pending, t)
		}
	}
	return pending
}

func WithRequireHeightSeed(on bool) SessionOption {
	return func(sess *Session) { sess.requireHeightSeed = on }
}

func (s *Session) SetRequireHeightSeed(on bool) {
	if s == nil {
		return
	}
	s.requireHeightSeed = on
}

func (s *Session) SetDisableHeightSyncHeartbeat(on bool) {
	if s == nil {
		return
	}
	s.disableHeightSyncHeartbeat = on
}
