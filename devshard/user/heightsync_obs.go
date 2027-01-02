package user

import (
	"strings"
	"time"

	"devshard/heightsync"
	"devshard/host"
	"devshard/transport"
	"devshard/types"
)

const heightSyncDefaultMinPublish = 100 * time.Millisecond

type heightSyncPublished struct {
	seq  uint64
	view heightsync.OperatorView
}

// See devshard/docs/height-sync-session.md, "Heartbeat turns".
func (s *Session) CachedHeightSyncView() heightsync.OperatorView {
	if s == nil {
		return heightsync.OperatorView{}
	}
	if p := s.heightSyncView.Load(); p != nil {
		return p.view
	}
	return heightsync.OperatorView{}
}

func (s *Session) HeightSyncWired() bool {
	return s != nil && s.heightSyncWired.Load()
}

func (s *Session) publishHeightSyncView() {
	if s == nil || !s.heightSyncWired.Load() {
		return
	}
	s.heightSyncDirty.Store(true)
	s.publishHeightSyncViewOpt(false)
}

func (s *Session) publishHeightSyncViewOffPath() {
	if s == nil || !s.heightSyncWired.Load() {
		return
	}
	s.heightSyncDirty.Store(true)
	if !s.heightSyncPublishMu.TryLock() {
		return
	}
	defer s.heightSyncPublishMu.Unlock()
	s.armHeightSyncFlushLocked(s.heightSyncPublishInterval())
}

func (s *Session) unlockHeightSyncPublish() {
	s.heightSyncPublishMu.Unlock()
	if s.heightSyncDirty.Load() && s.heightSyncPublishMu.TryLock() {
		s.armHeightSyncFlushLocked(s.heightSyncPublishInterval())
		s.heightSyncPublishMu.Unlock()
	}
}

func (s *Session) heightSyncPublishInterval() time.Duration {
	configured := s.heightSyncMinPublishNs.Load()
	if configured == 0 {
		return heightSyncDefaultMinPublish
	}
	return max(time.Duration(configured), 0)
}

func (s *Session) publishHeightSyncViewForce() {
	if s == nil || !s.heightSyncWired.Load() {
		return
	}
	s.heightSyncDirty.Store(true)
	s.publishHeightSyncViewOpt(true)
}

func (s *Session) publishHeightSyncViewOpt(force bool) {
	if s == nil || !s.heightSyncWired.Load() {
		return
	}

	s.heightSyncPublishMu.Lock()
	defer s.unlockHeightSyncPublish()

	if !force {
		if !s.heightSyncDirty.Load() {
			return
		}
		if minNs := s.heightSyncPublishInterval().Nanoseconds(); minNs > 0 {
			now := time.Now().UnixNano()
			if last := s.heightSyncLastPubNs.Load(); last > 0 && now-last < minNs {
				s.armHeightSyncFlushLocked(time.Duration(minNs - (now - last)))
				return
			}
		}
	}

	s.heightSyncDirty.Store(false)
	view := s.SnapshotHeightSync()
	seq := s.heightSyncPubSeq.Add(1)
	next := &heightSyncPublished{seq: seq, view: view}

	for {
		cur := s.heightSyncView.Load()
		if cur != nil && cur.seq >= seq {
			s.heightSyncDirty.Store(true)
			return
		}
		if s.heightSyncView.CompareAndSwap(cur, next) {
			s.heightSyncLastPubNs.Store(time.Now().UnixNano())
			s.heightSyncPubCount.Add(1)
			return
		}
	}
}

func (s *Session) armHeightSyncFlushLocked(d time.Duration) {
	if s.heightSyncFlushClosed || s.heightSyncFlush != nil {
		return
	}
	if d <= 0 {
		d = time.Millisecond
	}
	s.heightSyncFlush = time.AfterFunc(d, func() {
		s.heightSyncPublishMu.Lock()
		s.heightSyncFlush = nil
		closed := s.heightSyncFlushClosed
		s.heightSyncPublishMu.Unlock()
		if closed {
			return
		}
		s.publishHeightSyncViewOpt(false)
	})
}

func (s *Session) stopHeightSyncFlush() {
	if s == nil {
		return
	}
	s.heightSyncPublishMu.Lock()
	s.heightSyncFlushClosed = true
	t := s.heightSyncFlush
	s.heightSyncFlush = nil
	s.heightSyncPublishMu.Unlock()
	if t != nil {
		t.Stop()
	}
}

func (s *Session) SnapshotHeightSync() heightsync.OperatorView {
	if s == nil {
		return heightsync.OperatorView{}
	}
	s.mu.Lock()
	now := s.nowLocked()
	cfg := s.heartbeat.Config()
	view := heightsync.OperatorView{
		DevshardID:           s.escrowID,
		Now:                  now,
		Freshness:            s.peerTipsFreshnessLocked(),
		IdleTimeout:          cfg.IdleTimeout,
		AckDeadlineBlocks:    cfg.AckDeadlineBlocks,
		AbandonedTurns:       uint64(s.heartbeat.AbandonedTurns()),
		SecondsSinceTurnover: s.heartbeat.SinceTurnover(now).Seconds(),
		Overlap:              s.overlap,
	}
	h, _, ok := s.observedHeightLocked()
	if ok {
		view.GatewayTip = h
	}
	view.Slots = make([]heightsync.SlotIdentity, len(s.group))
	view.Contacts = make([]heightsync.SlotContact, len(s.group))
	for i, slot := range s.group {
		view.Slots[i] = heightsync.SlotIdentity{Slot: slot.SlotID, ParticipantKey: slot.ValidatorAddress}
		contact := heightsync.SlotContact{Slot: slot.SlotID}
		if i < len(s.lastContact) && !s.lastContact[i].IsZero() {
			contact.LastAt = s.lastContact[i]
			contact.SinceContact = now.Sub(s.lastContact[i])
		}
		view.Contacts[i] = contact
		if bits := s.lastPeerSeen[slot.SlotID]; len(bits) > 0 {
			cp := append([]byte(nil), bits...)
			view.PeerSeen = append(view.PeerSeen, heightsync.PeerSeenRow{
				Observer: slot.SlotID,
				Bits:     cp,
				Count:    heightsync.PeerSeenPopcount(cp, uint32(len(s.group))),
			})
		}
		if st, ok := s.lastSyncState[slot.SlotID]; ok {
			view.SyncStates = append(view.SyncStates, heightsync.SlotSyncState{Slot: slot.SlotID, State: st})
		}
	}
	tips := s.peerTipsLocked()
	anchors := s.anchors
	s.mu.Unlock()

	view.CadenceEvents, view.CadenceCounts = s.heartbeat.CadenceSnapshot()
	if view.CadenceCounts == nil {
		view.CadenceCounts = map[string]uint64{}
	}

	if tips != nil {
		origin := tips.PerOriginator(now)
		byKey := make(map[string]transport.OriginTipView, len(origin))
		for _, t := range origin {
			byKey[strings.TrimSpace(t.Originator)] = t
		}
		view.Tips = make([]heightsync.OriginTip, 0, len(view.Slots))
		for _, slot := range view.Slots {
			tip, ok := byKey[strings.TrimSpace(slot.ParticipantKey)]
			if !ok {
				continue
			}
			withinBudget := view.Freshness <= 0 || tip.Age <= view.Freshness
			fresh := tip.Eligible && tip.ObservedAtKnown && withinBudget
			view.Tips = append(view.Tips, heightsync.OriginTip{
				Slot:       slot.Slot,
				Originator: slot.ParticipantKey,
				Height:     uint64(tip.Height),
				Age:        tip.Age,
				Verified:   tip.Verified,
				Fresh:      fresh && tip.Height > 0,
				AgeKnown:   tip.ObservedAtKnown,
			})
		}
	}

	if anchors != nil {
		var late, future uint64
		view.AnchorsLastSealed, view.DebugHeights, view.BlocksWithoutAnchor, late, future, view.AnchorsPerBlock, view.TurnoversPerBlock = anchors.Snapshot()
		view.AnchorsLate = late
		view.AnchorsFuture = future
	}
	return view
}

func (s *Session) noteGatewayTipLocked() {
	if s.anchors == nil {
		return
	}
	h, _, ok := s.observedHeightLocked()
	if ok && h > 0 {
		s.anchors.ObserveTip(h)
	}
}

func (s *Session) peerTipsFreshnessLocked() time.Duration {
	if tips := s.peerTipsLocked(); tips != nil && tips.Freshness > 0 {
		return tips.Freshness
	}
	return heightsync.DefaultOriginatorFreshness
}

func (s *Session) peerTipsLocked() *transport.HeightSyncPeerTips {
	if s.peerTips != nil {
		return s.peerTips
	}
	for _, c := range s.clients {
		if hc, ok := c.(interface {
			HeightSyncPeerTips() *transport.HeightSyncPeerTips
		}); ok {
			if pt := hc.HeightSyncPeerTips(); pt != nil {
				s.peerTips = pt
				return pt
			}
		}
	}
	return nil
}

func (s *Session) noteContactLocked(hostIdx int, at time.Time) {
	if hostIdx < 0 || hostIdx >= len(s.lastContact) {
		return
	}
	s.lastContact[hostIdx] = at
	s.clearHeartbeatBackoffLocked(hostIdx)
}

func (s *Session) noteAckObsLocked(ack *types.MsgHeightAck) {
	if ack == nil {
		return
	}
	if !s.knownSlotLocked(ack.SlotId) {
		return
	}
	slotsNum := uint32(len(s.group))
	if len(ack.PeerSeen) > 0 && heightsync.PeerSeenByteLenValid(ack.PeerSeen, slotsNum) {
		s.lastPeerSeen[ack.SlotId] = append([]byte(nil), ack.PeerSeen...)
	}
	s.lastSyncState[ack.SlotId] = ack.SyncState.String()
	if s.anchors != nil && ack.ObservedHeight > 0 {
		s.anchors.Record(ack.ObservedHeight, heightsync.AnchorKindResponse)
	}
}

func (s *Session) knownSlotLocked(slot uint32) bool {
	for _, g := range s.group {
		if g.SlotID == slot {
			return true
		}
	}
	return false
}

func (s *Session) noteOverlapLocked(resp *host.HostResponse) {
	if resp == nil {
		return
	}
	s.overlap.Total++
	if resp.HasEnvelope {
		s.overlap.WithSection++
	}
	hasStamp := heightsync.StampPresent(resp.ObservedBlockHash)
	if hasStamp {
		s.overlap.WithStamp++
	}
	if resp.HasEnvelope && hasStamp && resp.EnvelopeHeight == resp.ObservedHeight {
		s.overlap.Agreed++
	}
}

func (s *Session) SetHeightSyncPeerTips(tips *transport.HeightSyncPeerTips) {
	if s == nil {
		return
	}
	s.mu.Lock()
	s.peerTips = tips
	s.mu.Unlock()
	if tips != nil {
		s.heightSyncWired.Store(true)
		s.publishHeightSyncViewForce()
	}
}

func (s *Session) NoteHeightSyncContact(hostIdx int, at time.Time) {
	if s == nil {
		return
	}
	s.mu.Lock()
	s.noteContactLocked(hostIdx, at)
	s.mu.Unlock()
	s.publishHeightSyncView()
}

func (s *Session) NoteExchangeOverlap(hasSection, hasStamp, agreed bool) {
	if s == nil {
		return
	}
	s.mu.Lock()
	s.overlap.Total++
	if hasSection {
		s.overlap.WithSection++
	}
	if hasStamp {
		s.overlap.WithStamp++
	}
	if agreed {
		s.overlap.Agreed++
	}
	s.mu.Unlock()
	s.publishHeightSyncView()
}

func (s *Session) TestingOnlyHoldMu() (release func()) {
	s.mu.Lock()
	return s.mu.Unlock
}

func (s *Session) TestingOnlyHeightSyncPublishCount() uint64 {
	if s == nil {
		return 0
	}
	return s.heightSyncPubCount.Load()
}

func (s *Session) TestingOnlySetHeightSyncMinPublish(d time.Duration) {
	if s == nil {
		return
	}
	if d < 0 {
		s.heightSyncMinPublishNs.Store(-1)
		return
	}
	if d == 0 {
		s.heightSyncMinPublishNs.Store(0)
		return
	}
	s.heightSyncMinPublishNs.Store(d.Nanoseconds())
}

func (s *Session) TestingOnlyFlushHeightSyncView() {
	if s == nil {
		return
	}
	s.publishHeightSyncViewForce()
}

func (s *Session) HeartbeatCadence() []heightsync.CadenceEvent {
	if s == nil {
		return nil
	}
	events, _ := s.heartbeat.CadenceSnapshot()
	return events
}
