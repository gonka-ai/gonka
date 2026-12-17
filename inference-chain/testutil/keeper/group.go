package keeper

import (
	"context"
	"testing"

	storetypes "cosmossdk.io/store/types"
	"github.com/cosmos/cosmos-sdk/baseapp"
	addresscodec "github.com/cosmos/cosmos-sdk/codec/address"
	sdk "github.com/cosmos/cosmos-sdk/types"
	moduletestutil "github.com/cosmos/cosmos-sdk/types/module/testutil"
	"github.com/cosmos/cosmos-sdk/x/group"
	groupkeeper "github.com/cosmos/cosmos-sdk/x/group/keeper"
	groupmodule "github.com/cosmos/cosmos-sdk/x/group/module"
	grouptestutil "github.com/cosmos/cosmos-sdk/x/group/testutil"
	"go.uber.org/mock/gomock"

	"github.com/productscience/inference/x/inference/keeper"
	"github.com/productscience/inference/x/inference/types"
)

func InferenceKeeperWithGroupKeeper(t testing.TB) (keeper.Keeper, sdk.Context, InferenceMocks, groupkeeper.Keeper) {
	ensureBech32Config()
	ctrl := gomock.NewController(t)
	groupStoreKey := storetypes.NewKVStoreKey(group.StoreKey)
	groupAccounts := grouptestutil.NewMockAccountKeeper(ctrl)
	groupAccounts.EXPECT().AddressCodec().Return(addresscodec.NewBech32Codec(sdk.GetConfig().GetBech32AccountAddrPrefix())).AnyTimes()
	groupAccounts.EXPECT().GetAccount(gomock.Any(), gomock.Any()).Return(nil).AnyTimes()
	groupAccounts.EXPECT().NewAccount(gomock.Any(), gomock.Any()).DoAndReturn(
		func(_ context.Context, acc sdk.AccountI) sdk.AccountI { return acc }).AnyTimes()
	groupAccounts.EXPECT().SetAccount(gomock.Any(), gomock.Any()).AnyTimes()
	gk := groupkeeper.NewKeeper(groupStoreKey, moduletestutil.MakeTestEncodingConfig(groupmodule.AppModuleBasic{}).Codec,
		baseapp.NewMsgServiceRouter(), groupAccounts, group.DefaultConfig())

	mocks := InferenceMocks{
		BankKeeper:          NewMockBookkeepingBankKeeper(ctrl),
		AccountKeeper:       NewMockAccountKeeper(ctrl),
		StakingKeeper:       NewMockStakingKeeper(ctrl),
		CollateralKeeper:    NewMockCollateralKeeper(ctrl),
		StreamVestingKeeper: NewMockStreamVestingKeeper(ctrl),
		BankViewKeeper:      NewMockBankKeeper(ctrl),
		AuthzKeeper:         NewMockAuthzKeeper(ctrl),
	}
	k, ctx := InferenceKeeperWithMock(t, mocks.BankKeeper, mocks.AccountKeeper, NewMockValidatorSet(ctrl), gk,
		mocks.StakingKeeper, mocks.CollateralKeeper, mocks.StreamVestingKeeper, mocks.BankViewKeeper, mocks.AuthzKeeper,
		NewMockUpgradeKeeper(ctrl), groupStoreKey)
	k.SetTokenomicsData(ctx, types.TokenomicsData{})
	genesisParams := types.DefaultGenesisOnlyParams()
	k.SetGenesisOnlyParams(ctx, &genesisParams)
	k.PrecomputeSPRTValues(ctx)
	return k, ctx, mocks, gk
}
