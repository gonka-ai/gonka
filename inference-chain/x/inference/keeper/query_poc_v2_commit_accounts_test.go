package keeper_test

import (
	"testing"

	"github.com/cosmos/cosmos-sdk/crypto/keys/secp256k1"
	sdk "github.com/cosmos/cosmos-sdk/types"
	authtypes "github.com/cosmos/cosmos-sdk/x/auth/types"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	keepertest "github.com/productscience/inference/testutil/keeper"
	"github.com/productscience/inference/x/inference/types"
	"github.com/productscience/inference/x/inference/utils"
)

func TestAllPoCV2StoreCommitsForStage_ReadsAccountOncePerParticipant(t *testing.T) {
	k, ctx, mocks := keepertest.InferenceKeeperReturningMocks(t)
	const stage = int64(100)
	models := []string{"a", "b", "c"}

	want := map[string]string{}
	add := func(acc *authtypes.BaseAccount, addr sdk.AccAddress) {
		var ret sdk.AccountI
		if acc != nil {
			ret = acc
		}
		mocks.AccountKeeper.EXPECT().GetAccount(gomock.Any(), addr).Return(ret).Times(1)
		for _, m := range models {
			require.NoError(t, k.SetPoCV2StoreCommit(ctx, types.PoCV2StoreCommit{
				ParticipantAddress: addr.String(), PocStageStartBlockHeight: stage, ModelId: m, Count: 1, RootHash: make([]byte, 32),
			}))
		}
	}
	for i := 0; i < 2; i++ {
		pub := secp256k1.GenPrivKey().PubKey()
		addr := sdk.AccAddress(pub.Address())
		want[addr.String()] = utils.PubKeyToHexString(pub)
		add(authtypes.NewBaseAccount(addr, pub, 0, 0), addr)
	}
	noKey := sdk.AccAddress(secp256k1.GenPrivKey().PubKey().Address())
	add(authtypes.NewBaseAccount(noKey, nil, 0, 0), noKey)
	add(nil, sdk.AccAddress(secp256k1.GenPrivKey().PubKey().Address()))

	resp, err := k.AllPoCV2StoreCommitsForStage(ctx, &types.QueryAllPoCV2StoreCommitsForStageRequest{PocStageStartBlockHeight: stage})
	require.NoError(t, err)
	require.Len(t, resp.Commits, len(want)*len(models))
	for _, c := range resp.Commits {
		require.Equal(t, want[c.ParticipantAddress], c.HexPubKey)
	}
}
