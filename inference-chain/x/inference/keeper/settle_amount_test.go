package keeper_test

import (
	"context"
	"encoding/binary"
	"errors"
	"math"
	"testing"
	"time"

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
	require.NoError(t, k.SetEffectiveEpochIndex(ctx, 1))
	require.NoError(t, k.MigrateLegacyPayouts(ctx))
	items := make([]types.SettleAmount, n)
	for i := range items {
		addr := sample.AccAddress()
		require.NoError(t, k.InsertPayoutForTest(sdk.UnwrapSDKContext(ctx), types.SettleAmount{Participant: addr, WorkCoins: 1}))
		items[i], _ = k.GetSettleAmount(ctx, addr)
	}
	return items
}

func TestAutomaticPayoutRetryAcrossEpochs(t *testing.T) {
	k, ctx, mocks := keepertest.InferenceKeeperReturningMocks(t)
	host := sdk.MustAccAddressFromBech32(testutil.Creator)
	recipient := sdk.MustAccAddressFromBech32(testutil.Bech32Addr(8))
	require.NoError(t, k.SetClaimRecipientForEpoch(ctx, host, 1, recipient.String()))
	require.NoError(t, k.SetEffectiveEpochIndex(ctx, 1))
	old := types.SettleAmount{Participant: host.String(), EpochIndex: 1, WorkCoins: 10, RewardCoins: 5}
	require.NoError(t, k.SettleAmounts.Set(ctx, host, old))
	require.NoError(t, k.SetEpochPerformanceSummary(ctx, types.EpochPerformanceSummary{EpochIndex: 1, ParticipantId: host.String()}))
	require.NoError(t, k.MigrateLegacyPayouts(ctx))
	_, err := k.SettleAmounts.Get(ctx, host)
	require.ErrorIs(t, err, collections.ErrNotFound)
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
		send(recipient, 10),
		send(recipient, 5),
	)
	require.NoError(t, k.RetryPayouts(ctx))
	pending, found := k.GetSettleAmount(ctx, host.String())
	require.True(t, found)
	require.Equal(t, uint64(1), pending.EpochIndex)
	data, _ := k.GetTokenomicsData(ctx)
	require.Equal(t, uint64(7), data.TotalFees)
	summary, _ := k.GetEpochPerformanceSummary(ctx, 1, host.String())
	require.False(t, summary.Claimed)
	require.NoError(t, k.SetEffectiveEpochIndex(ctx, 100))
	require.NoError(t, k.RetryPayouts(ctx))
	require.NoError(t, k.RetryPayouts(ctx))
	_, found = k.GetSettleAmount(ctx, host.String())
	require.False(t, found)
	data, _ = k.GetTokenomicsData(ctx)
	require.Equal(t, uint64(17), data.TotalFees)
	summary, _ = k.GetEpochPerformanceSummary(ctx, 1, host.String())
	require.True(t, summary.Claimed)
}

func TestAutomaticPayoutBoundedScan(t *testing.T) {
	k, ctx, mocks := keepertest.InferenceKeeperReturningMocks(t)
	host := sdk.MustAccAddressFromBech32(testutil.Creator)
	require.NoError(t, k.SetEffectiveEpochIndex(ctx, 2))
	require.NoError(t, k.MigrateLegacyPayouts(ctx))
	const n = keeper.PayoutBatchSizeForTest
	for epoch := uint64(1); epoch <= n; epoch++ {
		require.NoError(t, k.InsertPayoutForTest(ctx, types.SettleAmount{Participant: host.String(), EpochIndex: epoch, WorkCoins: math.MaxUint64}))
	}
	add := func(epoch uint64) {
		require.NoError(t, k.InsertPayoutForTest(ctx, types.SettleAmount{Participant: host.String(), EpochIndex: epoch, WorkCoins: 1}))
		require.NoError(t, k.SetEffectiveEpochIndex(ctx, epoch+1))
	}
	add(n + 1)
	require.NoError(t, k.RetryPayouts(ctx))
	add(n + 2)
	mocks.BankKeeper.EXPECT().SendCoinsFromModuleToAccount(gomock.Any(), types.ModuleName, host, gomock.Any(), gomock.Any()).Times(1)
	require.NoError(t, k.RetryPayouts(ctx))
	for _, epoch := range []uint64{1, n, n + 2} {
		ok, err := k.PendingPayouts.Has(ctx, collections.Join(epoch, host))
		require.NoError(t, err)
		require.True(t, ok)
	}
	ok, err := k.PendingPayouts.Has(ctx, collections.Join(uint64(n+1), host))
	require.NoError(t, err)
	require.False(t, ok)
	// Clearing the retry cursor must preserve the settlement watermark.
	_, err = k.SettleAccounts(ctx, 1)
	require.ErrorContains(t, err, "already settled")
}

func TestSynchronousPayoutUsesCurrentVesting(t *testing.T) {
	k, ctx, mocks := keepertest.InferenceKeeperReturningMocks(t)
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
	require.NoError(t, k.DistributeRewards(ctx, 1))
}

func TestClaimRewardsDisabled(t *testing.T) {
	k, ctx := keepertest.InferenceKeeper(t)
	require.NoError(t, k.SetEffectiveEpochIndex(ctx, 2))
	require.NoError(t, k.ActiveParticipantsSet.Set(ctx, collections.Join(uint64(1), sdk.MustAccAddressFromBech32(testutil.Creator))))
	_, err := keeper.NewMsgServerImpl(k).ClaimRewards(ctx, &types.MsgClaimRewards{Creator: testutil.Creator, EpochIndex: 1})
	require.ErrorIs(t, err, types.ErrAutomaticRewards)
}

func TestLegacyPayoutRetainsPrunedRecipient(t *testing.T) {
	k, ctx, mocks := keepertest.InferenceKeeperReturningMocks(t)
	host := sdk.MustAccAddressFromBech32(testutil.Creator)
	recipient := sdk.MustAccAddressFromBech32(testutil.Bech32Addr(8))
	require.NoError(t, k.SetEffectiveEpochIndex(ctx, 10))
	require.NoError(t, k.SetClaimRecipientForEpoch(ctx, host, 1, recipient.String()))
	require.NoError(t, k.SettleAmounts.Set(ctx, host, types.SettleAmount{Participant: host.String(), EpochIndex: 1, WorkCoins: 10}))
	require.NoError(t, k.MigrateLegacyPayouts(ctx))
	pruner := k.GetClaimRecipientPruner(types.DefaultParams())
	count, err := pruner.PruneEpoch(ctx, 1, 1)
	require.NoError(t, err)
	require.Equal(t, int64(1), count)
	require.NoError(t, k.PruningState.Set(ctx, types.PruningState{ClaimRecipientsPrunedEpoch: 1}))
	mocks.BankKeeper.EXPECT().SendCoinsFromModuleToAccount(gomock.Any(), types.ModuleName, recipient, gomock.Any(), gomock.Any())
	require.NoError(t, k.RetryPayouts(ctx))
	_, found := k.GetSettleAmount(ctx, host.String())
	require.False(t, found)
}

func TestMigrateLegacyPayouts(t *testing.T) {
	k, ctx := keepertest.InferenceKeeper(t)
	require.NoError(t, k.SetEffectiveEpochIndex(ctx, 10))
	const n = 999
	for i := 1; i <= n; i++ {
		addr := make(sdk.AccAddress, 20)
		binary.BigEndian.PutUint64(addr[12:], uint64(i))
		require.NoError(t, k.SettleAmounts.Set(ctx, addr, types.SettleAmount{Participant: addr.String(), EpochIndex: 9, RewardCoins: uint64(i)}))
	}
	// A failure on the final key must roll back all preceding rows.
	bad := make(sdk.AccAddress, 20)
	binary.BigEndian.PutUint64(bad[12:], n+1)
	require.NoError(t, k.SettleAmounts.Set(ctx, bad, types.SettleAmount{Participant: testutil.Creator, EpochIndex: 9}))
	require.ErrorContains(t, k.MigrateLegacyPayouts(ctx), "invalid settlement")
	first := make(sdk.AccAddress, 20)
	first[19] = 1
	legacy, err := k.SettleAmounts.Has(ctx, first)
	require.NoError(t, err)
	require.True(t, legacy)
	moved, err := k.PendingPayouts.Has(ctx, collections.Join(uint64(9), first))
	require.NoError(t, err)
	require.False(t, moved)
	require.NoError(t, k.SettleAmounts.Remove(ctx, bad))
	start := time.Now()
	require.NoError(t, k.MigrateLegacyPayouts(ctx))
	t.Logf("migrated %d rows in %s", n, time.Since(start))
	require.NoError(t, k.MigrateLegacyPayouts(ctx))
	it, err := k.SettleAmounts.Iterate(ctx, nil)
	require.NoError(t, err)
	require.False(t, it.Valid())
	require.NoError(t, it.Close())
	pending, err := k.PendingPayouts.Iterate(ctx, nil)
	require.NoError(t, err)
	rows, err := pending.Values()
	require.NoError(t, err)
	require.Len(t, rows, n)
	for i, row := range rows {
		require.Equal(t, row.Participant, row.Recipient)
		require.Equal(t, uint64(i+1), row.RewardCoins)
	}
	_, err = k.SettleAccounts(ctx, 9)
	require.ErrorContains(t, err, "already settled")
}

func TestSynchronousPayoutIsolatesFailureAndCreditsOnce(t *testing.T) {
	k, ctx, mocks := keepertest.InferenceKeeperReturningMocks(t)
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
	require.NoError(t, k.DistributeRewards(ctx, 2))
	row, found := k.GetSettleAmount(ctx, host.String())
	require.True(t, found)
	require.Equal(t, uint64(2), row.EpochIndex)
	state, found := k.GetMaintenanceState(ctx, host)
	require.True(t, found)
	require.Equal(t, uint64(20), state.CreditBlocks)
	summary, _ := k.GetTokenomicsData(ctx)
	require.Equal(t, uint64(7), summary.TotalFees)

	// Retry both outstanding epochs after validator activation.
	require.NoError(t, k.SetEffectiveEpochIndex(ctx, 3))
	send(other, 5)
	send(host, 7)
	require.NoError(t, k.RetryPayouts(ctx))
	require.NoError(t, k.RetryPayouts(ctx))
	state, _ = k.GetMaintenanceState(ctx, host)
	require.Equal(t, uint64(20), state.CreditBlocks)
	summary, _ = k.GetTokenomicsData(ctx)
	require.Equal(t, uint64(14), summary.TotalFees)
}

func TestSynchronousPayoutLimit(t *testing.T) {
	k, ctx, mocks := keepertest.InferenceKeeperReturningMocks(t)
	for i := 0; i < 1000; i++ {
		require.NoError(t, k.InsertPayoutForTest(ctx, types.SettleAmount{Participant: sample.AccAddress(), EpochIndex: 1, RewardCoins: 1}))
	}
	send := func() *gomock.Call {
		return mocks.BankKeeper.EXPECT().SendCoinsFromModuleToAccount(gomock.Any(), types.ModuleName, gomock.Any(), gomock.Any(), gomock.Any())
	}
	send().Times(999)
	require.NoError(t, k.DistributeRewards(ctx, 1))
	require.NoError(t, k.SetEffectiveEpochIndex(ctx, 2))
	send().Times(1)
	require.NoError(t, k.RetryPayouts(ctx))
	it, err := k.PendingPayouts.Iterate(ctx, nil)
	require.NoError(t, err)
	defer it.Close()
	require.False(t, it.Valid())
}

func TestLegacyPayoutAmbiguousRouting(t *testing.T) {
	k, ctx, mocks := keepertest.InferenceKeeperReturningMocks(t)
	require.NoError(t, k.SetEffectiveEpochIndex(ctx, 10))
	// Epoch 5 may have been partially pruned before the watermark advanced.
	require.NoError(t, k.PruningState.Set(ctx, types.PruningState{ClaimRecipientsPrunedEpoch: 4}))
	host := sdk.MustAccAddressFromBech32(testutil.Creator)
	other := sdk.MustAccAddressFromBech32(testutil.Bech32Addr(8))
	for _, addr := range []sdk.AccAddress{host, other} {
		require.NoError(t, k.SettleAmounts.Set(ctx, addr, types.SettleAmount{Participant: addr.String(), EpochIndex: 5, WorkCoins: 7}))
	}
	require.NoError(t, k.SetClaimRecipientForEpoch(ctx, other, 5, host.String()))
	legacy, err := k.SettleAmountAll(ctx, &types.QueryAllSettleAmountRequest{})
	require.NoError(t, err)
	require.Len(t, legacy.SettleAmount, 2)
	require.NoError(t, k.MigrateLegacyPayouts(ctx))
	mocks.BankKeeper.EXPECT().SendCoinsFromModuleToAccount(gomock.Any(), types.ModuleName, host, gomock.Any(), "work_coins:"+other.String())
	require.NoError(t, k.RetryPayouts(ctx))
	require.NoError(t, k.RetryPayouts(ctx))
	resp, err := k.SettleAmountAll(ctx, &types.QueryAllSettleAmountRequest{})
	require.NoError(t, err)
	require.Len(t, resp.SettleAmount, 1)
	require.Equal(t, host.String(), resp.SettleAmount[0].Participant)
	require.Empty(t, resp.SettleAmount[0].Recipient)
}
