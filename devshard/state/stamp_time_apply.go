package state

import (
	"bytes"
	"encoding/hex"
	"fmt"

	"devshard/heightsync"
	"devshard/logging"
	"devshard/types"
)

const hostRaiseNeedsStrongProofMsg = "host stamp raises the floor past the polled tip; strong proof is deferred"

const hostRaiseRejectedMsg = "host stamp raises the floor too far past the polled tip; compose omits it"

const stampTimeRaiseDeferredMsg = "host stamp time is more than 45s ahead of the floor; strong check deferred"

// See docs/height-floor.md, "Checks that apply makes on a stamp".
func (sm *StateMachine) checkObservedStampTimeLocked(leg string, height uint64, hash []byte, observedTimeMs int64) error {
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
	sm.warnStampVersusMapLocked(src, leg, height, hash, observedTimeMs)
	return nil
}

type latestHeaderClock interface {
	LatestStored() (height uint64, timeMs int64, ok bool)
}

// See docs/height-floor.md, "Checks that only the composer makes".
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

// See docs/height-floor.md, "Checks that only the composer makes".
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

func (sm *StateMachine) warnDeferredStampTimeMismatches() {
	if sm == nil {
		return
	}
	sm.mu.RLock()
	defer sm.mu.RUnlock()
	sm.warnDeferredStampTimeMismatchesLocked()
}

func (sm *StateMachine) warnDeferredStampTimeMismatchesLocked() {
	src, ok := sm.storedHeadersLocked()
	if !ok {
		return
	}
	for id, rec := range sm.state.Inferences {
		if rec == nil {
			continue
		}
		if rec.StartedAtTimeMs > 0 && rec.StartedAtHeight > 0 {
			sm.warnRecordStampLocked(src, "started_at", id, rec.StartedAtHeight, rec.StartedAtBlockHash, rec.StartedAtTimeMs)
		}
		if rec.ConfirmedAtTimeMs > 0 && rec.ConfirmedAtHeight > 0 {
			sm.warnRecordStampLocked(src, "confirmed_at", id, rec.ConfirmedAtHeight, rec.ConfirmedAtBlockHash, rec.ConfirmedAtTimeMs)
		}
	}
	sm.warnFloorStampLocked(src)
}

func (sm *StateMachine) warnFloorStampLocked(src storedHeaderReader) {
	if !sm.floorReady || sm.heightSyncFloor == nil || src == nil {
		return
	}
	p, known := sm.heightSyncFloor.PointAsOf(sm.state.LatestNonce + 1)
	if !known || p.Height == 0 || p.TimeMs <= 0 {
		return
	}
	sm.warnStampVersusMapLocked(src, "floor", p.Height, p.Hash, p.TimeMs)
}

func (sm *StateMachine) warnRecordStampLocked(src storedHeaderReader, leg string, id, height uint64, hash []byte, stampMs int64) {
	sm.warnStampVersusMapLocked(src, fmt.Sprintf("%s:%d", leg, id), height, hash, stampMs)
}

func (sm *StateMachine) warnStampVersusMapLocked(src storedHeaderReader, leg string, height uint64, hash []byte, stampMs int64) {
	row, found := src.StoredAt(height)
	if !found || row.TimeMs <= 0 {
		return
	}
	if len(hash) > 0 && len(row.Hash) > 0 && !bytes.Equal(hash, row.Hash) {
		return
	}
	if row.TimeMs == stampMs {
		return
	}
	sm.emitStampTimeMismatchLocked(leg, height, hash, stampMs, row.TimeMs)
}

func (sm *StateMachine) emitStampTimeMismatchLocked(leg string, height uint64, hash []byte, stampMs, mapMs int64) {
	logging.Warn("accepted stamp time disagrees with header map",
		"subsystem", "state",
		"escrow_id", sm.state.EscrowID,
		"leg", leg,
		"height", height,
		"hash", hex.EncodeToString(hash),
		"stamp_time_ms", stampMs,
		"map_time_ms", mapMs,
	)
	if sm.stampTimeMismatchHook != nil {
		sm.stampTimeMismatchHook(leg, height, hash, stampMs, mapMs)
	}
}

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

func (sm *StateMachine) wireHeaderStampWatch(src HeaderTimeSource) {
	if sm == nil {
		return
	}
	sm.mu.Lock()
	cancel := sm.headerStampWatchCancel
	sm.headerStampWatchCancel = nil
	sm.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	w, ok := src.(HeaderTimeWatch)
	if !ok || w == nil {
		return
	}
	cancel = w.Watch(func() { sm.warnDeferredStampTimeMismatches() })
	sm.mu.Lock()
	sm.headerStampWatchCancel = cancel
	sm.mu.Unlock()
}

func (sm *StateMachine) SetStampTimeMismatchHook(fn func(leg string, height uint64, hash []byte, stampMs, mapMs int64)) {
	if sm == nil {
		return
	}
	sm.mu.Lock()
	defer sm.mu.Unlock()
	sm.stampTimeMismatchHook = fn
}
