package keeper_test

import (
	"bytes"
	"encoding/hex"
	"fmt"
	"math"
	"testing"

	"cosmossdk.io/collections"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	keepertest "github.com/productscience/inference/testutil/keeper"
	"github.com/productscience/inference/x/inference/calculations"
	"github.com/productscience/inference/x/inference/keeper"
	"github.com/productscience/inference/x/inference/types"
)

func setupDevshardEscrowTest(t testing.TB) (keeper.Keeper, types.MsgServer, sdk.Context, *keepertest.InferenceMocks) {
	k, ctx, mock := keepertest.InferenceKeeperReturningMocks(t)
	sdk.GetConfig().SetBech32PrefixForAccount("gonka", "gonka")
	return k, keeper.NewMsgServerImpl(k), ctx, &mock
}

const testDevshardModelID = "llama3"

func setupEpochGroupForDevshard(ctx sdk.Context, k keeper.Keeper, epochIndex uint64, modelID string, addrs []string) {
	_ = k.EffectiveEpochIndex.Set(ctx, epochIndex)

	epoch := types.Epoch{
		Index:               epochIndex,
		PocStartBlockHeight: int64(epochIndex * 100),
	}
	_ = k.Epochs.Set(ctx, epochIndex, epoch)

	weights := make([]*types.ValidationWeight, len(addrs))
	for i, addr := range addrs {
		weights[i] = &types.ValidationWeight{MemberAddress: addr, Weight: 100}
	}

	groupData := types.EpochGroupData{
		PocStartBlockHeight: epochIndex * 100,
		ModelId:             modelID,
		EpochIndex:          epochIndex,
		ValidationWeights:   weights,
		TotalWeight:         int64(len(weights) * 100),
	}
	_ = k.EpochGroupDataMap.Set(ctx, collections.Join(epochIndex, modelID), groupData)
}

func makeDevshardAddrs(start byte, count int) []string {
	addrs := make([]string, count)
	for i := 0; i < count; i++ {
		addr := sdk.AccAddress(make([]byte, 20))
		addr[0] = start + byte(i)
		addrs[i] = addr.String()
	}
	return addrs
}

func TestCreateDevshardEscrow_HappyPath(t *testing.T) {
	k, ms, ctx, mocks := setupDevshardEscrowTest(t)
	const anchorHeight int64 = 123
	anchorHash := bytes.Repeat([]byte{42}, 32)
	info := ctx.HeaderInfo()
	info.Height = anchorHeight
	info.Hash = anchorHash
	ctx = ctx.WithBlockHeight(anchorHeight).WithHeaderInfo(info).WithExecMode(sdk.ExecModeFinalize)

	rootAddrs := makeDevshardAddrs(1, 20)
	subgroupAddrs := rootAddrs[:3]
	setupEpochGroupForDevshard(ctx, k, 5, "", rootAddrs)
	setupEpochGroupForDevshard(ctx, k, 5, testDevshardModelID, subgroupAddrs)

	creator := sdk.AccAddress(make([]byte, 20))
	creator[0] = 0xFF
	amount := uint64(7_000_000_000) // 7 GNK

	mocks.BankKeeper.EXPECT().
		SendCoinsFromAccountToModule(gomock.Any(), creator, types.ModuleName, gomock.Any(), gomock.Any()).
		Return(nil)

	resp, err := ms.CreateDevshardEscrow(ctx, &types.MsgCreateDevshardEscrow{
		Creator: creator.String(),
		Amount:  amount,
		ModelId: testDevshardModelID,
	})
	require.NoError(t, err)
	require.NotNil(t, resp)
	require.Equal(t, uint64(1), resp.EscrowId)

	escrow, found := k.GetDevshardEscrow(ctx, 1)
	require.True(t, found)
	require.Equal(t, creator.String(), escrow.Creator)
	require.Equal(t, amount, escrow.Amount)
	require.Len(t, escrow.Slots, int(types.DefaultDevshardGroupSize))
	require.Equal(t, uint64(5), escrow.EpochIndex)
	require.Equal(t, testDevshardModelID, escrow.ModelId)
	require.False(t, escrow.Settled)
	require.Equal(t, types.DefaultDevshardCreateDevshardFee, escrow.CreateDevshardFee)
	require.Equal(t, types.DefaultDevshardFeePerNonce, escrow.FeePerNonce)
	require.Equal(t, types.DevshardInferenceSealGraceNoncesForCreate(
		types.DefaultDevshardEscrowParams(), uint32(len(escrow.Slots)),
	), escrow.InferenceSealGraceNonces)
	require.Equal(t, types.DevshardInferenceSealGraceSecondsForCreate(
		types.DefaultDevshardEscrowParams(),
	), escrow.InferenceSealGraceSeconds)
	require.Equal(t, types.DevshardAutoSealEveryNNoncesForCreate(
		types.DefaultDevshardEscrowParams(),
	), escrow.AutoSealEveryNNonces)
	require.Equal(t, types.DevshardValidationRateForCreate(
		types.DefaultDevshardEscrowParams(),
	), escrow.ValidationRate)
	require.Equal(t, types.DevshardRefusalTimeoutForCreate(
		types.DefaultDevshardEscrowParams(),
	), escrow.RefusalTimeout)
	require.Equal(t, types.DevshardExecutionTimeoutForCreate(
		types.DefaultDevshardEscrowParams(),
	), escrow.ExecutionTimeout)
	require.False(t, escrow.HeightsyncTimeoutClock)
	require.Equal(t, anchorHeight, escrow.MainnetAnchorHeight)
	require.Equal(t, anchorHash, escrow.MainnetAnchorHash)
	require.Equal(t, types.DevshardChatFrameJoinForCreate(
		types.DefaultDevshardEscrowParams(),
	), escrow.ChatFrameJoin)
	require.Equal(t, types.DevshardChatFrameSignEveryForCreate(
		types.DefaultDevshardEscrowParams(),
	), escrow.ChatFrameSignEvery)
	for _, slotAddr := range escrow.Slots {
		require.Contains(t, subgroupAddrs, slotAddr)
	}

	count := k.GetDevshardEscrowEpochCount(ctx, 5)
	require.Equal(t, uint64(1), count)
}

func TestCreateDevshardEscrow_AmountBelowMin(t *testing.T) {
	k, ms, ctx, _ := setupDevshardEscrowTest(t)

	setupEpochGroupForDevshard(ctx, k, 5, testDevshardModelID, makeDevshardAddrs(1, 5))

	creator := sdk.AccAddress(make([]byte, 20))
	creator[0] = 0xFF

	_, err := ms.CreateDevshardEscrow(ctx, &types.MsgCreateDevshardEscrow{
		Creator: creator.String(),
		Amount:  4_000_000_000,
		ModelId: testDevshardModelID,
	})
	require.Error(t, err)
	require.Contains(t, err.Error(), "out of range")
}

func TestCreateDevshardEscrow_AmountAboveMax(t *testing.T) {
	k, ms, ctx, _ := setupDevshardEscrowTest(t)

	setupEpochGroupForDevshard(ctx, k, 5, testDevshardModelID, makeDevshardAddrs(1, 5))

	creator := sdk.AccAddress(make([]byte, 20))
	creator[0] = 0xFF

	_, err := ms.CreateDevshardEscrow(ctx, &types.MsgCreateDevshardEscrow{
		Creator: creator.String(),
		Amount:  11_000_000_000,
		ModelId: testDevshardModelID,
	})
	require.Error(t, err)
	require.Contains(t, err.Error(), "out of range")
}

func TestCreateDevshardEscrow_EpochLimitReached(t *testing.T) {
	k, ms, ctx, _ := setupDevshardEscrowTest(t)

	setupEpochGroupForDevshard(ctx, k, 5, testDevshardModelID, makeDevshardAddrs(1, 5))
	_ = k.DevshardEscrowEpochCount.Set(ctx, 5, 100)

	creator := sdk.AccAddress(make([]byte, 20))
	creator[0] = 0xFF

	_, err := ms.CreateDevshardEscrow(ctx, &types.MsgCreateDevshardEscrow{
		Creator: creator.String(),
		Amount:  5_000_000_000,
		ModelId: testDevshardModelID,
	})
	require.Error(t, err)
	require.Contains(t, err.Error(), "max")
}

func TestCreateDevshardEscrow_InsufficientFunds(t *testing.T) {
	k, ms, ctx, mocks := setupDevshardEscrowTest(t)

	setupEpochGroupForDevshard(ctx, k, 5, testDevshardModelID, makeDevshardAddrs(1, 5))

	creator := sdk.AccAddress(make([]byte, 20))
	creator[0] = 0xFF

	mocks.BankKeeper.EXPECT().
		SendCoinsFromAccountToModule(gomock.Any(), creator, types.ModuleName, gomock.Any(), gomock.Any()).
		Return(types.ErrNegativeCoinBalance)

	_, err := ms.CreateDevshardEscrow(ctx, &types.MsgCreateDevshardEscrow{
		Creator: creator.String(),
		Amount:  5_000_000_000,
		ModelId: testDevshardModelID,
	})
	require.Error(t, err)
	require.Contains(t, err.Error(), "failed to lock funds")
}

func TestCreateDevshardEscrow_CounterOverflow(t *testing.T) {
	k, ms, ctx, _ := setupDevshardEscrowTest(t)

	setupEpochGroupForDevshard(ctx, k, 5, testDevshardModelID, makeDevshardAddrs(1, 5))

	// Set counter to max uint64
	err := k.DevshardEscrowCounter.Set(ctx, math.MaxUint64)
	require.NoError(t, err)

	creator := sdk.AccAddress(make([]byte, 20))
	creator[0] = 0xFF

	_, err = ms.CreateDevshardEscrow(ctx, &types.MsgCreateDevshardEscrow{
		Creator: creator.String(),
		Amount:  5_000_000_000,
		ModelId: testDevshardModelID,
	})
	require.Error(t, err)
	require.Contains(t, err.Error(), "overflow")
}

func TestCreateDevshardEscrow_AllowlistBlocks(t *testing.T) {
	k, ms, ctx, _ := setupDevshardEscrowTest(t)

	setupEpochGroupForDevshard(ctx, k, 5, testDevshardModelID, makeDevshardAddrs(1, 5))

	creator := sdk.AccAddress(make([]byte, 20))
	creator[0] = 0xFF

	// Set params with allowlist that does NOT include the creator.
	params, err := k.GetParams(ctx)
	require.NoError(t, err)
	params.DevshardEscrowParams = &types.DevshardEscrowParams{
		MinAmount:               types.DefaultDevshardEscrowMinAmount,
		MaxAmount:               types.DefaultDevshardEscrowMaxAmount,
		MaxEscrowsPerEpoch:      types.DefaultDevshardMaxEscrowsPerEpoch,
		GroupSize:               types.DefaultDevshardGroupSize,
		AllowedCreatorAddresses: []string{"gonka1someotheraddressxxxxxxxxxxxxxxxxxx"},
		TokenPrice:              types.DefaultDevshardTokenPrice,
		MaxNonce:                types.DefaultDevshardMaxNonce,
	}
	require.NoError(t, k.SetParams(ctx, params))

	_, err = ms.CreateDevshardEscrow(ctx, &types.MsgCreateDevshardEscrow{
		Creator: creator.String(),
		Amount:  7_000_000_000,
		ModelId: testDevshardModelID,
	})
	require.Error(t, err)
	require.Contains(t, err.Error(), "address is not allowed to create devshard escrows")
}

func TestCreateDevshardEscrow_ParamsOverrideDefaults(t *testing.T) {
	k, ms, ctx, mocks := setupDevshardEscrowTest(t)

	setupEpochGroupForDevshard(ctx, k, 5, testDevshardModelID, makeDevshardAddrs(1, 20))

	creator := sdk.AccAddress(make([]byte, 20))
	creator[0] = 0xFF

	// Set params with custom min=1000, max=2000, group_size=8.
	params, err := k.GetParams(ctx)
	require.NoError(t, err)
	params.DevshardEscrowParams = &types.DevshardEscrowParams{
		MinAmount:               1_000_000_000,
		MaxAmount:               2_000_000_000,
		MaxEscrowsPerEpoch:      types.DefaultDevshardMaxEscrowsPerEpoch,
		GroupSize:               8,
		AllowedCreatorAddresses: nil, // no restriction
		TokenPrice:              types.DefaultDevshardTokenPrice,
		MaxNonce:                types.DefaultDevshardMaxNonce,
		RefusalTimeout:          5,
		ExecutionTimeout:        17,
		HeightsyncTimeoutClock:  true,
		VoteThresholdFactor:     types.DefaultDevshardVoteThresholdFactor,
		ChatFrameJoin:           7,
		ChatFrameSignEvery:      11,
	}
	require.NoError(t, k.SetParams(ctx, params))

	mocks.BankKeeper.EXPECT().
		SendCoinsFromAccountToModule(gomock.Any(), creator, types.ModuleName, gomock.Any(), gomock.Any()).
		Return(nil)

	resp, err := ms.CreateDevshardEscrow(ctx, &types.MsgCreateDevshardEscrow{
		Creator: creator.String(),
		Amount:  1_500_000_000,
		ModelId: testDevshardModelID,
	})
	require.NoError(t, err)
	require.NotNil(t, resp)

	escrow, found := k.GetDevshardEscrow(ctx, resp.EscrowId)
	require.True(t, found)
	require.Len(t, escrow.Slots, 8)
	require.Equal(t, int64(5), escrow.RefusalTimeout)
	require.Equal(t, int64(17), escrow.ExecutionTimeout)
	require.True(t, escrow.HeightsyncTimeoutClock)
	require.Equal(t, uint32(7), escrow.ChatFrameJoin)
	require.Equal(t, uint32(11), escrow.ChatFrameSignEvery)
}

func TestCreateDevshardEscrow_ChatFrameZeroParamsUseCompiledDefaults(t *testing.T) {
	k, ms, ctx, mocks := setupDevshardEscrowTest(t)

	setupEpochGroupForDevshard(ctx, k, 5, testDevshardModelID, makeDevshardAddrs(1, 20))

	creator := sdk.AccAddress(make([]byte, 20))
	creator[0] = 0xFF

	params, err := k.GetParams(ctx)
	require.NoError(t, err)
	ep := types.DefaultDevshardEscrowParams()
	ep.ChatFrameJoin = 0
	ep.ChatFrameSignEvery = 0
	params.DevshardEscrowParams = ep
	require.NoError(t, k.SetParams(ctx, params))

	mocks.BankKeeper.EXPECT().
		SendCoinsFromAccountToModule(gomock.Any(), creator, types.ModuleName, gomock.Any(), gomock.Any()).
		Return(nil)

	resp, err := ms.CreateDevshardEscrow(ctx, &types.MsgCreateDevshardEscrow{
		Creator: creator.String(),
		Amount:  7_000_000_000,
		ModelId: testDevshardModelID,
	})
	require.NoError(t, err)

	escrow, found := k.GetDevshardEscrow(ctx, resp.EscrowId)
	require.True(t, found)
	require.Equal(t, uint32(5), escrow.ChatFrameJoin)
	require.Equal(t, uint32(61), escrow.ChatFrameSignEvery)
}

// Test flow:
//  1. Create escrows under default, omitted and custom fee parameters.
//  2. Verify each escrow stores the resolved effective fees.
//  3. Change governance fee parameters and verify the stored escrow fees remain frozen.
func TestCreateDevshardEscrow_SnapshotsEffectiveFees(t *testing.T) {
	for _, tc := range []struct {
		name                                        string
		createFee, feePerNonce, wantCreate, wantFee uint64
	}{
		{name: "defaults", createFee: 10_000, feePerNonce: 1_000, wantCreate: 10_000, wantFee: 1_000},
		{name: "both omitted", wantCreate: 10_000, wantFee: 1_000},
		{name: "create fee omitted", feePerNonce: 19, wantCreate: 10_000, wantFee: 19},
		{name: "start fee omitted", createFee: 12_345, wantCreate: 12_345, wantFee: 1_000},
		{name: "custom fees", createFee: 12_345, feePerNonce: 19, wantCreate: 12_345, wantFee: 19},
	} {
		t.Run(tc.name, func(t *testing.T) {
			k, ms, ctx, mocks := setupDevshardEscrowTest(t)
			setupEpochGroupForDevshard(ctx, k, 5, testDevshardModelID, makeDevshardAddrs(1, 20))
			params, err := k.GetParams(ctx)
			require.NoError(t, err)
			params.DevshardEscrowParams.CreateDevshardFee = tc.createFee
			params.DevshardEscrowParams.FeePerNonce = tc.feePerNonce
			require.NoError(t, params.DevshardEscrowParams.Validate())
			require.NoError(t, k.SetParams(ctx, params))

			creator := sdk.AccAddress(make([]byte, 20))
			creator[0] = 0xFF
			mocks.BankKeeper.EXPECT().
				SendCoinsFromAccountToModule(gomock.Any(), creator, types.ModuleName, gomock.Any(), gomock.Any()).
				Return(nil)
			resp, err := ms.CreateDevshardEscrow(ctx, &types.MsgCreateDevshardEscrow{
				Creator: creator.String(), Amount: 7_000_000_000, ModelId: testDevshardModelID,
			})
			require.NoError(t, err)
			escrow, found := k.GetDevshardEscrow(ctx, resp.EscrowId)
			require.True(t, found)
			require.Equal(t, tc.wantCreate, escrow.CreateDevshardFee)
			require.Equal(t, tc.wantFee, escrow.FeePerNonce)

			params.DevshardEscrowParams.CreateDevshardFee = 99_999
			params.DevshardEscrowParams.FeePerNonce = 3
			require.NoError(t, k.SetParams(ctx, params))
			frozen, found := k.GetDevshardEscrow(ctx, resp.EscrowId)
			require.True(t, found)
			require.Equal(t, escrow.CreateDevshardFee, frozen.CreateDevshardFee)
			require.Equal(t, escrow.FeePerNonce, frozen.FeePerNonce)
		})
	}
}

func TestCreateDevshardEscrow_RejectsAmountBelowCreateFee(t *testing.T) {
	k, ms, ctx, _ := setupDevshardEscrowTest(t)
	setupEpochGroupForDevshard(ctx, k, 5, testDevshardModelID, makeDevshardAddrs(1, 20))
	params, err := k.GetParams(ctx)
	require.NoError(t, err)
	params.DevshardEscrowParams.MinAmount = 1
	require.NoError(t, params.DevshardEscrowParams.Validate())
	require.NoError(t, k.SetParams(ctx, params))

	creator := sdk.AccAddress(make([]byte, 20))
	creator[0] = 0xFF
	_, err = ms.CreateDevshardEscrow(ctx, &types.MsgCreateDevshardEscrow{
		Creator: creator.String(), Amount: 1, ModelId: testDevshardModelID,
	})
	require.ErrorContains(t, err, "below create fee")
}

func TestCreateDevshardEscrow_ModelIDRequired(t *testing.T) {
	k, ms, ctx, _ := setupDevshardEscrowTest(t)

	setupEpochGroupForDevshard(ctx, k, 5, testDevshardModelID, makeDevshardAddrs(1, 5))

	creator := sdk.AccAddress(make([]byte, 20))
	creator[0] = 0xFF

	_, err := ms.CreateDevshardEscrow(ctx, &types.MsgCreateDevshardEscrow{
		Creator: creator.String(),
		Amount:  7_000_000_000,
	})
	require.Error(t, err)
	require.Contains(t, err.Error(), "model_id is required")
}

func TestCreateDevshardEscrow_ModelGroupMustExist(t *testing.T) {
	k, ms, ctx, _ := setupDevshardEscrowTest(t)

	setupEpochGroupForDevshard(ctx, k, 5, "", makeDevshardAddrs(1, 20))

	creator := sdk.AccAddress(make([]byte, 20))
	creator[0] = 0xFF

	_, err := ms.CreateDevshardEscrow(ctx, &types.MsgCreateDevshardEscrow{
		Creator: creator.String(),
		Amount:  7_000_000_000,
		ModelId: testDevshardModelID,
	})
	require.Error(t, err)
	require.Contains(t, err.Error(), "failed to get epoch group for model")
}

// Keep the escrow ID and weights fixed across branches to isolate the entropy source.
func TestCreateDevshardEscrow_CurrentBlockHashDeterminesSlots(t *testing.T) {
	k, ms, ctx, mocks := setupDevshardEscrowTest(t)
	addrs := makeDevshardAddrs(1, 20)
	setupEpochGroupForDevshard(ctx, k, 5, testDevshardModelID, addrs)
	creator := sdk.AccAddress(bytes.Repeat([]byte{0xff}, 20))
	weights := make(map[string]int64, len(addrs))
	for _, addr := range addrs {
		weights[addr] = 100
	}
	sorted, total := calculations.PrepareSortedEntries(weights)
	draw := func(blockHash, appHash byte) []string {
		t.Helper()
		branch, _ := ctx.CacheContext()
		info := branch.HeaderInfo()
		info.Hash = bytes.Repeat([]byte{blockHash}, 32)
		info.AppHash = bytes.Repeat([]byte{appHash}, 32)
		branch = branch.WithHeaderInfo(info).WithExecMode(sdk.ExecModeFinalize).WithEventManager(sdk.NewEventManager())
		mocks.BankKeeper.EXPECT().SendCoinsFromAccountToModule(gomock.Any(), creator, types.ModuleName, gomock.Any(), gomock.Any()).Return(nil)
		resp, err := ms.CreateDevshardEscrow(branch, &types.MsgCreateDevshardEscrow{Creator: creator.String(), Amount: 7_000_000_000, ModelId: testDevshardModelID})
		require.NoError(t, err)
		require.Equal(t, uint64(1), resp.EscrowId)
		query, err := k.DevshardEscrow(branch, &types.QueryGetDevshardEscrowRequest{Id: resp.EscrowId})
		require.NoError(t, err)
		require.True(t, query.Found, "escrow must be queryable in the create transaction")
		require.NotNil(t, query.Escrow)
		require.Equal(t, hex.EncodeToString(info.Hash), query.Escrow.AppHash)
		require.Equal(t, calculations.GetSlotsFromSorted(hex.EncodeToString(info.Hash), fmt.Sprintf("devshard_escrow:%d", resp.EscrowId), testDevshardModelID, sorted, total, int(types.DefaultDevshardGroupSize)), query.Escrow.Slots)
		var created bool
		for _, event := range branch.EventManager().Events() {
			if event.Type == "devshard_escrow_created" {
				created = true
			}
		}
		require.True(t, created, "create event must remain in the transaction result")
		return query.Escrow.Slots
	}
	first := draw(0x11, 0x22)
	require.Equal(t, first, draw(0x11, 0x33), "previous app hash must not affect the draw")
	require.NotEqual(t, first, draw(0x44, 0x22), "a different current block must change this committee")
}

func TestCreateDevshardEscrow_FinalizeRequiresBlockHash(t *testing.T) {
	k, ms, ctx, _ := setupDevshardEscrowTest(t)
	setupEpochGroupForDevshard(ctx, k, 5, testDevshardModelID, makeDevshardAddrs(1, 20))
	info := ctx.HeaderInfo()
	info.Hash = nil
	info.AppHash = bytes.Repeat([]byte{0x22}, 32)
	ctx = ctx.WithHeaderInfo(info).WithExecMode(sdk.ExecModeFinalize)
	_, err := ms.CreateDevshardEscrow(ctx, &types.MsgCreateDevshardEscrow{Creator: sdk.AccAddress(bytes.Repeat([]byte{0xff}, 20)).String(), Amount: 7_000_000_000, ModelId: testDevshardModelID})
	require.ErrorContains(t, err, "block hash unavailable for devshard slot draw")
	require.Zero(t, k.GetDevshardEscrowEpochCount(ctx, 5))
	_, found := k.GetDevshardEscrow(ctx, 1)
	require.False(t, found)
	// No bank expectation: failure must happen before funds are locked.
}

func TestCreateDevshardEscrow_EmptyBlockHashOutsideFinalize(t *testing.T) {
	for _, mode := range []sdk.ExecMode{sdk.ExecModeCheck, sdk.ExecModeReCheck, sdk.ExecModeSimulate} {
		t.Run(fmt.Sprint(mode), func(t *testing.T) {
			k, ms, ctx, mocks := setupDevshardEscrowTest(t)
			setupEpochGroupForDevshard(ctx, k, 5, testDevshardModelID, makeDevshardAddrs(1, 20))
			info := ctx.HeaderInfo()
			info.Hash = nil
			ctx = ctx.WithHeaderInfo(info).WithExecMode(mode)
			creator := sdk.AccAddress(bytes.Repeat([]byte{0xff}, 20))
			mocks.BankKeeper.EXPECT().SendCoinsFromAccountToModule(gomock.Any(), creator, types.ModuleName, gomock.Any(), gomock.Any()).Return(nil)
			_, err := ms.CreateDevshardEscrow(ctx, &types.MsgCreateDevshardEscrow{Creator: creator.String(), Amount: 7_000_000_000, ModelId: testDevshardModelID})
			require.NoError(t, err)
		})
	}
}
