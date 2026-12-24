package usagechallenge

import (
	"slices"

	"devshard/types"
)

const noRecipient = ""

// Builder constructs usage challenge requests and transactions from collected evidence.
type Builder struct{}

// UsageFailures preserves queue order even at the same floor, returning preceding failures for an assignment or all other failures for a group request.
func (Builder) UsageFailures(record *types.InferenceRecord, known map[string]*types.UsageChallengeRPCFailure, address string, isGroup bool) []*types.UsageChallengeRPCFailure {
	failures := make([]*types.UsageChallengeRPCFailure, 0, len(known))
	for _, queued := range record.UsageChallengeQueue {
		if !isGroup && queued == address {
			break
		}
		if failure := known[queued]; failure != nil && queued != address {
			failures = append(failures, failure)
		}
	}
	if isGroup {
		var outsideQueue []string
		for failed := range known {
			if failed != address && !slices.Contains(record.UsageChallengeQueue, failed) {
				outsideQueue = append(outsideQueue, failed)
			}
		}
		slices.Sort(outsideQueue)
		for _, failed := range outsideQueue {
			failures = append(failures, known[failed])
		}
	}
	return failures
}

// UsageBatch sorts the supplied votes by slot and attaches the complete failure record.
func (builder Builder) UsageBatch(id uint64, record *types.InferenceRecord, votes []*types.UsageChallengeVote, known map[string]*types.UsageChallengeRPCFailure, isHistory bool) *types.DevshardTx {
	slices.SortFunc(votes, func(a, b *types.UsageChallengeVote) int {
		return int(a.VoterSlot) - int(b.VoterSlot)
	})
	return &types.DevshardTx{Tx: &types.DevshardTx_UsageChallengeVotes{UsageChallengeVotes: &types.MsgUsageChallengeVotes{
		InferenceId: id, Votes: votes, RpcFailures: builder.UsageFailures(record, known, noRecipient, true), ClosedByMl: isHistory,
	}}}
}

// UsageOpening identifies the disputed Finish and the observation that triggered the check.
func (Builder) UsageOpening(nonce uint64, reason types.UsageChallengeReason) *types.DevshardTx {
	return &types.DevshardTx{Tx: &types.DevshardTx_UsageChallenge{UsageChallenge: &types.MsgUsageChallenge{
		InferenceId: nonce, Reason: reason,
	}}}
}

// UsageAnswer carries an assigned vote and the failures preceding that verifier.
func (Builder) UsageAnswer(id uint64, vote *types.UsageChallengeVote, failures []*types.UsageChallengeRPCFailure) *types.DevshardTx {
	return &types.DevshardTx{Tx: &types.DevshardTx_UsageChallengeVote{UsageChallengeVote: &types.MsgUsageChallengeVote{
		InferenceId: id, Vote: vote, RpcFailures: failures,
	}}}
}
