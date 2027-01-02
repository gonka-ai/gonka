package user

import (
	"context"
	"errors"
	"sort"
	"sync"
	"time"

	"devshard/heightsync"
	"devshard/host"
	"devshard/logging"
	"devshard/types"
)

const (
	heartbeatForceReason         = "heartbeat"
	heartbeatBackoffMaxIntervals = 8
	heartbeatSendTimeout         = 5 * time.Second
)

type composedDiff struct {
	diff    types.Diff
	hostIdx int
}

// See devshard/docs/height-sync-session.md, "Heartbeat turns".
func (s *Session) MaybeHeartbeat(ctx context.Context) error {
	if s == nil || s.disableHeightSyncHeartbeat {
		return nil
	}
	if s.sm != nil && s.sm.Phase() != types.PhaseActive {
		return nil
	}
	span, err := s.composeHeartbeatSpan()
	s.dispatchHeartbeatSpan(ctx, span)
	if err != nil {
		s.publishHeightSyncView()
		return err
	}
	err = s.flushHeartbeatAckRounds(ctx)
	s.publishHeightSyncView()
	return err
}

// See devshard/docs/height-sync-session.md, "Heartbeat turns".
func (s *Session) StartHeartbeatLoop() {
	if s == nil {
		return
	}
	s.startBootstrapSpan()
	if s.disableHeightSyncHeartbeat {
		logging.Info("heartbeat loop disabled", "subsystem", "heightsync",
			"escrow", s.escrowID)
		return
	}
	s.heartbeatLoopOnce.Do(func() {
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan struct{})
		go func() {
			defer close(done)
			s.runHeartbeatLoop(ctx)
		}()
		s.mu.Lock()
		if s.heartbeatClosed {
			s.mu.Unlock()
			cancel()
			<-done
			return
		}
		s.heartbeatStop = cancel
		s.heartbeatDone = done
		s.mu.Unlock()
	})
}

func (s *Session) StopHeartbeatLoop() {
	if s == nil {
		return
	}
	s.mu.Lock()
	s.heartbeatClosed = true
	stop := s.heartbeatStop
	done := s.heartbeatDone
	bootstrapStop := s.bootstrapStop
	bootstrapDone := s.bootstrapDone
	s.mu.Unlock()
	if stop != nil {
		stop()
	}
	if bootstrapStop != nil {
		bootstrapStop()
	}
	if done != nil {
		<-done
	}
	if bootstrapDone != nil {
		<-bootstrapDone
	}
}

// See devshard/docs/height-sync-session.md, "The opening span".
func (s *Session) startBootstrapSpan() {
	if s == nil {
		return
	}
	s.bootstrapOnce.Do(func() {
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan struct{})
		go func() {
			defer close(done)
			if err := s.WaitRouterCatalog(ctx); err != nil {
				logging.Debug("bootstrap span stopped before catalog", "subsystem", "heightsync",
					"escrow", s.escrowID, "error", err)
				return
			}
			s.markHeightSeedAdmitted()
			s.runBootstrapLoop(ctx)
		}()
		s.mu.Lock()
		if s.heartbeatClosed {
			s.mu.Unlock()
			cancel()
			<-done
			return
		}
		s.bootstrapStop = cancel
		s.bootstrapDone = done
		s.mu.Unlock()
	})
}

func (s *Session) runBootstrapLoop(ctx context.Context) {
	for {
		if err := s.sendBootstrapSpan(ctx); err != nil {
			logging.Debug("bootstrap span failed", "subsystem", "heightsync",
				"escrow", s.escrowID, "error", err)
		}
		if s.bootstrapSettled() {
			return
		}
		timer := time.NewTimer(s.bootstrapRetryInterval())
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
	}
}

func (s *Session) bootstrapSettled() bool {
	if s.sm == nil || s.sm.Phase() != types.PhaseActive {
		return true
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	hNow, _, ok := s.referenceStampLocked(s.nonce + 1)
	return ok && hNow != 0
}

func (s *Session) bootstrapRetryInterval() time.Duration {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.heartbeatIntervalLocked()
}

func (s *Session) heartbeatIntervalLocked() time.Duration {
	if s.heartbeat != nil {
		if cfg := s.heartbeat.Config().Interval; cfg > 0 {
			return cfg
		}
	}
	return heightsync.DefaultHeartbeatInterval
}

func (s *Session) refreshFloorForChat(ctx context.Context) error {
	if s == nil || s.sm == nil || s.sm.Phase() != types.PhaseActive {
		return nil
	}
	s.mu.Lock()
	_, mode := s.floorChatEvalLocked()
	s.mu.Unlock()
	switch mode {
	case floorRefreshBootstrap:
		return s.sendBootstrapSpan(ctx)
	case floorRefreshStale:
		s.mu.Lock()
		recent := s.floorSpanRecentLocked(s.nowLocked())
		s.mu.Unlock()
		if recent {
			return nil
		}
		span, err := s.composeSpan(true)
		s.dispatchHeartbeatSpan(ctx, span)
		if err != nil {
			s.publishHeightSyncView()
			return err
		}
		err = s.flushHeartbeatAckRounds(ctx)
		s.publishHeightSyncView()
		return err
	default:
		return nil
	}
}

func (s *Session) floorSpanRecentLocked(now time.Time) bool {
	if s.lastFloorSpanAt.IsZero() {
		return false
	}
	return now.Sub(s.lastFloorSpanAt) < s.heartbeatIntervalLocked()
}

func (s *Session) sendBootstrapSpan(ctx context.Context) error {
	if s == nil || s.sm == nil || s.sm.Phase() != types.PhaseActive {
		return nil
	}
	span, err := s.composeBootstrapOnly()
	s.dispatchHeartbeatSpan(ctx, span)
	if err != nil {
		s.publishHeightSyncView()
		return err
	}
	err = s.flushHeartbeatAckRounds(ctx)
	s.publishHeightSyncView()
	return err
}

func (s *Session) runHeartbeatLoop(ctx context.Context) {
	if err := s.WaitRouterCatalog(ctx); err != nil {
		logging.Debug("heartbeat loop stopped before catalog", "subsystem", "heightsync",
			"escrow", s.escrowID, "error", err)
		return
	}
	past := s.heartbeatDelay() <= time.Millisecond
	s.tickHeartbeat(ctx)
	delay := s.heartbeatDelayAfterTick(past)
	timer := time.NewTimer(delay)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
			past = s.heartbeatDelay() <= time.Millisecond
			s.tickHeartbeat(ctx)
			delay = s.heartbeatDelayAfterTick(past)
		case <-s.heartbeatPoke:
			delay = s.heartbeatDelay()
		}
		if !timer.Stop() {
			select {
			case <-timer.C:
			default:
			}
		}
		timer.Reset(delay)
	}
}

func (s *Session) tickHeartbeat(ctx context.Context) {
	if err := s.MaybeHeartbeat(ctx); err != nil {
		logging.Debug("heartbeat loop tick failed", "subsystem", "heightsync",
			"escrow", s.escrowID, "error", err)
	}
}

func (s *Session) heartbeatDelay() time.Duration {
	if s == nil || s.heartbeat == nil {
		return heightsync.DefaultHeartbeatInterval
	}
	return s.heartbeat.NextWake(s.now())
}

func (s *Session) heartbeatDelayAfterTick(alreadyPast bool) time.Duration {
	delay := s.heartbeatDelay()
	if delay > time.Millisecond || !alreadyPast {
		return delay
	}
	interval := heightsync.DefaultHeartbeatInterval
	if s != nil && s.heartbeat != nil {
		if cfg := s.heartbeat.Config().Interval; cfg > 0 {
			interval = cfg
		}
	}
	return interval
}

func (s *Session) now() time.Time {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.nowLocked()
}

func (s *Session) pokeHeartbeat() {
	if s == nil || s.heartbeatPoke == nil {
		return
	}
	select {
	case s.heartbeatPoke <- struct{}{}:
	default:
	}
}

func (s *Session) dispatchHeartbeatSpan(ctx context.Context, span []composedDiff) {
	if len(span) == 0 {
		return
	}
	var wg sync.WaitGroup
	for _, item := range span {
		wg.Add(1)
		go func(item composedDiff) {
			defer wg.Done()
			if err := s.sendComposedDiff(ctx, item); err != nil {
				logging.Warn("heartbeat span send failed", "subsystem", "heightsync",
					"escrow", s.escrowID, "nonce", item.diff.Nonce, "host", item.hostIdx, "error", err)
			}
		}(item)
	}
	wg.Wait()
}

func (s *Session) HeartbeatSkippedNoHeight() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.heartbeat == nil {
		return 0
	}
	return s.heartbeat.SkippedNoHeight()
}

func (s *Session) HeartbeatTurnovers() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.heartbeat.Turnovers()
}

func (s *Session) HeartbeatTurnTracker() *heightsync.TurnTracker {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.turnTracker
}

func (s *Session) timeoutFloorRoundInterval() time.Duration {
	if interval := s.sm.HeartbeatConfig().BlockTime; interval > 0 {
		return interval
	}
	return heightsync.DefaultBlockTime
}

func (s *Session) DriveTimeoutFloor(ctx context.Context) error {
	if s == nil || s.sm == nil || s.sm.Phase() != types.PhaseActive {
		return nil
	}
	interval := s.timeoutFloorRoundInterval()
	s.mu.Lock()
	now := time.Now()
	if !s.lastTimeoutFloorRound.IsZero() && now.Sub(s.lastTimeoutFloorRound) < interval {
		s.mu.Unlock()
		return nil
	}
	s.lastTimeoutFloorRound = now
	s.mu.Unlock()
	span, err := s.composeSpan(true)
	s.dispatchHeartbeatSpan(ctx, span)
	if err != nil {
		s.publishHeightSyncView()
		return err
	}
	err = s.flushHeartbeatAckRounds(ctx)
	s.publishHeightSyncView()
	return err
}

func (s *Session) composeHeartbeatSpan() ([]composedDiff, error) {
	return s.composeSpan(false)
}

func (s *Session) composeBootstrapOnly() ([]composedDiff, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	hNow, _, ok := s.referenceStampLocked(s.nonce + 1)
	if ok && hNow != 0 {
		return nil, nil
	}
	return s.composeBootstrapSpanLocked(s.nowLocked())
}

// See devshard/docs/height-sync-session.md, "The opening span".
func (s *Session) composeBootstrapSpanLocked(now time.Time) ([]composedDiff, error) {
	if !s.bootstrapSentAt.IsZero() && now.Before(s.bootstrapSentAt.Add(s.heartbeatIntervalLocked())) {
		return nil, nil
	}
	hNow, _, ok := s.referenceStampLocked(s.nonce + 1)
	if ok && hNow != 0 {
		return nil, nil
	}
	if resend, ok := s.bootstrapResendLocked(); ok {
		s.bootstrapSentAt = now
		s.bootstrapAckFlush = true
		logging.Info("bootstrap span resent", "subsystem", "heightsync",
			"escrow", s.escrowID, "turn_start", s.turnTracker.Latest().TurnStart,
			"unacked", len(resend))
		return resend, nil
	}

	slots := uint64(len(s.group))
	spanStart := s.nonce + 1
	prev := s.turnTracker.Latest()
	var prevStart uint64
	if prev != nil {
		prevStart = prev.TurnStart
	}
	vector := heightsync.ComposeSyncVector(uint32(slots), prev)
	spanTxs := s.heartbeat.BootstrapSpanTxs(slots, vector)
	if len(spanTxs) == 0 {
		return nil, nil
	}

	parked := s.detachNonAckPendingLocked()
	out := []composedDiff{}
	for _, hbTx := range spanTxs {
		diff, hostIdx, err := s.composeDiffLocked(context.Background(), []*types.DevshardTx{hbTx})
		if err != nil {
			s.restoreParkedPendingLocked(parked)
			return out, err
		}
		out = append(out, composedDiff{diff: diff, hostIdx: hostIdx})
	}
	s.restoreParkedPendingLocked(parked)
	s.heartbeatFlushLeft = 1
	s.bootstrapAckFlush = true
	s.bootstrapSentAt = now
	s.lastFloorSpanAt = now
	abandoned := s.heartbeat.OpenTurn(now)
	if abandoned {
		s.heartbeat.RecordCadence(heightsync.CadenceEvent{
			At:        now,
			Event:     heightsync.CadenceTurnAbandoned,
			TurnStart: prevStart,
			Reason:    string(heightsync.ReasonQuietSession),
		})
	}
	s.heartbeat.RecordCadence(heightsync.CadenceEvent{
		At:        now,
		Event:     heightsync.CadenceHeartbeatOpened,
		TurnStart: spanStart,
		Span:      len(spanTxs),
		Reason:    string(heightsync.ReasonQuietSession),
	})
	logging.Info("heartbeat span dispatched", "subsystem", "heightsync",
		"escrow", s.escrowID, "turn_start", spanStart,
		"height", uint64(0), "span", len(spanTxs), "reason", string(heightsync.ReasonQuietSession))
	return out, nil
}

func (s *Session) bootstrapResendLocked() ([]composedDiff, bool) {
	if s.turnTracker == nil || len(s.group) == 0 {
		return nil, false
	}
	rec := s.turnTracker.Latest()
	if rec == nil || rec.State != heightsync.TurnOpen || rec.HReq != 0 {
		return nil, false
	}
	slots := uint64(len(s.group))
	var out []composedDiff
	for n := rec.RequestSpan[0]; n <= rec.RequestSpan[1] && n <= s.nonce; n++ {
		if _, acked := rec.Acks[heightsync.SlotForNonce(n, slots)]; acked {
			continue
		}
		diffs, err := s.diffRangeLocked(n, n)
		if err != nil || len(diffs) != 1 {
			return nil, false
		}
		out = append(out, composedDiff{diff: diffs[0], hostIdx: int(n % slots)})
	}
	return out, true
}

func (s *Session) composeSpan(force bool) ([]composedDiff, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	now := s.nowLocked()
	hNow, hash, ok := s.referenceStampLocked(s.nonce + 1)
	if !ok || hNow == 0 {
		return s.composeBootstrapSpanLocked(now)
	}

	if rec := s.turnTracker.Latest(); rec != nil && rec.State != heightsync.TurnOpen {
		if rec.State == heightsync.TurnDegraded && s.heartbeat.TurnOpen() {
			s.heartbeat.RecordCadence(heightsync.CadenceEvent{
				At:        now,
				Event:     heightsync.CadenceTurnSettledDegraded,
				TurnStart: rec.TurnStart,
				HRef:      rec.HReq,
				Outcome:   rec.State.String(),
			})
		}
		s.heartbeat.SettleTurn()
	}

	due, reason := s.heartbeat.Due(now, hNow)
	if force && !due && !s.heartbeat.TurnOpen() {
		due, reason = true, heightsync.ReasonQuietSession
	}
	if !due {
		s.heartbeat.MaybeRecordDischarged(now, hNow)
		return nil, nil
	}

	drain, err := s.drainUnpinnedPendingLocked()
	if err != nil {
		return drain, err
	}

	hNow, hash, ok = s.referenceStampLocked(s.nonce + 1)
	if !ok || hNow == 0 {
		return drain, nil
	}
	stampTime, err := s.resolveStampTimeLocked(hNow, hash, s.floorStampCandidateLocked(s.nonce+1, hNow))
	if err != nil {
		return drain, err
	}

	slots := uint64(len(s.group))
	spanStart := s.nonce + 1
	prev := s.turnTracker.Latest()
	var prevStart uint64
	if prev != nil {
		prevStart = prev.TurnStart
	}
	vector := heightsync.ComposeSyncVector(uint32(slots), prev)
	spanTxs := s.heartbeat.SpanTxs(hNow, hash, slots, reason, vector)
	if len(spanTxs) == 0 {
		return drain, nil
	}
	for _, tx := range spanTxs {
		if hb := tx.GetHeartbeat(); hb != nil {
			hb.ObservedTimeMs = stampTime
		}
	}

	out := drain
	for i, hbTx := range spanTxs {
		extra := []*types.DevshardTx{hbTx}
		if i == 0 {
			force := s.heartbeatForceTxLocked(s.nonce + 1)
			if force != nil {
				extra = []*types.DevshardTx{force, hbTx}
			}
		}
		diff, hostIdx, err := s.composeDiffLocked(context.Background(), extra)
		if err != nil {
			return out, err
		}
		out = append(out, composedDiff{diff: diff, hostIdx: hostIdx})
	}
	s.heartbeatFlushLeft = 1
	s.lastFloorSpanAt = now
	abandoned := s.heartbeat.OpenTurn(now)
	if abandoned {
		s.heartbeat.RecordCadence(heightsync.CadenceEvent{
			At:        now,
			Event:     heightsync.CadenceTurnAbandoned,
			TurnStart: prevStart,
			HRef:      hNow,
			Reason:    string(reason),
		})
	}
	s.heartbeat.RecordCadence(heightsync.CadenceEvent{
		At:        now,
		Event:     heightsync.CadenceHeartbeatOpened,
		TurnStart: spanStart,
		HRef:      hNow,
		Span:      len(spanTxs),
		Reason:    string(reason),
	})
	if s.anchors != nil {
		s.anchors.Record(hNow, heightsync.AnchorKindHeartbeat)
		s.anchors.ObserveTip(hNow)
	}
	logging.Info("heartbeat span dispatched", "subsystem", "heightsync",
		"escrow", s.escrowID, "turn_start", spanStart,
		"height", hNow, "span", len(spanTxs), "drain", len(drain), "reason", string(reason))
	return out, nil
}

func (s *Session) drainUnpinnedPendingLocked() ([]composedDiff, error) {
	var out []composedDiff
	limit := len(s.pendingTxs) + 1
	for i := 0; i < limit; i++ {
		candidates, _ := s.splitPendingForComposeLocked(nil)
		if len(candidates) == 0 {
			return out, nil
		}
		before := len(s.pendingTxs)
		diff, hostIdx, err := s.composeDiffLockedInclude(context.Background(), nil, nil, 0, true)
		if err != nil {
			return out, err
		}
		if diff.Nonce == 0 {
			if len(s.pendingTxs) >= before {
				return out, nil
			}
			continue
		}
		out = append(out, composedDiff{diff: diff, hostIdx: hostIdx})
	}
	return out, nil
}

func (s *Session) flushHeartbeatAckRounds(ctx context.Context) error {
	if s == nil || !s.ackFlushInFlight.CompareAndSwap(false, true) {
		return nil
	}
	defer s.ackFlushInFlight.Store(false)
	defer func() {
		s.mu.Lock()
		s.bootstrapAckFlush = false
		s.mu.Unlock()
	}()
	maxRounds := len(s.group) + 1
	for i := 0; i < maxRounds; i++ {
		s.mu.Lock()
		var parked parkedPending
		if s.bootstrapAckFlush {
			parked = s.detachNonAckPendingLocked()
		}
		need := s.heartbeatFlushLeft > 0 || s.hasPendingHeightAckLocked()
		open := false
		if rec := s.turnTracker.Latest(); rec != nil && rec.State == heightsync.TurnOpen {
			open = true
		}
		if !need || !open {
			s.restoreParkedPendingLocked(parked)
			s.mu.Unlock()
			return nil
		}
		diff, hostIdx, err := s.composeDiffLocked(ctx, nil)
		s.restoreParkedPendingLocked(parked)
		if err != nil {
			s.mu.Unlock()
			return err
		}
		if s.heartbeatFlushLeft > 0 {
			s.heartbeatFlushLeft--
		}
		s.mu.Unlock()
		if err := s.sendComposedDiff(ctx, composedDiff{diff: diff, hostIdx: hostIdx}); err != nil {
			return err
		}
	}
	return nil
}

type indexedPending struct {
	tx    *types.DevshardTx
	index int
}

type parkedPending struct {
	parked []indexedPending
	ackAt  []indexedPending
}

func (s *Session) detachNonAckPendingLocked() parkedPending {
	if len(s.pendingTxs) == 0 {
		return parkedPending{}
	}
	acks := make([]*types.DevshardTx, 0, len(s.pendingTxs))
	var split parkedPending
	for i, tx := range s.pendingTxs {
		if tx == nil {
			continue
		}
		if tx.GetHeightAck() != nil {
			acks = append(acks, tx)
			split.ackAt = append(split.ackAt, indexedPending{tx: tx, index: i})
			continue
		}
		split.parked = append(split.parked, indexedPending{tx: tx, index: i})
	}
	s.pendingTxs = acks
	s.reindexPendingLocked()
	return split
}

func (s *Session) restoreParkedPendingLocked(split parkedPending) {
	if len(split.parked) == 0 {
		return
	}
	surviving := make(map[*types.DevshardTx]struct{}, len(s.pendingTxs))
	for _, tx := range s.pendingTxs {
		if tx != nil {
			surviving[tx] = struct{}{}
		}
	}
	merged := make([]indexedPending, 0, len(split.parked)+len(split.ackAt))
	seen := make(map[*types.DevshardTx]struct{}, len(split.ackAt))
	for _, ack := range split.ackAt {
		if _, ok := surviving[ack.tx]; !ok {
			continue
		}
		merged = append(merged, ack)
		seen[ack.tx] = struct{}{}
	}
	merged = append(merged, split.parked...)
	sort.SliceStable(merged, func(i, j int) bool {
		return merged[i].index < merged[j].index
	})
	out := make([]*types.DevshardTx, 0, len(merged)+len(s.pendingTxs))
	for _, item := range merged {
		out = append(out, item.tx)
	}
	for _, tx := range s.pendingTxs {
		if tx == nil {
			continue
		}
		if _, ok := seen[tx]; ok {
			continue
		}
		out = append(out, tx)
	}
	s.pendingTxs = out
	s.reindexPendingLocked()
}

func (s *Session) reindexPendingLocked() {
	clear(s.pendingTxKeys)
	for _, tx := range s.pendingTxs {
		if key := devshardTxKey(tx); key != "" {
			s.pendingTxKeys[key] = struct{}{}
		}
	}
}

func (s *Session) heartbeatForceTxLocked(nonce uint64) *types.DevshardTx {
	slots := s.heightSyncForceSlotsLocked()
	k := s.heightSyncK
	if k == 0 {
		k = 10
	}
	if k < slots {
		k = slots
	}
	if s.sm.HeightSyncForcedTurnActive(nonce) {
		return nil
	}
	return &types.DevshardTx{Tx: &types.DevshardTx_ForceHeightSyncTurn{
		ForceHeightSyncTurn: &types.MsgForceHeightSyncTurn{
			TriggerNonce: nonce,
			EndNonce:     nonce + slots - 1,
			AnchorK:      k,
			SlotsNum:     slots,
			Reason:       heartbeatForceReason,
		},
	}}
}

func (s *Session) hasPendingHeightAckLocked() bool {
	for _, tx := range s.pendingTxs {
		if tx != nil && tx.GetHeightAck() != nil {
			return true
		}
	}
	return false
}

// See devshard/docs/height-sync-session.md, "The sequencer is not a height source".
func (s *Session) referenceStampLocked(nonce uint64) (uint64, []byte, bool) {
	if !s.sm.HeightSyncFloorReady() {
		return 0, nil, false
	}
	floor, floorHash, known := s.sm.HeightSyncFloorAsOf(nonce)
	if !known || floor == 0 || !heightsync.StampPresent(floorHash) {
		return 0, nil, false
	}
	return floor, floorHash, true
}

func (s *Session) observedHeightLocked() (uint64, []byte, bool) {
	if s.observedHeight != nil {
		return s.observedHeight()
	}
	for _, c := range s.clients {
		if src, ok := c.(interface {
			ObservedStampNow() (uint64, []byte, bool)
		}); ok {
			h, hash, ok := src.ObservedStampNow()
			if ok && h > 0 {
				return h, hash, true
			}
			continue
		}
		src, ok := c.(interface{ ObservedHeightNow() (uint64, bool) })
		if !ok {
			continue
		}
		h, ok := src.ObservedHeightNow()
		if ok && h > 0 {
			return h, nil, true
		}
	}
	return 0, nil, false
}

func (s *Session) sendComposedDiff(ctx context.Context, item composedDiff) error {
	s.mu.Lock()
	backedOff := s.nowLocked().Before(s.heartbeatRetryAt[item.hostIdx])
	s.mu.Unlock()
	if backedOff {
		return nil
	}

	catchUp, err := s.catchUpForSend(ctx, item.hostIdx, item.diff.Nonce)
	if err != nil {
		logging.Warn("heartbeat catch-up failed", "subsystem", "heightsync",
			"escrow", s.escrowID, "nonce", item.diff.Nonce, "host", item.hostIdx, "error", err)
		return nil
	}

	sendCtx, cancel := context.WithTimeout(ctx, heartbeatSendTimeout)
	resp, err := s.clients[item.hostIdx].Send(sendCtx, host.HostRequest{
		Diffs:            catchUp,
		Nonce:            item.diff.Nonce,
		HeightSyncEscrow: s.heightSyncEscrowHints(),
	}, nil, nil)
	cancel()
	if err != nil {
		backoff := s.noteHeartbeatSendFailure(item.hostIdx)
		logging.Warn("heartbeat send failed", "subsystem", "heightsync",
			"escrow", s.escrowID, "nonce", item.diff.Nonce, "host", item.hostIdx,
			"catch_up", len(catchUp), "timed_out", errors.Is(err, context.DeadlineExceeded),
			"backoff", backoff, "error", err)
		return nil
	}
	s.mu.Lock()
	err = s.processResponse(item.hostIdx, resp, item.diff.Nonce)
	s.mu.Unlock()
	s.publishHeightSyncView()
	return err
}

func (s *Session) noteHeartbeatSendFailure(hostIdx int) time.Duration {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.heartbeatSendFailures[hostIdx]++
	backoff := heartbeatBackoff(s.heartbeatSendFailures[hostIdx], s.heartbeat.Config().Interval)
	s.heartbeatRetryAt[hostIdx] = s.nowLocked().Add(backoff)
	return backoff
}

func heartbeatBackoff(consecutiveFailures int, interval time.Duration) time.Duration {
	if consecutiveFailures < 2 {
		return 0
	}
	intervals := min(1<<min(consecutiveFailures-2, 30), heartbeatBackoffMaxIntervals)
	return time.Duration(intervals) * interval
}

func (s *Session) clearHeartbeatBackoffLocked(hostIdx int) {
	if hostIdx < 0 || hostIdx >= len(s.heartbeatSendFailures) {
		return
	}
	s.heartbeatSendFailures[hostIdx] = 0
	s.heartbeatRetryAt[hostIdx] = time.Time{}
}
