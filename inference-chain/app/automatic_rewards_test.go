package app_test

import (
	"testing"
	"time"

	"cosmossdk.io/collections"
	upgradetypes "cosmossdk.io/x/upgrade/types"
	cmtproto "github.com/cometbft/cometbft/proto/tendermint/types"
	sdk "github.com/cosmos/cosmos-sdk/types"
	authtypes "github.com/cosmos/cosmos-sdk/x/auth/types"
	"github.com/cosmos/cosmos-sdk/x/authz"
	"github.com/productscience/inference/app/upgrades/v0_2_18"
	"github.com/stretchr/testify/require"

	"github.com/productscience/inference/x/inference/keeper"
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

// Exercise the real bank and vesting keepers during the one-time migration.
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
	require.NoError(t, k.SetEffectiveEpochIndex(ctx, 2))
	require.NoError(t, k.SetClaimRecipientForEpoch(ctx, f.granter, 1, f.grantee.String()))
	require.NoError(t, k.SettleAmounts.Set(ctx, f.granter, types.SettleAmount{
		Participant: f.granter.String(), EpochIndex: 1, WorkCoins: 7, RewardCoins: 10,
	}))
	coins := sdk.NewCoins(sdk.NewInt64Coin(types.BaseCoin, 17))
	require.NoError(t, app.BankKeeper.MintCoins(ctx, types.ModuleName, coins))
	balance := func() int64 { return app.BankKeeper.GetBalance(ctx, f.grantee, types.BaseCoin).Amount.Int64() }
	before := balance()
	require.True(t, app.UpgradeKeeper.HasHandler(v0_2_18.UpgradeName))
	require.NoError(t, app.UpgradeKeeper.SetModuleVersionMap(ctx, app.ModuleManager.GetVersionMap()))
	require.NoError(t, app.UpgradeKeeper.ApplyUpgrade(ctx, upgradetypes.Plan{Name: v0_2_18.UpgradeName, Height: ctx.BlockHeight()}))
	legacy, err := k.SettleAmounts.Has(ctx, f.granter)
	require.NoError(t, err)
	require.False(t, legacy)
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

// The blocked host sorts first, so the healthy payment requires continuing
// after the bank blocklist rejects the first recipient.
func TestBlockedRecipientDoesNotStopOtherHosts(t *testing.T) {
	for _, tc := range []struct {
		name   string
		period uint64
	}{{"direct", 0}, {"vested", 1}} {
		t.Run(tc.name, func(t *testing.T) {
			app := createTestApp(t)
			ctx := app.NewUncachedContext(false, cmtproto.Header{Height: app.LastBlockHeight(), ChainID: TallyTestChainID, Time: time.Now().UTC()})
			k := app.InferenceKeeper
			params, err := k.GetParams(ctx)
			require.NoError(t, err)
			params.TokenomicsParams.WorkVestingPeriod = tc.period
			require.NoError(t, k.SetParams(ctx, params))
			require.NoError(t, k.SetEffectiveEpochIndex(ctx, 1))
			first, second := make(sdk.AccAddress, 20), make(sdk.AccAddress, 20)
			first[19], second[0] = 1, 255
			blocked := app.AccountKeeper.GetModuleAddress(authtypes.FeeCollectorName)
			require.True(t, app.BankKeeper.BlockedAddr(blocked))
			require.NoError(t, k.SetClaimRecipientForEpoch(ctx, first, 1, blocked.String()))
			var batch keeper.PayoutBatch
			for _, host := range []sdk.AccAddress{first, second} {
				batch.Add(host, 1)
				row := types.SettleAmount{Participant: host.String(), EpochIndex: 1, WorkCoins: 7}
				require.NoError(t, k.InsertPayout(ctx, host, row, host.String()))
			}
			require.NoError(t, app.BankKeeper.MintCoins(ctx, types.ModuleName, sdk.NewCoins(sdk.NewInt64Coin(types.BaseCoin, 14))))
			require.NoError(t, app.StreamvestingKeeper.AdvanceEpoch(ctx, 1))
			require.NoError(t, k.PayRecordedRewards(ctx, batch))
			if tc.period > 0 {
				require.True(t, app.BankKeeper.GetBalance(ctx, second, types.BaseCoin).IsZero())
			}
			require.NoError(t, k.SetEffectiveEpochIndex(ctx, 2))
			for epoch := uint64(2); epoch <= 3; epoch++ {
				require.NoError(t, app.StreamvestingKeeper.AdvanceEpoch(ctx, epoch))
				require.Equal(t, int64(7), app.BankKeeper.GetBalance(ctx, second, types.BaseCoin).Amount.Int64())
				row, found := k.GetSettleAmount(ctx, first.String())
				require.True(t, found)
				require.Equal(t, uint64(7), row.WorkCoins)
				require.Equal(t, blocked.String(), row.Recipient)
				_, vested := app.StreamvestingKeeper.GetVestingSchedule(ctx, blocked.String())
				require.False(t, vested)
			}
		})
	}
}

func TestMaintenanceCreditFailureDoesNotBlockRewards(t *testing.T) {
	app := createTestApp(t)
	ctx := app.NewUncachedContext(false, cmtproto.Header{Height: app.LastBlockHeight(), ChainID: TallyTestChainID, Time: time.Now().UTC()})
	k := app.InferenceKeeper
	params, err := k.GetParams(ctx)
	require.NoError(t, err)
	params.MaintenanceParams.MaintenanceEnabled = true
	params.MaintenanceParams.MaintenanceCreditEarnPerSuccessfulEpochBlocks = 20
	params.MaintenanceParams.MaintenanceCreditCapBlocks = 100
	params.TokenomicsParams.WorkVestingPeriod = 0
	require.NoError(t, k.SetParams(ctx, params))
	require.NoError(t, k.SetEffectiveEpochIndex(ctx, 2))

	first, second := make(sdk.AccAddress, 20), make(sdk.AccAddress, 20)
	first[19], second[19] = 1, 2
	// Only the first host's maintenance record is unreadable.
	key, err := collections.EncodeKeyWithPrefix(types.MaintenanceStatesPrefix, sdk.AccAddressKey, first)
	require.NoError(t, err)
	ctx.KVStore(app.GetKey(types.StoreKey)).Set(key, []byte{0xff})
	for _, host := range []sdk.AccAddress{first, second} {
		require.NoError(t, k.SettleAmounts.Set(ctx, host, types.SettleAmount{Participant: host.String(), EpochIndex: 1, WorkCoins: 7}))
	}
	require.NoError(t, app.BankKeeper.MintCoins(ctx, types.ModuleName, sdk.NewCoins(sdk.NewInt64Coin(types.BaseCoin, 14))))
	require.NoError(t, app.UpgradeKeeper.SetModuleVersionMap(ctx, app.ModuleManager.GetVersionMap()))
	require.NoError(t, app.UpgradeKeeper.ApplyUpgrade(ctx, upgradetypes.Plan{Name: v0_2_18.UpgradeName, Height: ctx.BlockHeight()}))

	for _, host := range []sdk.AccAddress{first, second} {
		require.Equal(t, int64(7), app.BankKeeper.GetBalance(ctx, host, types.BaseCoin).Amount.Int64())
		_, pending := k.GetSettleAmount(ctx, host.String())
		require.False(t, pending)
	}
	require.Equal(t, []byte{0xff}, ctx.KVStore(app.GetKey(types.StoreKey)).Get(key))
	credit, err := k.MaintenanceStates.Get(ctx, second)
	require.NoError(t, err)
	require.Equal(t, uint64(20), credit.CreditBlocks)
}
