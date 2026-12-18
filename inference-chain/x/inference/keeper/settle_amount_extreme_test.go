package keeper_test

import (
	"math"
	"testing"

	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/productscience/inference/testutil"
	keepertest "github.com/productscience/inference/testutil/keeper"
	"github.com/productscience/inference/x/inference/types"
	"github.com/stretchr/testify/require"
)

// GetTotalCoins must saturate to MaxInt64 when RewardCoins+WorkCoins overflows uint64.
func TestSettleAmount_StoredExtremeCoins_GetTotalCoinsSaturates(t *testing.T) {
	k, ctx := keepertest.InferenceKeeper(t)
	sdkCtx := sdk.UnwrapSDKContext(ctx)
	sa := types.SettleAmount{
		Participant:   testutil.Creator,
		EpochIndex:    1,
		RewardCoins:   math.MaxUint64,
		WorkCoins:     1,
		SeedSignature: "",
	}
	require.NoError(t, k.InsertPayoutForTest(sdkCtx, sa))
	loaded, found := k.GetSettleAmount(sdkCtx, testutil.Creator)
	require.True(t, found)
	require.Equal(t, uint64(math.MaxUint64), loaded.RewardCoins)
	require.Equal(t, uint64(1), loaded.WorkCoins)
	require.Equal(t, int64(math.MaxInt64), loaded.GetTotalCoins())
}
