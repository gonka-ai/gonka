package keeper_test

import (
	"context"
	"errors"
	"math"
	"testing"

	"cosmossdk.io/collections"
	"cosmossdk.io/core/store"
	sdk "github.com/cosmos/cosmos-sdk/types"
	authtypes "github.com/cosmos/cosmos-sdk/x/auth/types"
	"github.com/productscience/inference/x/inference/types"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
)

type failedWorkEpochStore struct{ store.KVStore }

func (failedWorkEpochStore) Delete([]byte) error {
	return errors.New("cannot close work epoch")
}

func TestAdditionalWorkCoins(t *testing.T) {
	k, ms, ctx, m := setupDevshardEscrowTest(t)
	keys, hosts := generateDevshardKeys(t, 2)
	var err error
	for _, addr := range hosts {
		setParticipantForDevshardTest(t, k, ctx, addr)
	}
	setupEpochGroupForDevshard(ctx, k, 5, "", hosts)
	setupEpochGroupForDevshard(ctx, k, 5, "M", hosts)
	setActiveParticipantsForDevshardTest(t, k, ctx, 5, hosts...)
	require.NoError(t, k.SetApprovedVersion(ctx, types.DevshardApprovedVersion{Name: settlementVersion}))
	sender := sdk.AccAddress(make([]byte, 32))
	m.AccountKeeper.EXPECT().HasAccount(gomock.Any(), sender).Return(true).AnyTimes()
	fund := types.MsgFundAdditionalWorkCoins{Sender: sender.String(), Epoch: 5, ModelId: "M", ProtocolVersion: settlementVersion, Amount: 500}
	_, err = ms.FundAdditionalWorkCoins(ctx, &fund)
	require.ErrorContains(t, err, "closed")
	require.NoError(t, k.SetEffectiveEpochIndex(ctx, 5))
	for _, bad := range []func(*types.MsgFundAdditionalWorkCoins){
		func(f *types.MsgFundAdditionalWorkCoins) { f.Amount = 0 },
		func(f *types.MsgFundAdditionalWorkCoins) { f.Amount = math.MaxUint64 },
		func(f *types.MsgFundAdditionalWorkCoins) { f.Epoch-- },
		func(f *types.MsgFundAdditionalWorkCoins) { f.Epoch++ },
		func(f *types.MsgFundAdditionalWorkCoins) { f.ModelId = "missing" },
		func(f *types.MsgFundAdditionalWorkCoins) { f.ProtocolVersion = "unknown" },
		func(f *types.MsgFundAdditionalWorkCoins) { f.Sender = "bad" },
	} {
		f := fund
		bad(&f)
		_, err := ms.FundAdditionalWorkCoins(ctx, &f)
		require.Error(t, err)
	}
	coins, _ := types.GetCoins(500)
	transfer := func(err error) {
		m.BankKeeper.EXPECT().SendCoinsFromAccountToModule(gomock.Any(), sender, types.ModuleName, coins, "additional_work_coins").Return(err)
	}
	transfer(errors.New("insufficient funds"))
	_, err = ms.FundAdditionalWorkCoins(ctx, &fund)
	require.Error(t, err)
	m.BankKeeper.EXPECT().LogSubAccountTransaction(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).AnyTimes()
	for i, cost := range [][2]uint64{{30, 20}, {10, 40}, {100, 0}} {
		e := types.DevshardEscrow{EpochIndex: 5, ModelId: "M", Amount: cost[0] + cost[1] + 4, Creator: sender.String(), Slots: hosts}
		_, err = k.StoreDevshardEscrow(ctx, &e, uint64(i+1))
		require.NoError(t, err)
		if i == 2 {
			break
		}
		msg := buildSettlementTestDataWithNonce(t, e, keys, []*types.DevshardSettlementHostStats{{SlotId: 0, Cost: cost[0]}, {SlotId: 1, Cost: cost[1]}}, 4, 10)
		_, err = ms.SettleDevshardEscrow(ctx, msg)
		require.NoError(t, err)
		_, err = ms.SettleDevshardEscrow(ctx, msg)
		require.Error(t, err)
		transfer(nil)
		_, err = ms.FundAdditionalWorkCoins(ctx, &fund)
		require.NoError(t, err)
	}
	// A funded version with no matching work goes to governance.
	other := fund
	other.ProtocolVersion = "other"
	require.NoError(t, k.SetApprovedVersion(ctx, types.DevshardApprovedVersion{Name: other.ProtocolVersion}))
	transfer(nil)
	_, err = ms.FundAdditionalWorkCoins(ctx, &other)
	require.NoError(t, err)
	params, err := k.GetParams(ctx)
	require.NoError(t, err)
	params.TokenomicsParams.WorkCoinsBurnRateBps = 1000
	require.NoError(t, k.SetParams(ctx, params))
	bank := m.BankKeeper.EXPECT()
	bank.SendCoinsFromModuleToModule(gomock.Any(), "inference", "gov", coins, "additional_work_remainder").Times(3)
	bank.SendCoinsFromModuleToModule(gomock.Any(), "inference", "gov", gomock.Any(), "bitcoin_reward_to_governance:epoch=5").AnyTimes()
	m.AccountKeeper.EXPECT().GetModuleAccount(gomock.Any(), types.ModuleName).Return(authtypes.NewEmptyModuleAccount(types.ModuleName, authtypes.Burner)).AnyTimes()
	burn, _ := types.GetCoins(100)
	before, err := k.AdditionalWork.Iterate(ctx, nil)
	require.NoError(t, err)
	rows, err := before.KeyValues()
	require.NoError(t, err)
	for _, tc := range []struct {
		name          string
		closeFails    bool
		burnErr       error
		secondBalance int64
	}{
		{name: "funding close failure", closeFails: true, secondBalance: 64},
		{name: "burn failure", burnErr: errors.New("burn failed"), secondBalance: 64},
		{name: "second host overflows after burn", secondBalance: math.MaxInt64},
	} {
		t.Run(tc.name, func(t *testing.T) {
			failedCtx, _ := ctx.CacheContext()
			second, ok := k.GetParticipant(failedCtx, hosts[1])
			require.True(t, ok)
			second.CoinBalance = tc.secondBalance
			require.NoError(t, k.SetParticipant(failedCtx, second))
			failedKeeper := k
			if tc.closeFails {
				schema := collections.NewSchemaBuilderFromAccessor(func(context.Context) store.KVStore {
					return failedWorkEpochStore{}
				})
				failedKeeper.WorkOpenEpoch = collections.NewItem(schema, types.WorkOpenEpochPrefix, "work_open_epoch", collections.Uint64Value)
			} else {
				bank.BurnCoins(gomock.Any(), types.ModuleName, burn, "devshard_work_coins").Return(tc.burnErr)
			}
			bank.MintCoins(gomock.Any(), types.ModuleName, gomock.Any(), gomock.Any())
			_, err := failedKeeper.SettleAccounts(failedCtx, 5, 0)
			require.NoError(t, err)
			for i, want := range []uint64{44, uint64(tc.secondBalance)} {
				amount, ok := k.GetSettleAmount(failedCtx, hosts[i])
				require.True(t, ok)
				require.Equal(t, want, amount.WorkCoins)
			}
			data, found := k.GetTokenomicsData(failedCtx)
			require.True(t, found)
			require.Zero(t, data.TotalBurned)
			after, err := k.AdditionalWork.Iterate(failedCtx, nil)
			require.NoError(t, err)
			retained, err := after.KeyValues()
			require.NoError(t, err)
			require.Equal(t, rows, retained)
			if !tc.closeFails {
				_, err = ms.FundAdditionalWorkCoins(failedCtx, &fund)
				require.ErrorContains(t, err, "closed")
			}
		})
	}

	bank.BurnCoins(gomock.Any(), types.ModuleName, burn, "devshard_work_coins")
	bank.MintCoins(gomock.Any(), types.ModuleName, gomock.Any(), gomock.Any()).Return(nil)
	_, err = k.SettleAccounts(ctx, 5, 0)
	require.NoError(t, err)
	for i, want := range []uint64{404, 604} {
		amount, ok := k.GetSettleAmount(ctx, hosts[i])
		require.True(t, ok)
		require.Equal(t, want, amount.WorkCoins)
	}
	_, err = ms.FundAdditionalWorkCoins(ctx, &fund)
	require.Error(t, err)
	it, err := k.AdditionalWork.Iterate(ctx, nil)
	require.NoError(t, err)
	defer it.Close()
	require.False(t, it.Valid())
}

func TestAdditionalWorkCoinsAcrossModels(t *testing.T) {
	k, ms, ctx, m := setupDevshardEscrowTest(t)
	keys, hosts := generateDevshardKeys(t, 2)
	for _, addr := range hosts {
		setParticipantForDevshardTest(t, k, ctx, addr)
	}
	setupEpochGroupForDevshard(ctx, k, 5, "", hosts)
	setActiveParticipantsForDevshardTest(t, k, ctx, 5, hosts...)
	require.NoError(t, k.SetEffectiveEpochIndex(ctx, 5))
	require.NoError(t, k.SetApprovedVersion(ctx, types.DevshardApprovedVersion{Name: settlementVersion}))
	sender := sdk.AccAddress(make([]byte, 20))
	m.AccountKeeper.EXPECT().HasAccount(gomock.Any(), sender).Return(true).Times(2)
	bank := m.BankKeeper.EXPECT()
	bank.LogSubAccountTransaction(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).AnyTimes()
	for i, model := range []string{"M", "N"} {
		setupEpochGroupForDevshard(ctx, k, 5, model, hosts)
		coins, _ := types.GetCoins(17)
		bank.SendCoinsFromAccountToModule(gomock.Any(), sender, types.ModuleName, coins, "additional_work_coins")
		_, err := ms.FundAdditionalWorkCoins(ctx, &types.MsgFundAdditionalWorkCoins{Sender: sender.String(), Epoch: 5, ModelId: model, ProtocolVersion: settlementVersion, Amount: 17})
		require.NoError(t, err)
		e := types.DevshardEscrow{EpochIndex: 5, ModelId: model, Amount: 3, Creator: sender.String(), Slots: hosts}
		_, err = k.StoreDevshardEscrow(ctx, &e, uint64(i+1))
		require.NoError(t, err)
		msg := buildSettlementTestDataWithNonce(t, e, keys, []*types.DevshardSettlementHostStats{{SlotId: 0, Cost: 1}, {SlotId: 1, Cost: 2}}, 0, 10)
		_, err = ms.SettleDevshardEscrow(ctx, msg)
		require.NoError(t, err)
	}
	b, ok := k.GetParticipant(ctx, hosts[1])
	require.True(t, ok)
	b.Status = types.ParticipantStatus_INVALID
	require.NoError(t, k.SetParticipant(ctx, b))
	params, err := k.GetParams(ctx)
	require.NoError(t, err)
	params.TokenomicsParams.WorkCoinsBurnRateBps = 1000
	require.NoError(t, k.SetParams(ctx, params))
	// Each pool pays floor(17/3)=5. The invalid host's share and dust go to governance.
	remainder, _ := types.GetCoins(24)
	bank.SendCoinsFromModuleToModule(gomock.Any(), "inference", "gov", remainder, "additional_work_remainder")
	// b is INVALID, so its unpaid work coins go to governance.
	forfeited, _ := types.GetCoins(4)
	bank.SendCoinsFromModuleToModule(gomock.Any(), "inference", "gov", forfeited, "forfeited_work_coins_to_governance:epoch=5")
	bank.SendCoinsFromModuleToModule(gomock.Any(), "inference", "gov", gomock.Any(), "bitcoin_reward_to_governance:epoch=5").AnyTimes()
	m.AccountKeeper.EXPECT().GetModuleAccount(gomock.Any(), types.ModuleName).Return(authtypes.NewEmptyModuleAccount(types.ModuleName, authtypes.Burner)).AnyTimes()
	burn, _ := types.GetCoins(1)
	bank.BurnCoins(gomock.Any(), types.ModuleName, burn, "devshard_work_coins")
	bank.MintCoins(gomock.Any(), types.ModuleName, gomock.Any(), gomock.Any()).AnyTimes()
	_, err = k.SettleAccounts(ctx, 5, 0)
	require.NoError(t, err)
	amount, ok := k.GetSettleAmount(ctx, hosts[0])
	require.True(t, ok)
	require.Equal(t, uint64(2+5+5-1), amount.WorkCoins)
}
