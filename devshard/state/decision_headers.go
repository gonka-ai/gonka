package state

import "devshard/types"

func (sm *StateMachine) withResolvedDecision(nonce uint64, _ []*types.DevshardTx, replay bool, fn func() error) error {
	if !replay {
		if err := sm.waitFloorTimeIfMissing(nonce); err != nil {
			return err
		}
	}
	sm.mu.Lock()
	defer sm.mu.Unlock()
	prevReplay := sm.replayingPersisted
	if replay {
		sm.replayingPersisted = true
	}
	defer func() { sm.replayingPersisted = prevReplay }()
	return fn()
}

// See docs/height-floor.md, "Carried time, not the header map".
func (sm *StateMachine) waitFloorTimeIfMissing(uint64) error {
	return nil
}

func (sm *StateMachine) maySettlementDrainOnNonceLocked(nonce uint64) bool {
	if sm.state.Phase != types.PhaseFinalizing {
		return false
	}
	fin := sm.state.FinalizeNonce
	if fin == 0 {
		fin = nonce
	}
	group := uint64(len(sm.state.Group))
	return nonce >= fin+group
}
