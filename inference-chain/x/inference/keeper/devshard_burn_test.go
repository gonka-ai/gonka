package keeper_test

import (
	"context"
	"errors"
	"testing"

	sdk "github.com/cosmos/cosmos-sdk/types"
	authtypes "github.com/cosmos/cosmos-sdk/x/auth/types"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/productscience/inference/x/inference/keeper"
	"github.com/productscience/inference/x/inference/types"
)

func TestDevshardBurnMixedSettlement(t *testing.T) {
	k, ms, ctx, mocks := setupDevshardEscrowTest(t)
	params, err := k.GetParams(ctx)
	require.NoError(t, err)
	params.TokenomicsParams.WorkCoinsBurnRateBps = 5000
	require.NoError(t, k.SetParams(ctx, params))
	require.NoError(t, k.SetEffectiveEpochIndex(ctx, 5))
	keys, slots := generateDevshardKeys(t, 3)
	slots[1], keys[1] = slots[0], keys[0]
	for _, addr := range []string{slots[0], slots[2]} {
		setParticipantForDevshardTest(t, k, ctx, addr)
	}
	setActiveParticipantsForDevshardTest(t, k, ctx, 5, slots[0])
	creator := sdk.AccAddress(make([]byte, 20))
	escrow := types.DevshardEscrow{Creator: creator.String(), Amount: 20, Slots: slots, EpochIndex: 5}
	_, err = k.StoreDevshardEscrow(ctx, &escrow, 1)
	require.NoError(t, err)
	msg := buildSettlementTestData(t, escrow, keys, makeHostStats(3, 2), 3)
	mocks.AccountKeeper.EXPECT().GetModuleAccount(gomock.Any(), types.ModuleName).Return(authtypes.NewEmptyModuleAccount(types.ModuleName, authtypes.Burner)).AnyTimes()
	bank := mocks.BankKeeper.EXPECT()
	bank.BurnCoins(gomock.Any(), types.ModuleName, sdk.NewCoins(sdk.NewInt64Coin(types.BaseCoin, 4)), "devshard_work_coins")
	bank.LogSubAccountTransaction(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).AnyTimes()
	bank.SendCoinsFromModuleToAccount(gomock.Any(), types.ModuleName, cosmosAddressFromDcrdKey(keys[2]), sdk.NewCoins(sdk.NewInt64Coin(types.BaseCoin, 2)), "devshard_escrow_payment")
	bank.SendCoinsFromModuleToAccount(gomock.Any(), types.ModuleName, creator, sdk.NewCoins(sdk.NewInt64Coin(types.BaseCoin, 11)), "devshard_escrow_refund")
	_, err = ms.SettleDevshardEscrow(ctx, msg)
	require.NoError(t, err)
	participant, ok := k.GetParticipant(ctx, slots[0])
	require.True(t, ok)
	require.Equal(t, int64(3), participant.CoinBalance)
	require.Equal(t, uint64(3), participant.CurrentEpochStats.EarnedCoins)
	_, err = ms.SettleDevshardEscrow(ctx, msg)
	require.Error(t, err)
	require.NoError(t, k.PruningState.Set(ctx, types.PruningState{DevshardPrunedEpoch: 4}))
	require.NoError(t, pruneDevshard(k, ctx, 7))
	data, _ := k.GetTokenomicsData(ctx)
	require.Equal(t, uint64(4), data.TotalBurned)
}

func TestDevshardBurnPruningRetry(t *testing.T) {
	k, _, ctx, mocks := setupDevshardEscrowTest(t)
	params, err := k.GetParams(ctx)
	require.NoError(t, err)
	params.TokenomicsParams.WorkCoinsBurnRateBps = 5000
	require.NoError(t, k.SetParams(ctx, params))
	require.NoError(t, k.PruningState.Set(ctx, types.PruningState{}))
	slots := makeDevshardAddrs(1, 2)
	escrow := types.DevshardEscrow{Amount: 11, Slots: slots, EpochIndex: 1}
	_, err = k.StoreDevshardEscrow(ctx, &escrow, 1)
	require.NoError(t, err)
	mocks.AccountKeeper.EXPECT().GetModuleAccount(gomock.Any(), types.ModuleName).Return(authtypes.NewEmptyModuleAccount(types.ModuleName, authtypes.Burner)).AnyTimes()
	bank := mocks.BankKeeper.EXPECT()
	bank.BurnCoins(gomock.Any(), types.ModuleName, sdk.NewCoins(sdk.NewInt64Coin(types.BaseCoin, 4)), "devshard_work_coins").Times(2)
	coins := sdk.NewCoins(sdk.NewInt64Coin(types.BaseCoin, 3))
	first, err := sdk.AccAddressFromBech32(slots[0])
	require.NoError(t, err)
	second, err := sdk.AccAddressFromBech32(slots[1])
	require.NoError(t, err)
	const memo = "devshard_escrow_unsettled_distribution"
	bank.SendCoinsFromModuleToAccount(gomock.Any(), types.ModuleName, first, coins, memo).
		Do(func(paymentCtx context.Context, _ string, _ sdk.AccAddress, _ sdk.Coins, _ string) {
			sdk.UnwrapSDKContext(paymentCtx).EventManager().EmitEvent(sdk.NewEvent("payment"))
		}).Times(2)
	bank.SendCoinsFromModuleToAccount(gomock.Any(), types.ModuleName, second, coins, memo).Return(errors.New("payment failed"))
	before := len(ctx.EventManager().Events())
	require.NoError(t, pruneDevshard(k, ctx, 4))
	require.Len(t, ctx.EventManager().Events(), before)
	_, ok := k.GetDevshardEscrow(ctx, 1)
	require.True(t, ok)
	data, _ := k.GetTokenomicsData(ctx)
	require.Zero(t, data.TotalBurned)
	bank.SendCoinsFromModuleToAccount(gomock.Any(), types.ModuleName, second, coins, memo)
	require.NoError(t, pruneDevshard(k, ctx, 4))
	require.Len(t, ctx.EventManager().Events(), before+1)
	_, ok = k.GetDevshardEscrow(ctx, 1)
	require.False(t, ok)
	data, _ = k.GetTokenomicsData(ctx)
	require.Equal(t, uint64(4), data.TotalBurned)
}

func TestDevshardPruningRetriesFailedBatch(t *testing.T) {
	k, _, ctx, mocks := setupDevshardEscrowTest(t)
	require.NoError(t, k.PruningState.Set(ctx, types.PruningState{}))
	const last = uint64(keeper.DevshardPruningMax) + 1
	escrow := types.DevshardEscrow{Amount: 10, Slots: makeDevshardAddrs(1, 1), EpochIndex: 1}
	for id := uint64(1); id <= last; id++ {
		_, err := k.StoreDevshardEscrow(ctx, &escrow, id)
		require.NoError(t, err)
	}
	mocks.AccountKeeper.EXPECT().GetModuleAccount(gomock.Any(), types.ModuleName).Return(authtypes.NewEmptyModuleAccount(types.ModuleName, authtypes.Burner)).AnyTimes()
	bank := mocks.BankKeeper.EXPECT()
	coins := sdk.NewCoins(sdk.NewInt64Coin(types.BaseCoin, 10))
	bank.BurnCoins(gomock.Any(), types.ModuleName, coins, "devshard_work_coins").Return(errors.New("burn failed")).Times(int(keeper.DevshardPruningMax))
	require.NoError(t, k.PruneDevshard(ctx, 3, 10000))
	state, err := k.PruningState.Get(ctx)
	require.NoError(t, err)
	require.Zero(t, state.DevshardPrunedEpoch)
	bank.BurnCoins(gomock.Any(), types.ModuleName, coins, "devshard_work_coins").Times(int(last))
	require.NoError(t, k.PruneDevshard(ctx, 4, 10000))
	_, found := k.GetDevshardEscrow(ctx, 1)
	require.False(t, found)
	_, found = k.GetDevshardEscrow(ctx, last)
	require.True(t, found)
	require.NoError(t, k.PruneDevshard(ctx, 4, 10000))
	_, found = k.GetDevshardEscrow(ctx, last)
	require.False(t, found)
	data, _ := k.GetTokenomicsData(ctx)
	require.Equal(t, last*10, data.TotalBurned)
}

func TestWorkCoinsBurnPermission(t *testing.T) {
	k, _, ctx, mocks := setupDevshardEscrowTest(t)
	mocks.AccountKeeper.EXPECT().GetModuleAccount(gomock.Any(), types.ModuleName).Return(authtypes.NewEmptyModuleAccount(types.ModuleName))
	require.Error(t, k.BurnModuleCoins(ctx, 1, "test"))
}

func TestWorkCoinsLegacyState(t *testing.T) {
	// Pre-upgrade wire fields: vesting periods 6/7 and pruning epochs 5/10.
	var tokenomics types.TokenomicsParams
	require.NoError(t, tokenomics.Unmarshal([]byte{0x30, 2, 0x38, 3}))
	require.Equal(t, uint64(2), tokenomics.WorkVestingPeriod)
	require.Equal(t, uint64(3), tokenomics.RewardVestingPeriod)
	require.Zero(t, tokenomics.WorkCoinsBurnRateBps)
	var state types.PruningState
	require.NoError(t, state.Unmarshal([]byte{0x28, 4, 0x50, 1}))
	require.Equal(t, int64(4), state.DevshardPrunedEpoch)
	require.Equal(t, int64(1), state.ClaimRecipientsPrunedEpoch)

	k, _, ctx, mocks := setupDevshardEscrowTest(t)
	require.NoError(t, k.PruningState.Set(ctx, state))
	escrow := types.DevshardEscrow{Amount: 100, Slots: makeDevshardAddrs(1, 1), EpochIndex: 5}
	_, err := k.StoreDevshardEscrow(ctx, &escrow, 1)
	require.NoError(t, err)
	mocks.BankKeeper.EXPECT().SendCoinsFromModuleToAccount(gomock.Any(), types.ModuleName, gomock.Any(), sdk.NewCoins(sdk.NewInt64Coin(types.BaseCoin, 100)), "devshard_escrow_unsettled_distribution")
	require.NoError(t, k.PruneDevshard(ctx, 7, tokenomics.WorkCoinsBurnRateBps))
	_, found := k.GetDevshardEscrow(ctx, 1)
	require.False(t, found)
}

func TestDevshardBurnPreviousEpoch(t *testing.T) {
	k, ms, ctx, mocks := setupDevshardEscrowTest(t)
	keys, slots := generateDevshardKeys(t, 3)
	for _, addr := range slots {
		setParticipantForDevshardTest(t, k, ctx, addr)
	}
	creator := sdk.AccAddress(make([]byte, 20))
	escrow := types.DevshardEscrow{Creator: creator.String(), Amount: 500, Slots: slots, EpochIndex: 5}
	_, err := k.StoreDevshardEscrow(ctx, &escrow, 1)
	require.NoError(t, err)
	require.NoError(t, k.SetEffectiveEpochIndex(ctx, 6))
	params, err := k.GetParams(ctx)
	require.NoError(t, err)
	params.TokenomicsParams.WorkCoinsBurnRateBps = 1000
	require.NoError(t, k.SetParams(ctx, params))
	blocked := authtypes.NewModuleAddress(authtypes.FeeCollectorName)
	require.NoError(t, k.SetClaimRecipientForEpoch(ctx, cosmosAddressFromDcrdKey(keys[0]), escrow.EpochIndex, blocked.String()))
	msg := buildSettlementTestData(t, escrow, keys, makeHostStats(3, 100), 3)
	mocks.AccountKeeper.EXPECT().GetModuleAccount(gomock.Any(), types.ModuleName).Return(authtypes.NewEmptyModuleAccount(types.ModuleName, authtypes.Burner))
	bank := mocks.BankKeeper.EXPECT()
	bank.BurnCoins(gomock.Any(), types.ModuleName, sdk.NewCoins(sdk.NewInt64Coin(types.BaseCoin, 30)), "devshard_work_coins")
	for _, key := range keys {
		bank.SendCoinsFromModuleToAccount(gomock.Any(), types.ModuleName, cosmosAddressFromDcrdKey(key), sdk.NewCoins(sdk.NewInt64Coin(types.BaseCoin, 91)), "devshard_escrow_payment")
	}
	bank.SendCoinsFromModuleToAccount(gomock.Any(), types.ModuleName, creator, sdk.NewCoins(sdk.NewInt64Coin(types.BaseCoin, 197)), "devshard_escrow_refund")
	_, err = ms.SettleDevshardEscrow(ctx, msg)
	require.NoError(t, err)
}

func TestDevshardPruningBlockedRecipient(t *testing.T) {
	k, _, ctx, mocks := setupDevshardEscrowTest(t)
	require.NoError(t, k.PruningState.Set(ctx, types.PruningState{}))
	slots := makeDevshardAddrs(1, 1)
	participant, err := sdk.AccAddressFromBech32(slots[0])
	require.NoError(t, err)
	blocked := authtypes.NewModuleAddress(authtypes.FeeCollectorName)
	require.NoError(t, k.SetClaimRecipientForEpoch(ctx, participant, 1, blocked.String()))
	escrow := types.DevshardEscrow{Amount: 10, Slots: slots, EpochIndex: 1}
	_, err = k.StoreDevshardEscrow(ctx, &escrow, 1)
	require.NoError(t, err)
	coins := sdk.NewCoins(sdk.NewInt64Coin(types.BaseCoin, 10))
	mocks.BankKeeper.EXPECT().SendCoinsFromModuleToAccount(gomock.Any(), types.ModuleName, participant, coins, "devshard_escrow_unsettled_distribution")
	require.NoError(t, k.PruneDevshard(ctx, 3, 0))
	recipient, err := k.ResolveClaimRecipientAddress(ctx, participant.String(), 1)
	require.NoError(t, err)
	require.Equal(t, blocked, recipient)
}
