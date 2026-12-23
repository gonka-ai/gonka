package types

// ThresholdOverVotersProtocolVersion is the first state-root tag on which a
// vote on an executor's work is measured against the slots that can cast it.
// Earlier tags apply the session VoteThreshold as is. Tags that are not vN keep
// the earlier rule.
const ThresholdOverVotersProtocolVersion = "v7"

// ThresholdOverVoters reports whether a session at version measures a vote on
// an executor's work against the slots that can cast it. v7 and later do. v6
// and non-numeric tags do not.
func ThresholdOverVoters(version string) bool {
	n, ok := stateRootVersionOrdinal(version)
	floor, fok := stateRootVersionOrdinal(ThresholdOverVotersProtocolVersion)
	return ok && fok && n >= floor
}

// ExecutorVoteThreshold returns the weight the votes on one executor's work must
// exceed: a timeout, an error miss, or the verdict on a challenge. The slots of
// the executor's validator address never count toward such a vote, so in a
// group of groupSize slots where that address holds executorSlots only
// voters = groupSize - executorSlots can vote.
//
// Before v7 the session threshold applies as is. An address that holds
// groupSize - threshold slots or more then cannot be outvoted on its own
// nonces: their timeouts never apply and a challenge against them never
// resolves (#1570).
//
// From v7 a vote needs the same share of the voters that passes a vote of the
// whole group, (threshold+1)/groupSize, rounded up:
//
//	need = ceil((threshold+1) * voters / groupSize), and need-1 is returned.
//
// This never asks for more than threshold+1 votes, asks exactly that when the
// executor holds one slot of a group that does not require unanimity, and can
// be reached by the voters whenever a unanimous group could pass a vote
// (threshold < groupSize). An executor that holds every slot leaves no voters,
// and the session threshold is returned.
func ExecutorVoteThreshold(version string, threshold, groupSize, executorSlots uint32) uint32 {
	if !ThresholdOverVoters(version) || groupSize == 0 || executorSlots >= groupSize {
		return threshold
	}
	voters := uint64(groupSize - executorSlots)
	need := ((uint64(threshold)+1)*voters + uint64(groupSize) - 1) / uint64(groupSize)
	return uint32(need - 1)
}
