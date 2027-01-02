package state

import (
	"fmt"

	"devshard/types"
)

func EvidenceSequence(rec *types.InferenceRecord, confirm, tx *types.DevshardTx) []*types.DevshardTx {
	if rec == nil || tx == nil {
		return nil
	}
	if tx.GetFinishInference() != nil && rec.Status == types.StatusPending {
		if confirm == nil || confirm.GetConfirmStart() == nil {
			return nil
		}
		return []*types.DevshardTx{confirm, tx}
	}
	return []*types.DevshardTx{tx}
}

// See docs/state-machine.md, "Judging challenge evidence".
func (sm *StateMachine) CheckEvidence(rec *types.InferenceRecord, txs ...*types.DevshardTx) error {
	return sm.checkEvidence(rec, txs, true)
}

func (sm *StateMachine) CheckEvidenceCached(rec *types.InferenceRecord, txs ...*types.DevshardTx) error {
	return sm.checkEvidence(rec, txs, false)
}

type unboundSigner struct {
	recovered, expected string
	err                 error
}

func (sm *StateMachine) checkEvidence(rec *types.InferenceRecord, txs []*types.DevshardTx, resolve bool) error {
	unbound, err := sm.checkEvidenceState(rec, txs, resolve)
	if err != nil {
		return err
	}
	for _, u := range unbound {
		if !sm.CheckWarmKey(u.recovered, u.expected) {
			return u.err
		}
	}
	return nil
}

func (sm *StateMachine) checkEvidenceState(rec *types.InferenceRecord, txs []*types.DevshardTx, resolve bool) ([]unboundSigner, error) {
	if rec == nil || len(txs) == 0 {
		return nil, fmt.Errorf("%w: no evidence", types.ErrInvalidTransition)
	}
	sm.mu.RLock()
	defer sm.mu.RUnlock()

	expected, ok := sm.slotToAddress[rec.ExecutorSlot]
	if !ok {
		return nil, fmt.Errorf("%w: slot %d", types.ErrSlotNotInGroup, rec.ExecutorSlot)
	}
	var unbound []unboundSigner
	allowed := func(slot uint32, recovered string) bool {
		if sm.hostSignerCachedLocked(slot, recovered) {
			return true
		}
		if _, bound := sm.state.WarmKeys[slot]; bound || !resolve {
			return false
		}
		unbound = append(unbound, unboundSigner{recovered: recovered, expected: expected})
		return true
	}

	status := rec.Status
	var inferenceID uint64
	for i, tx := range txs {
		n := len(unbound)
		var id uint64
		var sigErr error
		var err error
		switch {
		case tx.GetConfirmStart() != nil:
			msg := tx.GetConfirmStart()
			id, sigErr = msg.InferenceId, types.ErrInvalidExecutorSig
			if status != types.StatusPending {
				return nil, fmt.Errorf("%w: confirm expects pending, got %d", types.ErrInvalidTransition, status)
			}
			err = sm.checkReceiptLocked(rec, msg, allowed)
			if err == nil {
				sm.noteStampTimeRaiseLocked("challenge", "confirm", msg.ObservedHeight, msg.ObservedTimeMs)
				err = sm.checkConfirmObservedTimeLocked("challenge", rec, msg.ObservedHeight, msg.ObservedBlockHash, msg.ObservedTimeMs)
			}
			if err == nil {
				err = sm.checkExecutorStampClockLocked("challenge", "confirm", msg.ObservedHeight, msg.ObservedTimeMs)
			}
			status = types.StatusStarted
		case tx.GetFinishInference() != nil:
			msg := tx.GetFinishInference()
			id, sigErr = msg.InferenceId, types.ErrInvalidProposerSig
			if status != types.StatusStarted {
				return nil, fmt.Errorf("%w: finish expects started, got %d", types.ErrInvalidTransition, status)
			}
			_, err = sm.checkFinishLocked(rec, msg, allowed)
			if err == nil {
				sm.noteStampTimeRaiseLocked("challenge", "finish", msg.ObservedHeight, msg.ObservedTimeMs)
				err = sm.checkExecutorStampClockLocked("challenge", "finish", msg.ObservedHeight, msg.ObservedTimeMs)
			}
			status = types.StatusFinished
		default:
			return nil, fmt.Errorf("%w: evidence is a ConfirmStart or a Finish", types.ErrInvalidTransition)
		}
		if err != nil {
			return nil, err
		}
		if i == 0 {
			inferenceID = id
		} else if id != inferenceID {
			return nil, fmt.Errorf("%w: evidence for inference %d and %d", types.ErrInvalidTransition, inferenceID, id)
		}
		for j := n; j < len(unbound); j++ {
			unbound[j].err = fmt.Errorf("%w: expected %s (slot %d), got %s", sigErr, expected, rec.ExecutorSlot, unbound[j].recovered)
		}
	}
	if _, err := sm.logPlaneErrLocked(sm.state.LatestNonce+1, txs); err != nil {
		return nil, err
	}
	for _, tx := range txs {
		if err := sm.ackHashMismatchLocked(tx.GetHeightAck()); err != nil {
			return nil, err
		}
	}
	return unbound, nil
}
