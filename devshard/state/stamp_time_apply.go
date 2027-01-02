package state

import (
	"bytes"
	"encoding/hex"
	"fmt"

	"devshard/chainoracle/blocks/headertime"
	"devshard/heightsync"
	"devshard/logging"
	"devshard/types"
)

// stampTimeRaiseDeferredMsg is the log line for a host stamp whose carried
// time is more than StampTimeRaiseDelta ahead of the previous floor time.
// The floor entry keeps that carried time.
// hostRaiseNeedsStrongProofMsg is the log line for a host stamp that raises
// the floor past the polled tip plus D and within HostRaiseRejectBlocks.
// Compose signs it.
const hostRaiseNeedsStrongProofMsg = "host stamp raises the floor past the polled tip; strong proof is deferred"

// hostRaiseRejectedMsg is the log line for a host stamp that raises the floor
// more than HostRaiseRejectBlocks past the polled tip. Compose omits it.
const hostRaiseRejectedMsg = "host stamp raises the floor too far past the polled tip; compose omits it"

const stampTimeRaiseDeferredMsg = "host stamp time is more than 45s ahead of the floor; strong check deferred"

// checkObservedStampTimeLocked checks a stamp while applying it.
// On StampRequiresTime tags, a stamped message (height > 0) with
// observed_time_ms <= 0 is ErrStampTimeMissing (never ErrHeaderPending).
// Earlier tags still accept 0. A map miss keeps the carried time. A map
// hit that disagrees is a warning: apply keeps the carried time, and a
// later dispute rolls back a timeout decided on it. Compose still rejects
// that disagreement before signing. Never waits and never calls HeaderTimeMs.
// inferenceID identifies the record for the dedup key; legs without a record
// (heartbeat, height_ack) pass 0. Caller holds sm.mu.
func (sm *StateMachine) checkObservedStampTimeLocked(leg string, height uint64, hash []byte, observedTimeMs int64, inferenceID uint64) error {
	if height == 0 {
		return nil
	}
	if observedTimeMs <= 0 {
		if types.StampRequiresTime(sm.state.StateRootAndProtocolVersion) {
			return fmt.Errorf("%w: %s height %d", types.ErrStampTimeMissing, leg, height)
		}
		return nil
	}
	src, ok := sm.storedHeadersLocked()
	if !ok {
		return nil
	}
	sm.warnStampVersusMapLocked(src, leg, height, hash, observedTimeMs, inferenceID)
	return nil
}

// latestHeaderClock is the newest block a header map still holds.
// *headertime.Source implements it. A source that only answers one height
// does not, and the newest-block check is skipped.
type latestHeaderClock interface {
	LatestStored() (height uint64, timeMs int64, ok bool)
}

// checkExecutorStampClockLocked compares an executor confirm or finish clock
// with the floor already in the log and with the newest block in the local
// header map. Caller holds sm.mu.
//
// A carried time before the previous floor needs the strong header proof.
// That proof is deferred, so this only logs.
//
// A carried time before the newest stored block, on a stamp at or above that
// block, is a local proof the executor backdated the stamp. Compose and
// challenge evidence reject the confirm or finish. Apply only logs it: the
// header map is local to each replica, so a reject there would make the
// replicas disagree on a signed diff. A later dispute rolls back a timeout
// decided on this time. A stamp below the newest stored block can still carry
// the floor while the poller has moved on, so that case stays on the floor rule.
func (sm *StateMachine) checkExecutorStampClockLocked(stage, leg string, height uint64, carried int64) error {
	if sm == nil || carried <= 0 {
		return nil
	}
	if err := sm.checkStampNotFutureLocked(stage, leg, height, carried); err != nil {
		return err
	}
	floorH, floorMs := sm.previousFloorClockLocked()
	latestH, latestMs, latestOK := sm.latestStoredClockLocked()
	beforeFloor := floorMs > 0 && carried < floorMs
	beforeLatest := latestOK && latestMs > 0 && height > 0 && height >= latestH && carried < latestMs
	if beforeFloor {
		logging.Warn("executor stamp time is before the floor; strong check deferred",
			"subsystem", "state",
			"stage", stage,
			"leg", leg,
			"escrow_id", sm.state.EscrowID,
			"height", height,
			"carried_time_ms", carried,
			"floor_height", floorH,
			"floor_time_ms", floorMs,
		)
	}
	if !beforeLatest {
		return nil
	}
	logging.Warn("executor stamp time is before the newest stored block",
		"subsystem", "state",
		"stage", stage,
		"leg", leg,
		"escrow_id", sm.state.EscrowID,
		"height", height,
		"carried_time_ms", carried,
		"latest_height", latestH,
		"latest_time_ms", latestMs,
		"floor_height", floorH,
		"floor_time_ms", floorMs,
	)
	if stage == "apply" {
		return nil
	}
	return fmt.Errorf("%w: %s height %d carried=%d latest_height=%d latest_time_ms=%d",
		types.ErrStampTimeBeforeChain, leg, height, carried, latestH, latestMs)
}

// checkHostRaiseWithinTipLocked guards a host ack, confirm, or finish that
// would raise F above the composing gateway's polled tip. Past tip + D the
// raise is the one the deferred Strong proof would check: compose signs it
// and warns. Past tip + HostRaiseRejectBlocks compose omits it and warns, so
// a host cannot pin F far ahead of the chain, while a feed a few blocks
// behind the hosts does not lose an honest receipt. A Finish is omitted
// whole because its stamp sits inside proposer_sig. Apply does not call
// this: replicas with different tips would split. A missing tip skips the
// check, and a stamp at or below the current floor is a carry and stays.
// Caller holds sm.mu.
func (sm *StateMachine) checkHostRaiseWithinTipLocked(tx *types.DevshardTx) error {
	if sm == nil {
		return nil
	}
	height, ok := heightsync.HostSignedStamp(tx)
	if !ok || height == 0 {
		return nil
	}
	if sm.heightSyncFloor != nil {
		floorH, _, known := sm.heightSyncFloor.AsOf(sm.state.LatestNonce + 1)
		if !known || height <= floorH {
			return nil
		}
	}
	tip, _, tipOK := sm.latestStoredClockLocked()
	if !tipOK || tip == 0 {
		return nil
	}
	d := sm.heartbeatCfg.DeltaBlocks
	if d == 0 {
		d = heightsync.DefaultSyncDeltaBlocks
	}
	if height <= saturatingAdd(tip, d) {
		return nil
	}
	reject := max(heightsync.HostRaiseRejectBlocks, d)
	fields := []any{
		"subsystem", "state",
		"escrow_id", sm.state.EscrowID,
		"height", height,
		"tip", tip,
		"delta_blocks", d,
		"reject_blocks", reject,
	}
	if height <= saturatingAdd(tip, reject) {
		logging.Warn(hostRaiseNeedsStrongProofMsg, fields...)
		return nil
	}
	logging.Warn(hostRaiseRejectedMsg, fields...)
	return fmt.Errorf("%w: height %d tip %d reject %d", types.ErrStampHeightAboveTip, height, tip, reject)
}

func saturatingAdd(a, b uint64) uint64 {
	if a > ^uint64(0)-b {
		return ^uint64(0)
	}
	return a + b
}

// checkStampNotFutureLocked rejects a host stamp dated more than
// StampFutureSkew ahead of the wall clock installed on this machine.
// Apply skips it: replicas with different clocks would split. A nil clock
// skips it, so replay and tests stay clock-free. Caller holds sm.mu.
func (sm *StateMachine) checkStampNotFutureLocked(stage, leg string, height uint64, carried int64) error {
	if sm == nil || carried <= 0 || stage == "apply" || sm.stampWallClock == nil {
		return nil
	}
	now := sm.stampWallClock()
	if now.IsZero() {
		return nil
	}
	limit := now.UnixMilli() + heightsync.StampFutureSkew.Milliseconds()
	if carried <= limit {
		return nil
	}
	return fmt.Errorf("%w: %s height %d carried=%d wall_ms=%d",
		types.ErrStampTimeInFuture, leg, height, carried, now.UnixMilli())
}

// noteStampTimeRaiseLocked logs a confirm or finish whose carried time is
// more than StampTimeRaiseDelta ahead of the previous floor. It does not
// change the stamp or the floor. Caller holds sm.mu.
func (sm *StateMachine) noteStampTimeRaiseLocked(stage, leg string, height uint64, carried int64) {
	if sm == nil || carried <= 0 {
		return
	}
	floorH, floorMs := sm.previousFloorClockLocked()
	if !timeRaisePastDelta(floorMs, carried) {
		return
	}
	logging.Warn(stampTimeRaiseDeferredMsg,
		"subsystem", "state",
		"stage", stage,
		"leg", leg,
		"escrow_id", sm.state.EscrowID,
		"height", height,
		"floor_height", floorH,
		"prev_time_ms", floorMs,
		"carried_time_ms", carried,
	)
}

func timeRaisePastDelta(prev, carried int64) bool {
	if prev <= 0 || carried <= 0 {
		return false
	}
	delta := heightsync.StampTimeRaiseDelta.Milliseconds()
	return carried > prev && carried-prev > delta
}

// checkConfirmObservedTimeLocked rejects a confirm whose observed time is before the start. That bound is on the record, so apply rejects it too. A time before the stored block at the confirm height is rejected only while composing or checking evidence: the header map is local, and apply must not split on it. A missing map row leaves the time to the other stamp checks. Caller holds sm.mu.
func (sm *StateMachine) checkConfirmObservedTimeLocked(stage string, rec *types.InferenceRecord, height uint64, hash []byte, observed int64) error {
	if sm == nil || observed <= 0 {
		return nil
	}
	if rec != nil && rec.StartedAtTimeMs > 0 && observed < rec.StartedAtTimeMs {
		logging.Warn("confirm time is before the start",
			"subsystem", "state",
			"stage", stage,
			"escrow_id", sm.state.EscrowID,
			"observed_time_ms", observed,
			"started_at_time_ms", rec.StartedAtTimeMs,
			"started_at_height", rec.StartedAtHeight,
			"confirmed_at_height", height,
		)
		return fmt.Errorf("%w: confirm=%d start=%d", types.ErrConfirmTimeBeforeStart, observed, rec.StartedAtTimeMs)
	}
	if stage == "apply" || height == 0 {
		return nil
	}
	src, ok := sm.storedHeadersLocked()
	if !ok {
		return nil
	}
	row, found := src.StoredAt(height)
	if !found || row.TimeMs <= 0 || !stampHashesAgree(hash, row.Hash) {
		return nil
	}
	if observed >= row.TimeMs {
		return nil
	}
	logging.Warn("confirm time is before the stored block",
		"subsystem", "state",
		"stage", stage,
		"escrow_id", sm.state.EscrowID,
		"observed_time_ms", observed,
		"confirmed_at_height", height,
		"block_time_ms", row.TimeMs,
	)
	return fmt.Errorf("%w: height %d confirm=%d block=%d", types.ErrConfirmTimeBeforeBlock, height, observed, row.TimeMs)
}

func (sm *StateMachine) checkTxExecutorStampClockLocked(stage string, tx *types.DevshardTx) error {
	if tx == nil {
		return nil
	}
	switch {
	case tx.GetConfirmStart() != nil:
		msg := tx.GetConfirmStart()
		var rec *types.InferenceRecord
		if sm.state.Inferences != nil {
			rec = sm.state.Inferences[msg.InferenceId]
		}
		if err := sm.checkConfirmObservedTimeLocked(stage, rec, msg.GetObservedHeight(), msg.GetObservedBlockHash(), msg.GetObservedTimeMs()); err != nil {
			return err
		}
		return sm.checkExecutorStampClockLocked(stage, "confirm", msg.GetObservedHeight(), msg.GetObservedTimeMs())
	case tx.GetFinishInference() != nil:
		msg := tx.GetFinishInference()
		return sm.checkExecutorStampClockLocked(stage, "finish", msg.GetObservedHeight(), msg.GetObservedTimeMs())
	default:
		return nil
	}
}

// previousFloorClockLocked is the floor as of the next diff, before this
// diff's stamps are observed. The map time wins when the stored hash agrees.
func (sm *StateMachine) previousFloorClockLocked() (height uint64, timeMs int64) {
	p, err := sm.floorPointLocked(sm.state.LatestNonce + 1)
	if err != nil || p.Height == 0 {
		return 0, 0
	}
	if src, ok := sm.storedHeadersLocked(); ok {
		if row, found := src.StoredAt(p.Height); found && row.TimeMs > 0 && stampHashesAgree(p.Hash, row.Hash) {
			return p.Height, row.TimeMs
		}
	}
	if p.TimeMs > 0 {
		return p.Height, p.TimeMs
	}
	return p.Height, 0
}

func (sm *StateMachine) latestStoredClockLocked() (height uint64, timeMs int64, ok bool) {
	src, isClock := sm.headerTimes.(latestHeaderClock)
	if !isClock || src == nil {
		return 0, 0, false
	}
	return src.LatestStored()
}

func stampHashesAgree(a, b []byte) bool {
	if len(a) == 0 || len(b) == 0 {
		return true
	}
	return bytes.Equal(a, b)
}

// mapRowDisagrees reports a stored map row whose time disagrees with a carried
// stamp, the single skip rule shared by the scanner/apply path
// (warnStampVersusMap) and the floor-read path (warnFloorTimeAgainstMapLocked).
// A zero map time never disagrees; a pair of non-empty differing hashes never
// disagrees (an empty or one-empty hash pair stays in agreement); an equal map
// time never disagrees. Only a map row that clears all three is a disagreement
// worth a warning. The caller handles a map miss (found == false) itself.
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

// stampMismatchKey identifies one mismatch warning so a permanent mismatch is
// logged once instead of on every scan.
type stampMismatchKey struct {
	leg    string
	height uint64
	hash   string
	mapMs  int64
}

// stampMismatchDedupLeg collapses the apply-path and deferred-scanner leg names
// to one dedup identity, so one physical mismatch warns once instead of twice.
// The apply path emits the literal "start"/"confirm" plus the inference id; the
// deferred scanner emits "started_at:<id>"/"confirmed_at:<id>". Both resolve to
// "started_at:<id>"/"confirmed_at:<id>", keeping the id so distinct records at
// one block key separately. Every other leg (floor, finish, heartbeat,
// height_ack, and the scanner's already-qualified legs) keys unchanged. The
// display and hook leg keep their original value.
func stampMismatchDedupLeg(leg string, inferenceID uint64) string {
	switch leg {
	case "start":
		return fmt.Sprintf("started_at:%d", inferenceID)
	case "confirm":
		return fmt.Sprintf("confirmed_at:%d", inferenceID)
	}
	return leg
}

// stampWarnTarget is one carried stamp copied out from under sm.mu so the
// header map lookup and warning run after the read lock is released.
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

// triggerStampMismatchScan schedules the deferred stamp scan on a background
// goroutine instead of running it inline on the header-store goroutine. At
// most one scan goroutine runs per StateMachine; triggers that arrive while it
// is running coalesce into one pending pass.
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

// warnDeferredStampTimeMismatches compares carried clocks against the header
// map after a later poller fill. Warn only; state and floor are not mutated.
// It re-checks only the ids whose start/confirm stamp was accepted while the
// map lacked its row (deferredStampIDs) plus the tip floor TimeMs, so the scan
// cost is O(missed + 1), not O(live records). It copies what it needs under
// sm.mu (RLock) and releases the lock before any StoredAt map call or warning,
// so the scan never blocks a state write under sm.mu.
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
	// A pending record can carry both a start and a confirm target. Keep the
	// id until every target leg has a stored row; otherwise a present start
	// row would resolve the id before a delayed confirm row arrives and its
	// deferred mismatch would be missed.
	remaining := make(map[uint64]int, len(targets))
	for _, t := range targets {
		if t.hasID {
			remaining[t.id]++
		}
	}
	for _, t := range targets {
		row, found := src.StoredAt(t.height)
		if !found || row.TimeMs <= 0 {
			continue
		}
		if mapRowDisagrees(row, t.hash, t.stampMs) {
			sm.emitStampTimeMismatch(t.label(), t.height, t.hash, t.stampMs, row.TimeMs, escrowID, hook, 0)
		}
		if t.hasID {
			remaining[t.id]--
			if remaining[t.id] == 0 {
				resolved[t.id] = struct{}{}
			}
		}
	}
	sm.deleteDeferredStampIDs(resolved)
}

// deleteDeferredStampIDs removes resolved pending ids from deferredStampIDs.
// It takes sm.mu (write), so it never runs while the caller still holds sm.mu;
// the caller must have released sm.mu first.
func (sm *StateMachine) deleteDeferredStampIDs(ids map[uint64]struct{}) {
	if len(ids) == 0 {
		return
	}
	sm.mu.Lock()
	for id := range ids {
		delete(sm.deferredStampIDs, id)
	}
	if len(sm.deferredStampIDs) == 0 {
		sm.deferredStampIDs = nil
	}
	sm.mu.Unlock()
}

// snapshotDeferredStampTargetsLocked copies the carried stamps of the pending
// ids the deferred mismatch check must re-check, plus the single tip floor
// point. Pending ids whose record is no longer live (sealed/evicted) are
// returned in gone for the caller to delete. Caller holds sm.mu.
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
				leg: "started_at", id: id, hasID: true,
				height: rec.StartedAtHeight, hash: cloneStampHash(rec.StartedAtBlockHash), stampMs: rec.StartedAtTimeMs,
			})
		}
		if rec.ConfirmedAtTimeMs > 0 && rec.ConfirmedAtHeight > 0 {
			targets = append(targets, stampWarnTarget{
				leg: "confirmed_at", id: id, hasID: true,
				height: rec.ConfirmedAtHeight, hash: cloneStampHash(rec.ConfirmedAtBlockHash), stampMs: rec.ConfirmedAtTimeMs,
			})
		}
	}
	if sm.floorReady && sm.heightSyncFloor != nil {
		p, known := sm.heightSyncFloor.PointAsOf(sm.state.LatestNonce + 1)
		if known && p.Height != 0 && p.TimeMs > 0 {
			targets = append(targets, stampWarnTarget{
				leg: "floor", height: p.Height, hash: cloneStampHash(p.Hash), stampMs: p.TimeMs,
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
		// The map had no usable row at apply time, so the carried stamp is
		// accepted as-is. Track the record so the deferred scan re-checks it
		// when the row arrives, instead of walking every live inference. Only
		// start/confirm record legs (with a real inference id) at or above the
		// retention floor are deferred; heartbeat/height_ack (id 0) and finish
		// are not re-checked. A row present at apply keeps the immediate
		// compare/warn and is not tracked.
		if inferenceID != 0 && (leg == "start" || leg == "confirm") && (floor == 0 || height >= floor) {
			if sm.deferredStampIDs == nil {
				sm.deferredStampIDs = make(map[uint64]struct{})
			}
			sm.deferredStampIDs[inferenceID] = struct{}{}
		}
		return
	}
	sm.warnStampVersusMap(src, leg, height, hash, stampMs, sm.state.EscrowID, sm.stampTimeMismatchHook, inferenceID)
}

func (sm *StateMachine) warnStampVersusMap(src storedHeaderReader, leg string, height uint64, hash []byte, stampMs int64, escrowID string, hook func(string, uint64, []byte, int64, int64), inferenceID uint64) {
	row, found := src.StoredAt(height)
	if !found || !mapRowDisagrees(row, hash, stampMs) {
		return
	}
	sm.emitStampTimeMismatch(leg, height, hash, stampMs, row.TimeMs, escrowID, hook, inferenceID)
}

// emitStampTimeMismatchLocked logs and reports a mismatch once. Caller holds sm.mu.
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

	if leg == "floor" {
		logging.Warn("claimed floor time disagrees with the header map; a later dispute rolls back a timeout decided on this time",
			"subsystem", "state",
			"escrow_id", escrowID,
			"height", height,
			"hash", key.hash,
			"carried_time_ms", stampMs,
			"map_time_ms", mapMs,
		)
	} else {
		logging.Warn("accepted stamp time disagrees with header map",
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

// stampFloor is a header map that exposes its retention floor. *headertime.Source
// implements it; a source without a Floor keeps dedup keys until Close.
type stampFloor interface {
	Floor() uint64
}

// stampFloorOf reads the header map's retention floor, 0 when the map has none.
func stampFloorOf(src storedHeaderReader) uint64 {
	if src == nil {
		return 0
	}
	if fl, ok := src.(stampFloor); ok && fl != nil {
		return fl.Floor()
	}
	return 0
}

// pruneStampMismatchWarned deletes dedup keys whose height is below the header
// retention floor. StoredAt already returns false below the floor, so a pruned
// key cannot match while the floor is monotone (the header floor is expected
// to advance; if a floor ever regressed, a pruned key could match again and
// its mismatch would be logged once more — warn-only). It takes stampMismatchMu
// (a leaf lock), so it is safe under sm.mu or without it. A floor that has not
// advanced past the last pruned floor returns without ranging the map, so an
// apply-stamp or floor read whose header floor is unchanged skips the O(map)
// range.
func (sm *StateMachine) pruneStampMismatchWarned(floor uint64) {
	if sm == nil || floor == 0 {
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

// warnStartTimeAwayFromFloorLocked reports a start dated away from the floor it
// copies. A gateway composes the floor's own time, so a difference is evidence
// for a later dispute: the diff at nonce holds the signed start time, and the
// diff at floor_nonce holds the host stamp that set the floor time. Warn only.
// Caller holds sm.mu.
func (sm *StateMachine) warnStartTimeAwayFromFloorLocked(msg *types.MsgStartInference, nonce uint64, floor heightsync.FloorPoint, recordedMs int64) {
	if floor.TimeMs <= 0 || msg.ObservedTimeMs == floor.TimeMs {
		return
	}
	logging.Warn("start is not dated at the floor it copies",
		"subsystem", "state",
		"escrow_id", sm.state.EscrowID,
		"nonce", nonce,
		"inference_id", msg.InferenceId,
		"floor_height", floor.Height,
		"floor_hash", hex.EncodeToString(floor.Hash),
		"floor_nonce", floor.Nonce,
		"floor_author_slot", floor.Author,
		"start_time_ms", msg.ObservedTimeMs,
		"floor_time_ms", floor.TimeMs,
		"recorded_time_ms", recordedMs,
	)
}

// wireHeaderStampWatch installs a Watch callback that warns on deferred map
// disagrees. Cancel runs outside sm.mu. A closed machine is not re-armed: the
// closed bit is checked under sm.mu before Watch, and again after Watch so a
// Close that raced the registration still cancels the fresh listener instead
// of leaving it stored.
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

// Close cancels the deferred stamp-time mismatch Watch installed on the
// header map, so a closed session's machine stops scanning on later stores.
// It also marks the machine closed so a later SetHeaderTimes cannot re-arm the
// watch. Safe to call multiple times.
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

// SetStampTimeMismatchHook registers a callback for deferred map disagrees
// (tests). Nil clears it. The callback runs without sm.mu on the deferred scan
// path and with sm.mu held on the apply path; it must not take sm.mu itself.
func (sm *StateMachine) SetStampTimeMismatchHook(fn func(leg string, height uint64, hash []byte, stampMs, mapMs int64)) {
	if sm == nil {
		return
	}
	sm.mu.Lock()
	defer sm.mu.Unlock()
	sm.stampTimeMismatchHook = fn
}
