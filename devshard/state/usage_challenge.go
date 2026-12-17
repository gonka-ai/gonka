package state

import (
	"errors"
	"fmt"
	"math"
	"slices"
	"time"

	"devshard/types"
)

// See devshard/docs/inference-lifecycle.md.

// UsageChallengeWindow bounds one check and the wait for the next verifier without a yield.
const UsageChallengeWindow = 3 * time.Minute

// ErrUsageChallengeRPCFailure identifies an invalid verifier failure report.
var ErrUsageChallengeRPCFailure = errors.New("invalid usage challenge RPC failure report")

// IsUsageChallengeFloorUnavailable reports whether carrying the floor and time can resolve the error.
func IsUsageChallengeFloorUnavailable(err error) bool {
	return errors.Is(err, types.ErrFloorTimeMissing) ||
		errors.Is(err, types.ErrFloorNotRestored) ||
		errors.Is(err, types.ErrStampNotFloor)
}

// UsageChallengeMarks returns verifier and group admission times from floor-verified yields.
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
		if yieldedAt, ok := yields[address]; ok && yieldedAt >= mark {
			deadline = min(deadline, yieldedAt)
		}
		mark = deadline
	}
	if rec.UsageChallengeGroupAdmittedAtMs > 0 {
		mark = min(mark, rec.UsageChallengeGroupAdmittedAtMs)
	}
	return marks, mark
}

func usageChallengeOpen(rec *types.InferenceRecord) bool {
	return rec.UsageChallenged && rec.UsageChallengeClosure == types.UsageChallengeClosure_USAGE_CHALLENGE_CLOSURE_UNSPECIFIED
}

// UsageChallengeInProgress reports whether a dispute can still take votes.
func UsageChallengeInProgress(rec *types.InferenceRecord) bool {
	return rec.Status == types.StatusFinished && usageChallengeOpen(rec)
}

// UsageChallengeAnswerCloses reports whether an assigned outcome ends the dispute without the group.
func UsageChallengeAnswerCloses(outcome types.UsageChallengeOutcome) bool {
	return outcome == types.UsageChallengeOutcome_USAGE_CHALLENGE_OUTCOME_VALID ||
		outcome == types.UsageChallengeOutcome_USAGE_CHALLENGE_OUTCOME_INCONCLUSIVE_RECORD
}

// UsageChallengeAnswerOpensGroup reports whether the group must confirm an assigned answer.
func UsageChallengeAnswerOpensGroup(outcome types.UsageChallengeOutcome) bool {
	return outcome == types.UsageChallengeOutcome_USAGE_CHALLENGE_OUTCOME_VIOLATION
}

func (sm *StateMachine) usageChallengeFinishedAndOpen(rec *types.InferenceRecord) error {
	if sm.state.Phase != types.PhaseActive {
		return types.ErrSessionFinalizing
	}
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
	if err := sm.usageChallengeFinishedAndOpen(rec); err != nil {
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
	if err := usageChallengeFailureOrder(rec, failures, index); err != nil {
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
	yields, err := sm.usageChallengeRPCYieldsLocked(rec, failures, signed, diffNonce)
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

// VerifyUsageChallengeVote checks the signature and returns the group address without checking admission.
func (sm *StateMachine) VerifyUsageChallengeVote(id uint64, vote *types.UsageChallengeVote) (string, error) {
	verify, err := sm.UsageChallengeVoteVerifier(id)
	if err != nil {
		return "", err
	}
	return verify(vote)
}

// VerifyStoredUsageChallengeVote checks a saved answer against its live or sealed response.
func (sm *StateMachine) VerifyStoredUsageChallengeVote(id uint64, vote *types.UsageChallengeVote) (string, error) {
	address, err := sm.VerifyUsageChallengeVote(id, vote)
	if !errors.Is(err, types.ErrInferenceSealed) {
		return address, err
	}
	sm.mu.RLock()
	escrowID := sm.state.EscrowID
	record, found := sm.lookupSealedInferenceLocked(id)
	sm.mu.RUnlock()
	if !found {
		return "", err
	}
	return sm.verifyUsageChallengeVote(id, escrowID, record.ExecutorSlot, record.ResponseHash, vote, sm.HostSignerAllowed)
}

// UsageChallengeVoteVerifier captures the record binding and checks signer authority when the vote is ready.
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

// UsageChallengeAnswerInconclusive reports whether the answer gives a reason without assigning blame.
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
		return vote.Fault == types.UsageChallengeFault_USAGE_CHALLENGE_FAULT_UNSPECIFIED && vote.Deviation == 0 && vote.Reason == types.UsageChallengeInconclusiveReason_USAGE_CHALLENGE_INCONCLUSIVE_REASON_UNSPECIFIED
	case types.UsageChallengeOutcome_USAGE_CHALLENGE_OUTCOME_VIOLATION:
		switch vote.Fault {
		case types.UsageChallengeFault_USAGE_CHALLENGE_FAULT_PAYLOAD_UNAVAILABLE,
			types.UsageChallengeFault_USAGE_CHALLENGE_FAULT_HASH_MISMATCH,
			types.UsageChallengeFault_USAGE_CHALLENGE_FAULT_EMPTY_STREAM,
			types.UsageChallengeFault_USAGE_CHALLENGE_FAULT_MALFORMED_PAYLOAD:
			return vote.Reason == types.UsageChallengeInconclusiveReason_USAGE_CHALLENGE_INCONCLUSIVE_REASON_UNSPECIFIED && vote.Deviation == 0
		case types.UsageChallengeFault_USAGE_CHALLENGE_FAULT_USAGE_INFLATED:
			return vote.Reason == types.UsageChallengeInconclusiveReason_USAGE_CHALLENGE_INCONCLUSIVE_REASON_UNSPECIFIED && vote.Deviation >= 0
		}
	case types.UsageChallengeOutcome_USAGE_CHALLENGE_OUTCOME_INCONCLUSIVE_VERIFIER:
		switch vote.Reason {
		case types.UsageChallengeInconclusiveReason_USAGE_CHALLENGE_INCONCLUSIVE_REASON_VERIFIER_FETCH,
			types.UsageChallengeInconclusiveReason_USAGE_CHALLENGE_INCONCLUSIVE_REASON_FETCH_BLAME_DISABLED,
			types.UsageChallengeInconclusiveReason_USAGE_CHALLENGE_INCONCLUSIVE_REASON_NO_RENDER,
			types.UsageChallengeInconclusiveReason_USAGE_CHALLENGE_INCONCLUSIVE_REASON_RENDER_BUSY,
			types.UsageChallengeInconclusiveReason_USAGE_CHALLENGE_INCONCLUSIVE_REASON_RENDER_UNAVAILABLE,
			types.UsageChallengeInconclusiveReason_USAGE_CHALLENGE_INCONCLUSIVE_REASON_RENDER_AMBIGUOUS,
			types.UsageChallengeInconclusiveReason_USAGE_CHALLENGE_INCONCLUSIVE_REASON_RENDER_FAILED,
			types.UsageChallengeInconclusiveReason_USAGE_CHALLENGE_INCONCLUSIVE_REASON_ALLOWANCE_UNAVAILABLE:
			return vote.Fault == types.UsageChallengeFault_USAGE_CHALLENGE_FAULT_UNSPECIFIED && vote.Deviation == 0
		}
	case types.UsageChallengeOutcome_USAGE_CHALLENGE_OUTCOME_INCONCLUSIVE_RECORD:
		return vote.Fault == types.UsageChallengeFault_USAGE_CHALLENGE_FAULT_UNSPECIFIED && vote.Deviation == 0 &&
			(vote.Reason == types.UsageChallengeInconclusiveReason_USAGE_CHALLENGE_INCONCLUSIVE_REASON_PAYLOAD_EXPIRED ||
				vote.Reason == types.UsageChallengeInconclusiveReason_USAGE_CHALLENGE_INCONCLUSIVE_REASON_TERMINAL_ERROR ||
				vote.Reason == types.UsageChallengeInconclusiveReason_USAGE_CHALLENGE_INCONCLUSIVE_REASON_TRUNCATED_TOOL_ARGUMENT)
	}
	return false
}

func usageChallengeFailureOrder(rec *types.InferenceRecord, failures []*types.UsageChallengeRPCFailure, beforeQueueIndex int) error {
	lastQueueIndex := -1
	for _, failure := range failures {
		index := slices.Index(rec.UsageChallengeQueue, failure.GetAddress())
		if index <= lastQueueIndex || index >= beforeQueueIndex {
			return fmt.Errorf("%w: RPC failure out of verifier order", types.ErrInvalidTransition)
		}
		lastQueueIndex = index
	}
	return nil
}

func (sm *StateMachine) usageChallengeRPCYieldsLocked(rec *types.InferenceRecord, failures []*types.UsageChallengeRPCFailure,
	signed map[string]struct{}, diffNonce uint64) ([]types.UsageChallengeYield, error) {
	seen := make(map[string]struct{}, len(failures))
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

		// Reports without a recoverable point remain in the diff history.
		if index < 0 || rec.UsageChallengeOpenedAtNonce == 0 || failure.FloorAsOfNonce <= rec.UsageChallengeOpenedAtNonce ||
			failure.FloorAsOfNonce > diffNonce || usageChallengeYieldIndex(rec, address) >= 0 {
			continue
		}
		floorTimeMs, err := sm.usageChallengeFloorTimeLocked(failure.FloorAsOfNonce)
		if err == nil && floorTimeMs == failure.FloorTimeMs {
			yields = append(yields, types.UsageChallengeYield{Address: address, FloorTimeMs: floorTimeMs, RPCCode: failure.Code})
		}
	}
	return yields, nil
}

func usageChallengeEligibleYields(yields []types.UsageChallengeYield, marks map[string]int64) []types.UsageChallengeYield {
	return slices.DeleteFunc(yields, func(report types.UsageChallengeYield) bool {
		return report.FloorTimeMs < marks[report.Address]
	})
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
	if priorYield >= 0 && rec.UsageChallengeYields[priorYield].Reason != types.UsageChallengeInconclusiveReason_USAGE_CHALLENGE_INCONCLUSIVE_REASON_UNSPECIFIED {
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
