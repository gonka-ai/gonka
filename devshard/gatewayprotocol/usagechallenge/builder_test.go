package usagechallenge

import (
	"testing"

	"github.com/stretchr/testify/require"

	"devshard/types"
)

// Test flow:
//  1. Open a dispute and construct its assigned answer with a preceding failure.
//  2. Check both transaction variants bind the evidence to the same inference.
func TestUsageOpeningAndAnswerKeepTheInferenceAndEvidence(t *testing.T) {
	t.Parallel()
	const (
		inferenceID = uint64(42)
		reason      = types.UsageChallengeReason_USAGE_CHALLENGE_REASON_EMPTY_STREAM
	)
	builder := Builder{}
	opening := builder.UsageOpening(inferenceID, reason).GetUsageChallenge()
	require.NotNil(t, opening)
	require.Equal(t, inferenceID, opening.InferenceId)
	require.Equal(t, reason, opening.Reason)
	vote := &types.UsageChallengeVote{Signature: []byte("assigned")}
	failures := []*types.UsageChallengeRPCFailure{{Address: "prior"}}
	answer := builder.UsageAnswer(inferenceID, vote, failures).GetUsageChallengeVote()
	require.NotNil(t, answer)
	require.Equal(t, inferenceID, answer.InferenceId)
	require.Equal(t, vote, answer.Vote)
	require.Equal(t, failures, answer.RpcFailures)
}

// Test flow:
//  1. Collect failures inside and outside a verifier queue whose order differs from address order.
//  2. Ask for the middle verifier's individual and group requests.
//  3. Check the preceding prefix and the full ordered group list excluding the recipient.
func TestUsageFailuresRespectAssignmentAndExcludeTheRecipient(t *testing.T) {
	t.Parallel()
	record := &types.InferenceRecord{UsageChallengeQueue: []string{"zeta", "beta", "alpha"}}
	failures := map[string]*types.UsageChallengeRPCFailure{
		"gamma": {Address: "gamma"},
		"alpha": {Address: "alpha"},
		"beta":  {Address: "beta"},
		"zeta":  {Address: "zeta"},
		"delta": {Address: "delta"},
	}
	builder := Builder{}
	require.Equal(t, []*types.UsageChallengeRPCFailure{failures["zeta"]}, builder.UsageFailures(record, failures, "beta", false))
	require.Equal(t, []*types.UsageChallengeRPCFailure{
		failures["zeta"], failures["alpha"], failures["delta"], failures["gamma"],
	}, builder.UsageFailures(record, failures, "beta", true))
}

// Test flow:
//  1. Collect two signed answers in reverse slot order and one RPC failure.
//  2. Build both a voting transaction and a history transaction.
//  3. Check the inference, evidence, slot order and closure flag on each wire message.
func TestUsageBatchPreservesEvidenceInSlotOrderForVotingAndHistory(t *testing.T) {
	t.Parallel()
	const (
		inferenceID = uint64(12)
		firstSlot   = 1
		lastSlot    = 3
	)
	first := &types.UsageChallengeVote{VoterSlot: firstSlot, Signature: []byte("first")}
	last := &types.UsageChallengeVote{VoterSlot: lastSlot, Signature: []byte("last")}
	failure := &types.UsageChallengeRPCFailure{Address: "unavailable"}
	failures := map[string]*types.UsageChallengeRPCFailure{failure.Address: failure}
	record := &types.InferenceRecord{UsageChallengeQueue: []string{failure.Address}}
	for _, history := range []bool{false, true} {
		transaction := Builder{}.UsageBatch(inferenceID, record, []*types.UsageChallengeVote{last, first}, failures, history)
		batch := transaction.GetUsageChallengeVotes()
		require.NotNil(t, batch)
		require.Equal(t, inferenceID, batch.InferenceId)
		require.Equal(t, []*types.UsageChallengeVote{first, last}, batch.Votes)
		require.Equal(t, []*types.UsageChallengeRPCFailure{failure}, batch.RpcFailures)
		require.Equal(t, history, batch.ClosedByMl)
	}
}
