package heightsync

import (
	"context"
	"slices"
	"sync"
	"time"
)

type RepairSkip string

const (
	RepairSkipNone      RepairSkip = ""
	RepairSkipArmed     RepairSkip = "armed"
	RepairSkipProbed    RepairSkip = "already_probed"
	RepairSkipBudget    RepairSkip = "budget_exhausted"
	RepairSkipAckLanded RepairSkip = "skipped_ack_landed"
	RepairSkipBackoff   RepairSkip = "backoff"
	RepairSkipOwnSlot   RepairSkip = "own_slot"
)

type turnSlot struct {
	turn uint64
	slot uint32
}

// See devshard/docs/height-sync-implementation.md#prober-budget.
type RepairBudget struct {
	mu sync.Mutex

	cfg      RepairConfig
	slotsNum uint32
	vSlot    uint32
	window   time.Duration

	probed         map[turnSlot]struct{}
	windowStart    time.Time
	probesInWindow int
	failCount      map[uint32]int
	backoffUntil   map[uint32]time.Time
	counts         map[string]int

	now   func() time.Time
	sleep func(context.Context, time.Duration) error
}

func NewRepairBudget(cfg RepairConfig, slotsNum, vSlot uint32, window time.Duration) *RepairBudget {
	if slotsNum == 0 {
		slotsNum = 1
	}
	if window <= 0 {
		window = DefaultHeartbeatInterval
	}
	if cfg.MaxProbesPerWindow <= 0 {
		cfg.MaxProbesPerWindow = int(slotsNum)
	}
	return &RepairBudget{
		cfg:          cfg,
		slotsNum:     slotsNum,
		vSlot:        vSlot,
		window:       window,
		probed:       make(map[turnSlot]struct{}),
		failCount:    make(map[uint32]int),
		backoffUntil: make(map[uint32]time.Time),
		counts:       make(map[string]int),
		now:          time.Now,
		sleep:        sleepCtx,
	}
}

func (b *RepairBudget) SetClock(now func() time.Time, sleep func(time.Duration)) {
	if b == nil {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if now != nil {
		b.now = now
	}
	if sleep != nil {
		b.sleep = func(ctx context.Context, d time.Duration) error {
			sleep(d)
			if ctx != nil {
				return ctx.Err()
			}
			return nil
		}
	}
}

func (b *RepairBudget) Count(outcome string) int {
	if b == nil {
		return 0
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.counts[outcome]
}

func (b *RepairBudget) InBackoff(slot uint32) bool {
	if b == nil {
		return false
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	until, ok := b.backoffUntil[slot]
	if !ok {
		return false
	}
	return b.now().Before(until)
}

func (b *RepairBudget) FailCount(slot uint32) int {
	if b == nil {
		return 0
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.failCount[slot]
}

func ProbeStagger(vSlot, j, slotsNum uint32, d time.Duration) time.Duration {
	if slotsNum == 0 || d <= 0 {
		return 0
	}
	diff := (int64(vSlot) - int64(j)) % int64(slotsNum)
	if diff < 0 {
		diff += int64(slotsNum)
	}
	return time.Duration(diff) * d
}

func (b *RepairBudget) Begin(turnStart uint64, slot uint32, armed bool) (delay time.Duration, skip RepairSkip) {
	if b == nil {
		return 0, RepairSkipBudget
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if armed {
		b.counts[string(RepairSkipArmed)]++
		return 0, RepairSkipArmed
	}
	if slot == b.vSlot {
		b.counts[string(RepairSkipOwnSlot)]++
		return 0, RepairSkipOwnSlot
	}
	key := turnSlot{turn: turnStart, slot: slot}
	if _, ok := b.probed[key]; ok {
		b.counts[string(RepairSkipProbed)]++
		return 0, RepairSkipProbed
	}
	if until, ok := b.backoffUntil[slot]; ok && b.now().Before(until) {
		b.counts[string(RepairSkipBackoff)]++
		return 0, RepairSkipBackoff
	}
	b.rollWindowLocked()
	if b.probesInWindow >= b.cfg.MaxProbesPerWindow {
		b.counts[string(RepairSkipBudget)]++
		IncRepairProbe(string(RepairSkipBudget))
		return 0, RepairSkipBudget
	}
	b.pruneLocked()
	return ProbeStagger(b.vSlot, slot, b.slotsNum, b.cfg.Stagger), RepairSkipNone
}

func sleepCtx(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		if ctx != nil {
			return ctx.Err()
		}
		return nil
	}
	t := time.NewTimer(d)
	defer t.Stop()
	if ctx == nil {
		<-t.C
		return nil
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

func (b *RepairBudget) Sleep(ctx context.Context, delay time.Duration) error {
	if b == nil || delay <= 0 {
		if ctx != nil {
			return ctx.Err()
		}
		return nil
	}
	b.mu.Lock()
	sleep := b.sleep
	b.mu.Unlock()
	if sleep == nil {
		return sleepCtx(ctx, delay)
	}
	return sleep(ctx, delay)
}

func (b *RepairBudget) AfterWait(turnStart uint64, slot uint32, ackLanded bool) RepairSkip {
	if b == nil {
		return RepairSkipBudget
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if ackLanded {
		b.probed[turnSlot{turn: turnStart, slot: slot}] = struct{}{}
		b.counts[string(RepairSkipAckLanded)]++
		IncRepairProbe(string(RepairSkipAckLanded))
		return RepairSkipAckLanded
	}
	return RepairSkipNone
}

func (b *RepairBudget) Record(turnStart uint64, slot uint32, outcome string) {
	if b == nil {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	b.probed[turnSlot{turn: turnStart, slot: slot}] = struct{}{}
	b.probesInWindow++
	b.counts[outcome]++
	IncRepairProbe(outcome)
	b.pruneLocked()
	if outcome != RepairOutcomeUnreachable {
		return
	}
	n := b.failCount[slot] + 1
	b.failCount[slot] = n
	if n > 5 {
		n = 5
	}
	stagger := b.cfg.Stagger
	if stagger <= 0 {
		stagger = time.Millisecond
	}
	b.backoffUntil[slot] = b.now().Add(stagger << n)
}

func (b *RepairBudget) rollWindowLocked() {
	now := b.now()
	if b.windowStart.IsZero() || now.Sub(b.windowStart) >= b.window {
		b.windowStart = now
		b.probesInWindow = 0
	}
}

func retainedTurnCutoff[V any](turns map[turnSlot]V) uint64 {
	seen := make(map[uint64]struct{}, len(turns))
	for k := range turns {
		seen[k.turn] = struct{}{}
	}
	if uint64(len(seen)) <= DefaultTurnRetain {
		return 0
	}
	starts := make([]uint64, 0, len(seen))
	for start := range seen {
		starts = append(starts, start)
	}
	slices.Sort(starts)
	return starts[uint64(len(starts))-DefaultTurnRetain]
}

func (b *RepairBudget) Prune() {
	if b == nil {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	b.pruneLocked()
}

func (b *RepairBudget) pruneLocked() {
	cutoff := retainedTurnCutoff(b.probed)
	for k := range b.probed {
		if k.turn < cutoff {
			delete(b.probed, k)
		}
	}
}

func (b *RepairBudget) ProbedCount() int {
	if b == nil {
		return 0
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	return len(b.probed)
}

// See devshard/docs/height-sync-implementation.md#responder-budget.
type RepairResponderBudget struct {
	mu sync.Mutex

	cfg               RepairConfig
	window            time.Duration
	served            map[turnSlot]*RepairResponse
	windowStart       time.Time
	responsesInWindow int
	counts            map[string]int
	now               func() time.Time
}

func NewRepairResponderBudget(cfg RepairConfig, slotsNum uint32, window time.Duration) *RepairResponderBudget {
	if slotsNum == 0 {
		slotsNum = 1
	}
	if window <= 0 {
		window = DefaultHeartbeatInterval
	}
	if cfg.MaxProbesPerWindow <= 0 {
		cfg.MaxProbesPerWindow = int(slotsNum)
	}
	return &RepairResponderBudget{
		cfg:    cfg,
		window: window,
		served: make(map[turnSlot]*RepairResponse),
		counts: make(map[string]int),
		now:    time.Now,
	}
}

func (b *RepairResponderBudget) SetClock(now func() time.Time) {
	if b == nil {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if now != nil {
		b.now = now
	}
}

func (b *RepairResponderBudget) Count(outcome string) int {
	if b == nil {
		return 0
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.counts[outcome]
}

func (b *RepairResponderBudget) Allow(turnStart uint64, requesterSlot uint32) bool {
	if b == nil {
		return true
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	key := turnSlot{turn: turnStart, slot: requesterSlot}
	if _, ok := b.served[key]; ok {
		b.counts[string(RepairSkipProbed)]++
		return false
	}
	b.rollWindowLocked()
	if b.responsesInWindow >= b.cfg.MaxProbesPerWindow {
		b.counts[string(RepairSkipBudget)]++
		return false
	}
	b.served[key] = nil
	b.responsesInWindow++
	b.counts[RepairOutcomeHeight]++
	b.pruneLocked()
	return true
}

func (b *RepairResponderBudget) Replay(turnStart uint64, requesterSlot uint32) *RepairResponse {
	if b == nil {
		return nil
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	resp := b.served[turnSlot{turn: turnStart, slot: requesterSlot}]
	return cloneRepairResponse(resp)
}

func (b *RepairResponderBudget) Remember(turnStart uint64, requesterSlot uint32, resp *RepairResponse) {
	if b == nil || resp == nil {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	key := turnSlot{turn: turnStart, slot: requesterSlot}
	if _, ok := b.served[key]; !ok {
		return
	}
	b.served[key] = cloneRepairResponse(resp)
}

func (b *RepairResponderBudget) rollWindowLocked() {
	now := b.now()
	if b.windowStart.IsZero() || now.Sub(b.windowStart) >= b.window {
		b.windowStart = now
		b.responsesInWindow = 0
	}
}

func (b *RepairResponderBudget) pruneLocked() {
	cutoff := retainedTurnCutoff(b.served)
	for k := range b.served {
		if k.turn < cutoff {
			delete(b.served, k)
		}
	}
}

func (b *RepairResponderBudget) ServedCount() int {
	if b == nil {
		return 0
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	return len(b.served)
}
