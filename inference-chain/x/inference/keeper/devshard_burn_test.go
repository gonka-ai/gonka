package keeper_test

import (
	"context"
	"errors"
	"math"
	"testing"

	"cosmossdk.io/collections"
	sdk "github.com/cosmos/cosmos-sdk/types"
	authtypes "github.com/cosmos/cosmos-sdk/x/auth/types"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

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

func TestDevshardBurnPruningRollback(t *testing.T) {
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
	bank.BurnCoins(gomock.Any(), types.ModuleName, sdk.NewCoins(sdk.NewInt64Coin(types.BaseCoin, 4)), "devshard_work_coins")
	coins := sdk.NewCoins(sdk.NewInt64Coin(types.BaseCoin, 3))
	first, err := sdk.AccAddressFromBech32(slots[0])
	require.NoError(t, err)
	second, err := sdk.AccAddressFromBech32(slots[1])
	require.NoError(t, err)
	const memo = "devshard_escrow_unsettled_distribution"
	bank.SendCoinsFromModuleToAccount(gomock.Any(), types.ModuleName, first, coins, memo).
		Do(func(paymentCtx context.Context, _ string, _ sdk.AccAddress, _ sdk.Coins, _ string) {
			sdk.UnwrapSDKContext(paymentCtx).EventManager().EmitEvent(sdk.NewEvent("payment"))
		})
	bank.SendCoinsFromModuleToAccount(gomock.Any(), types.ModuleName, second, coins, memo).Return(errors.New("payment failed"))
	settled := types.DevshardEscrow{EpochIndex: 1, Settled: true}
	_, err = k.StoreDevshardEscrow(ctx, &settled, 2)
	require.NoError(t, err)
	before := len(ctx.EventManager().Events())
	require.NoError(t, pruneDevshard(k, ctx, 3))
	require.Len(t, ctx.EventManager().Events(), before)
	unpaid, found := k.GetDevshardEscrow(ctx, 1)
	require.True(t, found)
	require.Equal(t, escrow, unpaid)
	indexed, err := k.DevshardEscrowsByEpoch.Has(ctx, collections.Join(escrow.EpochIndex, escrow.Id))
	require.NoError(t, err)
	require.False(t, indexed)
	_, found = k.GetDevshardEscrow(ctx, 2)
	require.False(t, found)
	data, _ := k.GetTokenomicsData(ctx)
	require.Zero(t, data.TotalBurned)
	require.NoError(t, pruneDevshard(k, ctx, 4))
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
	require.NoError(t, k.GetDevshardPruner(types.Params{TokenomicsParams: &tokenomics}).Prune(ctx, k, 7))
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
	require.NoError(t, pruneDevshard(k, ctx, 3))
	stored, found, err := k.GetClaimRecipientForEpoch(ctx, participant, 1)
	require.NoError(t, err)
	require.True(t, found)
	require.Equal(t, blocked.String(), stored)
	recipient, err := k.ResolveClaimRecipientAddress(ctx, participant.String(), 1)
	require.NoError(t, err)
	require.Equal(t, participant, recipient)
}

func TestDevshardPruningCorruptEscrow(t *testing.T) {
	k, _, ctx, mocks := setupDevshardEscrowTest(t)
	require.NoError(t, k.PruningState.Set(ctx, types.PruningState{}))
	require.NoError(t, k.SetRawDevshardEscrowForTest(ctx, 1, []byte{0xff}))
	key := collections.Join(uint64(1), uint64(1))
	require.NoError(t, k.DevshardEscrowsByEpoch.Set(ctx, key, collections.NoValue{}))
	escrow := types.DevshardEscrow{EpochIndex: 1, Amount: 10, Slots: makeDevshardAddrs(1, 1)}
	_, err := k.StoreDevshardEscrow(ctx, &escrow, 2)
	require.NoError(t, err)
	coins := sdk.NewCoins(sdk.NewInt64Coin(types.BaseCoin, 10))
	mocks.BankKeeper.EXPECT().SendCoinsFromModuleToAccount(gomock.Any(), types.ModuleName, gomock.Any(), coins, "devshard_escrow_unsettled_distribution")
	require.NoError(t, pruneDevshard(k, ctx, 4))
	require.NoError(t, pruneDevshard(k, ctx, 5))
	_, found := k.GetDevshardEscrow(ctx, 2)
	require.False(t, found)
	exists, err := k.DevshardEscrows.Has(ctx, 1)
	require.NoError(t, err)
	require.True(t, exists)
	indexed, err := k.DevshardEscrowsByEpoch.Has(ctx, key)
	require.NoError(t, err)
	require.False(t, indexed)
}

func TestDevshardBurnPruning(t *testing.T) {
	for _, tc := range []struct {
		name      string
		rate      uint32
		burn, net int64
	}{
		{"rounds down to zero", 1, 0, 5},
		{"partial", 5000, 4, 3},
		{"full", 10000, 10, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			k, _, ctx, mocks := setupDevshardEscrowTest(t)
			require.NoError(t, k.PruningState.Set(ctx, types.PruningState{}))
			escrow := types.DevshardEscrow{EpochIndex: 1, Amount: 11, Slots: makeDevshardAddrs(1, 2)}
			_, err := k.StoreDevshardEscrow(ctx, &escrow, 1)
			require.NoError(t, err)
			bank := mocks.BankKeeper.EXPECT()
			if tc.burn > 0 {
				module := authtypes.NewEmptyModuleAccount(types.ModuleName, authtypes.Burner)
				mocks.AccountKeeper.EXPECT().GetModuleAccount(gomock.Any(), types.ModuleName).Return(module)
				bank.BurnCoins(gomock.Any(), types.ModuleName, sdk.NewCoins(sdk.NewInt64Coin(types.BaseCoin, tc.burn)), "devshard_work_coins")
			}
			if tc.net > 0 {
				coins := sdk.NewCoins(sdk.NewInt64Coin(types.BaseCoin, tc.net))
				for _, slot := range escrow.Slots {
					addr, err := sdk.AccAddressFromBech32(slot)
					require.NoError(t, err)
					bank.SendCoinsFromModuleToAccount(gomock.Any(), types.ModuleName, addr, coins, "devshard_escrow_unsettled_distribution")
				}
			}
			params := types.Params{TokenomicsParams: &types.TokenomicsParams{WorkCoinsBurnRateBps: tc.rate}}
			require.NoError(t, k.GetDevshardPruner(params).Prune(ctx, k, 3))
			_, found := k.GetDevshardEscrow(ctx, 1)
			require.False(t, found)
			data, _ := k.GetTokenomicsData(ctx)
			require.Equal(t, uint64(tc.burn), data.TotalBurned)
		})
	}
}

func TestWorkCoinsBurnTotalOverflow(t *testing.T) {
	k, _, ctx, _ := setupDevshardEscrowTest(t)
	require.NoError(t, k.SetTokenomicsData(ctx, types.TokenomicsData{TotalBurned: math.MaxUint64}))
	require.ErrorIs(t, k.AddTokenomicsData(ctx, &types.TokenomicsData{TotalBurned: 1}), types.ErrArithmeticOverflow)
	data, found := k.GetTokenomicsData(ctx)
	require.True(t, found)
	require.Equal(t, uint64(math.MaxUint64), data.TotalBurned)
}
