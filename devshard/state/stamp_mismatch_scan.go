package state

import (
	"encoding/hex"
	"fmt"

	"devshard/chainoracle/blocks/headertime"
	"devshard/logging"
)

// The two mismatch log lines, named so the dedup test and dashboards key on
// the constant rather than a scattered literal.
const (
	claimedFloorTimeDisagreesMsg  = "claimed floor time disagrees with the header map; a later dispute rolls back a timeout decided on this time"
	acceptedStampTimeDisagreesMsg = "accepted stamp time disagrees with header map"
)

func mapRowDisagrees(row headertime.Record, hash []byte, stampMs int64) bool {
	if row.TimeMs <= 0 {
		return false
	}
	if !stampHashesAgree(hash, row.Hash) {
		return false
	}
	if row.TimeMs == stampMs {
		return false
	}
	return true
}

type stampMismatchKey struct {
	leg    string
	height uint64
	hash   string
	mapMs  int64
}

// Leg names shared by the apply path, the deferred scanner, and the dedup
// key: the apply path carries the bare leg, the scanner qualifies it with the
// inference id, and stampMismatchDedupLeg collapses the two onto one identity.
const (
	legStart       = "start"
	legConfirm     = "confirm"
	legStartedAt   = "started_at"
	legConfirmedAt = "confirmed_at"
	legFloor       = "floor"
)

func stampMismatchDedupLeg(leg string, inferenceID uint64) string {
	switch leg {
	case legStart:
		return fmt.Sprintf(legStartedAt+":%d", inferenceID)
	case legConfirm:
		return fmt.Sprintf(legConfirmedAt+":%d", inferenceID)
	}
	return leg
}

type stampWarnTarget struct {
	leg     string
	id      uint64
	hasID   bool
	height  uint64
	hash    []byte
	stampMs int64
}

func (t stampWarnTarget) label() string {
	if t.hasID {
		return fmt.Sprintf("%s:%d", t.leg, t.id)
	}
	return t.leg
}

func cloneStampHash(hash []byte) []byte {
	if len(hash) == 0 {
		return nil
	}
	return append([]byte(nil), hash...)
}

func (sm *StateMachine) triggerStampMismatchScan() {
	if sm == nil {
		return
	}
	sm.stampScanMu.Lock()
	if sm.stampScanClosed {
		sm.stampScanMu.Unlock()
		return
	}
	if sm.stampScanScheduled {
		sm.stampScanPending = true
		sm.stampScanMu.Unlock()
		return
	}
	sm.stampScanScheduled = true
	sm.stampScanMu.Unlock()
	go sm.runStampMismatchScan()
}

func (sm *StateMachine) runStampMismatchScan() {
	for {
		sm.warnDeferredStampTimeMismatches()
		sm.stampScanMu.Lock()
		if sm.stampScanClosed {
			sm.stampScanPending = false
			sm.stampScanScheduled = false
			sm.stampScanMu.Unlock()
			return
		}
		if sm.stampScanPending {
			sm.stampScanPending = false
			sm.stampScanMu.Unlock()
			continue
		}
		sm.stampScanScheduled = false
		sm.stampScanMu.Unlock()
		return
	}
}

func (sm *StateMachine) warnDeferredStampTimeMismatches() {
	if sm == nil {
		return
	}
	sm.mu.RLock()
	src, targets, gone := sm.snapshotDeferredStampTargetsLocked()
	escrowID := sm.state.EscrowID
	hook := sm.stampTimeMismatchHook
	sm.mu.RUnlock()
	if src == nil {
		return
	}
	sm.pruneStampMismatchWarned(stampFloorOf(src))
	resolved := make(map[uint64]struct{}, len(gone)+1)
	for id := range gone {
		resolved[id] = struct{}{}
	}
	remaining := make(map[uint64]int, len(targets))
	for _, t := range targets {
		if t.hasID {
			remaining[t.id]++
		}
	}
	checked := make(map[uint64]stampLegRowsFound, len(targets))
	for _, t := range targets {
		row, found := src.StoredAt(t.height)
		if !found || row.TimeMs <= 0 {
			continue
		}
		if mapRowDisagrees(row, t.hash, t.stampMs) {
			sm.emitStampTimeMismatch(t.label(), t.height, t.hash, t.stampMs, row.TimeMs, escrowID, hook, 0)
		}
		if t.hasID {
			legs := checked[t.id]
			if t.leg == legStartedAt {
				legs.startRowFound = true
			} else {
				legs.confirmRowFound = true
			}
			checked[t.id] = legs
			remaining[t.id]--
			if remaining[t.id] == 0 {
				resolved[t.id] = struct{}{}
			}
		}
	}
	sm.deleteDeferredStampIDs(resolved, checked)
}

type stampLegRowsFound struct {
	startRowFound   bool
	confirmRowFound bool
}

func (sm *StateMachine) deleteDeferredStampIDs(ids map[uint64]struct{}, checked map[uint64]stampLegRowsFound) {
	if len(ids) == 0 {
		return
	}
	sm.mu.Lock()
	for id := range ids {
		if rec := sm.state.Inferences[id]; rec != nil {
			if rec.StartedAtTimeMs > 0 && rec.StartedAtHeight > 0 && !checked[id].startRowFound {
				continue
			}
			if rec.ConfirmedAtTimeMs > 0 && rec.ConfirmedAtHeight > 0 && !checked[id].confirmRowFound {
				continue
			}
		}
		delete(sm.deferredStampIDs, id)
	}
	if len(sm.deferredStampIDs) == 0 {
		sm.deferredStampIDs = nil
	}
	sm.mu.Unlock()
}

func (sm *StateMachine) snapshotDeferredStampTargetsLocked() (storedHeaderReader, []stampWarnTarget, map[uint64]struct{}) {
	src, ok := sm.storedHeadersLocked()
	if !ok || src == nil {
		return nil, nil, nil
	}
	gone := make(map[uint64]struct{})
	targets := make([]stampWarnTarget, 0, 2*len(sm.deferredStampIDs)+1)
	for id := range sm.deferredStampIDs {
		rec := sm.state.Inferences[id]
		if rec == nil {
			gone[id] = struct{}{}
			continue
		}
		if rec.StartedAtTimeMs > 0 && rec.StartedAtHeight > 0 {
			targets = append(targets, stampWarnTarget{
				leg: legStartedAt, id: id, hasID: true,
				height: rec.StartedAtHeight, hash: cloneStampHash(rec.StartedAtBlockHash), stampMs: rec.StartedAtTimeMs,
			})
		}
		if rec.ConfirmedAtTimeMs > 0 && rec.ConfirmedAtHeight > 0 {
			targets = append(targets, stampWarnTarget{
				leg: legConfirmedAt, id: id, hasID: true,
				height: rec.ConfirmedAtHeight, hash: cloneStampHash(rec.ConfirmedAtBlockHash), stampMs: rec.ConfirmedAtTimeMs,
			})
		}
	}
	if sm.floorReady && sm.heightSyncFloor != nil {
		p, known := sm.heightSyncFloor.PointAsOf(sm.state.LatestNonce + 1)
		if known && p.Height != 0 && p.TimeMs > 0 {
			targets = append(targets, stampWarnTarget{
				leg: legFloor, height: p.Height, hash: cloneStampHash(p.Hash), stampMs: p.TimeMs,
			})
		}
	}
	return src, targets, gone
}

func (sm *StateMachine) warnStampVersusMapLocked(src storedHeaderReader, leg string, height uint64, hash []byte, stampMs int64, inferenceID uint64) {
	floor := stampFloorOf(src)
	sm.pruneStampMismatchWarned(floor)
	row, found := src.StoredAt(height)
	if !found || row.TimeMs <= 0 {
		if inferenceID != 0 && (leg == legStart || leg == legConfirm) && (floor == stampNoFloor || height >= floor) {
			if sm.deferredStampIDs == nil {
				sm.deferredStampIDs = make(map[uint64]struct{})
			}
			sm.deferredStampIDs[inferenceID] = struct{}{}
		}
		return
	}
	sm.warnStampVersusMap(row, true, leg, height, hash, stampMs, sm.state.EscrowID, sm.stampTimeMismatchHook, inferenceID)
}

func (sm *StateMachine) warnStampVersusMap(row headertime.Record, found bool, leg string, height uint64, hash []byte, stampMs int64, escrowID string, hook func(string, uint64, []byte, int64, int64), inferenceID uint64) {
	if !found || !mapRowDisagrees(row, hash, stampMs) {
		return
	}
	sm.emitStampTimeMismatch(leg, height, hash, stampMs, row.TimeMs, escrowID, hook, inferenceID)
}

func (sm *StateMachine) emitStampTimeMismatchLocked(leg string, height uint64, hash []byte, stampMs, mapMs int64) {
	sm.emitStampTimeMismatch(leg, height, hash, stampMs, mapMs, sm.state.EscrowID, sm.stampTimeMismatchHook, 0)
}

func (sm *StateMachine) emitStampTimeMismatch(leg string, height uint64, hash []byte, stampMs, mapMs int64, escrowID string, hook func(string, uint64, []byte, int64, int64), inferenceID uint64) {
	key := stampMismatchKey{
		leg:    stampMismatchDedupLeg(leg, inferenceID),
		height: height,
		hash:   hex.EncodeToString(hash),
		mapMs:  mapMs,
	}
	sm.stampMismatchMu.Lock()
	defer sm.stampMismatchMu.Unlock()
	if sm.stampMismatchClosed {
		return
	}
	if sm.stampMismatchWarned == nil {
		sm.stampMismatchWarned = make(map[stampMismatchKey]struct{})
	}
	if _, seen := sm.stampMismatchWarned[key]; seen {
		return
	}
	sm.stampMismatchWarned[key] = struct{}{}

	if leg == legFloor {
		logging.Warn(claimedFloorTimeDisagreesMsg,
			"subsystem", "state",
			"escrow_id", escrowID,
			"height", height,
			"hash", key.hash,
			"carried_time_ms", stampMs,
			"map_time_ms", mapMs,
		)
	} else {
		logging.Warn(acceptedStampTimeDisagreesMsg,
			"subsystem", "state",
			"escrow_id", escrowID,
			"leg", leg,
			"height", height,
			"hash", key.hash,
			"stamp_time_ms", stampMs,
			"map_time_ms", mapMs,
		)
	}
	if hook != nil {
		hook(leg, height, hash, stampMs, mapMs)
	}
}

type stampFloor interface {
	Floor() uint64
}

// stampNoFloor is the retention floor of a header map that exposes none; a
// map without a floor defers every miss and prunes no dedup key.
const stampNoFloor = 0

func stampFloorOf(src storedHeaderReader) uint64 {
	if src == nil {
		return stampNoFloor
	}
	if fl, ok := src.(stampFloor); ok && fl != nil {
		return fl.Floor()
	}
	return stampNoFloor
}

func (sm *StateMachine) pruneStampMismatchWarned(floor uint64) {
	if sm == nil || floor == stampNoFloor {
		return
	}
	sm.stampMismatchMu.Lock()
	if floor <= sm.lastPrunedFloor {
		sm.stampMismatchMu.Unlock()
		return
	}
	for k := range sm.stampMismatchWarned {
		if k.height < floor {
			delete(sm.stampMismatchWarned, k)
		}
	}
	sm.lastPrunedFloor = floor
	sm.stampMismatchMu.Unlock()
}

// wireHeaderStampWatch installs a Watch callback that warns on deferred map
// disagrees. Cancel runs outside sm.mu.
func (sm *StateMachine) wireHeaderStampWatch(src HeaderTimeSource) {
	if sm == nil {
		return
	}
	sm.mu.Lock()
	cancel := sm.headerStampWatchCancel
	sm.headerStampWatchCancel = nil
	closed := sm.closed
	sm.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	if closed {
		return
	}
	w, ok := src.(HeaderTimeWatch)
	if !ok || w == nil {
		return
	}
	cancel = w.Watch(func() { sm.triggerStampMismatchScan() })
	sm.mu.Lock()
	closed = sm.closed
	if closed {
		sm.mu.Unlock()
		cancel()
		return
	}
	sm.headerStampWatchCancel = cancel
	sm.mu.Unlock()
}

// Close cancels the deferred stamp-time mismatch watch and makes the machine final.
func (sm *StateMachine) Close() {
	if sm == nil {
		return
	}
	sm.mu.Lock()
	cancel := sm.headerStampWatchCancel
	sm.headerStampWatchCancel = nil
	sm.closed = true
	sm.deferredStampIDs = nil
	sm.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	sm.stampMismatchMu.Lock()
	clear(sm.stampMismatchWarned)
	sm.stampMismatchWarned = nil
	sm.lastPrunedFloor = 0
	sm.stampMismatchClosed = true
	sm.stampMismatchMu.Unlock()
	sm.stampScanMu.Lock()
	sm.stampScanClosed = true
	sm.stampScanPending = false
	sm.stampScanMu.Unlock()
}

// SetStampTimeMismatchHook registers or clears the deferred map disagree hook.
func (sm *StateMachine) SetStampTimeMismatchHook(fn func(leg string, height uint64, hash []byte, stampMs, mapMs int64)) {
	if sm == nil {
		return
	}
	sm.mu.Lock()
	defer sm.mu.Unlock()
	sm.stampTimeMismatchHook = fn
}
