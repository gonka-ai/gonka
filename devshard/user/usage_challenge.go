package user

import (
	"slices"

	"devshard/state"
	"devshard/types"
)

type usageChallengeOpening struct {
	reason  types.UsageChallengeReason
	release func()
	tx      *types.DevshardTx
}

// SetUsageChallengePoC sets the gateway's empty stream check.
func (s *Session) SetUsageChallengePoC(check UsageChallengePoC) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.usageChallengePoC = check
}

func (s *Session) openServedUsageChallengeLocked(nonce uint64, comparison UsageChallengeComparison, facts ServedStreamFacts, outputTokens uint64) {
	if s.sm == nil || !s.timeoutLaneOpen || s.usageSink() == nil || s.usageChallengeOpenings[nonce] != nil {
		return
	}
	rec, live := s.sm.Inference(nonce)
	reason := comparison.Reason
	trigger := UsageChallengeEvent{
		EscrowID: s.escrowID, Nonce: nonce, Reason: reason, Stage: UsageChallengeTriggered,
		HasEvidence: true, DeclaredOutputTokens: outputTokens, StreamHashes: len(facts.Hashes),
		ClaimedTokens: comparison.ClaimedTokens, TokenBound: comparison.TokenBound,
	}
	if live {
		trigger.Model = rec.Model
	}
	s.usageSink().ReportUsageChallenge(trigger)
	if detail := s.usageChallengeBlockReasonLocked(nonce); detail != noUsageDetail {
		s.reportUsageChallengeLocked(nonce, reason, UsageChallengeSkipped, detail)
		return
	}
	release, held := s.usageSink().HoldUsageChallenge(s.escrowID)
	if !held {
		s.reportUsageChallengeLocked(nonce, reason, UsageChallengeSkipped, UsageChallengeDetailHoldUnavailable)
		return
	}
	opening := &usageChallengeOpening{reason: reason, release: release}
	if s.usageChallengeOpenings == nil {
		s.usageChallengeOpenings = make(map[uint64]*usageChallengeOpening)
	}
	s.usageChallengeOpenings[nonce] = opening
	if !usageChallengeAwaitsPoC(reason, outputTokens) {
		s.queueUsageChallengeLocked(nonce, opening)
		return
	}

	if s.usageChallengePoC == nil {
		s.discardUsageChallengeLocked(nonce, opening, UsageChallengeDetailPoCUnknown)
		return
	}
	check := UsageChallengePoCCheck{
		Participant: s.hostParticipantKeyLocked(int(nonce % uint64(len(s.group)))),
		StartedAt:   facts.StartedAt,
		CompletedAt: facts.CompletedAt,
	}
	if !s.usageChallengePoC.CheckEmptyStream(check, func(result UsageChallengePoCResult) {
		s.finishUsageChallengePoC(nonce, opening, result)
	}) {
		s.discardUsageChallengeLocked(nonce, opening, UsageChallengeDetailPoCStopped)
	}
}

func usageChallengeAwaitsPoC(reason types.UsageChallengeReason, outputTokens uint64) bool {
	return reason == types.UsageChallengeReason_USAGE_CHALLENGE_REASON_EMPTY_STREAM && outputTokens == 0
}

func (s *Session) finishUsageChallengePoC(nonce uint64, opening *usageChallengeOpening, result UsageChallengePoCResult) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.usageChallengeOpenings[nonce] != opening {
		return
	}
	switch result {
	case UsageChallengePoCDoesNotExplain:
		if detail := s.usageChallengeBlockReasonLocked(nonce); detail != noUsageDetail {
			s.discardUsageChallengeLocked(nonce, opening, detail)
			return
		}
		s.queueUsageChallengeLocked(nonce, opening)
	case UsageChallengePoCExplains:
		s.discardUsageChallengeLocked(nonce, opening, UsageChallengeDetailPoCExplainsEmptyStream)
	default:
		s.discardUsageChallengeLocked(nonce, opening, UsageChallengeDetailPoCUnknown)
	}
}

func (s *Session) queueUsageChallengeLocked(nonce uint64, opening *usageChallengeOpening) {
	tx := s.usageSink().UsageOpening(nonce, opening.reason)
	if s.txKeyQueuedOrApplied(devshardTxKey(tx)) {
		s.discardUsageChallengeLocked(nonce, opening, UsageChallengeDetailAlreadyOpened)
		return
	}
	opening.tx = tx
	s.addPendingTx(tx)
	s.armQuietSettleLocked()
}

func (s *Session) usageChallengeOpeningPendingLocked(id uint64, tx *types.DevshardTx) bool {
	opening := s.usageChallengeOpenings[id]
	return opening != nil && opening.tx == tx
}

func (s *Session) usageChallengeBlockReasonLocked(nonce uint64) UsageChallengeDetail {
	if result := s.usageChallengeFundsLocked(); result.Outcome != UsageChallengePollReady {
		return result.Detail
	}
	switch s.sm.UsageChallengeOpening(nonce) {
	case state.UsageChallengeCanOpen:
		return noUsageDetail
	case state.UsageChallengeSealed:
		return UsageChallengeDetailInferenceSealed
	case state.UsageChallengeAlreadyOpened:
		return UsageChallengeDetailAlreadyOpened
	case state.UsageChallengeHasMLVote:
		return UsageChallengeDetailMLVoteApplied
	case state.UsageChallengeNotFinished:
		return UsageChallengeDetailInferenceNotFinished
	case state.UsageChallengeNoVerifier:
		return UsageChallengeDetailNoVerifier
	default:
		return UsageChallengeDetailOpeningRejected
	}
}

func (s *Session) discardUsageChallengeLocked(nonce uint64, opening *usageChallengeOpening, detail UsageChallengeDetail) {
	delete(s.usageChallengeOpenings, nonce)
	s.reportUsageChallengeLocked(nonce, opening.reason, UsageChallengeSkipped, detail)
	opening.release()
}

func (s *Session) pruneUsageChallengesLocked() {
	if len(s.usageChallengeOpenings) == 0 {
		return
	}
	for nonce, opening := range s.usageChallengeOpenings {
		if detail := s.usageChallengeBlockReasonLocked(nonce); detail != noUsageDetail {
			s.discardUsageChallengeLocked(nonce, opening, detail)
			delete(s.pendingTxKeys, devshardTxKey(opening.tx))
		}
	}
	s.pendingTxs = slices.DeleteFunc(s.pendingTxs, func(tx *types.DevshardTx) bool {
		challenge := tx.GetUsageChallenge()
		return challenge != nil && !s.usageChallengeOpeningPendingLocked(challenge.InferenceId, tx)
	})
}

func (s *Session) dropUnretainedUsageChallengesLocked(previous, held, applied []*types.DevshardTx) {
	if len(s.usageChallengeOpenings) == 0 {
		return
	}
	for _, tx := range previous {
		challenge := tx.GetUsageChallenge()
		if challenge == nil || slices.Contains(held, tx) || slices.Contains(applied, tx) ||
			!s.usageChallengeOpeningPendingLocked(challenge.InferenceId, tx) {
			continue
		}
		opening := s.usageChallengeOpenings[challenge.InferenceId]
		s.discardUsageChallengeLocked(challenge.InferenceId, opening, UsageChallengeDetailOpeningRejected)
	}
}

func (s *Session) noteUsageChallengeAppliedLocked(challenge *types.MsgUsageChallenge) {
	nonce := challenge.InferenceId
	opening := s.usageChallengeOpenings[nonce]
	if opening == nil {
		return
	}
	delete(s.usageChallengeOpenings, nonce)
	s.reportUsageChallengeLocked(nonce, challenge.Reason, UsageChallengeApplied, noUsageDetail)
	rec, _ := s.sm.Inference(nonce)
	if s.registerUsagePollLocked(nonce, rec, opening.release) {
		return
	}
	opening.release()
}

func (s *Session) reportUsageChallengeLocked(nonce uint64, reason types.UsageChallengeReason, stage UsageChallengeStage, detail UsageChallengeDetail) {
	event := UsageChallengeEvent{
		EscrowID: s.escrowID, Nonce: nonce, Reason: reason, Stage: stage, Detail: detail,
	}
	if stage == UsageChallengeApplied {
		event.DiffNonce = s.nonce
	}
	s.usageSink().ReportUsageChallenge(event)
}

func (s *Session) deferMLUntilFinishLocked(pending, held []*types.DevshardTx) ([]*types.DevshardTx, []*types.DevshardTx) {
	if len(s.receivedStreams) == 0 || !s.timeoutLaneOpen || s.usageSink() == nil || s.usageChallengeSessionLocked().Outcome != UsageChallengePollReady ||
		!s.sm.UsageChallengeFloorKnown() {
		return pending, held
	}
	var finishing map[uint64]struct{}
	for _, tx := range pending {
		finish := tx.GetFinishInference()
		if finish == nil {
			continue
		}
		stream, waiting := s.receivedStreams[finish.InferenceId]
		if !waiting || stream.decision != UsageChallengeEligible {
			continue
		}
		hashes := servedFinishHashes{
			responseHash: finish.ResponseHash, servedHash: finish.ServedHash,
			inputTokens: finish.InputTokens, outputTokens: finish.OutputTokens,
		}
		reason := s.servedUsageChallengeReasonLocked(finish.InferenceId, stream.facts, hashes, judgeServedBinding(stream.facts.Hashes, hashes)).Reason
		if reason == types.UsageChallengeReason_USAGE_CHALLENGE_REASON_UNSPECIFIED || usageChallengeAwaitsPoC(reason, finish.OutputTokens) ||
			len(s.sm.UsageChallengeTargets(finish.ExecutorSlot)) == 0 {
			continue
		}
		if finishing == nil {
			finishing = make(map[uint64]struct{})
		}
		finishing[finish.InferenceId] = struct{}{}
	}
	if len(finishing) == 0 {
		return pending, held
	}
	pending = slices.DeleteFunc(pending, func(tx *types.DevshardTx) bool {
		if tx.GetValidation() == nil && tx.GetValidationVote() == nil {
			return false
		}
		id, _ := hostTxInferenceID(tx)
		if _, deferVote := finishing[id]; deferVote {
			held = append(held, tx)
			return true
		}
		return false
	})
	return pending, held
}
