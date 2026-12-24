package state

import (
	"fmt"
	"slices"

	"devshard/types"
)

func requiresActiveUsageChallengeNonce(tx *types.DevshardTx) bool {
	return tx.GetUsageChallenge() != nil ||
		tx.GetUsageChallengeVote() != nil ||
		(tx.GetUsageChallengeVotes() != nil && !tx.GetUsageChallengeVotes().ClosedByMl)
}

func (sm *StateMachine) applyUsageChallenge(msg *types.MsgUsageChallenge, diffNonce uint64) error {
	if msg == nil {
		return types.ErrEmptyTx
	}
	rec, err := sm.usageChallengeRecordLocked(msg.InferenceId)
	if err != nil {
		return err
	}
	if sm.state.Phase != types.PhaseActive {
		return types.ErrSessionFinalizing
	}
	if !types.SupportsUsageChallenge(sm.state.StateRootAndProtocolVersion) {
		return fmt.Errorf("%w: usage challenge in session %s", types.ErrProtocolVersionMismatch, sm.state.StateRootAndProtocolVersion)
	}
	switch msg.Reason {
	case types.UsageChallengeReason_USAGE_CHALLENGE_REASON_STREAM_UNBOUND,
		types.UsageChallengeReason_USAGE_CHALLENGE_REASON_EMPTY_STREAM,
		types.UsageChallengeReason_USAGE_CHALLENGE_REASON_OUTPUT_ABOVE_BYTES,
		types.UsageChallengeReason_USAGE_CHALLENGE_REASON_INPUT_ABOVE_BYTES,
		types.UsageChallengeReason_USAGE_CHALLENGE_REASON_UNMEASURED:
	default:
		return fmt.Errorf("%w: unknown usage challenge reason %d", types.ErrInvalidTransition, msg.Reason)
	}
	switch usageChallengeOpeningStatus(rec) {
	case UsageChallengeAlreadyOpened:
		return fmt.Errorf("%w: usage challenge already opened", types.ErrInvalidTransition)
	case UsageChallengeHasMLVote:
		return fmt.Errorf("%w: inference already has an ML vote", types.ErrInvalidTransition)
	case UsageChallengeNotFinished:
		return fmt.Errorf("%w: usage challenge requires finished, got %d", types.ErrInvalidTransition, rec.Status)
	}
	floorTimeMs, err := sm.usageChallengeFloorTimeLocked(diffNonce)
	if err != nil {
		return err
	}
	queue, err := usageChallengeQueue(sm.lastDiffRoot, msg.InferenceId, sm.state.Group, rec.ExecutorSlot)
	if err != nil {
		return err
	}
	if len(queue) == 0 {
		return types.ErrNoUsageChallengeVerifier
	}

	rec, _ = sm.inferenceForWriteLocked(msg.InferenceId)
	rec.UsageChallenged = true
	rec.UsageChallengeReason = msg.Reason
	rec.UsageChallengeOpenedAtMs = floorTimeMs
	rec.UsageChallengeOpenedAtNonce = diffNonce
	rec.UsageChallengeQueue = queue
	return sm.updateCommittedEntryLocked(msg.InferenceId, rec)
}

func (sm *StateMachine) applyUsageChallengeVote(msg *types.MsgUsageChallengeVote, diffNonce uint64) error {
	if msg == nil {
		return types.ErrEmptyTx
	}
	id := msg.InferenceId
	rec, err := sm.usageChallengeRecordLocked(id)
	if err != nil {
		return err
	}
	if err := sm.usageChallengeFinishedAndOpen(rec); err != nil {
		return err
	}
	floorTimeMs, err := sm.usageChallengeFloorTimeLocked(diffNonce)
	if err != nil {
		return err
	}
	address, err := sm.verifyUsageChallengeVote(id, sm.state.EscrowID, rec.ExecutorSlot, rec.ResponseHash, msg.Vote, sm.hostSignerAllowedLocked)
	if err != nil {
		return err
	}
	index, priorYield, err := usageChallengeIndividualVerifier(rec, address)
	if err != nil {
		return err
	}
	yields, err := sm.usageChallengeRPCYieldsLocked(rec, msg.RpcFailures, map[string]struct{}{address: {}}, diffNonce)
	if err != nil {
		return err
	}
	if err := usageChallengeFailureOrder(rec, msg.RpcFailures, index); err != nil {
		return err
	}
	marks, groupAt := UsageChallengeMarks(rec, yields)
	yields = usageChallengeEligibleYields(yields, marks)
	if err := usageChallengeIndividualAdmission(rec, address, priorYield, floorTimeMs, marks[address], groupAt); err != nil {
		return err
	}

	rec, _ = sm.inferenceForWriteLocked(id)
	switch outcome := msg.Vote.Outcome; {
	case UsageChallengeAnswerCloses(outcome):
		rec.UsageChallengeClosure = types.UsageChallengeClosure_USAGE_CHALLENGE_CLOSURE_CPU
	case UsageChallengeAnswerOpensGroup(outcome):
		rec.UsageChallengeGroupAdmittedAtMs = floorTimeMs
	case outcome == types.UsageChallengeOutcome_USAGE_CHALLENGE_OUTCOME_INCONCLUSIVE_VERIFIER:
		if priorYield >= 0 {
			// The queue already moved on the RPC failure; keep that time.
			prior := rec.UsageChallengeYields[priorYield]
			prior.Reason = msg.Vote.Reason
			rec.UsageChallengeYields = slices.Clone(rec.UsageChallengeYields)
			rec.UsageChallengeYields[priorYield] = prior
		} else {
			yields = append(yields, types.UsageChallengeYield{Address: address, FloorTimeMs: floorTimeMs, Reason: msg.Vote.Reason})
		}
	}
	if len(yields) != 0 {
		// Replace the slice so a trial apply cannot write into the journal's pre-state.
		rec.UsageChallengeYields = slices.Concat(rec.UsageChallengeYields, yields)
	}
	return sm.updateCommittedEntryLocked(id, rec)
}

func (sm *StateMachine) applyUsageChallengeVotes(msg *types.MsgUsageChallengeVotes, diffNonce uint64) error {
	if msg == nil {
		return types.ErrEmptyTx
	}
	id := msg.InferenceId
	rec, err := sm.usageChallengeRecordLocked(id)
	if err != nil {
		return err
	}
	if msg.ClosedByMl {
		if rec.UsageChallengeClosure != types.UsageChallengeClosure_USAGE_CHALLENGE_CLOSURE_ML {
			return fmt.Errorf("%w: usage challenge history requires ML closure", types.ErrInvalidTransition)
		}
	} else if err := sm.usageChallengeFinishedAndOpen(rec); err != nil {
		return err
	}
	if len(msg.Votes) == 0 {
		return fmt.Errorf("%w: empty usage challenge vote batch", types.ErrInvalidTransition)
	}
	floorTimeMs, err := sm.usageChallengeFloorTimeLocked(diffNonce)
	if err != nil {
		return err
	}
	signed := make(map[string]struct{}, len(msg.Votes))
	for _, vote := range msg.Votes {
		address, err := sm.verifyUsageChallengeVote(id, sm.state.EscrowID, rec.ExecutorSlot, rec.ResponseHash, vote, sm.hostSignerAllowedLocked)
		if err != nil {
			return err
		}
		if _, ok := signed[address]; ok {
			return fmt.Errorf("%w: slot %d", types.ErrDuplicateVote, vote.VoterSlot)
		}
		signed[address] = struct{}{}
	}
	yields, err := sm.usageChallengeRPCYieldsLocked(rec, msg.RpcFailures, signed, diffNonce)
	if err != nil {
		return err
	}
	if !msg.ClosedByMl {
		marks, groupAt := UsageChallengeMarks(rec, yields)
		yields = usageChallengeEligibleYields(yields, marks)
		if !usageChallengeGroupAdmitted(floorTimeMs, groupAt) {
			return fmt.Errorf("%w: usage challenge group is not admitted", types.ErrInvalidTransition)
		}
	}

	rec, _ = sm.inferenceForWriteLocked(id)
	if msg.ClosedByMl {
		rec.UsageChallengeClosure = types.UsageChallengeClosure_USAGE_CHALLENGE_CLOSURE_ML_HISTORY_RECORDED
	} else {
		rec.UsageChallengeClosure = types.UsageChallengeClosure_USAGE_CHALLENGE_CLOSURE_CPU
		if len(yields) != 0 {
			rec.UsageChallengeYields = slices.Concat(rec.UsageChallengeYields, yields)
		}
		if sm.usageChallengeViolationReached(msg.Votes, sm.state.Config.VoteThreshold) {
			if err := sm.invalidateInferenceLocked(id, rec); err != nil {
				return err
			}
		}
	}
	return sm.updateCommittedEntryLocked(id, rec)
}

// UsageChallengeViolationReached reports whether verified votes from distinct group addresses invalidate the inference.
func (sm *StateMachine) UsageChallengeViolationReached(votes []*types.UsageChallengeVote) bool {
	sm.mu.RLock()
	defer sm.mu.RUnlock()
	return sm.usageChallengeViolationReached(votes, sm.state.Config.VoteThreshold)
}

func (sm *StateMachine) usageChallengeViolationReached(votes []*types.UsageChallengeVote, threshold uint32) bool {
	var weight uint32
	for _, vote := range votes {
		if vote.Outcome == types.UsageChallengeOutcome_USAGE_CHALLENGE_OUTCOME_VIOLATION {
			weight += sm.addressToSlotCount[sm.slotToAddress[vote.VoterSlot]]
		}
	}
	return weight > threshold
}
