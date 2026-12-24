package state

import (
	"testing"

	"github.com/stretchr/testify/require"

	"devshard/internal/testutil"
	"devshard/signing"
	"devshard/types"
)

func validationBy(t *testing.T, signer *signing.Secp256k1Signer, slot uint32) *types.DevshardTx {
	t.Helper()
	msg := &types.MsgValidation{InferenceId: 1, ValidatorSlot: slot, Valid: false, EscrowId: "escrow-1"}
	msg.ProposerSig = testutil.SignProposerTx(t, signer, msg)
	return &types.DevshardTx{Tx: &types.DevshardTx_Validation{Validation: msg}}
}

func voteBy(t *testing.T, signer *signing.Secp256k1Signer, slot uint32) *types.DevshardTx {
	t.Helper()
	msg := &types.MsgValidationVote{InferenceId: 1, VoterSlot: slot, VoteValid: false, EscrowId: "escrow-1"}
	msg.ProposerSig = testutil.SignProposerTx(t, signer, msg)
	return &types.DevshardTx{Tx: &types.DevshardTx_ValidationVote{ValidationVote: msg}}
}

// Test flow:
//  1. Finish an answer in a group of five and try an "invalid" that host 2 signed with its warm key. Expect it to count and nothing in the state to change, the binding of the key included.
//  2. Open the vote with host 0. Expect the vote of host 3 to count, and neither the validation of host 0 again nor its vote.
//  3. Let the votes of hosts 2 and 3 decide. Expect the vote of host 4 not to count, although apply accepts it.
func TestVerdictCounts(t *testing.T) {
	hosts := make([]*signing.Secp256k1Signer, 5)
	for i := range hosts {
		hosts[i] = testutil.MustGenerateKey(t)
	}
	warm := testutil.MustGenerateKey(t)
	sm, user := newTestSMWithWarmKey(t, hosts, 1_000_000, func(warmAddr, coldAddr string) (bool, error) {
		return warmAddr == warm.Address() && coldAddr == hosts[2].Address(), nil
	})
	apply := func(txs ...*types.DevshardTx) {
		t.Helper()
		_, err := sm.ApplyDiff(testutil.SignDiff(t, user, "escrow-1", sm.LatestNonce()+1, txs))
		require.NoError(t, err)
	}
	applyStartConfirmFinish(t, sm, user, hosts, 1)

	before := viewOf(t, sm)
	require.True(t, sm.VerdictCounts(1, validationBy(t, warm, 2)))
	require.Equal(t, before, viewOf(t, sm))
	require.False(t, sm.VerdictCounts(1, voteBy(t, hosts[3], 3)))
	require.False(t, sm.VerdictCounts(9, validationBy(t, hosts[2], 2)))

	apply(validationBy(t, hosts[0], 0))
	require.True(t, sm.VerdictCounts(1, voteBy(t, hosts[3], 3)))
	require.False(t, sm.VerdictCounts(1, validationBy(t, hosts[0], 0)))
	require.False(t, sm.VerdictCounts(1, voteBy(t, hosts[0], 0)))

	apply(voteBy(t, hosts[2], 2), voteBy(t, hosts[3], 3))
	record, _ := sm.GetInference(1)
	require.Equal(t, types.StatusInvalidated, record.Status)
	require.False(t, sm.VerdictCounts(1, voteBy(t, hosts[4], 4)))
}
