package state

import (
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"time"

	"devshard/heightsync"
	"devshard/logging"
	"devshard/types"
)

// errAckHashMismatch is a host ack whose hash disagrees with a header this
// process already stored, or with a host ack already accepted at that height.
// It is not ErrHeaderPending: compose leaves the ack out, and does not retry it.
// A later version should open a dispute from this disagreement.
var errAckHashMismatch = errors.New("host ack hash disagrees with the stored header")

func (sm *StateMachine) floorPointLocked(m uint64) (heightsync.FloorPoint, error) {
	if !sm.floorReady {
		return heightsync.FloorPoint{}, types.ErrFloorNotRestored
	}
	p, known := sm.heightSyncFloor.PointAsOf(m)
	if !known {
		return heightsync.FloorPoint{}, fmt.Errorf("%w: floor as of nonce %d is pruned", types.ErrStampNotFloor, m)
	}
	if p.Height == 0 || !heightsync.StampPresent(p.Hash) {
		return heightsync.FloorPoint{}, nil
	}
	return p, nil
}

func (sm *StateMachine) checkFloorStampLocked(leg string, m, height uint64, hash []byte) (heightsync.FloorPoint, error) {
	p, err := sm.floorPointLocked(m)
	if err != nil {
		return p, err
	}
	stamped := heightsync.StampPresent(hash)
	if p.Height == 0 {
		// The carried heightstamp clock (HeightsyncTimeoutClock on) rejects a
		// start while F is empty, stamped or not, on StartRequiresFloor tags:
		// the timeout clock needs the anchor an unstamped start would skip.
		// An earlier tag still applies an empty first start so a stored
		// session replays. With the flag off the machine follows upstream v7
		// exactly: an unstamped start applies. A stamp on an empty floor was
		// already rejected on either path.
		if leg == "start" && sm.state.Config.HeightsyncTimeoutClock && types.StartRequiresFloor(sm.state.StateRootAndProtocolVersion) {
			return p, fmt.Errorf("%w: %s stamp %d, floor as of nonce %d is empty", types.ErrStampNotFloor, leg, height, m)
		}
		if stamped || height != 0 {
			return p, fmt.Errorf("%w: %s stamp %d, floor as of nonce %d is empty", types.ErrStampNotFloor, leg, height, m)
		}
		return p, nil
	}
	if !stamped || height != p.Height || !bytes.Equal(hash, p.Hash) {
		return p, fmt.Errorf("%w: %s stamp %d, floor as of nonce %d is %d", types.ErrStampNotFloor, leg, height, m, p.Height)
	}
	return p, nil
}

func StartStamp(rec *types.InferenceRecord) (uint64, []byte) {
	if rec == nil || rec.StartedAtHeight == 0 || !heightsync.StampPresent(rec.StartedAtBlockHash) {
		return 0, nil
	}
	return rec.StartedAtHeight, append([]byte(nil), rec.StartedAtBlockHash...)
}

// checkStartStamp admits the executor's confirm. carriedClock is the
// session's HeightsyncTimeoutClock.
//
// With the carried heightstamp clock on: a start with no floor may be
// confirmed at the host's tip: that stamp is what first raises the floor. A
// start that already carried a floor may be confirmed at that same block, or
// at a newer one. A lower height, or the same height on a different block, is
// rejected. An empty confirm is still legal when the start itself carried no
// floor.
//
// With the flag off the rule is upstream v7's: a confirm carries exactly the
// start's floor; a stamped confirm on a floorless start, a newer height, or a
// different block is rejected, and an empty confirm on a floorless start is
// legal.
func checkStartStamp(rec *types.InferenceRecord, height uint64, hash []byte, carriedClock bool) error {
	want, wantHash := StartStamp(rec)
	present := heightsync.StampPresent(hash)
	if !carriedClock {
		if want == 0 {
			if present || height != 0 {
				return fmt.Errorf("%w: confirm stamp %d, start carried no floor", types.ErrStampNotFloor, height)
			}
			return nil
		}
		if !present || height != want || !bytes.Equal(hash, wantHash) {
			return fmt.Errorf("%w: confirm stamp %d, start floor %d", types.ErrStampNotFloor, height, want)
		}
		return nil
	}
	if height == 0 && !present {
		if want == 0 {
			return nil
		}
		return fmt.Errorf("%w: confirm stamp %d, start floor %d", types.ErrStampNotFloor, height, want)
	}
	if height == 0 || !present {
		return fmt.Errorf("%w: confirm stamp %d, start floor %d", types.ErrStampNotFloor, height, want)
	}
	if want == 0 || height > want {
		return nil
	}
	if height == want && bytes.Equal(hash, wantHash) {
		return nil
	}
	return fmt.Errorf("%w: confirm stamp %d, start floor %d", types.ErrStampNotFloor, height, want)
}

// floorTimeMsLocked is the carried time of a floor point. With
// HeightsyncTimeoutClock on, the header map does not supply this clock. A
// stored row whose hash agrees and whose time differs is a warning: a later
// dispute rolls back a timeout that was decided on this claimed time.
//
// With the flag off the timeouts path is v7's: the floor clock is the header
// source itself, resolved the way v7 resolved it. Caller holds sm.mu.
func (sm *StateMachine) floorTimeMsLocked(p heightsync.FloorPoint) (int64, error) {
	if p.Height == 0 {
		return 0, nil
	}
	if !sm.state.Config.HeightsyncTimeoutClock {
		// v7's floor clock: the header source answers the point's stamp,
		// regardless of any time the claim carried. A bogus carried time
		// (forged far-future raise) must not move this clock.
		return sm.resolveFloorTimeMsLocked(p.Height, p.Hash)
	}
	if p.TimeMs > 0 {
		sm.warnFloorTimeAgainstMapLocked(p)
		return p.TimeMs, nil
	}
	return 0, fmt.Errorf("%w: height %d", types.ErrFloorTimeMissing, p.Height)
}

// resolveFloorTimeMsLocked is v7's floorTimeMsLocked: the block time for a
// stamp, answered by the header source. A source that has not stored the
// height yet is ErrHeaderPending; journal replay waits for it the way v7 did,
// because the binary that wrote the journal resolved the same stamp. Caller
// holds sm.mu; this is the v7 timeouts path, not the carried one.
func (sm *StateMachine) resolveFloorTimeMsLocked(height uint64, hash []byte) (int64, error) {
	if sm.headerTimes == nil {
		return 0, fmt.Errorf("%w: no header time source for height %d", types.ErrHeaderPending, height)
	}
	ms, err := sm.headerTimes.HeaderTimeMs(height, hash)
	if errors.Is(err, types.ErrHeaderPending) && sm.replayingPersisted {
		if awaiter, ok := sm.headerTimes.(HeaderTimeAwaiter); ok {
			ctx, cancel := context.WithTimeout(context.Background(), ReplayHeaderAwait)
			ms, err = awaiter.AwaitHeaderTimeMs(ctx, height, hash)
			cancel()
		}
	}
	if err != nil {
		return 0, err
	}
	if ms <= 0 {
		return 0, fmt.Errorf("%w: height %d has no block time", types.ErrHeaderPending, height)
	}
	return ms, nil
}

// checkRaiseResolvableLocked refuses a diff whose floor claim raises F to a
// stamp this machine cannot date. It runs only on the v7 timeouts path
// (HeightsyncTimeoutClock off): there the floor clock is the header source,
// so a raise the source cannot resolve would jam every later timeout. On the
// carried path a claim that brought no time is simply inert. Caller holds
// sm.mu.
func (sm *StateMachine) checkRaiseResolvableLocked(nonce uint64, tx *types.DevshardTx) error {
	if sm.state.Config.HeightsyncTimeoutClock || sm.heightSyncFloor == nil {
		return nil
	}
	cur, _ := sm.heightSyncFloor.Max()
	for _, c := range floorClaims(sm.state, []*types.DevshardTx{tx}) {
		if c.Signer == heightsync.SequencerSigner || c.Height <= cur || !heightsync.StampPresent(c.Hash) {
			continue
		}
		if c.TimeMs > 0 {
			continue
		}
		if _, err := sm.resolveFloorTimeMsLocked(c.Height, c.Hash); err != nil {
			return fmt.Errorf("floor claim %d at nonce %d: %w", c.Height, nonce, err)
		}
	}
	return nil
}

// warnFloorTimeAgainstMapLocked logs a carried floor time that disagrees with
// a header the poller has since stored. The decision keeps the carried time.
// Caller holds sm.mu.
func (sm *StateMachine) warnFloorTimeAgainstMapLocked(p heightsync.FloorPoint) {
	src, ok := sm.storedHeadersLocked()
	if !ok {
		return
	}
	row, found := src.StoredAt(p.Height)
	if !found || row.TimeMs <= 0 || row.TimeMs == p.TimeMs || !stampHashesAgree(p.Hash, row.Hash) {
		return
	}
	logging.Warn("claimed floor time disagrees with the header map; a later dispute rolls back a timeout decided on this time",
		"subsystem", "state",
		"escrow_id", sm.state.EscrowID,
		"height", p.Height,
		"hash", hex.EncodeToString(p.Hash),
		"carried_time_ms", p.TimeMs,
		"map_time_ms", row.TimeMs,
	)
	sm.emitStampTimeMismatchLocked("floor", p.Height, p.Hash, p.TimeMs, row.TimeMs)
}

// settledFloorPointLocked is the seal and drain clock: the newest carried
// floor point at least SealDrainFloorLagBlocks below the current floor.
// Caller holds sm.mu.
func (sm *StateMachine) settledFloorPointLocked(nonce uint64) (heightsync.FloorPoint, error) {
	if !sm.floorReady {
		return heightsync.FloorPoint{}, types.ErrFloorNotRestored
	}
	p, known, behind := sm.heightSyncFloor.PointBehind(nonce, heightsync.SealDrainFloorLagBlocks)
	if !known {
		return heightsync.FloorPoint{}, fmt.Errorf("%w: settled floor as of nonce %d is pruned", types.ErrStampNotFloor, nonce)
	}
	if !behind || p.Height == 0 {
		return heightsync.FloorPoint{}, fmt.Errorf("%w: floor is not yet %d blocks behind a carried point", types.ErrFloorTimeMissing, heightsync.SealDrainFloorLagBlocks)
	}
	return p, nil
}

// fillStampTimeMsLocked is the v7-path apply-time fill for a stamp that
// carried no observed_time_ms: the record keeps the source's block time, the
// way v7 filled StartedAtTimeMs from the header map at apply. StoredAt is
// preferred. A source without a stored-row view (test clocks) answers through
// HeaderTimeMs; production sources implement StoredAt, so this never fetches
// under sm.mu. A miss leaves the stamp time zero, as an uncarried stamp was
// before. On the carried path (HeightsyncTimeoutClock on) anchors come from
// the message alone. Caller holds sm.mu.
func (sm *StateMachine) fillStampTimeMsLocked(height uint64, hash []byte, carried int64) int64 {
	if carried > 0 || height == 0 || sm.state.Config.HeightsyncTimeoutClock {
		return carried
	}
	if ms, err := sm.stampTimeMsLocked(height, hash); err == nil && ms > 0 {
		return ms
	}
	if _, hasStored := sm.storedHeadersLocked(); hasStored || sm.headerTimes == nil {
		return 0
	}
	ms, err := sm.headerTimes.HeaderTimeMs(height, hash)
	if err != nil || ms <= 0 {
		return 0
	}
	return ms
}

// stampTimeMsLocked reads a stamp time from the stored header map for gateway
// TimeoutDue when carried times are unset. StoredAt only — never HeaderTimeMs /
// fetch under sm.mu. A miss is ErrHeaderPending; a different hash is
// ErrHeaderMismatch. Seal/drain do not call this. Caller holds sm.mu.
func (sm *StateMachine) stampTimeMsLocked(height uint64, hash []byte) (int64, error) {
	if height == 0 {
		return 0, fmt.Errorf("%w: no height", types.ErrTimeoutNotArmed)
	}
	reader, ok := sm.storedHeadersLocked()
	if !ok {
		return 0, fmt.Errorf("%w: no header time source for height %d", types.ErrHeaderPending, height)
	}
	row, ok := reader.StoredAt(height)
	if !ok || row.TimeMs <= 0 {
		return 0, fmt.Errorf("%w: height %d", types.ErrHeaderPending, height)
	}
	if len(hash) > 0 && len(row.Hash) > 0 && !bytes.Equal(row.Hash, hash) {
		return 0, fmt.Errorf("%w: height %d", types.ErrHeaderMismatch, height)
	}
	return row.TimeMs, nil
}

// HeightAckHashDisagrees reports an ack that must not enter the log.
// A missing row is not a mismatch. The error is not ErrHeaderPending.
func (sm *StateMachine) HeightAckHashDisagrees(ack *types.MsgHeightAck) error {
	if sm == nil {
		return nil
	}
	sm.mu.Lock()
	defer sm.mu.Unlock()
	return sm.ackHashMismatchLocked(ack)
}

// ackHashMismatchLocked reports an ack that must not enter the log.
// A missing row is not a mismatch: the poller may still be catching up, and
// the ack applies. The check runs on compose, and only on the carried-clock
// path: v7 (HeightsyncTimeoutClock off) has no such rule. A replica applying
// a committed diff still records the ack and logs the disagreement from
// NoteHostAck.
func (sm *StateMachine) ackHashMismatchLocked(ack *types.MsgHeightAck) error {
	if sm == nil || ack == nil || ack.ObservedHeight == 0 || !heightsync.StampPresent(ack.ObservedBlockHash) {
		return nil
	}
	if !sm.state.Config.HeightsyncTimeoutClock {
		return nil
	}
	view, ok := sm.headerTimes.(HeaderAckView)
	if !ok || view == nil {
		return nil
	}
	if hash, found := view.StoredHash(ack.ObservedHeight); found && !bytes.Equal(hash, ack.ObservedBlockHash) {
		// A later version should open a dispute from this disagreement.
		logging.Warn("host ack hash disagrees with the polled header",
			"subsystem", "state",
			"height", ack.ObservedHeight,
			"slot", ack.SlotId,
			"ack_hash", hex.EncodeToString(ack.ObservedBlockHash),
			"polled_hash", hex.EncodeToString(hash))
		return fmt.Errorf("%w: height %d", errAckHashMismatch, ack.ObservedHeight)
	}
	if hash, found := view.HostAckHash(ack.ObservedHeight); found && !bytes.Equal(hash, ack.ObservedBlockHash) {
		// A later version should open a dispute from this disagreement.
		logging.Warn("host ack hash disagrees with an earlier host ack",
			"subsystem", "state",
			"height", ack.ObservedHeight,
			"slot", ack.SlotId,
			"ack_hash", hex.EncodeToString(ack.ObservedBlockHash),
			"host_hash", hex.EncodeToString(hash))
		return fmt.Errorf("%w: height %d", errAckHashMismatch, ack.ObservedHeight)
	}
	return nil
}

func (sm *StateMachine) noteAcceptedHostAckLocked(ack *types.MsgHeightAck) {
	if sm == nil || ack == nil || ack.ObservedHeight == 0 || !heightsync.StampPresent(ack.ObservedBlockHash) {
		return
	}
	if !sm.state.Config.HeightsyncTimeoutClock {
		return
	}
	view, ok := sm.headerTimes.(HeaderAckView)
	if !ok || view == nil {
		return
	}
	view.NoteHostAck(ack.ObservedHeight, ack.ObservedBlockHash)
}

func secondsToMs(seconds int64) int64 {
	if seconds <= 0 {
		return 0
	}
	if seconds > math.MaxInt64/1000 {
		return math.MaxInt64
	}
	return seconds * 1000
}

// checkTimeoutReasonLocked verifies the timeout reason matches the record
// status and that the reason has a carried time or a height stamp. It does
// not read the header map and does not check whether the interval has elapsed.
func (sm *StateMachine) checkTimeoutReasonLocked(rec *types.InferenceRecord, reason types.TimeoutReason) error {
	switch reason {
	case types.TimeoutReason_TIMEOUT_REASON_REFUSED:
		if rec.Status != types.StatusPending {
			return fmt.Errorf("%w: reason=refused requires pending, got %d", types.ErrInvalidTimeoutReason, rec.Status)
		}
		if rec.StartedAtHeight == 0 && rec.StartedAtTimeMs <= 0 {
			return fmt.Errorf("%w: no height", types.ErrTimeoutNotArmed)
		}
	case types.TimeoutReason_TIMEOUT_REASON_EXECUTION:
		if rec.Status != types.StatusStarted {
			return fmt.Errorf("%w: reason=execution requires started, got %d", types.ErrInvalidTimeoutReason, rec.Status)
		}
		if rec.ConfirmedAtHeight == 0 && rec.ConfirmedAtTimeMs <= 0 {
			return fmt.Errorf("%w: no height", types.ErrTimeoutNotArmed)
		}
	default:
		return fmt.Errorf("%w: unknown reason %v", types.ErrInvalidTimeoutReason, reason)
	}
	return nil
}

// TimeoutMarkMs is the floor block time from which a timeout of this reason applies to rec.
func TimeoutMarkMs(rec *types.InferenceRecord, config types.SessionConfig, reason types.TimeoutReason) (int64, error) {
	anchorMs, windowMs, err := timeoutWindow(rec, config, reason)
	if err != nil {
		return 0, err
	}
	if anchorMs > math.MaxInt64-windowMs {
		return math.MaxInt64, nil
	}
	return anchorMs + windowMs, nil
}

// TimeoutFloorMs is the block time of the floor the next diff is judged at.
func (sm *StateMachine) TimeoutFloorMs() (int64, error) {
	sm.mu.RLock()
	defer sm.mu.RUnlock()
	p, err := sm.floorPointLocked(sm.state.LatestNonce + 1)
	if err != nil {
		return 0, err
	}
	return sm.floorTimeMsLocked(p)
}

func timeoutWindow(rec *types.InferenceRecord, config types.SessionConfig, reason types.TimeoutReason) (anchorMs, windowMs int64, err error) {
	switch reason {
	case types.TimeoutReason_TIMEOUT_REASON_REFUSED:
		if rec.Status != types.StatusPending {
			return 0, 0, fmt.Errorf("%w: reason=refused requires pending, got %d", types.ErrInvalidTimeoutReason, rec.Status)
		}
		anchorMs, windowMs = rec.StartedAtTimeMs, secondsToMs(config.RefusalTimeout)
	case types.TimeoutReason_TIMEOUT_REASON_EXECUTION:
		if rec.Status != types.StatusStarted {
			return 0, 0, fmt.Errorf("%w: reason=execution requires started, got %d", types.ErrInvalidTimeoutReason, rec.Status)
		}
		anchorMs, windowMs = rec.ConfirmedAtTimeMs, secondsToMs(config.ExecutionTimeout)
	default:
		return 0, 0, fmt.Errorf("%w: unknown reason %v", types.ErrInvalidTimeoutReason, reason)
	}
	if anchorMs <= 0 {
		return 0, 0, fmt.Errorf("%w: reason=%s", types.ErrTimeoutNotArmed, reason)
	}
	return anchorMs, windowMs, nil
}

// timeoutWindowLocked is the gateway TimeoutDue / verifier trigger clock.
// Prefer carried stamp times; fall back to StoredAt only (never HeaderTimeMs
// under sm.mu).
func (sm *StateMachine) timeoutWindowLocked(rec *types.InferenceRecord, reason types.TimeoutReason) (anchorMs, windowMs int64, err error) {
	return sm.timeoutWindowChooseLocked(rec, reason, false)
}

// timeoutWindowCarriedLocked is the drain / seal-adjacent clock: carried
// stamp times only (no map).
func (sm *StateMachine) timeoutWindowCarriedLocked(rec *types.InferenceRecord, reason types.TimeoutReason) (anchorMs, windowMs int64, err error) {
	return sm.timeoutWindowChooseLocked(rec, reason, true)
}

func (sm *StateMachine) timeoutWindowChooseLocked(rec *types.InferenceRecord, reason types.TimeoutReason, carriedOnly bool) (anchorMs, windowMs int64, err error) {
	if err = sm.checkTimeoutReasonLocked(rec, reason); err != nil {
		return 0, 0, err
	}
	var height uint64
	var hash []byte
	switch reason {
	case types.TimeoutReason_TIMEOUT_REASON_REFUSED:
		anchorMs = rec.StartedAtTimeMs
		height, hash = rec.StartedAtHeight, rec.StartedAtBlockHash
		windowMs = secondsToMs(sm.state.Config.RefusalTimeout)
	case types.TimeoutReason_TIMEOUT_REASON_EXECUTION:
		anchorMs = rec.ConfirmedAtTimeMs
		height, hash = rec.ConfirmedAtHeight, rec.ConfirmedAtBlockHash
		windowMs = secondsToMs(sm.state.Config.ExecutionTimeout)
	}
	if anchorMs > 0 {
		return anchorMs, windowMs, nil
	}
	if carriedOnly {
		return 0, 0, fmt.Errorf("%w: no carried stamp time", types.ErrTimeoutNotArmed)
	}
	anchorMs, err = sm.stampTimeMsLocked(height, hash)
	if err != nil {
		return 0, 0, err
	}
	return anchorMs, windowMs, nil
}

func (sm *StateMachine) timeoutRemainingLocked(rec *types.InferenceRecord, reason types.TimeoutReason, nonce uint64) (time.Duration, error) {
	return sm.timeoutRemainingChooseLocked(rec, reason, nonce, false)
}

func (sm *StateMachine) timeoutRemainingCarriedLocked(rec *types.InferenceRecord, reason types.TimeoutReason, nonce uint64) (time.Duration, error) {
	return sm.timeoutRemainingChooseLocked(rec, reason, nonce, true)
}

func (sm *StateMachine) timeoutRemainingChooseLocked(rec *types.InferenceRecord, reason types.TimeoutReason, nonce uint64, carriedOnly bool) (time.Duration, error) {
	var anchorMs, windowMs int64
	var err error
	if carriedOnly {
		anchorMs, windowMs, err = sm.timeoutWindowCarriedLocked(rec, reason)
	} else {
		anchorMs, windowMs, err = sm.timeoutWindowLocked(rec, reason)
	}
	if err != nil {
		return 0, err
	}
	var p heightsync.FloorPoint
	if carriedOnly {
		// Drain ages against the floor four blocks back, carried time only.
		p, err = sm.settledFloorPointLocked(nonce)
	} else {
		// TimeoutDue ages against the current floor's carried time. A map
		// row does not move this clock; a later dispute rolls the decision
		// back when that row disagrees.
		p, err = sm.floorPointLocked(nonce)
	}
	if err != nil {
		return 0, err
	}
	nowMs, err := sm.floorTimeMsLocked(p)
	if err != nil {
		return 0, err
	}
	elapsed := nowMs - anchorMs
	if elapsed >= windowMs {
		return 0, nil
	}
	maxRemainingMs := int64(time.Duration(math.MaxInt64) / time.Millisecond)
	if elapsed < windowMs-maxRemainingMs {
		return time.Duration(math.MaxInt64), nil
	}
	return time.Duration(windowMs-elapsed) * time.Millisecond, nil
}

func (sm *StateMachine) checkTimeoutDueLocked(rec *types.InferenceRecord, reason types.TimeoutReason, nonce uint64) error {
	remaining, err := sm.timeoutRemainingLocked(rec, reason, nonce)
	if err != nil {
		return err
	}
	if remaining > 0 {
		return fmt.Errorf("%w: reason=%s needs %s more block time at nonce %d", types.ErrTimeoutNotDue, reason, remaining, nonce)
	}
	return nil
}

func (sm *StateMachine) TimeoutRemaining(inferenceID uint64, reason types.TimeoutReason) (time.Duration, error) {
	sm.mu.RLock()
	defer sm.mu.RUnlock()
	rec, ok := sm.state.Inferences[inferenceID]
	if !ok {
		return 0, fmt.Errorf("%w: inference %d", types.ErrInferenceNotFound, inferenceID)
	}
	return sm.timeoutRemainingLocked(rec, reason, sm.state.LatestNonce+1)
}

// RefusalProofMarkMs is the floor block time from which a pending inference is past its refusal deadline plus RefusalProofWindowSeconds. It is a function of journaled state only: the record's anchor, the session config, and the protocol constant.
func RefusalProofMarkMs(rec *types.InferenceRecord, config types.SessionConfig) (int64, error) {
	mark, err := TimeoutMarkMs(rec, config, types.TimeoutReason_TIMEOUT_REASON_REFUSED)
	if err != nil {
		return 0, err
	}
	window := secondsToMs(types.RefusalProofWindowSeconds)
	if mark > math.MaxInt64-window {
		return math.MaxInt64, nil
	}
	return mark + window, nil
}

// RefusalProofClosed reports that a pending inference is past its refusal deadline plus RefusalProofWindowSeconds at the next diff's height floor. It is a function of journaled state only, so every verifier that has the journal agrees.
func (sm *StateMachine) RefusalProofClosed(inferenceID uint64) bool {
	sm.mu.RLock()
	defer sm.mu.RUnlock()
	rec, ok := sm.state.Inferences[inferenceID]
	if !ok {
		return false
	}
	mark, err := RefusalProofMarkMs(rec, sm.state.Config)
	if err != nil {
		return false
	}
	p, err := sm.floorPointLocked(sm.state.LatestNonce + 1)
	if err != nil {
		return false
	}
	floor, err := sm.floorTimeMsLocked(p)
	if err != nil {
		return false
	}
	return floor >= mark
}

func (sm *StateMachine) TimeoutDue(inferenceID uint64, reason types.TimeoutReason) error {
	sm.mu.RLock()
	defer sm.mu.RUnlock()
	rec, ok := sm.state.Inferences[inferenceID]
	if !ok {
		return fmt.Errorf("%w: inference %d", types.ErrInferenceNotFound, inferenceID)
	}
	return sm.checkTimeoutDueLocked(rec, reason, sm.state.LatestNonce+1)
}
