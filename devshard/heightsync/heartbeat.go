package heightsync

import (
	"sync"
	"time"

	"devshard/types"
)

type HeartbeatReason string

const (
	ReasonHeightCadence HeartbeatReason = "height_cadence"
	ReasonQuietSession  HeartbeatReason = "quiet_session"
	ReasonForced        HeartbeatReason = "forced"
	ReasonCPoCBand      HeartbeatReason = "cpoc_band"
	ReasonNoHeight      HeartbeatReason = "no_height"
	ReasonTurnTimeout   HeartbeatReason = "turn_timeout"
)

// See devshard/docs/height-sync-implementation.md#what-counts-as-a-turnover.
type Heartbeat struct {
	mu sync.Mutex

	cfg    HeartbeatConfig
	quorum int

	skippedNoHeight int

	claimed      map[uint32]struct{}
	lastTurnover time.Time
	turnOpenedAt time.Time
	turnOpen     bool
	turnovers    int
	abandoned    int

	lastTurnoverFromStamp bool
	onTurnover            func()
	lastLimited           map[CadenceEventKind]time.Time
	ring                  cadenceRing
	cadenceTotals         map[CadenceEventKind]uint64
	skippedRealTraffic    int
}

func NewHeartbeat(cfg HeartbeatConfig) *Heartbeat {
	return &Heartbeat{
		cfg:           cfg.withDefaults(),
		quorum:        1,
		claimed:       make(map[uint32]struct{}),
		ring:          newCadenceRing(DefaultCadenceRingCapacity),
		cadenceTotals: make(map[CadenceEventKind]uint64),
	}
}

func (h *Heartbeat) SetRoster(slotsNum uint64, quorum int) {
	if h == nil {
		return
	}
	if slotsNum == 0 {
		slotsNum = 1
	}
	if quorum <= 0 {
		quorum = QuorumForRoster(int(slotsNum))
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	h.quorum = quorum
}

func (h *Heartbeat) Config() HeartbeatConfig {
	if h == nil {
		return DefaultHeartbeatConfig()
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.cfg
}

func (h *Heartbeat) SkippedNoHeight() int {
	if h == nil {
		return 0
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.skippedNoHeight
}

func (h *Heartbeat) SkippedRealTraffic() int {
	if h == nil {
		return 0
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.skippedRealTraffic
}

func (h *Heartbeat) Turnovers() int {
	if h == nil {
		return 0
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.turnovers
}

func (h *Heartbeat) AbandonedTurns() int {
	if h == nil {
		return 0
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.abandoned
}

func (h *Heartbeat) SinceTurnover(now time.Time) time.Duration {
	if h == nil {
		return 0
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.lastTurnover.IsZero() {
		return 0
	}
	return now.Sub(h.lastTurnover)
}

// See devshard/docs/height-sync-implementation.md#opening-abandoning-and-settling-a-turn.
func (h *Heartbeat) Due(now time.Time, hNow uint64) (bool, HeartbeatReason) {
	if h == nil {
		h = NewHeartbeat(DefaultHeartbeatConfig())
	}
	h.mu.Lock()
	due, reason, logEv := h.dueLocked(now, hNow)
	h.mu.Unlock()
	if reason == ReasonNoHeight {
		IncHeartbeatSkipped("no_height")
	}
	if logEv != nil {
		logCadence(*logEv)
	}
	return due, reason
}

func (h *Heartbeat) dueLocked(now time.Time, hNow uint64) (bool, HeartbeatReason, *CadenceEvent) {
	if hNow == 0 {
		h.skippedNoHeight++
		ev, sampled := h.recordCadenceLocked(CadenceEvent{
			At:     now,
			Event:  CadenceSkippedNoHeight,
			Reason: string(ReasonNoHeight),
			Quorum: h.quorum,
		})
		if !sampled {
			return false, ReasonNoHeight, nil
		}
		return false, ReasonNoHeight, &ev
	}
	if h.turnOpen {
		if now.Sub(h.turnOpenedAt) < h.cfg.TurnTimeout {
			return false, "", nil
		}
		return true, ReasonTurnTimeout, nil
	}
	if h.lastTurnover.IsZero() || now.Sub(h.lastTurnover) >= h.cfg.Interval {
		return true, ReasonQuietSession, nil
	}
	return false, "", nil
}

const minHeartbeatWake = time.Millisecond

func (h *Heartbeat) SetTurnoverWake(fn func()) {
	if h == nil {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	h.onTurnover = fn
}

// See devshard/docs/height-sync-implementation.md#producer-wake-up.
func (h *Heartbeat) NextWake(now time.Time) time.Duration {
	if h == nil {
		return DefaultHeartbeatInterval
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	var deadline time.Time
	switch {
	case h.turnOpen:
		deadline = h.turnOpenedAt.Add(h.cfg.TurnTimeout)
		if poll := now.Add(h.cfg.Interval); poll.Before(deadline) {
			deadline = poll
		}
	case !h.lastTurnover.IsZero():
		deadline = h.lastTurnover.Add(h.cfg.Interval)
	default:
		deadline = now.Add(h.cfg.Interval)
	}
	d := deadline.Sub(now)
	if d < minHeartbeatWake {
		return minHeartbeatWake
	}
	return d
}

func (h *Heartbeat) Deadline(now time.Time) time.Time {
	if h == nil {
		h = NewHeartbeat(DefaultHeartbeatConfig())
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	from := h.lastTurnover
	if from.IsZero() {
		from = now
	}
	return from.Add(h.cfg.TurnoverBudget())
}

func (h *Heartbeat) OpenTurn(at time.Time) (abandoned bool) {
	if h == nil {
		return false
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.turnOpen {
		h.abandoned++
		abandoned = true
	}
	h.turnOpen = true
	h.turnOpenedAt = at
	h.claimed = make(map[uint32]struct{})
	return abandoned
}

func (h *Heartbeat) TurnOpen() bool {
	if h == nil {
		return false
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.turnOpen
}

func (h *Heartbeat) LastTurnoverFromStamp() bool {
	if h == nil {
		return false
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.lastTurnoverFromStamp
}

func (h *Heartbeat) Quorum() int {
	if h == nil {
		return 0
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.quorum
}

func (h *Heartbeat) SettleTurn() {
	if h == nil {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	h.turnOpen = false
	h.turnOpenedAt = time.Time{}
	h.claimed = make(map[uint32]struct{})
}

// See devshard/docs/height-sync-implementation.md#host-stamps-raise-the-floor-sequencer-stamps-never-do.
func (h *Heartbeat) NoteClaim(slot uint32, at time.Time) (turnover bool) {
	return h.noteClaim(slot, at, false)
}

func (h *Heartbeat) NoteStamp(slot uint32, at time.Time) (turnover bool) {
	return h.noteClaim(slot, at, true)
}

func (h *Heartbeat) noteClaim(slot uint32, at time.Time, stamp bool) (turnover bool) {
	if h == nil {
		return false
	}
	h.mu.Lock()
	if h.claimed == nil {
		h.claimed = make(map[uint32]struct{})
	}
	h.claimed[slot] = struct{}{}
	if len(h.claimed) < h.quorum {
		h.mu.Unlock()
		return false
	}
	h.lastTurnover = at
	h.turnOpen = false
	h.turnOpenedAt = time.Time{}
	h.turnovers++
	h.lastTurnoverFromStamp = stamp
	h.claimed = make(map[uint32]struct{})
	wake := h.onTurnover
	h.mu.Unlock()
	if wake != nil {
		wake()
	}
	return true
}

func (h *Heartbeat) RecordCadence(ev CadenceEvent) {
	if h == nil {
		return
	}
	h.mu.Lock()
	ev, sampled := h.recordCadenceLocked(ev)
	h.mu.Unlock()
	if sampled {
		logCadence(ev)
	}
}

func cadenceKindLimited(kind CadenceEventKind) bool {
	switch kind {
	case CadenceSkippedNoHeight, CadenceDischargedByInference:
		return true
	default:
		return false
	}
}

func (h *Heartbeat) allowLimitedLocked(kind CadenceEventKind, now time.Time) bool {
	if !cadenceKindLimited(kind) {
		return true
	}
	last := h.lastLimited[kind]
	if !last.IsZero() && now.Sub(last) < h.cfg.Interval {
		return false
	}
	return true
}

func (h *Heartbeat) recordCadenceLocked(ev CadenceEvent) (CadenceEvent, bool) {
	if ev.Quorum == 0 {
		ev.Quorum = h.quorum
	}
	if h.cadenceTotals == nil {
		h.cadenceTotals = make(map[CadenceEventKind]uint64)
	}
	h.cadenceTotals[ev.Event]++
	if !h.allowLimitedLocked(ev.Event, ev.At) {
		return ev, false
	}
	if h.ring.buf == nil {
		h.ring = newCadenceRing(DefaultCadenceRingCapacity)
	}
	h.ring.append(ev)
	if cadenceKindLimited(ev.Event) {
		if h.lastLimited == nil {
			h.lastLimited = make(map[CadenceEventKind]time.Time)
		}
		h.lastLimited[ev.Event] = ev.At
	}
	return ev, true
}

func (h *Heartbeat) MaybeRecordDischarged(now time.Time, hRef uint64) bool {
	if h == nil {
		return false
	}
	h.mu.Lock()
	if h.turnOpen || !h.lastTurnoverFromStamp {
		h.mu.Unlock()
		return false
	}
	h.skippedRealTraffic++
	ev, sampled := h.recordCadenceLocked(CadenceEvent{
		At:     now,
		Event:  CadenceDischargedByInference,
		HRef:   hRef,
		Quorum: h.quorum,
	})
	h.mu.Unlock()
	IncHeartbeatSkipped("real_traffic")
	if !sampled {
		return false
	}
	logCadence(ev)
	return true
}

func (h *Heartbeat) CadenceSnapshot() (events []CadenceEvent, counts map[string]uint64) {
	if h == nil {
		return nil, map[string]uint64{}
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	events, _ = h.ring.snapshot()
	return events, copyCadenceCounts(h.cadenceTotals)
}

func SlotForNonce(nonce, slotsNum uint64) uint32 {
	if slotsNum == 0 {
		return 0
	}
	return uint32(nonce % slotsNum)
}

func (h *Heartbeat) SpanTxs(hNow uint64, hash []byte, slotsNum uint64, reason HeartbeatReason, prevVector []*types.SyncVectorEntry) []*types.DevshardTx {
	if h == nil {
		h = NewHeartbeat(DefaultHeartbeatConfig())
	}
	if hNow == 0 {
		h.mu.Lock()
		h.skippedNoHeight++
		h.mu.Unlock()
		return nil
	}
	return spanTxs(hNow, hash, slotsNum, reason, prevVector)
}

func (h *Heartbeat) BootstrapSpanTxs(slotsNum uint64, prevVector []*types.SyncVectorEntry) []*types.DevshardTx {
	return spanTxs(0, nil, slotsNum, ReasonQuietSession, prevVector)
}

func spanTxs(hNow uint64, hash []byte, slotsNum uint64, reason HeartbeatReason, prevVector []*types.SyncVectorEntry) []*types.DevshardTx {
	if slotsNum == 0 {
		slotsNum = 1
	}
	if reason == "" {
		reason = ReasonQuietSession
	}
	out := make([]*types.DevshardTx, 0, slotsNum)
	for i := uint64(0); i < slotsNum; i++ {
		hb := &types.MsgHeartbeat{
			ObservedHeight: hNow,
			SlotsNum:       slotsNum,
			Reason:         string(reason),
			SyncVector:     prevVector,
		}
		if len(hash) > 0 {
			hb.ObservedBlockHash = append([]byte(nil), hash...)
		}
		out = append(out, &types.DevshardTx{Tx: &types.DevshardTx_Heartbeat{Heartbeat: hb}})
	}
	return out
}

func SpanNonces(startNonce, slotsNum uint64) []uint64 {
	if slotsNum == 0 {
		slotsNum = 1
	}
	out := make([]uint64, slotsNum)
	for i := uint64(0); i < slotsNum; i++ {
		out[i] = startNonce + i
	}
	return out
}
