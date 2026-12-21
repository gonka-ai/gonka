package host

import (
	"testing"

	"github.com/stretchr/testify/require"

	"devshard/internal/testutil"
	"devshard/signing"
	"devshard/types"
)

// Test flow:
//  1. Submit an opening, vote, batch or ML history at the last active nonce and reach state validation.
//  2. Retry in the finalization reserve and verify rejection without advancing the nonce.
func TestHostUsageChallengeTransactionsRespectActiveNonceReserve(t *testing.T) {
	const maxNonce, activeCap = 8, 4
	for _, testCase := range []struct {
		name string
		tx   *types.DevshardTx
	}{
		{"opening", &types.DevshardTx{Tx: &types.DevshardTx_UsageChallenge{
			UsageChallenge: &types.MsgUsageChallenge{InferenceId: 1},
		}}},
		{"individual vote", &types.DevshardTx{Tx: &types.DevshardTx_UsageChallengeVote{
			UsageChallengeVote: &types.MsgUsageChallengeVote{InferenceId: 1},
		}}},
		{"ML history", &types.DevshardTx{Tx: &types.DevshardTx_UsageChallengeVotes{
			UsageChallengeVotes: &types.MsgUsageChallengeVotes{InferenceId: 1, ClosedByMl: true},
		}}},
		{"batch", &types.DevshardTx{Tx: &types.DevshardTx_UsageChallengeVotes{
			UsageChallengeVotes: &types.MsgUsageChallengeVotes{InferenceId: 1},
		}}},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			hosts := []*signing.Secp256k1Signer{
				testutil.MustGenerateKey(t), testutil.MustGenerateKey(t), testutil.MustGenerateKey(t),
			}
			creator := testutil.MustGenerateKey(t)
			h := newTestHostWithMaxNonce(t, 0, hosts, creator, maxNonce)
			t.Cleanup(h.Close)
			send := func(nonce uint64, txs ...*types.DevshardTx) error {
				diff := testutil.SignDiff(t, creator, "escrow-1", nonce, txs)
				_, err := h.HandleRequest(t.Context(), HostRequest{Diffs: []types.Diff{diff}})
				return err
			}
			for nonce := uint64(1); nonce < activeCap; nonce++ {
				require.NoError(t, send(nonce))
			}
			require.ErrorIs(t, send(activeCap, testCase.tx), types.ErrInferenceNotFound)
			require.NoError(t, send(activeCap))
			require.ErrorIs(t, send(activeCap+1, testCase.tx), types.ErrNonceLimitExceeded)
			require.EqualValues(t, activeCap, h.SnapshotState().LatestNonce)
		})
	}
}
