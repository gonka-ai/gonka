package types

import (
	"encoding/hex"
	"testing"

	"github.com/stretchr/testify/require"
)

// Test flow:
//  1. Build a signed challenge vote.
//  2. Compare its preimage with the expected wire bytes.
func TestUsageChallengeVotePreimagePreservesWireBytes(t *testing.T) {
	vote := &UsageChallengeVote{
		VoterSlot: 7,
		Method:    UsageChallengeMethod_USAGE_CHALLENGE_METHOD_CPU,
		Outcome:   UsageChallengeOutcome_USAGE_CHALLENGE_OUTCOME_VIOLATION,
		Fault:     UsageChallengeFault_USAGE_CHALLENGE_FAULT_HASH_MISMATCH,
		Deviation: 5,
		Reason:    UsageChallengeInconclusiveReason_USAGE_CHALLENGE_INCONCLUSIVE_REASON_VERIFIER_FETCH,
		Signature: []byte{0xff},
	}
	raw, err := UsageChallengeVotePreimage("escrow", 42, []byte{0xaa, 0xbb}, vote)
	require.NoError(t, err)
	want, err := hex.DecodeString("0a06657363726f77102a1807200128023002380540014a02aabb")
	require.NoError(t, err)
	require.Equal(t, append([]byte("devshard.usagechallengevote.v1"), want...), raw)
}
