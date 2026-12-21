package user

import (
	"context"
	"errors"
	"slices"

	"devshard/logging"
	"devshard/state"
	"devshard/types"
)

func (s *Session) registerUsagePollLocked(id uint64, record *types.InferenceRecord, release func()) bool {
	if record == nil || !state.UsageChallengeInProgress(record) || s.usageChallengePolls[id] != nil {
		return false
	}
	if result := s.usageChallengeFundsLocked(); result.Outcome != UsageChallengePollReady {
		s.reportUsageChallengeLocked(id, record.UsageChallengeReason, UsageChallengeRefused, result.Detail)
		return false
	}
	mark := record.UsageChallengeOpenedAtMs
	if step, err := s.sm.NextUsageChallengeStep(id, nil); err == nil {
		mark = step.MarkMs
	}
	if !s.usageSink().RegisterUsageChallenge(s.escrowID, id, record.UsageChallengeReason, mark, release) {
		s.reportUsageChallengeLocked(id, record.UsageChallengeReason, UsageChallengeRefused, UsageChallengeDetailScheduleUnavailable)
		return false
	}
	if s.usageChallengePolls == nil {
		s.usageChallengePolls = make(map[uint64]*usageChallengePoll)
	}
	s.usageChallengePolls[id] = &usageChallengePoll{
		reason: record.UsageChallengeReason,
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
	diff, hostIndex, err := s.composeDiffLockedInclude(ctx, []*types.DevshardTx{tx}, nil, 0, true)
	if slices.Contains(diff.Txs, tx) {
		if tx.GetUsageChallengeVotes() != nil || state.UsageChallengeAnswerCloses(tx.GetUsageChallengeVote().GetVote().GetOutcome()) {
			return diff, hostIndex, UsageChallengePollResult{Outcome: UsageChallengePollDone, Applied: true, Detail: UsageChallengeDetailCPUClosed}
		}
		return diff, hostIndex, UsageChallengePollResult{Outcome: UsageChallengePollNext, Applied: true}
	}
	_, result := s.usageChallengePollStepLocked(id)
	switch {
	case result.Outcome != UsageChallengePollReady:
		return diff, hostIndex, result
	case errors.Is(err, types.ErrInsufficientBalance):
		return diff, hostIndex, usagePollUnfunded
	case errors.Is(err, types.ErrNonceLimitExceeded):
		return diff, hostIndex, usagePollNonceCapped
	case err != nil:
		return diff, hostIndex, usagePollBusy
	default:
		return diff, hostIndex, UsageChallengePollResult{Outcome: UsageChallengePollDone, Detail: UsageChallengeDetailVoteRejected}
	}
}

func (s *Session) dispatchUsagePoll(ctx context.Context, diff types.Diff, hostIndex int) {
	if diff.Nonce == noUsageDiff {
		return
	}
	if _, err := s.dispatchPendingDiff(ctx, diff, hostIndex); err != nil {
		logging.Debug("usage challenge diff broadcast deferred to catch-up", "escrow", s.escrowID, "nonce", diff.Nonce, "error", err)
	}
}

// ForgetUsageChallengePoll drops observations after the schedule exhausts its retries without closing the dispute.
func (s *Session) ForgetUsageChallengePoll(id uint64, detail UsageChallengeDetail) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if poll := s.usageChallengePolls[id]; poll != nil {
		s.dropUsageChallengePollLocked(id, poll, detail, true)
	}
}

func (s *Session) dropUsageChallengePollLocked(id uint64, poll *usageChallengePoll, detail UsageChallengeDetail, reportRefused bool) {
	if poll.cancel != nil {
		poll.cancel()
	}
	if reportRefused {
		s.refuseUsageChallengeVotesLocked(id, poll, detail)
	}
	delete(s.usageChallengePolls, id)
}

func (s *Session) finishUsageChallengePollLocked(id uint64, poll *usageChallengePoll, detail UsageChallengeDetail, reportRefused bool) {
	s.dropUsageChallengePollLocked(id, poll, detail, reportRefused)
	if poll.history != nil {
		s.pendingTxs = slices.DeleteFunc(s.pendingTxs, func(tx *types.DevshardTx) bool { return tx == poll.history })
		delete(s.pendingTxKeys, devshardTxKey(poll.history))
	}
	s.usageSink().CancelUsageChallenge(s.escrowID, id, string(detail))
}

// PruneUsageChallengePolls releases pending challenges the session can no longer fund.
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
		record, live := s.sm.Inference(id)
		switch {
		case !live:
			s.finishUsageChallengePollLocked(id, poll, UsageChallengeDetailInferenceSealed, true)
		case finalizing && poll.history != nil:
			continue
		case result.Outcome != UsageChallengePollReady:
			s.finishUsageChallengePollLocked(id, poll, result.Detail, true)
		case poll.history == nil && !state.UsageChallengeInProgress(record):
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
	s.usageSink().ReportUsageChallenge(UsageChallengeEvent{
		EscrowID: s.escrowID, Nonce: id, Reason: poll.reason, Stage: UsageChallengeRefused,
		Detail: detail, Verifier: failure.Address,
	})
}

func (s *Session) refuseUsageChallengeVotesLocked(id uint64, poll *usageChallengePoll, detail UsageChallengeDetail) {
	for _, vote := range poll.votes {
		if vote == poll.committedViolation {
			continue
		}
		s.usageSink().ReportUsageChallenge(UsageChallengeEvent{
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
					poll.committedViolation = msg.Vote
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
					stage, detail = UsageChallengeHistory, noUsageDetail
				case slices.Contains(invalidated, msg.InferenceId):
					detail = UsageChallengeDetailInvalidated
				}
				s.usageSink().ReportUsageChallenge(UsageChallengeEvent{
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
	s.usageSink().ReportUsageChallenge(event)
	if stage == UsageChallengeAnswered && state.UsageChallengeAnswerInconclusive(vote.Outcome) {
		event.Stage = UsageChallengeInconclusive
		s.usageSink().ReportUsageChallenge(event)
	}
}

func (s *Session) recordUsageChallengeHistoryLocked(id uint64) {
	poll := s.usageChallengePolls[id]
	if poll == nil || poll.history != nil {
		return
	}
	record, live := s.sm.Inference(id)
	if !live || record.UsageChallengeClosure != types.UsageChallengeClosure_USAGE_CHALLENGE_CLOSURE_ML {
		return
	}
	if len(poll.votes) == 0 {
		s.finishUsageChallengePollLocked(id, poll, UsageChallengeDetailMLClosed, false)
		return
	}
	// Freeze the replies collected under this lock and let the canceled workers drain outside it.
	if poll.cancel != nil {
		poll.cancel()
	}
	poll.history = s.usageSink().UsageBatch(id, record, poll.signedVotes(), poll.failures, true)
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

// FlushUsageChallengeHistory sends pending history before close, spending a nonce and its fee for a fresh diff without changing the verdict.
func (s *Session) FlushUsageChallengeHistory(ctx context.Context) {
	for ctx.Err() == nil && s.usageChallengeHistoryPending() {
		diff, err := s.sendPendingDiff(ctx, nil, nil)
		if diff.Nonce == noUsageDiff {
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
	return s.usageChallengeHistoryPendingLocked()
}

func (s *Session) usageChallengeHistoryPendingLocked() bool {
	for _, poll := range s.usageChallengePolls {
		if poll.history != nil {
			return true
		}
	}
	return false
}
