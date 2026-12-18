package app_test

import (
	"testing"
	"time"

	cmtproto "github.com/cometbft/cometbft/proto/tendermint/types"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/cosmos/cosmos-sdk/x/authz"
	"github.com/stretchr/testify/require"

	"github.com/productscience/inference/x/inference/types"
)

func TestWarmKeyGrantSurvivesClaimRetirement(t *testing.T) {
	f := setupMsgExecCheckTx(t, true)
	ctx := f.testApp.NewUncachedContext(false, cmtproto.Header{Height: f.testApp.LastBlockHeight(), ChainID: TallyTestChainID, Time: time.Now().UTC()})
	marker := types.WarmKeyGrantMarkerTypeURL
	expires := ctx.BlockTime().Add(time.Hour)
	grant, err := authz.NewMsgGrant(f.granter, f.grantee, authz.NewGenericAuthorization(marker), &expires)
	require.NoError(t, err)
	_, err = f.testApp.AuthzKeeper.Grant(ctx, grant)
	require.NoError(t, err)
	warm := func() bool {
		return f.testApp.InferenceKeeper.HasWarmKeyGrant(ctx, f.granter.String(), f.grantee.String())
	}
	require.True(t, warm())

	claim := &types.MsgClaimRewards{Creator: f.granter.String(), EpochIndex: 1}
	handler := f.testApp.MsgServiceRouter().HandlerByTypeURL(marker)
	require.NotNil(t, handler)
	_, err = handler(ctx, claim)
	require.ErrorContains(t, err, "rewards are distributed automatically")
	exec := authz.NewMsgExec(f.grantee, []sdk.Msg{claim})
	_, err = f.testApp.AuthzKeeper.Exec(ctx, &exec)
	require.ErrorContains(t, err, "rewards are distributed automatically")
	require.True(t, warm())
	revoke := authz.NewMsgRevoke(f.granter, f.grantee, marker)
	_, err = f.testApp.AuthzKeeper.Revoke(ctx, &revoke)
	require.NoError(t, err)
	require.False(t, warm())
}

// Exercise the real bank and vesting keepers across migration and retries.
func TestLegacyRewardsPaidOnce(t *testing.T) {
	f := setupMsgExecCheckTx(t, true)
	app := f.testApp
	ctx := app.NewUncachedContext(false, cmtproto.Header{Height: app.LastBlockHeight(), ChainID: TallyTestChainID, Time: time.Now().UTC()})
	k := app.InferenceKeeper
	params, err := k.GetParams(ctx)
	require.NoError(t, err)
	params.TokenomicsParams.WorkVestingPeriod = 0
	params.TokenomicsParams.RewardVestingPeriod = 2
	require.NoError(t, k.SetParams(ctx, params))
	require.NoError(t, k.SetEffectiveEpochIndex(ctx, 1))
	require.NoError(t, k.SetClaimRecipientForEpoch(ctx, f.granter, 1, f.grantee.String()))
	require.NoError(t, k.SettleAmounts.Set(ctx, f.granter, types.SettleAmount{
		Participant: f.granter.String(), EpochIndex: 1, WorkCoins: 7, RewardCoins: 10,
	}))
	coins := sdk.NewCoins(sdk.NewInt64Coin(types.BaseCoin, 17))
	require.NoError(t, app.BankKeeper.MintCoins(ctx, types.ModuleName, coins))
	balance := func() int64 { return app.BankKeeper.GetBalance(ctx, f.grantee, types.BaseCoin).Amount.Int64() }
	before := balance()
	require.NoError(t, k.ProcessPayouts(ctx))
	require.Equal(t, before, balance())
	require.NoError(t, k.SetEffectiveEpochIndex(ctx, 2))
	require.NoError(t, k.ProcessPayouts(ctx))
	require.NoError(t, k.ProcessPayouts(ctx))
	require.Equal(t, before+7, balance())
	schedule, found := app.StreamvestingKeeper.GetVestingSchedule(ctx, f.grantee.String())
	require.True(t, found)
	require.Len(t, schedule.EpochAmounts, 2)
	for _, entry := range schedule.EpochAmounts {
		require.Equal(t, int64(5), entry.Coins.AmountOf(types.BaseCoin).Int64())
	}
	_, found = k.GetSettleAmount(ctx, f.granter.String())
	require.False(t, found)
}
