package v0_2_18_test

import (
	"testing"

	sdk "github.com/cosmos/cosmos-sdk/types"
	authtypes "github.com/cosmos/cosmos-sdk/x/auth/types"
	"github.com/cosmos/cosmos-sdk/x/auth/vesting"
	vestingtypes "github.com/cosmos/cosmos-sdk/x/auth/vesting/types"
	banktypes "github.com/cosmos/cosmos-sdk/x/bank/types"
	distrtypes "github.com/cosmos/cosmos-sdk/x/distribution/types"
	minttypes "github.com/cosmos/cosmos-sdk/x/mint/types"
	upgradetypes "github.com/cosmos/cosmos-sdk/x/upgrade/types"
	"github.com/stretchr/testify/require"

	"github.com/productscience/inference/app/upgrades/v0_2_18"
)

// Test flow:
//  1. Build the real app and fund an ordinary account.
//  2. From that account, create a permanently locked account with 1 ngonka at the address of the ICS-29 module account, then send 2 ngonka there.
//  3. Run the registered v0.2.18 handler through ApplyUpgrade.
//  4. Check that the upgrade succeeds, the locked 1 ngonka is still at that address and the other 2 are in the community pool.
func TestUpgradeHandlerWithLockedCoinsOnICS29Account(t *testing.T) {
	testApp, ctx := newGuardsTestApp(t)
	require.NoError(t, testApp.BankKeeper.SetParams(ctx, banktypes.DefaultParams()))
	require.NoError(t, testApp.DistrKeeper.FeePool.Set(ctx, distrtypes.InitialFeePool()))

	ngonka := func(amount int64) sdk.Coins { return sdk.NewCoins(sdk.NewInt64Coin("ngonka", amount)) }
	ordinaryAccount := sdk.AccAddress("an ordinary account")
	feeAccount := authtypes.NewModuleAddress("feeibc")
	require.NoError(t, testApp.BankKeeper.MintCoins(ctx, minttypes.ModuleName, ngonka(3)))
	require.NoError(t, testApp.BankKeeper.SendCoinsFromModuleToAccount(ctx, minttypes.ModuleName, ordinaryAccount, ngonka(3)))

	_, err := vesting.NewMsgServerImpl(testApp.AccountKeeper, testApp.BankKeeper).CreatePermanentLockedAccount(
		ctx, vestingtypes.NewMsgCreatePermanentLockedAccount(ordinaryAccount, feeAccount, ngonka(1)),
	)
	require.NoError(t, err)
	require.NoError(t, testApp.BankKeeper.SendCoins(ctx, ordinaryAccount, feeAccount, ngonka(2)))

	require.NoError(t, testApp.UpgradeKeeper.SetModuleVersionMap(ctx, testApp.ModuleManager.GetVersionMap()))
	require.NoError(t, testApp.UpgradeKeeper.ApplyUpgrade(ctx, upgradetypes.Plan{
		Name:   v0_2_18.UpgradeName,
		Height: ctx.BlockHeight(),
	}))

	require.Equal(t, ngonka(1), testApp.BankKeeper.GetAllBalances(ctx, feeAccount))
	feePool, err := testApp.DistrKeeper.FeePool.Get(ctx)
	require.NoError(t, err)
	require.Equal(t, sdk.NewDecCoinsFromCoins(ngonka(2)...), feePool.CommunityPool)
}
