package state

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math"
	"time"

	"devshard/heightsync"
	"devshard/types"
)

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

func checkStartStamp(rec *types.InferenceRecord, height uint64, hash []byte) error {
	want, wantHash := StartStamp(rec)
	stamped := heightsync.StampPresent(hash)
	if want == 0 {
		if stamped || height != 0 {
			return fmt.Errorf("%w: confirm stamp %d, start carried no floor", types.ErrStampNotFloor, height)
		}
		return nil
	}
	if !stamped || height != want || !bytes.Equal(hash, wantHash) {
		return fmt.Errorf("%w: confirm stamp %d, start floor %d", types.ErrStampNotFloor, height, want)
	}
	return nil
}

func (sm *StateMachine) floorTimeMsLocked(p heightsync.FloorPoint) (int64, error) {
	if p.Height == 0 {
		return 0, nil
	}
	if sm.headerTimes == nil {
		return 0, fmt.Errorf("%w: no header time source for height %d", types.ErrHeaderPending, p.Height)
	}
	ms, err := sm.headerTimes.HeaderTimeMs(p.Height, p.Hash)
	if errors.Is(err, types.ErrHeaderPending) && sm.replayingPersisted {
		if awaiter, ok := sm.headerTimes.(HeaderTimeAwaiter); ok {
			ctx, cancel := context.WithTimeout(context.Background(), ReplayHeaderAwait)
			ms, err = awaiter.AwaitHeaderTimeMs(ctx, p.Height, p.Hash)
			cancel()
		}
	}
	if err != nil {
		return 0, err
	}
	if ms <= 0 {
		return 0, fmt.Errorf("%w: height %d has no block time", types.ErrHeaderPending, p.Height)
	}
	return ms, nil
}

func (sm *StateMachine) checkRaiseResolvableLocked(nonce uint64, tx *types.DevshardTx) error {
	cur, _ := sm.heightSyncFloor.Max()
	for _, c := range floorClaims(sm.state, []*types.DevshardTx{tx}) {
		if c.Signer == heightsync.SequencerSigner || c.Height <= cur || !heightsync.StampPresent(c.Hash) {
			continue
		}
		if _, err := sm.floorTimeMsLocked(heightsync.FloorPoint{Height: c.Height, Hash: c.Hash}); err != nil {
			return fmt.Errorf("floor claim %d at nonce %d: %w", c.Height, nonce, err)
		}
	}
	return nil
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

func (sm *StateMachine) timeoutWindowLocked(rec *types.InferenceRecord, reason types.TimeoutReason) (anchorMs, windowMs int64, err error) {
	return timeoutWindow(rec, sm.state.Config, reason)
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

func (sm *StateMachine) timeoutRemainingLocked(rec *types.InferenceRecord, reason types.TimeoutReason, nonce uint64) (time.Duration, error) {
	anchorMs, windowMs, err := sm.timeoutWindowLocked(rec, reason)
	if err != nil {
		return 0, err
	}
	p, err := sm.floorPointLocked(nonce)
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
