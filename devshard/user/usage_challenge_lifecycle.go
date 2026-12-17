package user

import (
	"context"
	"errors"
	"slices"

	"devshard/logging"
	"devshard/state"
	"devshard/types"
)

func (s *Session) registerUsagePollLocked(id uint64, rec *types.InferenceRecord, release func()) bool {
	if rec == nil || !state.UsageChallengeInProgress(rec) || s.usageChallengePolls[id] != nil {
		return false
	}
	if result := s.usageChallengeFundsLocked(); result.Outcome != UsageChallengePollReady {
		s.reportUsageChallengeLocked(id, rec.UsageChallengeReason, UsageChallengeRefused, result.Detail)
		return false
	}
	mark := rec.UsageChallengeOpenedAtMs
	if step, err := s.sm.NextUsageChallengeStep(id, nil); err == nil {
		mark = step.MarkMs
	}
	if !s.timeoutSink.RegisterUsageChallenge(s.escrowID, id, rec.UsageChallengeReason, mark, release) {
		s.reportUsageChallengeLocked(id, rec.UsageChallengeReason, UsageChallengeRefused, UsageChallengeDetailScheduleUnavailable)
		return false
	}
	if s.usageChallengePolls == nil {
		s.usageChallengePolls = make(map[uint64]*usageChallengePoll)
	}
	s.usageChallengePolls[id] = &usageChallengePoll{
		reason: rec.UsageChallengeReason,
		votes:  make(map[string]*types.UsageChallengeVote), failures: make(map[string]*types.UsageChallengeRPCFailure),
	}
	return true
}

func (s *Session) composeUsagePollLocked(ctx context.Context, id uint64, tx *types.DevshardTx) (types.Diff, int, UsageChallengePollResult) {
	if ctx.Err() != nil {
		return types.Diff{}, 0, usagePollCanceled
	}
	poll := s.usageChallengePolls[id]
	poll.posting = true
	defer func() { poll.posting = false }()
	diff, idx, err := s.composeDiffLockedInclude(ctx, []*types.DevshardTx{tx}, nil, 0, true)
	if slices.Contains(diff.Txs, tx) {
		if tx.GetUsageChallengeVotes() != nil || state.UsageChallengeAnswerCloses(tx.GetUsageChallengeVote().GetVote().GetOutcome()) {
			return diff, idx, UsageChallengePollResult{Outcome: UsageChallengePollDone, Applied: true, Detail: UsageChallengeDetailCPUClosed}
		}
		return diff, idx, UsageChallengePollResult{Outcome: UsageChallengePollNext, Applied: true}
	}
	_, result := s.usageChallengePollStepLocked(id)
	switch {
	case result.Outcome != UsageChallengePollReady:
		return diff, idx, result
	case errors.Is(err, types.ErrInsufficientBalance):
		return diff, idx, usagePollUnfunded
	case errors.Is(err, types.ErrNonceLimitExceeded):
		return diff, idx, usagePollNonceCapped
	case err != nil:
		return diff, idx, usagePollBusy
	default:
		return diff, idx, UsageChallengePollResult{Outcome: UsageChallengePollDone, Detail: UsageChallengeDetailVoteRejected}
	}
}

func (s *Session) dispatchUsagePoll(ctx context.Context, diff types.Diff, idx int) {
	if diff.Nonce == 0 {
		return
	}
	if _, err := s.dispatchPendingDiff(ctx, diff, idx); err != nil {
		logging.Debug("usage challenge diff broadcast deferred to catch-up", "escrow", s.escrowID, "nonce", diff.Nonce, "error", err)
	}
}

// ForgetUsageChallengePoll drops observations when the schedule exhausts its
// retries without applying a close to the dispute.
func (s *Session) ForgetUsageChallengePoll(id uint64, detail string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if poll := s.usageChallengePolls[id]; poll != nil {
		s.dropUsageChallengePollLocked(id, poll, detail, true)
	}
}

// dropUsageChallengePollLocked ends a poll. reportRefused tells that its collected votes reached no diff.
func (s *Session) dropUsageChallengePollLocked(id uint64, poll *usageChallengePoll, detail string, reportRefused bool) {
	if poll.cancel != nil {
		poll.cancel()
	}
	if reportRefused {
		s.refuseUsageChallengeVotesLocked(id, poll, detail)
	}
	delete(s.usageChallengePolls, id)
}

func (s *Session) finishUsageChallengePollLocked(id uint64, poll *usageChallengePoll, detail string, reportRefused bool) {
	s.dropUsageChallengePollLocked(id, poll, detail, reportRefused)
	if poll.history != nil {
		s.pendingTxs = slices.DeleteFunc(s.pendingTxs, func(tx *types.DevshardTx) bool { return tx == poll.history })
		delete(s.pendingTxKeys, devshardTxKey(poll.history))
	}
	s.timeoutSink.CancelUsageChallenge(s.escrowID, id, detail)
}

func (s *Session) PruneUsageChallengePolls() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.pruneUsageChallengesLocked()
	s.pruneUsageChallengePollsLocked()
}

func (s *Session) pruneUsageChallengePollsLocked() {
	if len(s.usageChallengePolls) == 0 {
		return
	}
	result := s.usageChallengeFundsLocked()
	finalizing := s.sm.Phase() == types.PhaseFinalizing
	for id, poll := range s.usageChallengePolls {
		if poll.posting || poll.cpuClosed {
			// Its caller reports the outcome and sends the committed diff.
			continue
		}
		rec, live := s.sm.Inference(id)
		switch {
		case !live:
			s.finishUsageChallengePollLocked(id, poll, UsageChallengeDetailInferenceSealed, true)
		case finalizing && poll.history != nil:
			continue
		case result.Outcome != UsageChallengePollReady:
			s.finishUsageChallengePollLocked(id, poll, result.Detail, true)
		case poll.history == nil && !state.UsageChallengeInProgress(rec):
			s.finishUsageChallengePollLocked(id, poll, UsageChallengeDetailChallengeClosed, true)
		}
	}
}

func (s *Session) noteUsageRPCFailureLocked(id uint64, poll *usageChallengePoll, failure *types.UsageChallengeRPCFailure) {
	if failure == nil || poll.failures[failure.Address] != nil {
		return
	}
	poll.failures[failure.Address] = failure
	detail := UsageChallengeDetailRPCInvalidArgument
	if failure.Code == types.UsageChallengeRPCCode_USAGE_CHALLENGE_RPC_CODE_UNIMPLEMENTED {
		detail = UsageChallengeDetailRPCUnimplemented
	}
	s.timeoutSink.ReportUsageChallenge(UsageChallengeEvent{
		EscrowID: s.escrowID, Nonce: id, Reason: poll.reason, Stage: UsageChallengeRefused,
		Detail: detail, Verifier: failure.Address,
	})
}

func (s *Session) refuseUsageChallengeVotesLocked(id uint64, poll *usageChallengePoll, detail string) {
	for _, vote := range poll.votes {
		s.timeoutSink.ReportUsageChallenge(UsageChallengeEvent{
			EscrowID: s.escrowID, Nonce: id, Reason: poll.reason, Stage: UsageChallengeRefused,
			Detail: detail, Outcome: vote.Outcome, VoteReason: vote.Reason,
		})
	}
}

func (s *Session) noteUsageChallengeDiffLocked(diff types.Diff, invalidated []uint64) {
	for _, tx := range diff.Txs {
		if msg := tx.GetUsageChallengeVote(); msg != nil {
			if poll := s.usageChallengePolls[msg.InferenceId]; poll != nil {
				s.reportUsageVoteLocked(diff.Nonce, msg.InferenceId, poll, msg.Vote, UsageChallengeAnswered)
				poll.cpuClosed = state.UsageChallengeAnswerCloses(msg.Vote.Outcome)
				if state.UsageChallengeAnswerOpensGroup(msg.Vote.Outcome) {
					poll.assignedViolationKnown = true
				}
				for _, failure := range msg.RpcFailures {
					delete(poll.failures, failure.Address)
				}
			}
		}
		if msg := tx.GetUsageChallengeVotes(); msg != nil {
			if poll := s.usageChallengePolls[msg.InferenceId]; poll != nil {
				stage, detail := UsageChallengeBatch, UsageChallengeDetailBelowThreshold
				switch {
				case msg.ClosedByMl:
					stage, detail = UsageChallengeHistory, ""
				case slices.Contains(invalidated, msg.InferenceId):
					detail = UsageChallengeDetailInvalidated
				}
				s.timeoutSink.ReportUsageChallenge(UsageChallengeEvent{
					EscrowID: s.escrowID, Nonce: msg.InferenceId, Reason: poll.reason, Stage: stage,
					DiffNonce: diff.Nonce, Detail: detail,
				})
				for _, vote := range msg.Votes {
					if state.UsageChallengeAnswerInconclusive(vote.Outcome) {
						s.reportUsageVoteLocked(diff.Nonce, msg.InferenceId, poll, vote, UsageChallengeInconclusive)
					}
				}
				if msg.ClosedByMl {
					s.finishUsageChallengePollLocked(msg.InferenceId, poll, UsageChallengeDetailHistoryApplied, false)
				} else {
					poll.cpuClosed = true
				}
			}
		}
		if msg := tx.GetValidation(); msg != nil {
			s.recordUsageChallengeHistoryLocked(msg.InferenceId)
		}
	}
	s.pruneUsageChallengePollsLocked()
}

func (s *Session) reportUsageVoteLocked(diffNonce, id uint64, poll *usageChallengePoll, vote *types.UsageChallengeVote, stage UsageChallengeStage) {
	event := UsageChallengeEvent{EscrowID: s.escrowID, Nonce: id, DiffNonce: diffNonce, Reason: poll.reason,
		Stage: stage, Outcome: vote.Outcome, VoteReason: vote.Reason}
	s.timeoutSink.ReportUsageChallenge(event)
	if stage == UsageChallengeAnswered && state.UsageChallengeAnswerInconclusive(vote.Outcome) {
		event.Stage = UsageChallengeInconclusive
		s.timeoutSink.ReportUsageChallenge(event)
	}
}

func (s *Session) recordUsageChallengeHistoryLocked(id uint64) {
	poll := s.usageChallengePolls[id]
	if poll == nil || poll.history != nil {
		return
	}
	rec, live := s.sm.Inference(id)
	if !live || rec.UsageChallengeClosure != types.UsageChallengeClosure_USAGE_CHALLENGE_CLOSURE_ML {
		return
	}
	if len(poll.votes) == 0 {
		s.finishUsageChallengePollLocked(id, poll, UsageChallengeDetailMLClosed, false)
		return
	}
	// A collector must hold this lock to add a response. Freeze what has
	// already been recorded and let the canceled workers drain outside it.
	if poll.cancel != nil {
		poll.cancel()
	}
	poll.history = poll.batch(id, rec, true)
	s.addPendingTx(poll.history)
	s.armQuietSettleLocked()
}

func (s *Session) dropUnretainedUsageHistoriesLocked(previous, held, applied []*types.DevshardTx) {
	for id, poll := range s.usageChallengePolls {
		if poll.history != nil && slices.Contains(previous, poll.history) &&
			!slices.Contains(held, poll.history) && !slices.Contains(applied, poll.history) {
			s.finishUsageChallengePollLocked(id, poll, UsageChallengeDetailHistoryRejected, true)
		}
	}
}

// FlushUsageChallengeHistory sends the pending history before a temporarily
// restored session closes. The history moves no money, so a failure is logged
// and the settlement goes on. Working sessions deliver it by the composer.
func (s *Session) FlushUsageChallengeHistory(ctx context.Context) {
	for ctx.Err() == nil && s.usageChallengeHistoryPending() {
		diff, err := s.sendPendingDiff(ctx, nil, nil)
		if diff.Nonce == 0 {
			if s.usageChallengeHistoryPending() {
				logging.Warn("usage challenge history not sent before close", "escrow", s.escrowID, "error", err)
			}
			return
		}
		if err != nil {
			logging.Debug("usage challenge history broadcast deferred to catch-up", "escrow", s.escrowID, "nonce", diff.Nonce, "error", err)
		}
	}
}

func (s *Session) usageChallengeHistoryPending() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, poll := range s.usageChallengePolls {
		if poll.history != nil {
			return true
		}
	}
	return false
}
