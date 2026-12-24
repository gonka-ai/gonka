package host

import (
	"context"
	"slices"

	"devshard"
	"devshard/observability"
	"devshard/types"
)

// The group may take onDemandStart validations of one executor plus one per onDemandShareDivisor of its finished answers. See devshard/docs/attacks.md, "On-demand validation".
const (
	onDemandStart             = 3
	onDemandShareDivisor      = 4
	onDemandStartGraceDivisor = 2
	onDemandNonceMargin       = 32
	onDemandUnjudgedMemory    = 256
)

// OnDemandAnswer is a host's reply to a request to validate one finished inference. Values match rpcpb.OnDemandAnswer.
type OnDemandAnswer int32

const (
	OnDemandAnswerUnspecified OnDemandAnswer = iota
	OnDemandAnswerTaken
	OnDemandAnswerAlreadyValidated
	OnDemandAnswerNotFinished
	OnDemandAnswerTooLate
	OnDemandAnswerQuota
	OnDemandAnswerNoCredit
	OnDemandAnswerOwnAnswer
	OnDemandAnswerCannotValidate
	OnDemandAnswerUnavailable
)

// String returns the metric and log label of the answer.
func (a OnDemandAnswer) String() string {
	switch a {
	case OnDemandAnswerTaken:
		return "taken"
	case OnDemandAnswerAlreadyValidated:
		return "already_validated"
	case OnDemandAnswerNotFinished:
		return "not_finished"
	case OnDemandAnswerTooLate:
		return "too_late"
	case OnDemandAnswerQuota:
		return "quota"
	case OnDemandAnswerNoCredit:
		return "no_credit"
	case OnDemandAnswerOwnAnswer:
		return "own_answer"
	case OnDemandAnswerCannotValidate:
		return "cannot_validate"
	case OnDemandAnswerUnavailable:
		return "unavailable"
	default:
		return "unspecified"
	}
}

// onDemandCount is what one executor's quota is computed from. It lives in memory, so a restart starts both counts at zero.
type onDemandCount struct {
	finished uint64
	taken    uint64
}

// onDemandFacts is everything decideOnDemand looks at.
type onDemandFacts struct {
	record           *types.InferenceRecord
	ownAnswer        bool
	alreadyValidated bool
	endedUnjudged    bool
	window           onDemandWindow
	hasCredit        bool
	taken            uint64
	allowance        uint64
}

// decideOnDemand returns OnDemandAnswerTaken, or the first rule that refuses the validation.
func decideOnDemand(f onDemandFacts) OnDemandAnswer {
	switch {
	case f.record == nil || f.record.Status != types.StatusFinished:
		return OnDemandAnswerNotFinished
	case f.ownAnswer:
		return OnDemandAnswerOwnAnswer
	case f.alreadyValidated:
		return OnDemandAnswerAlreadyValidated
	case f.endedUnjudged:
		return OnDemandAnswerCannotValidate
	case !f.window.open(f.record):
		return OnDemandAnswerTooLate
	case !f.hasCredit:
		return OnDemandAnswerNoCredit
	case f.taken >= f.allowance:
		return OnDemandAnswerQuota
	default:
		return OnDemandAnswerTaken
	}
}

// onDemandWindow is the session state that decides whether a validation can still start.
type onDemandWindow struct {
	Phase          types.SessionPhase
	Config         types.SessionConfig
	StateClock     int64
	LatestNonce    uint64
	MaxActiveNonce uint64
}

// open reports whether a validation of record may start. It leaves half of the seal grace and some nonces for the validation and the vote. The time counts from the start when the confirmation is dated before it. A finished video stays live until the settlement, so it has no deadline.
func (w onDemandWindow) open(record *types.InferenceRecord) bool {
	deadline := max(record.ConfirmedAt, record.StartedAt) + w.Config.ExecutionTimeout + int64(w.Config.InferenceSealGraceSeconds)/onDemandStartGraceDivisor
	return w.Phase == types.PhaseActive &&
		w.LatestNonce+onDemandNonceMargin <= w.MaxActiveNonce &&
		(record.ClaimsVideo() || w.StateClock <= deadline)
}

// onDemandAllowance is how many of executor's answers validator may validate on demand after finished of them. The allowances of all other addresses add up to onDemandStart + finished/onDemandShareDivisor.
func onDemandAllowance(group []types.SlotAssignment, executor, validator string, finished uint64) uint64 {
	owners := OnDemandSlotOwners(group, executor)
	if len(owners) == 0 {
		return 0
	}
	total := onDemandStart + finished/onDemandShareDivisor
	rounds, rest := total/uint64(len(owners)), total%uint64(len(owners))
	var allowance uint64
	for i, owner := range owners {
		if owner != validator {
			continue
		}
		allowance += rounds
		if uint64(i) < rest {
			allowance++
		}
	}
	return allowance
}

// OnDemandSlotOwners lists the owner of each slot that is not executor's: every address's first slot, then every second slot, and so on, walking the group from executor's first slot. Validation j belongs to entry j modulo the length, so the first validations go to different addresses.
func OnDemandSlotOwners(group []types.SlotAssignment, executor string) []string {
	start := 0
	for i, slot := range group {
		if slot.ValidatorAddress == executor {
			start = i
			break
		}
	}
	var rounds [][]string
	seen := make(map[string]int)
	for i := range group {
		addr := group[(start+i)%len(group)].ValidatorAddress
		if addr == executor {
			continue
		}
		round := seen[addr]
		seen[addr]++
		if round == len(rounds) {
			rounds = append(rounds, nil)
		}
		rounds[round] = append(rounds[round], addr)
	}
	return slices.Concat(rounds...)
}

// RequestValidation decides whether this host validates a finished inference of another executor and, if so, queues it like any other validation. OnDemandAnswerTaken promises an attempt, not a result: the same call sent again answers OnDemandAnswerAlreadyValidated until the attempt ends, and OnDemandAnswerCannotValidate if it ended without a verdict. A repeated call never counts toward the quota.
func (h *Host) RequestValidation(inferenceID uint64) OnDemandAnswer {
	job, answer := h.takeOnDemand(inferenceID)
	if answer == OnDemandAnswerTaken && !h.enqueueValidation(job) {
		h.mu.Lock()
		h.onDemandCountLocked(job.executorAddress).taken--
		h.mu.Unlock()
		answer = OnDemandAnswerUnavailable
	}

	observability.IncOnDemandValidation(answer.String())
	observability.Log(context.Background(), observability.LevelInfo, "on-demand validation answered", observability.StageValidationPicked, observability.WhereHostValidationQueue, h.escrowID, "", nil,
		"inference_id", inferenceID,
		"executor_address", job.executorAddress,
		"on_demand_answer", answer.String())
	return answer
}

// takeOnDemand decides on a validation and, when it is taken, marks it in flight and counts it. The job is empty for an inference that is not live.
func (h *Host) takeOnDemand(inferenceID uint64) (validateJob, OnDemandAnswer) {
	h.mu.Lock()
	defer h.mu.Unlock()
	rec, live := h.sm.GetInference(inferenceID)
	if !live {
		return validateJob{}, OnDemandAnswerNotFinished
	}
	job := h.newValidateJob(inferenceID, &rec, validationFlowOnDemand)
	answer := decideOnDemand(h.onDemandFactsLocked(inferenceID, &rec))
	if answer == OnDemandAnswerTaken {
		h.validating[inferenceID] = struct{}{}
		h.onDemandCountLocked(job.executorAddress).taken++
	}
	return job, answer
}

// rememberUnjudgedLocked keeps an on-demand validation that ended without a verdict, dropping the oldest when the memory is full. Caller holds h.mu.
func (h *Host) rememberUnjudgedLocked(inferenceID uint64) {
	if len(h.onDemandUnjudged) == onDemandUnjudgedMemory {
		h.onDemandUnjudged = slices.Delete(h.onDemandUnjudged, 0, 1)
	}
	h.onDemandUnjudged = append(h.onDemandUnjudged, inferenceID)
}

// onDemandFactsLocked gathers the facts for one live record. Caller holds h.mu.
func (h *Host) onDemandFactsLocked(inferenceID uint64, rec *types.InferenceRecord) onDemandFacts {
	executor := h.slotToAddr[rec.ExecutorSlot]
	self := h.slotToAddr[h.sortedSlots[0]]
	_, inFlight := h.validating[inferenceID]
	recorded := slices.ContainsFunc(h.addrToSlots[self], rec.ValidatedBy.IsSet)
	count := h.onDemandCountLocked(executor)
	until, held := h.validationCooldown[inferenceID]
	return onDemandFacts{
		record:           rec,
		ownAnswer:        executor == self,
		alreadyValidated: recorded || inFlight || h.hasMempoolValidationOrVote(inferenceID),
		endedUnjudged:    slices.Contains(h.onDemandUnjudged, inferenceID) || (held && until.IsZero()),
		window: onDemandWindow{
			Phase:          h.sm.Phase(),
			Config:         h.sm.Config(),
			StateClock:     h.sm.AutoSealStateClock().Clock,
			LatestNonce:    h.sm.LatestNonce(),
			MaxActiveNonce: types.MaxActiveNonce(h.chainMaxNonce(), len(h.group)),
		},
		hasCredit: devshard.CanValidate(h.validator, rec.Model),
		taken:     count.taken,
		allowance: onDemandAllowance(h.group, executor, self, count.finished),
	}
}

func (h *Host) onDemandCountLocked(executor string) *onDemandCount {
	count, ok := h.onDemandCounts[executor]
	if !ok {
		count = &onDemandCount{}
		h.onDemandCounts[executor] = count
	}
	return count
}

// countFinishedLocked adds the finished answers of an applied diff to their executors' quota. Every path that applies a diff to memory calls it once. Caller holds h.mu.
func (h *Host) countFinishedLocked(txs []*types.DevshardTx) {
	for _, tx := range txs {
		if fi := tx.GetFinishInference(); fi != nil {
			h.onDemandCountLocked(h.slotToAddr[fi.ExecutorSlot]).finished++
		}
	}
}
