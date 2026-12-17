package host

import (
	"testing"

	"github.com/stretchr/testify/require"

	"devshard/internal/testutil"
	"devshard/signing"
	"devshard/types"
)

func TestHostUsageChallengeTransactionsRespectActiveNonceReserve(t *testing.T) {
	const maxNonce, activeCap = 8, 4
	for _, tt := range []struct {
		name string
		tx   *types.DevshardTx
	}{
		{"opening", &types.DevshardTx{Tx: &types.DevshardTx_UsageChallenge{
			UsageChallenge: &types.MsgUsageChallenge{InferenceId: 1},
		}}},
		{"individual vote", &types.DevshardTx{Tx: &types.DevshardTx_UsageChallengeVote{
			UsageChallengeVote: &types.MsgUsageChallengeVote{InferenceId: 1},
		}}},
		{"batch", &types.DevshardTx{Tx: &types.DevshardTx_UsageChallengeVotes{
			UsageChallengeVotes: &types.MsgUsageChallengeVotes{InferenceId: 1},
		}}},
	} {
		t.Run(tt.name, func(t *testing.T) {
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
			// At the last active nonce, admission reaches the state machine.
			require.ErrorIs(t, send(activeCap, tt.tx), types.ErrInferenceNotFound)
			require.NoError(t, send(activeCap))
			// The same transaction cannot consume a nonce reserved for finalization.
			require.ErrorIs(t, send(activeCap+1, tt.tx), types.ErrNonceLimitExceeded)
			require.EqualValues(t, activeCap, h.SnapshotState().LatestNonce)
		})
	}
}
