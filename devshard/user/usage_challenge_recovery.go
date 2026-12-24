package user

import (
	"context"
	"errors"

	"devshard/logging"
	"devshard/state"
	"devshard/storage"
	"devshard/types"
)

func (s *Session) restoreUsageChallengeViolation(ctx context.Context, id uint64, poll *usageChallengePoll) bool {
	s.mu.Lock()
	record, live := s.sm.Inference(id)
	if !live || poll.committedViolation != nil || record.UsageChallengeGroupAdmittedAtMs == noGroupAdmission {
		s.mu.Unlock()
		return live
	}
	first := s.firstRetainedNonceLocked()
	retained := s.appendRetainedLocked(nil, id+1, s.nonce)
	store := s.store
	s.mu.Unlock()

	var vote *types.UsageChallengeVote
	find := func(diff types.Diff) bool {
		for _, tx := range diff.Txs {
			msg := tx.GetUsageChallengeVote()
			if msg.GetInferenceId() == id && state.UsageChallengeAnswerOpensGroup(msg.GetVote().GetOutcome()) {
				vote = msg.Vote
				return true
			}
		}
		return false
	}
	for _, diff := range retained {
		if find(diff) {
			break
		}
	}
	if vote == nil && store != nil && id+1 < first {
		found := errors.New("assigned usage challenge violation found")
		err := storage.ReadDiffPages(store, s.escrowID, id+1, first-1, func(page []types.DiffRecord) error {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			for _, row := range page {
				if find(row.Diff) {
					return found
				}
			}
			return nil
		})
		if err != nil && !errors.Is(err, found) {
			logging.Warn("could not restore assigned usage challenge vote", "escrow", s.escrowID, "nonce", id, "error", err)
			return false
		}
	}
	if vote == nil {
		return false
	}
	address, err := s.sm.VerifyUsageChallengeVote(id, vote)
	if err != nil {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, result := s.usageChallengePollStepLocked(id); result.Outcome != UsageChallengePollReady || s.usageChallengePolls[id] != poll || ctx.Err() != nil {
		return false
	}
	poll.votes[address] = vote
	poll.committedViolation = vote
	return true
}
