package v0_2_18

import (
	"encoding/binary"
	"errors"
	"testing"
	"time"

	"cosmossdk.io/collections"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/productscience/inference/testutil"
	keepertest "github.com/productscience/inference/testutil/keeper"
	"github.com/productscience/inference/x/inference/types"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
)

func TestLegacyPayoutHonorsSurvivingOverrideOnce(t *testing.T) {
	k, ctx, mocks := keepertest.InferenceKeeperReturningMocks(t)
	mocks.BankViewKeeper.EXPECT().BlockedAddr(gomock.Any()).Return(false).AnyTimes()
	host := sdk.MustAccAddressFromBech32(testutil.Creator)
	recipient := sdk.MustAccAddressFromBech32(testutil.Bech32Addr(8))
	require.NoError(t, k.SetEffectiveEpochIndex(ctx, 10))
	require.NoError(t, k.SetClaimRecipientForEpoch(ctx, host, 1, recipient.String()))
	require.NoError(t, k.SettleAmounts.Set(ctx, host, types.SettleAmount{Participant: host.String(), EpochIndex: 1, WorkCoins: 10}))
	mocks.BankKeeper.EXPECT().SendCoinsFromModuleToAccount(gomock.Any(), types.ModuleName, recipient, gomock.Any(), gomock.Any())
	require.NoError(t, migrateLegacyPayouts(ctx, k))
	require.NoError(t, migrateLegacyPayouts(ctx, k))
	_, found := k.GetSettleAmount(ctx, host.String())
	require.False(t, found)
}

func TestMigrateLegacyPayouts(t *testing.T) {
	k, ctx, mocks := keepertest.InferenceKeeperReturningMocks(t)
	mocks.BankViewKeeper.EXPECT().BlockedAddr(gomock.Any()).Return(false).AnyTimes()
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
	require.ErrorContains(t, migrateLegacyPayouts(ctx, k), "invalid settlement")
	first := make(sdk.AccAddress, 20)
	first[19] = 1
	legacy, err := k.SettleAmounts.Has(ctx, first)
	require.NoError(t, err)
	require.True(t, legacy)
	moved, err := k.PendingPayouts.Has(ctx, collections.Join(first, uint64(9)))
	require.NoError(t, err)
	require.False(t, moved)
	require.NoError(t, k.SettleAmounts.Remove(ctx, bad))
	// Even if the bank rejects the entire batch, every debt survives.
	mocks.BankKeeper.EXPECT().SendCoinsFromModuleToAccount(gomock.Any(), types.ModuleName, gomock.Any(), gomock.Any(), gomock.Any()).Return(errors.New("payment rejected")).Times(n)
	start := time.Now()
	require.NoError(t, migrateLegacyPayouts(ctx, k))
	t.Logf("migrated %d rows in %s", n, time.Since(start))
	require.NoError(t, migrateLegacyPayouts(ctx, k))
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

func TestLegacyPayoutAmbiguousRouting(t *testing.T) {
	k, ctx, mocks := keepertest.InferenceKeeperReturningMocks(t)
	mocks.BankViewKeeper.EXPECT().BlockedAddr(gomock.Any()).Return(false).AnyTimes()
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
	mocks.BankKeeper.EXPECT().SendCoinsFromModuleToAccount(gomock.Any(), types.ModuleName, host, gomock.Any(), "work_coins:"+other.String())
	require.NoError(t, migrateLegacyPayouts(ctx, k))
	resp, err := k.SettleAmountAll(ctx, &types.QueryAllSettleAmountRequest{})
	require.NoError(t, err)
	require.Len(t, resp.SettleAmount, 1)
	require.Equal(t, host.String(), resp.SettleAmount[0].Participant)
	require.Empty(t, resp.SettleAmount[0].Recipient)
}

func TestMigrationBetweenSettlementAndValidatorSwitch(t *testing.T) {
	for _, offset := range []int64{0, 1} {
		k, ctx := keepertest.InferenceKeeper(t)
		require.NoError(t, k.SetEffectiveEpochIndex(ctx, 10))
		next := types.Epoch{Index: 11, PocStartBlockHeight: 100}
		require.NoError(t, k.SetEpoch(ctx, &next))
		params, err := k.GetParams(ctx)
		require.NoError(t, err)
		stages := types.NewEpochContext(next, *params.EpochParams)
		ctx = ctx.WithBlockHeight(stages.EndOfPoCValidation() + offset)
		require.NoError(t, migrateLegacyPayouts(ctx, k))
		last, err := k.LastSettledEpoch.Get(ctx)
		require.NoError(t, err)
		require.Equal(t, uint64(9+offset), last)
	}
}
