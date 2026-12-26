package keeper_test

import (
	"math"
	"testing"

	sdk "github.com/cosmos/cosmos-sdk/types"
	dcrdsecp "github.com/decred/dcrd/dcrec/secp256k1/v4"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/productscience/inference/x/inference/types"
)

// Test flow:
// 1. Settle one escrow whose host stats carry the largest 32-bit validated count for a host.
// 2. Settle a second escrow in the same epoch that reports a validated count of one for that host.
// 3. The second settlement succeeds and the stored validated count stays at the 32-bit maximum.
func TestSettleDevshardEscrow_LargeValidatedCountDoesNotBlockLaterSettlement(t *testing.T) {
	k, ms, ctx, mocks := setupDevshardEscrowTest(t)
	sdk.GetConfig().SetBech32PrefixForAccount("gonka", "gonka")

	keyH1, err := dcrdsecp.GeneratePrivateKey()
	require.NoError(t, err)
	keyH2, err := dcrdsecp.GeneratePrivateKey()
	require.NoError(t, err)

	addrH1 := cosmosAddressFromDcrdKey(keyH1)
	addrH2 := cosmosAddressFromDcrdKey(keyH2)
	setParticipantForDevshardTest(t, k, ctx, addrH1.String())
	setParticipantForDevshardTest(t, k, ctx, addrH2.String())
	require.NoError(t, k.SetEffectiveEpochIndex(ctx, 5))
	setActiveParticipantsForDevshardTest(t, k, ctx, 5, addrH1.String(), addrH2.String())

	creator := sdk.AccAddress(make([]byte, 20))
	creator[0] = 0x21
	slots := []string{addrH1.String(), addrH1.String(), addrH2.String(), addrH2.String()}
	keys := []*dcrdsecp.PrivateKey{keyH1, keyH1, keyH2, keyH2}

	escrowA := types.DevshardEscrow{
		Id:         1,
		Creator:    creator.String(),
		Amount:     5_000,
		Slots:      slots,
		EpochIndex: 5,
		Settled:    false,
	}
	_, err = k.StoreDevshardEscrow(ctx, &escrowA, 1)
	require.NoError(t, err)

	escrowB := escrowA
	escrowB.Id = 2
	_, err = k.StoreDevshardEscrow(ctx, &escrowB, 2)
	require.NoError(t, err)

	hostStatsA := []*types.DevshardSettlementHostStats{
		{SlotId: 0, Validated: math.MaxUint32},
		{SlotId: 1},
		{SlotId: 2},
		{SlotId: 3},
	}
	hostStatsB := []*types.DevshardSettlementHostStats{
		{SlotId: 0, Validated: 1},
		{SlotId: 1},
		{SlotId: 2},
		{SlotId: 3},
	}
	msgA := buildSettlementTestDataWithNonce(t, escrowA, keys, hostStatsA, 0, 0)
	msgB := buildSettlementTestDataWithNonce(t, escrowB, keys, hostStatsB, 0, 0)

	mocks.BankKeeper.EXPECT().
		SendCoinsFromModuleToAccount(gomock.Any(), types.ModuleName, creator, gomock.Any(), gomock.Eq("devshard_escrow_refund")).
		Return(nil).
		Times(2)

	_, err = ms.SettleDevshardEscrow(ctx, msgA)
	require.NoError(t, err)

	stats, found := k.GetDevshardHostEpochStats(ctx, 5, addrH1)
	require.True(t, found)
	require.Equal(t, uint32(math.MaxUint32), stats.Validated)

	_, err = ms.SettleDevshardEscrow(ctx, msgB)
	require.NoError(t, err)

	settledB, found := k.GetDevshardEscrow(ctx, 2)
	require.True(t, found)
	require.True(t, settledB.Settled)

	stats, found = k.GetDevshardHostEpochStats(ctx, 5, addrH1)
	require.True(t, found)
	require.Equal(t, uint32(math.MaxUint32), stats.Validated)
}

// Test flow:
// 1. Aggregate a required-validations count at the 32-bit maximum for one host.
// 2. Aggregate a later count of one for the same host and epoch.
// 3. The later aggregation succeeds and the stored count stays at the 32-bit maximum.
func TestUpdateDevshardHostEpochStats_RequiredValidationsSaturateInsteadOfBlocking(t *testing.T) {
	k, _, ctx, _ := setupDevshardEscrowTest(t)
	host := sdk.AccAddress(make([]byte, 20))
	host[0] = 0x42
	setParticipantForDevshardTest(t, k, ctx, host.String())

	large := types.DevshardSettlementHostStats{SlotId: 0, RequiredValidations: math.MaxUint32}
	require.NoError(t, k.UpdateDevshardHostEpochStats(ctx, 7, host, large, true))

	small := types.DevshardSettlementHostStats{SlotId: 1, RequiredValidations: 1}
	require.NoError(t, k.UpdateDevshardHostEpochStats(ctx, 7, host, small, true))

	stats, found := k.GetDevshardHostEpochStats(ctx, 7, host)
	require.True(t, found)
	require.Equal(t, uint32(math.MaxUint32), stats.RequiredValidations)
}
