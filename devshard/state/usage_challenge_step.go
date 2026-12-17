package state

import (
	"time"

	"devshard/types"
)

// UsageChallengeWindowRemaining is how long an assigned verifier may still answer at this floor.
func UsageChallengeWindowRemaining(endMs, floorMs int64) time.Duration {
	return time.Duration(endMs-floorMs) * time.Millisecond
}

// UsageChallengeStep describes the next check and its admission window at
// the carried floor. Group checks have no individual window end.
type UsageChallengeStep struct {
	Address string
	MarkMs  int64
	EndMs   int64
	FloorMs int64
	Group   bool
}

// Due reports that the carried floor has reached the step's mark.
func (step UsageChallengeStep) Due() bool { return step.FloorMs >= step.MarkMs }

// NextUsageChallengeStep picks the active individual window or the group.
func (sm *StateMachine) NextUsageChallengeStep(id uint64, failures []*types.UsageChallengeRPCFailure) (UsageChallengeStep, error) {
	sm.mu.RLock()
	defer sm.mu.RUnlock()
	rec, err := sm.usageChallengeRecordLocked(id)
	if err != nil {
		return UsageChallengeStep{}, err
	}
	if err := usageChallengeFinishedAndOpen(rec); err != nil {
		return UsageChallengeStep{}, err
	}
	marks, groupAt, floor, err := sm.usageChallengeWindowLocked(rec, failures, nil, sm.state.LatestNonce+1)
	if err != nil {
		return UsageChallengeStep{}, err
	}
	step := UsageChallengeStep{MarkMs: groupAt, FloorMs: floor, Group: true}
	if usageChallengeGroupAdmitted(floor, groupAt) {
		return step, nil
	}
	for i, address := range rec.UsageChallengeQueue {
		end := groupAt
		if i+1 < len(rec.UsageChallengeQueue) {
			end = marks[rec.UsageChallengeQueue[i+1]]
		}
		mark := marks[address]
		if end > max(floor, mark) &&
			usageChallengeIndividualAdmission(rec, address, usageChallengeYieldIndex(rec, address), max(floor, mark), mark, groupAt) == nil {
			return UsageChallengeStep{Address: address, MarkMs: mark, EndMs: end, FloorMs: floor}, nil
		}
	}
	return step, nil
}

// UsageChallengeFailure anchors an RPC failure to the applied prefix visible
// when the call returns. An unknown point cannot shorten the protocol window.
func (sm *StateMachine) UsageChallengeFailure(address string, code types.UsageChallengeRPCCode) *types.UsageChallengeRPCFailure {
	sm.mu.RLock()
	defer sm.mu.RUnlock()
	failure := &types.UsageChallengeRPCFailure{Address: address, Code: code}
	asOf := sm.state.LatestNonce + 1
	if floor, err := sm.usageChallengeFloorTimeLocked(asOf); err == nil {
		failure.FloorAsOfNonce = asOf
		failure.FloorTimeMs = floor
	}
	return failure
}
