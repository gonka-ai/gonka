package state

import (
	"fmt"
	"slices"

	"devshard/types"
)

// ValidationPrefillDivisor is the inference-price divisor for a prefill-only
// validation. V = floor((InputTokens + OutputTokens) * TokenPrice / 8).
const ValidationPrefillDivisor uint64 = 8

// ValidationFee is the freeze for one finished record. Overflow refuses the
// pay tx. A zero result is not an error; apply refuses V == 0 itself.
func ValidationFee(inputTokens, outputTokens, tokenPrice uint64) (uint64, error) {
	sum, ok := safeAdd(inputTokens, outputTokens)
	if !ok {
		return 0, types.ErrCostOverflow
	}
	product, ok := safeMul(sum, tokenPrice)
	if !ok {
		return 0, types.ErrCostOverflow
	}
	return product / ValidationPrefillDivisor, nil
}

func (sm *StateMachine) applyPayValidation(msg *types.MsgPayValidation) error {
	if msg == nil {
		return types.ErrEmptyTx
	}
	if sm.state.Phase != types.PhaseActive {
		return types.ErrSessionFinalizing
	}
	rec, ok := sm.inferenceForWriteLocked(msg.InferenceId)
	if !ok {
		if sealNonce, sealed := sm.sealedNonces[msg.InferenceId]; sealed && sealNonce > 0 {
			return fmt.Errorf("%w: inference %d", types.ErrInferenceSealed, msg.InferenceId)
		}
		return fmt.Errorf("%w: inference %d", types.ErrInferenceNotFound, msg.InferenceId)
	}
	if msg.EscrowId != sm.state.EscrowID {
		return fmt.Errorf("%w: expected %s, got %s", types.ErrEscrowIDMismatch, sm.state.EscrowID, msg.EscrowId)
	}
	if rec.Status != types.StatusFinished {
		return fmt.Errorf("%w: expected finished, got %d", types.ErrInvalidTransition, rec.Status)
	}
	if rec.ValidationAccounted {
		return fmt.Errorf("%w: validation already paid", types.ErrInvalidTransition)
	}
	if rec.ValidationReserved != 0 {
		return fmt.Errorf("%w: validation fee already reserved", types.ErrInvalidTransition)
	}
	v, err := ValidationFee(rec.InputTokens, rec.OutputTokens, sm.state.Config.TokenPrice)
	if err != nil {
		return err
	}
	if v == 0 {
		return fmt.Errorf("%w: validation fee is zero", types.ErrInvalidTransition)
	}
	if sm.state.Balance < v {
		return types.ErrInsufficientBalance
	}
	sm.state.Balance -= v
	rec.ValidationReserved = v
	rec.ValidationAccounted = true
	return sm.updateCommittedEntryLocked(msg.InferenceId, rec)
}

// payValidationCleanPassLocked pays the whole freeze to the validator slot of
// a MsgValidation that stays Finished with Valid == true. Caller holds sm.mu
// and has already applied that tx's inference accounting.
func (sm *StateMachine) payValidationCleanPassLocked(rec *types.InferenceRecord, validatorSlot uint32) {
	if rec == nil || rec.ValidationReserved == 0 {
		return
	}
	sm.hostStatsForWriteLocked(validatorSlot).Cost += rec.ValidationReserved
	rec.ValidationReserved = 0
}

// payValidationSplitLocked splits a still-frozen fee across the addresses in
// ValidatedBy, excluding the executor. One share per address, credited to
// slot(A), the lowest slot of A that is set. The remainder returns to Balance.
// Caller holds sm.mu and has already closed the challenge.
func (sm *StateMachine) payValidationSplitLocked(rec *types.InferenceRecord) {
	if rec == nil || rec.ValidationReserved == 0 {
		return
	}
	slots := sm.validationPayeeSlotsLocked(rec)
	if len(slots) == 0 {
		sm.state.Balance += rec.ValidationReserved
		rec.ValidationReserved = 0
		return
	}
	n := uint64(len(slots))
	share := rec.ValidationReserved / n
	remainder := rec.ValidationReserved % n
	for _, slot := range slots {
		sm.hostStatsForWriteLocked(slot).Cost += share
	}
	sm.state.Balance += remainder
	rec.ValidationReserved = 0
}

// validationPayeeSlotsLocked returns slot(A) for each address in S, ascending.
// S is the addresses with a ValidatedBy bit set, excluding the executor.
func (sm *StateMachine) validationPayeeSlotsLocked(rec *types.InferenceRecord) []uint32 {
	executor := sm.slotToAddress[rec.ExecutorSlot]
	slots := make([]uint32, 0, len(sm.addressToSlots))
	for addr, owned := range sm.addressToSlots {
		if addr == executor {
			continue
		}
		for _, slot := range owned {
			if rec.ValidatedBy.IsSet(slot) {
				slots = append(slots, slot)
				break
			}
		}
	}
	slices.Sort(slots)
	return slots
}

// releaseUnresolvedValidationLocked returns a freeze that is still open when
// the record seals or the session settles. Finished and Challenged are the
// open checks. A resolved record has already paid the freeze out.
func (sm *StateMachine) releaseUnresolvedValidationLocked(rec *types.InferenceRecord) {
	if rec == nil || rec.ValidationReserved == 0 {
		return
	}
	if rec.Status != types.StatusFinished && rec.Status != types.StatusChallenged {
		return
	}
	sm.state.Balance += rec.ValidationReserved
	rec.ValidationReserved = 0
}
