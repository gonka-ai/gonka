package ondemand

import (
	"context"
	"errors"
	"maps"
	"slices"
	"time"

	"devshard/cmd/gateway/store"
	"devshard/host"
	"devshard/transport"
	"devshard/types"
)

func finished(state store.OnDemandState) bool {
	return state != store.OnDemandWaiting && state != store.OnDemandVoteOpen
}

func voted(state store.OnDemandState) bool {
	return slices.Contains([]store.OnDemandState{store.OnDemandVoteOpen, store.OnDemandInvalidated, store.OnDemandValidatedByVote, store.OnDemandVoteUnresolved}, state)
}

func foundInvalid(before, after store.OnDemandValidation) bool {
	return before.State != store.OnDemandValid && !voted(before.State) && voted(after.State) && after.Host != noHost
}

func findRecord(session Session, nonce uint64) (record types.InferenceRecord, sealed, found bool) {
	if record, live := session.Inference(nonce); live {
		return record, false, true
	}
	record, sealed = session.SealedInference(nonce)
	return record, sealed, sealed
}

func verdictDeadline(record types.InferenceRecord, config types.SessionConfig, now time.Time) time.Time {
	confirmedAt := now
	if record.ConfirmedAt > 0 && !record.ClaimsVideo() {
		confirmedAt = time.Unix(max(record.ConfirmedAt, record.StartedAt), 0)
	}
	return confirmedAt.Add(time.Duration(config.ExecutionTimeout+int64(config.InferenceSealGraceSeconds)) * time.Second)
}

func slotIndex(group []types.SlotAssignment, slot uint32) int {
	return slices.IndexFunc(group, func(assigned types.SlotAssignment) bool { return assigned.SlotID == slot })
}

func addressIndex(group []types.SlotAssignment, address string) int {
	return slices.IndexFunc(group, func(assigned types.SlotAssignment) bool { return assigned.ValidatorAddress == address })
}

func participantOf(session Session, group []types.SlotAssignment, slot uint32) string {
	index, keys := slotIndex(group, slot), session.HostParticipantKeyList()
	if index < 0 || index >= len(keys) {
		return noHost
	}
	return keys[index]
}

func hasValidated(group []types.SlotAssignment, record types.InferenceRecord, address string) bool {
	return slices.ContainsFunc(group, func(assigned types.SlotAssignment) bool {
		return assigned.ValidatorAddress == address && record.ValidatedBy.IsSet(assigned.SlotID)
	})
}

func validatingHost(group []types.SlotAssignment, record types.InferenceRecord, validation store.OnDemandValidation) string {
	for _, assigned := range group {
		_, answered := validation.HostAnswers[assigned.ValidatorAddress]
		if (answered || assigned.ValidatorAddress == validation.Host) && record.ValidatedBy.IsSet(assigned.SlotID) {
			return assigned.ValidatorAddress
		}
	}
	return noHost
}

func openRound(validation *store.OnDemandValidation, group []types.SlotAssignment, record types.InferenceRecord) {
	confirmed := validation.State == store.OnDemandValid
	maps.DeleteFunc(validation.HostAnswers, func(address, answer string) bool {
		return !tookTheAnswer(answer) || (confirmed && hasValidated(group, record, address))
	})
	validation.Host, validation.SilentCalls = noHost, 0
	validation.State, validation.Reason = store.OnDemandWaiting, store.OnDemandNoteNone
	validation.Requests++
}

func tookTheAnswer(answer string) bool {
	return answer == answerTaken || answer == answerCannotValidate || answer == answerSilent
}

func verdictPending(validation *store.OnDemandValidation) bool {
	return slices.Contains(slices.Collect(maps.Values(validation.HostAnswers)), answerTaken)
}

func closeUndecided(validation *store.OnDemandValidation, note store.OnDemandNote) {
	for _, answer := range validation.HostAnswers {
		if tookTheAnswer(answer) {
			validation.State, validation.Reason = store.OnDemandNoResult, store.OnDemandNoteNone
			return
		}
	}
	if validation.Reason == store.OnDemandNoteExecutorUnreachable {
		note = store.OnDemandNoteExecutorUnreachable
	}
	validation.State, validation.Reason = store.OnDemandNotValidated, note
}

func closeWithoutRecord(validation *store.OnDemandValidation) {
	validation.Final = true
	switch validation.State {
	case store.OnDemandVoteOpen:
		validation.State, validation.Reason = store.OnDemandVoteUnresolved, store.OnDemandNoteEscrowClosed
	case store.OnDemandWaiting:
		closeUndecided(validation, store.OnDemandNoteEscrowClosed)
	}
}

func (s *Service) judge(session Session, validation *store.OnDemandValidation) (record types.InferenceRecord, group []types.SlotAssignment, canAsk bool) {
	record, sealed, found := findRecord(session, validation.Nonce)
	escrow := session.SnapshotStateNoInferences()
	settled := sealed || escrow.Phase == types.PhaseSettlement
	if !found {
		if settled {
			closeWithoutRecord(validation)
		}
		return record, escrow.Group, false
	}
	validation.VotesValid, validation.VotesInvalid, validation.VoteThreshold = record.VotesValid, record.VotesInvalid, session.VoteThreshold()
	validation.Final = settled
	validatedBy := validatingHost(escrow.Group, record, *validation)
	switch record.Status {
	case types.StatusChallenged:
		validation.State, validation.Reason, validation.Host = store.OnDemandVoteOpen, store.OnDemandNoteNone, validatedBy
		if settled {
			validation.State = store.OnDemandVoteUnresolved
		}
	case types.StatusInvalidated:
		validation.State, validation.Reason, validation.Host, validation.Final = store.OnDemandInvalidated, store.OnDemandNoteNone, validatedBy, true
	case types.StatusValidated:
		validation.State, validation.Reason, validation.Host, validation.Final = store.OnDemandValidatedByVote, store.OnDemandNoteNone, validatedBy, true
	case types.StatusTimedOut:
		validation.State, validation.Reason, validation.Final = store.OnDemandNotValidated, store.OnDemandNoteNotFinished, true
	case types.StatusFinished:
		if validatedBy != noHost {
			validation.State, validation.Reason, validation.Host = store.OnDemandValid, store.OnDemandNoteNone, validatedBy
			return record, escrow.Group, false
		}
		if settled && validation.State == store.OnDemandWaiting {
			closeUndecided(validation, store.OnDemandNoteTooLate)
		}
	}
	return record, escrow.Group, !settled && record.Status == types.StatusFinished && escrow.Phase == types.PhaseActive
}

func (s *Service) advance(ctx context.Context, session Session, validation store.OnDemandValidation, reachable map[string]bool) {
	before := validation
	validation.HostAnswers = maps.Clone(validation.HostAnswers)
	record, group, canAsk := s.judge(session, &validation)
	if validation.State == store.OnDemandWaiting {
		switch {
		case !s.deps.Now().Before(validation.Deadline):
			closeUndecided(&validation, store.OnDemandNoteTooLate)
		case canAsk:
			s.ask(ctx, session, group, record, before, &validation, reachable)
		}
	}
	s.save(ctx, before, validation)
}

func (s *Service) ask(ctx context.Context, session Session, group []types.SlotAssignment, record types.InferenceRecord, before store.OnDemandValidation, validation *store.OnDemandValidation, reachable map[string]bool) {
	executor := group[slotIndex(group, record.ExecutorSlot)].ValidatorAddress
	for {
		if validation.Host == noHost {
			if !reachable[executor] && s.deps.Now().Before(validation.RequestedAt.Add(executorWait)) {
				validation.Reason = store.OnDemandNoteExecutorUnreachable
				return
			}
			validation.Reason = store.OnDemandNoteNone
			next := nextHost(group, executor, record, validation.HostAnswers)
			if next == noHost {
				if !verdictPending(validation) {
					validation.State = store.OnDemandNoHostCouldValidate
				}
				return
			}
			validation.Host, validation.HostSince, validation.SilentCalls = next, s.deps.Now(), 0
			// Saved before the call, so a restart repeats it to the same host instead of asking a second one.
			s.save(ctx, before, *validation)
		}
		answer, err := call(ctx, session, addressIndex(group, validation.Host), validation.Nonce)
		if ctx.Err() != nil {
			return
		}
		if !recordAnswer(validation, answer, err, s.deps.Now(), verdictWaitFor(record)) {
			return
		}
		if answer == host.OnDemandAnswerTooLate && !verdictPending(validation) {
			closeUndecided(validation, store.OnDemandNoteTooLate)
			return
		}
		validation.Host = noHost
	}
}

func call(ctx context.Context, session Session, hostIdx int, nonce uint64) (host.OnDemandAnswer, error) {
	ctx, cancel := context.WithTimeout(ctx, callTimeout)
	defer cancel()
	return session.RequestValidation(ctx, hostIdx, nonce)
}

func nextHost(group []types.SlotAssignment, executor string, record types.InferenceRecord, answers map[string]string) string {
	for _, address := range host.OnDemandSlotOwners(group, executor) {
		if _, asked := answers[address]; !asked && !hasValidated(group, record, address) {
			return address
		}
	}
	return noHost
}

func verdictWaitFor(record types.InferenceRecord) time.Duration {
	if record.ClaimsVideo() {
		return videoVerdictWait
	}
	return verdictWait
}

func recordAnswer(validation *store.OnDemandValidation, answer host.OnDemandAnswer, err error, now time.Time, wait time.Duration) (done bool) {
	switch {
	case errors.Is(err, transport.ErrRequestValidationUnsupported):
		validation.HostAnswers[validation.Host] = answerUnsupported
		return true
	case err != nil:
		validation.SilentCalls++
		validation.HostAnswers[validation.Host] = answerSilent
		return validation.SilentCalls >= silentCallsPerHost
	case answer == host.OnDemandAnswerTaken, answer == host.OnDemandAnswerAlreadyValidated:
		validation.SilentCalls = 0
		validation.HostAnswers[validation.Host] = answerTaken
		return !now.Before(validation.HostSince.Add(wait))
	case validation.HostAnswers[validation.Host] == answerTaken:
		validation.HostAnswers[validation.Host] = answerCannotValidate
		return true
	default:
		validation.HostAnswers[validation.Host] = answer.String()
		return true
	}
}
