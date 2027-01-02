package state

import (
	"devshard/observability"
	"devshard/types"
)

type OwedValidationPredicate func(id uint64, rec *types.InferenceRecord, validationRate uint32) bool

func (sm *StateMachine) SetOwedValidationPredicate(p OwedValidationPredicate) {
	sm.mu.Lock()
	defer sm.mu.Unlock()
	sm.owedPredicate = p
	sm.rebuildOwedLocked()
}

func (sm *StateMachine) OwedValidationIDs() []uint64 {
	sm.mu.RLock()
	defer sm.mu.RUnlock()
	if len(sm.owed) == 0 {
		return nil
	}
	ids := make([]uint64, 0, len(sm.owed))
	for id := range sm.owed {
		ids = append(ids, id)
	}
	return ids
}

func (sm *StateMachine) syncOwedLocked(id uint64) {
	if sm.owedPredicate == nil {
		return
	}
	rec := sm.state.Inferences[id]
	want := rec != nil && sm.owedPredicate(id, rec, sm.state.Config.ValidationRate)
	_, have := sm.owed[id]
	if want == have {
		return
	}
	if j := sm.journal; j != nil {
		j.owed.touch(sm.owed, id)
	}
	if sm.owed == nil {
		sm.owed = make(map[uint64]struct{})
	}
	if want {
		sm.owed[id] = struct{}{}
	} else {
		delete(sm.owed, id)
	}
	if sm.journal == nil {
		sm.publishOwedLocked()
	}
}

func (sm *StateMachine) publishOwedIfTouchedLocked(j *mutationJournal) {
	if j != nil && len(j.owed.pre) > 0 {
		sm.publishOwedLocked()
	}
}

// See docs/state-machine.md, "Validation obligations".
func (sm *StateMachine) rebuildOwedLocked() {
	if sm.owedPredicate == nil {
		sm.owed = nil
		sm.publishOwedLocked()
		return
	}
	rate := sm.state.Config.ValidationRate
	next := make(map[uint64]struct{})
	for id, rec := range sm.state.Inferences {
		if rec != nil && sm.owedPredicate(id, rec, rate) {
			next[id] = struct{}{}
		}
	}
	sm.owed = next
	sm.publishOwedLocked()
}

func (sm *StateMachine) publishOwedLocked() {
	if sm.owedPredicate == nil || sm.state == nil || sm.state.EscrowID == "" {
		return
	}
	observability.SetValidationOwed(sm.state.EscrowID, len(sm.owed))
}
