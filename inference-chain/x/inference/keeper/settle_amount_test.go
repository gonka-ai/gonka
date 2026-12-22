package keeper_test

import (
	"context"
	"errors"
	"math"
	"testing"

	"cosmossdk.io/collections"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/productscience/inference/testutil"
	keepertest "github.com/productscience/inference/testutil/keeper"
	"github.com/productscience/inference/testutil/sample"
	"github.com/productscience/inference/x/inference/keeper"
	"github.com/productscience/inference/x/inference/types"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
)

func createNSettleAmount(t *testing.T, k keeper.Keeper, ctx context.Context, n int) []types.SettleAmount {
	require.NoError(t, k.LastSettledEpoch.Set(ctx, 0))
	items := make([]types.SettleAmount, n)
	for i := range items {
		addr := sample.AccAddress()
		require.NoError(t, k.InsertPayoutForTest(sdk.UnwrapSDKContext(ctx), types.SettleAmount{Participant: addr, WorkCoins: 1}))
		items[i], _ = k.GetSettleAmount(ctx, addr)
	}
	return items
}

func TestFailedPaymentPreservedAcrossEpochs(t *testing.T) {
	k, ctx, mocks := keepertest.InferenceKeeperReturningMocks(t)
	mocks.BankViewKeeper.EXPECT().BlockedAddr(gomock.Any()).Return(false).Times(2)
	host := sdk.MustAccAddressFromBech32(testutil.Creator)
	recipient := sdk.MustAccAddressFromBech32(testutil.Bech32Addr(8))
	require.NoError(t, k.SetClaimRecipientForEpoch(ctx, host, 1, recipient.String()))
	require.NoError(t, k.SetEffectiveEpochIndex(ctx, 1))
	old := types.SettleAmount{Participant: host.String(), EpochIndex: 1, WorkCoins: 10, RewardCoins: 5}
	require.NoError(t, k.InsertPayoutForTest(ctx, old))
	require.NoError(t, k.SetEpochPerformanceSummary(ctx, types.EpochPerformanceSummary{EpochIndex: 1, ParticipantId: host.String()}))
	require.Error(t, k.InsertPayoutForTest(ctx, old))
	require.NoError(t, k.RemoveClaimRecipientForEpoch(ctx, host, 1))
	require.NoError(t, k.InsertPayoutForTest(ctx, types.SettleAmount{Participant: host.String(), EpochIndex: 2, WorkCoins: 7}))
	require.NoError(t, k.SetEffectiveEpochIndex(ctx, 3))
	send := func(addr sdk.AccAddress, amount int64) *gomock.Call {
		return mocks.BankKeeper.EXPECT().SendCoinsFromModuleToAccount(gomock.Any(), types.ModuleName, addr, sdk.NewCoins(sdk.NewInt64Coin(types.BaseCoin, amount)), gomock.Any())
	}
	// A write made during the first leg must disappear if the second fails.
	gomock.InOrder(
		send(recipient, 10).Do(func(c context.Context, _ string, _ sdk.AccAddress, _ sdk.Coins, _ string) {
			require.NoError(t, k.SetTokenomicsData(c, types.TokenomicsData{TotalFees: 100}))
		}),
		send(recipient, 5).Return(errors.New("temporary failure")),
		send(host, 7),
	)
	require.NoError(t, k.PayRecordedRewards(ctx, keeper.PayoutBatch{collections.Join(host, uint64(1))}))
	require.NoError(t, k.PayRecordedRewards(ctx, keeper.PayoutBatch{collections.Join(host, uint64(2))}))
	pending, found := k.GetSettleAmount(ctx, host.String())
	require.True(t, found)
	require.Equal(t, uint64(1), pending.EpochIndex)
	data, _ := k.GetTokenomicsData(ctx)
	require.Equal(t, uint64(7), data.TotalFees)
	summary, _ := k.GetEpochPerformanceSummary(ctx, 1, host.String())
	require.False(t, summary.Claimed)
	require.Equal(t, recipient.String(), pending.Recipient)
	require.Equal(t, old.WorkCoins, pending.WorkCoins)
	require.Equal(t, old.RewardCoins, pending.RewardCoins)
	require.Contains(t, ctx.EventManager().Events(), sdk.NewEvent("reward_payment_failed",
		sdk.NewAttribute("participant", host.String()), sdk.NewAttribute("epoch", "1")))
}

func TestSynchronousPayoutUsesCurrentVesting(t *testing.T) {
	k, ctx, mocks := keepertest.InferenceKeeperReturningMocks(t)
	mocks.BankViewKeeper.EXPECT().BlockedAddr(gomock.Any()).Return(false).Times(1)
	params := types.DefaultParams()
	work, reward := uint64(2), uint64(3)
	host := sdk.MustAccAddressFromBech32(testutil.Creator)
	recipient := testutil.Bech32Addr(8)
	require.NoError(t, k.SetClaimRecipientForEpoch(ctx, host, 1, recipient))
	require.NoError(t, k.InsertPayoutForTest(ctx, types.SettleAmount{Participant: host.String(), EpochIndex: 1, WorkCoins: 10, RewardCoins: 5}))
	params.TokenomicsParams.WorkVestingPeriod = work
	params.TokenomicsParams.RewardVestingPeriod = reward
	require.NoError(t, k.SetParams(ctx, params))
	require.NoError(t, k.SetEffectiveEpochIndex(ctx, 2))
	mocks.StreamVestingKeeper.EXPECT().AddVestedRewards(gomock.Any(), recipient, types.ModuleName, sdk.NewCoins(sdk.NewInt64Coin(types.BaseCoin, 10)), &work, gomock.Any())
	mocks.StreamVestingKeeper.EXPECT().AddVestedRewards(gomock.Any(), recipient, types.ModuleName, sdk.NewCoins(sdk.NewInt64Coin(types.BaseCoin, 5)), &reward, gomock.Any())
	require.NoError(t, k.PayRecordedRewards(ctx, keeper.PayoutBatch{collections.Join(host, uint64(1))}))
}

func TestClaimRewardsDisabled(t *testing.T) {
	k, ctx := keepertest.InferenceKeeper(t)
	require.NoError(t, k.SetEffectiveEpochIndex(ctx, 2))
	require.NoError(t, k.ActiveParticipantsSet.Set(ctx, collections.Join(uint64(1), sdk.MustAccAddressFromBech32(testutil.Creator))))
	_, err := keeper.NewMsgServerImpl(k).ClaimRewards(ctx, &types.MsgClaimRewards{Creator: testutil.Creator, EpochIndex: 1})
	require.ErrorIs(t, err, types.ErrAutomaticRewards)
}

func TestSynchronousPayoutIsolatesFailureAndCreditsOnce(t *testing.T) {
	k, ctx, mocks := keepertest.InferenceKeeperReturningMocks(t)
	mocks.BankViewKeeper.EXPECT().BlockedAddr(gomock.Any()).Return(false).Times(2)
	params := types.DefaultParams()
	params.MaintenanceParams.MaintenanceEnabled = true
	params.MaintenanceParams.MaintenanceCreditEarnPerSuccessfulEpochBlocks = 20
	params.MaintenanceParams.MaintenanceCreditCapBlocks = 100
	require.NoError(t, k.SetParams(ctx, params))
	require.NoError(t, k.SetEffectiveEpochIndex(ctx, 2))
	host := sdk.MustAccAddressFromBech32(testutil.Creator)
	other := sdk.MustAccAddressFromBech32(testutil.Bech32Addr(8))
	for _, addr := range []sdk.AccAddress{host, other} {
		require.NoError(t, k.InsertPayoutForTest(ctx, types.SettleAmount{Participant: addr.String(), EpochIndex: 2, WorkCoins: 7}))
	}
	require.NoError(t, k.InsertPayoutForTest(ctx, types.SettleAmount{Participant: other.String(), EpochIndex: 1, RewardCoins: 5}))
	send := func(addr sdk.AccAddress, n int64) *gomock.Call {
		return mocks.BankKeeper.EXPECT().SendCoinsFromModuleToAccount(gomock.Any(), types.ModuleName, addr, sdk.NewCoins(sdk.NewInt64Coin(types.BaseCoin, n)), gomock.Any())
	}
	send(host, 7).Return(errors.New("temporary failure"))
	send(other, 7)
	require.NoError(t, k.PayRecordedRewards(ctx, keeper.PayoutBatch{collections.Join(host, uint64(2)), collections.Join(other, uint64(2))}))
	row, found := k.GetSettleAmount(ctx, host.String())
	require.True(t, found)
	require.Equal(t, uint64(2), row.EpochIndex)
	state, found := k.GetMaintenanceState(ctx, host)
	require.True(t, found)
	require.Equal(t, uint64(20), state.CreditBlocks)
	summary, _ := k.GetTokenomicsData(ctx)
	require.Equal(t, uint64(7), summary.TotalFees)

	otherDebt, found := k.GetSettleAmount(ctx, other.String())
	require.True(t, found)
	require.Equal(t, uint64(1), otherDebt.EpochIndex)
}

func TestSynchronousPayoutLimit(t *testing.T) {
	k, ctx, mocks := keepertest.InferenceKeeperReturningMocks(t)
	mocks.BankViewKeeper.EXPECT().BlockedAddr(gomock.Any()).Return(false).Times(999)
	var batch keeper.PayoutBatch
	for i := 0; i < 1000; i++ {
		addr := sdk.MustAccAddressFromBech32(sample.AccAddress())
		batch.Add(addr, 1)
		require.NoError(t, k.InsertPayoutForTest(ctx, types.SettleAmount{Participant: addr.String(), EpochIndex: 1, RewardCoins: 1}))
	}
	mocks.BankKeeper.EXPECT().SendCoinsFromModuleToAccount(gomock.Any(), types.ModuleName, gomock.Any(), gomock.Any(), gomock.Any()).Times(999)
	require.ErrorContains(t, k.PayRecordedRewards(ctx, batch), "payout limit")
	it, err := k.PendingPayouts.Iterate(ctx, nil)
	require.NoError(t, err)
	rows, err := it.Values()
	require.NoError(t, err)
	require.Len(t, rows, 1)
	require.Equal(t, uint64(1), rows[0].EpochIndex)
}

func FuzzRecordedPayout(f *testing.F) {
	f.Add(uint64(7), uint64(11), false)
	f.Add(uint64(7), uint64(11), true)
	f.Add(uint64(math.MaxInt64), uint64(1), false)
	f.Add(uint64(0), uint64(math.MaxUint64), false)
	f.Fuzz(func(t *testing.T, work, reward uint64, reject bool) {
		k, ctx, mocks := keepertest.InferenceKeeperReturningMocks(t)
		host := sdk.MustAccAddressFromBech32(testutil.Creator)
		row := types.SettleAmount{Participant: host.String(), EpochIndex: 1, WorkCoins: work, RewardCoins: reward}
		require.NoError(t, k.InsertPayoutForTest(ctx, row))
		mocks.BankViewKeeper.EXPECT().BlockedAddr(host).Return(false)
		overflow := work > math.MaxInt64 || reward > math.MaxInt64
		if !overflow {
			for _, n := range []uint64{work, reward} {
				if n == 0 {
					continue
				}
				call := mocks.BankKeeper.EXPECT().SendCoinsFromModuleToAccount(gomock.Any(), types.ModuleName, host, sdk.NewCoins(sdk.NewInt64Coin(types.BaseCoin, int64(n))), gomock.Any())
				if reject {
					call.Return(errors.New("bank rejected"))
					break
				}
			}
		}
		var batch keeper.PayoutBatch
		batch.Add(host, 1)
		require.NoError(t, k.PayRecordedRewards(ctx, batch))
		debt, pending := k.GetSettleAmount(ctx, host.String())
		failed := overflow || (reject && (work != 0 || reward != 0))
		require.Equal(t, failed, pending)
		data, _ := k.GetTokenomicsData(ctx)
		if failed {
			require.Equal(t, work, debt.WorkCoins)
			require.Equal(t, reward, debt.RewardCoins)
			require.Zero(t, data.TotalFees)
		} else {
			require.Equal(t, work, data.TotalFees)
			// A stale batch cannot transfer twice.
			require.NoError(t, k.PayRecordedRewards(ctx, batch))
		}
	})
}
