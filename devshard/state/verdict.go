package state

import "devshard/types"

// VerdictCounts reports whether a validation or a vote on inferenceID would count if the next diff carried it: apply accepts it and marks its signer in the record. It tries the tx and undoes it, so the state does not change.
func (sm *StateMachine) VerdictCounts(inferenceID uint64, tx *types.DevshardTx) bool {
	sm.mu.Lock()
	defer sm.mu.Unlock()
	before, live := sm.state.Inferences[inferenceID]
	if !live {
		return false
	}
	trial, err := sm.beginJournalLocked()
	if err != nil {
		return false
	}
	defer sm.closeJournalLocked(trial)
	var discarded []deferredObsWrite
	sm.obsDeferred = &discarded
	defer func() { sm.obsDeferred = nil }()
	if err := sm.applyTx(tx, sm.state.LatestNonce+1); err != nil {
		return false
	}
	return sm.state.Inferences[inferenceID].ValidatedBy != before.ValidatedBy
}
