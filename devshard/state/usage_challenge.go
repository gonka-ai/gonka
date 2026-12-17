package state

import (
	"errors"
	"fmt"
	"math"
	"slices"
	"time"

	"devshard/types"
)

// UsageChallengeWindow bounds one check and sets the floor time before the
// next queued verifier is admitted without a yield.
const UsageChallengeWindow = 3 * time.Minute

var ErrUsageChallengeRPCFailure = errors.New("invalid usage challenge RPC failure report")

// IsUsageChallengeFloorUnavailable reports an error that passes once the floor and its time are carried.
func IsUsageChallengeFloorUnavailable(err error) bool {
	return errors.Is(err, types.ErrFloorTimeMissing) ||
		errors.Is(err, types.ErrFloorNotRestored) ||
		errors.Is(err, types.ErrStampNotFloor)
}

// UsageChallengeMarks returns per-verifier marks and when individual admission
// ends and the group takes over. Pending yields must already have a verified floor.
func UsageChallengeMarks(rec *types.InferenceRecord, pending []types.UsageChallengeYield) (map[string]int64, int64) {
	if rec == nil || rec.UsageChallengeOpenedAtMs <= 0 {
		return nil, 0
	}

	yields := make(map[string]int64, len(rec.UsageChallengeYields)+len(pending))
	for _, yield := range rec.UsageChallengeYields {
		yields[yield.Address] = yield.FloorTimeMs
	}
	for _, yield := range pending {
		if _, exists := yields[yield.Address]; !exists {
			yields[yield.Address] = yield.FloorTimeMs
		}
	}

	mark := rec.UsageChallengeOpenedAtMs
	marks := make(map[string]int64, len(rec.UsageChallengeQueue))
	for _, address := range rec.UsageChallengeQueue {
		marks[address] = mark
		deadline := mark + min(UsageChallengeWindow.Milliseconds(), math.MaxInt64-mark)
		if yieldedAt, ok := yields[address]; ok {
			deadline = min(deadline, max(mark, yieldedAt))
		}
		mark = deadline
	}
	if rec.UsageChallengeGroupAdmittedAtMs > 0 {
		mark = min(mark, rec.UsageChallengeGroupAdmittedAtMs)
	}
	return marks, mark
}

func usageChallengeOpen(rec *types.InferenceRecord) bool {
	return rec.UsageChallenged && rec.UsageChallengeClosure == 0
}

// UsageChallengeInProgress reports a dispute that can still take votes.
func UsageChallengeInProgress(rec *types.InferenceRecord) bool {
	return rec.Status == types.StatusFinished && usageChallengeOpen(rec)
}

// UsageChallengeAnswerCloses reports an assigned verifier's outcome that ends the dispute without the group.
func UsageChallengeAnswerCloses(outcome types.UsageChallengeOutcome) bool {
	return outcome == types.UsageChallengeOutcome_USAGE_CHALLENGE_OUTCOME_VALID ||
		outcome == types.UsageChallengeOutcome_USAGE_CHALLENGE_OUTCOME_INCONCLUSIVE_RECORD
}

// UsageChallengeAnswerOpensGroup reports an assigned answer that the whole group must confirm.
func UsageChallengeAnswerOpensGroup(outcome types.UsageChallengeOutcome) bool {
	return outcome == types.UsageChallengeOutcome_USAGE_CHALLENGE_OUTCOME_VIOLATION
}

func usageChallengeFinishedAndOpen(rec *types.InferenceRecord) error {
	if !UsageChallengeInProgress(rec) {
		return fmt.Errorf("%w: usage challenge requires an open finished inference", types.ErrInvalidTransition)
	}
	return nil
}

// CanVerifyUsageChallenge checks admission against the latest applied prefix.
func (sm *StateMachine) CanVerifyUsageChallenge(id uint64, address string, failures []*types.UsageChallengeRPCFailure) error {
	sm.mu.RLock()
	defer sm.mu.RUnlock()
	rec, err := sm.usageChallengeRecordLocked(id)
	if err != nil {
		return err
	}
	if err := usageChallengeFinishedAndOpen(rec); err != nil {
		return err
	}
	if err := sm.usageChallengeVoterLocked(rec, address); err != nil {
		return err
	}
	diffNonce := sm.state.LatestNonce + 1
	signed := map[string]struct{}{address: {}}
	marks, groupAt, floorTimeMs, err := sm.usageChallengeWindowLocked(rec, failures, signed, diffNonce)
	if err != nil {
		return err
	}
	if usageChallengeGroupAdmitted(floorTimeMs, groupAt) {
		return nil
	}
	index, priorYield, err := usageChallengeIndividualVerifier(rec, address)
	if err != nil {
		return err
	}
	if _, err := sm.usageChallengeRPCYieldsLocked(rec, failures, signed, index, diffNonce); err != nil {
		return fmt.Errorf("%w: %w", ErrUsageChallengeRPCFailure, err)
	}
	return usageChallengeIndividualAdmission(rec, address, priorYield, floorTimeMs, marks[address], groupAt)
}

func (sm *StateMachine) usageChallengeWindowLocked(rec *types.InferenceRecord, failures []*types.UsageChallengeRPCFailure,
	signed map[string]struct{}, diffNonce uint64) (marks map[string]int64, groupAt, floorTimeMs int64, err error) {
	floorTimeMs, err = sm.usageChallengeFloorTimeLocked(diffNonce)
	if err != nil {
		return nil, 0, 0, err
	}
	yields, err := sm.usageChallengeRPCYieldsLocked(rec, failures, signed, -1, diffNonce)
	if err != nil {
		return nil, 0, 0, fmt.Errorf("%w: %w", ErrUsageChallengeRPCFailure, err)
	}
	marks, groupAt = UsageChallengeMarks(rec, yields)
	return marks, groupAt, floorTimeMs, nil
}

func (sm *StateMachine) usageChallengeRecordLocked(id uint64) (*types.InferenceRecord, error) {
	if rec := sm.state.Inferences[id]; rec != nil {
		return rec, nil
	}
	if sm.sealedNonces[id] > 0 {
		return nil, fmt.Errorf("%w: inference %d", types.ErrInferenceSealed, id)
	}
	return nil, fmt.Errorf("%w: inference %d", types.ErrInferenceNotFound, id)
}

func (sm *StateMachine) usageChallengeFloorTimeLocked(diffNonce uint64) (int64, error) {
	floor, err := sm.floorPointLocked(diffNonce)
	if err != nil {
		return 0, err
	}
	if floor.TimeMs <= 0 {
		return 0, fmt.Errorf("%w: usage challenge at height %d", types.ErrFloorTimeMissing, floor.Height)
	}
	return floor.TimeMs, nil
}

// UsageChallengeFloorKnown reports whether the next diff can time a dispute.
func (sm *StateMachine) UsageChallengeFloorKnown() bool {
	sm.mu.RLock()
	defer sm.mu.RUnlock()
	_, err := sm.usageChallengeFloorTimeLocked(sm.state.LatestNonce + 1)
	return err == nil
}

// UsageChallengeOpeningStatus tells whether a record can be disputed and, if not, the first reason against it.
type UsageChallengeOpeningStatus uint8

const (
	UsageChallengeCanOpen UsageChallengeOpeningStatus = iota
	UsageChallengeAlreadyOpened
	UsageChallengeHasMLVote
	UsageChallengeNotFinished
	UsageChallengeSealed
	UsageChallengeNoVerifier
)

func usageChallengeOpeningStatus(rec *types.InferenceRecord) UsageChallengeOpeningStatus {
	switch {
	case rec.UsageChallenged:
		return UsageChallengeAlreadyOpened
	case rec.ValidatedBy.Count() != 0:
		return UsageChallengeHasMLVote
	case rec.Status != types.StatusFinished:
		return UsageChallengeNotFinished
	default:
		return UsageChallengeCanOpen
	}
}

// UsageChallengeOpening answers for the current state what applying the opening will decide from the record.
func (sm *StateMachine) UsageChallengeOpening(id uint64) UsageChallengeOpeningStatus {
	sm.mu.RLock()
	defer sm.mu.RUnlock()
	rec, err := sm.usageChallengeRecordLocked(id)
	if errors.Is(err, types.ErrInferenceSealed) {
		return UsageChallengeSealed
	}
	if err != nil {
		return UsageChallengeNotFinished
	}
	status := usageChallengeOpeningStatus(rec)
	if status == UsageChallengeCanOpen && len(sm.usageChallengeTargetsLocked(rec.ExecutorSlot)) == 0 {
		return UsageChallengeNoVerifier
	}
	return status
}

// usageChallengeVerifier reports an address that may judge the executor's answer.
func usageChallengeVerifier(address, executor string) bool {
	return address != executor
}

// UsageChallengeTarget is a verifier's address and the group position of its first slot.
type UsageChallengeTarget struct {
	Address string
	Index   int
}

// UsageChallengeTargets lists every address that may check this executor, once each and in group order.
func (sm *StateMachine) UsageChallengeTargets(executorSlot uint32) []UsageChallengeTarget {
	sm.mu.RLock()
	defer sm.mu.RUnlock()
	return sm.usageChallengeTargetsLocked(executorSlot)
}

func (sm *StateMachine) usageChallengeTargetsLocked(executorSlot uint32) []UsageChallengeTarget {
	executor := sm.slotToAddress[executorSlot]
	seen := make(map[string]bool)
	var targets []UsageChallengeTarget
	for index, slot := range sm.state.Group {
		address := slot.ValidatorAddress
		if !usageChallengeVerifier(address, executor) || seen[address] {
			continue
		}
		seen[address] = true
		targets = append(targets, UsageChallengeTarget{Address: address, Index: index})
	}
	return targets
}

// VerifyUsageChallengeVote checks the signed response without changing state.
// It returns the voter's group address. Admission is checked when the vote is applied.
func (sm *StateMachine) VerifyUsageChallengeVote(id uint64, vote *types.UsageChallengeVote) (string, error) {
	verify, err := sm.UsageChallengeVoteVerifier(id)
	if err != nil {
		return "", err
	}
	return verify(vote)
}

// UsageChallengeVoteVerifier captures the record binding before a check starts.
// The verifier still checks the signer's authority when the vote is ready.
func (sm *StateMachine) UsageChallengeVoteVerifier(id uint64) (func(*types.UsageChallengeVote) (string, error), error) {
	sm.mu.RLock()
	defer sm.mu.RUnlock()
	rec, err := sm.usageChallengeRecordLocked(id)
	if err != nil {
		return nil, err
	}
	escrowID, executorSlot, responseHash := sm.state.EscrowID, rec.ExecutorSlot, rec.ResponseHash
	return func(vote *types.UsageChallengeVote) (string, error) {
		return sm.verifyUsageChallengeVote(id, escrowID, executorSlot, responseHash, vote, sm.HostSignerAllowed)
	}, nil
}

func (sm *StateMachine) verifyUsageChallengeVote(id uint64, escrowID string, executorSlot uint32, responseHash []byte,
	vote *types.UsageChallengeVote, signerAllowed func(uint32, string) bool) (string, error) {
	if vote == nil {
		return "", types.ErrEmptyTx
	}
	address, ok := sm.slotToAddress[vote.VoterSlot]
	if !ok {
		return "", fmt.Errorf("%w: slot %d", types.ErrSlotNotInGroup, vote.VoterSlot)
	}
	if !usageChallengeVerifier(address, sm.slotToAddress[executorSlot]) {
		return "", types.ErrSelfValidation
	}
	if !validUsageChallengeVoteShape(vote) {
		return "", fmt.Errorf("%w: malformed usage challenge vote", types.ErrInvalidTransition)
	}
	data, err := types.UsageChallengeVotePreimage(escrowID, id, responseHash, vote)
	if err != nil {
		return "", fmt.Errorf("marshal usage challenge vote: %w", err)
	}
	recovered, err := sm.verifier.RecoverAddress(data, vote.Signature)
	if err != nil {
		return "", fmt.Errorf("%w: vote from slot %d: %v", types.ErrInvalidVoteSig, vote.VoterSlot, err)
	}
	if !signerAllowed(vote.VoterSlot, recovered) {
		return "", fmt.Errorf("%w: vote from slot %d: expected %s, got %s",
			types.ErrInvalidVoteSig, vote.VoterSlot, address, recovered)
	}
	return address, nil
}

func (sm *StateMachine) usageChallengeVoterLocked(rec *types.InferenceRecord, address string) error {
	if address == "" || sm.addressToSlotCount[address] == 0 {
		return fmt.Errorf("%w: usage challenge address %q", types.ErrSlotNotInGroup, address)
	}
	if !usageChallengeVerifier(address, sm.slotToAddress[rec.ExecutorSlot]) {
		return types.ErrSelfValidation
	}
	return nil
}

// UsageChallengeAnswerInconclusive reports an answer that blames nobody and explains itself with a reason.
func UsageChallengeAnswerInconclusive(outcome types.UsageChallengeOutcome) bool {
	return outcome == types.UsageChallengeOutcome_USAGE_CHALLENGE_OUTCOME_INCONCLUSIVE_VERIFIER ||
		outcome == types.UsageChallengeOutcome_USAGE_CHALLENGE_OUTCOME_INCONCLUSIVE_RECORD
}

func validUsageChallengeVoteShape(vote *types.UsageChallengeVote) bool {
	if vote.Method != types.UsageChallengeMethod_USAGE_CHALLENGE_METHOD_CPU {
		return false
	}
	switch vote.Outcome {
	case types.UsageChallengeOutcome_USAGE_CHALLENGE_OUTCOME_VALID:
		return vote.Fault == 0 && vote.Deviation == 0 && vote.Reason == 0
	case types.UsageChallengeOutcome_USAGE_CHALLENGE_OUTCOME_VIOLATION:
		switch vote.Fault {
		case types.UsageChallengeFault_USAGE_CHALLENGE_FAULT_PAYLOAD_UNAVAILABLE,
			types.UsageChallengeFault_USAGE_CHALLENGE_FAULT_HASH_MISMATCH,
			types.UsageChallengeFault_USAGE_CHALLENGE_FAULT_EMPTY_STREAM,
			types.UsageChallengeFault_USAGE_CHALLENGE_FAULT_MALFORMED_PAYLOAD:
			return vote.Reason == 0
		}
	case types.UsageChallengeOutcome_USAGE_CHALLENGE_OUTCOME_INCONCLUSIVE_VERIFIER:
		return vote.Fault == 0 && vote.Deviation == 0 &&
			(vote.Reason == types.UsageChallengeInconclusiveReason_USAGE_CHALLENGE_INCONCLUSIVE_REASON_VERIFIER_FETCH ||
				vote.Reason == types.UsageChallengeInconclusiveReason_USAGE_CHALLENGE_INCONCLUSIVE_REASON_FETCH_BLAME_DISABLED)
	case types.UsageChallengeOutcome_USAGE_CHALLENGE_OUTCOME_INCONCLUSIVE_RECORD:
		return vote.Fault == 0 && vote.Deviation == 0 &&
			(vote.Reason == types.UsageChallengeInconclusiveReason_USAGE_CHALLENGE_INCONCLUSIVE_REASON_PAYLOAD_EXPIRED ||
				vote.Reason == types.UsageChallengeInconclusiveReason_USAGE_CHALLENGE_INCONCLUSIVE_REASON_TERMINAL_ERROR)
	}
	return false
}

func (sm *StateMachine) usageChallengeRPCYieldsLocked(rec *types.InferenceRecord, failures []*types.UsageChallengeRPCFailure,
	signed map[string]struct{}, beforeQueueIndex int, diffNonce uint64) ([]types.UsageChallengeYield, error) {
	seen := make(map[string]struct{}, len(failures))
	lastQueueIndex := -1
	var yields []types.UsageChallengeYield
	for _, failure := range failures {
		address := failure.GetAddress()
		if err := sm.usageChallengeVoterLocked(rec, address); err != nil {
			return nil, err
		}
		if _, ok := signed[address]; ok {
			return nil, fmt.Errorf("%w: RPC failure and signed vote for %s", types.ErrDuplicateVote, address)
		}
		if _, ok := seen[address]; ok {
			return nil, fmt.Errorf("%w: repeated RPC failure for %s", types.ErrDuplicateVote, address)
		}
		seen[address] = struct{}{}
		switch failure.Code {
		case types.UsageChallengeRPCCode_USAGE_CHALLENGE_RPC_CODE_INVALID_ARGUMENT,
			types.UsageChallengeRPCCode_USAGE_CHALLENGE_RPC_CODE_UNIMPLEMENTED:
		default:
			return nil, fmt.Errorf("%w: unknown usage challenge RPC code %d", types.ErrInvalidTransition, failure.Code)
		}
		index := slices.Index(rec.UsageChallengeQueue, address)
		if beforeQueueIndex >= 0 {
			if index <= lastQueueIndex || index >= beforeQueueIndex {
				return nil, fmt.Errorf("%w: RPC failure out of verifier order", types.ErrInvalidTransition)
			}
			lastQueueIndex = index
		}

		// Reports without a recoverable point remain in the diff history.
		if index < 0 || failure.FloorAsOfNonce > diffNonce || usageChallengeYieldIndex(rec, address) >= 0 {
			continue
		}
		floorTimeMs, err := sm.usageChallengeFloorTimeLocked(failure.FloorAsOfNonce)
		if err == nil && floorTimeMs == failure.FloorTimeMs {
			yields = append(yields, types.UsageChallengeYield{Address: address, FloorTimeMs: floorTimeMs, RPCCode: failure.Code})
		}
	}
	return yields, nil
}

func usageChallengeYieldIndex(rec *types.InferenceRecord, address string) int {
	return slices.IndexFunc(rec.UsageChallengeYields, func(yield types.UsageChallengeYield) bool {
		return yield.Address == address
	})
}

func usageChallengeIndividualVerifier(rec *types.InferenceRecord, address string) (index, priorYield int, err error) {
	index = slices.Index(rec.UsageChallengeQueue, address)
	if index < 0 {
		return -1, -1, fmt.Errorf("%w: address %s is not a queued verifier", types.ErrInvalidTransition, address)
	}
	return index, usageChallengeYieldIndex(rec, address), nil
}

func usageChallengeIndividualAdmission(rec *types.InferenceRecord, address string, priorYield int, floorTimeMs, mark, groupAt int64) error {
	if priorYield >= 0 && rec.UsageChallengeYields[priorYield].Reason != 0 {
		return fmt.Errorf("%w: verifier %s already yielded", types.ErrInvalidTransition, address)
	}
	if floorTimeMs < mark || floorTimeMs >= groupAt {
		return fmt.Errorf("%w: verifier %s is not admitted for an individual vote", types.ErrInvalidTransition, address)
	}
	return nil
}

func usageChallengeGroupAdmitted(floorTimeMs, groupAt int64) bool {
	return groupAt > 0 && floorTimeMs >= groupAt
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
	if err := usageChallengeFinishedAndOpen(rec); err != nil {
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
	yields, err := sm.usageChallengeRPCYieldsLocked(rec, msg.RpcFailures, map[string]struct{}{address: {}}, index, diffNonce)
	if err != nil {
		return err
	}
	marks, groupAt := UsageChallengeMarks(rec, yields)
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
	} else if err := usageChallengeFinishedAndOpen(rec); err != nil {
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
	yields, err := sm.usageChallengeRPCYieldsLocked(rec, msg.RpcFailures, signed, -1, diffNonce)
	if err != nil {
		return err
	}
	if !msg.ClosedByMl {
		_, groupAt := UsageChallengeMarks(rec, yields)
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
			sm.invalidateInferenceLocked(id, rec)
		}
	}
	return sm.updateCommittedEntryLocked(id, rec)
}

// UsageChallengeViolationReached reports votes that invalidate the inference. It takes verified votes
// from distinct group addresses.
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
