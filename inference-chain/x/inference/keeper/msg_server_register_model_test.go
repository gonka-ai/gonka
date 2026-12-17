package keeper_test

import (
	"testing"

	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/productscience/inference/testutil"
	keepertest "github.com/productscience/inference/testutil/keeper"
	"github.com/productscience/inference/x/inference/keeper"
	"github.com/productscience/inference/x/inference/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestMsgServer_RegisterModel_Permissions(t *testing.T) {
	k, ms, ctx := setupMsgServer(t)
	wctx := sdk.UnwrapSDKContext(ctx)

	// Non-authority should fail
	msg := &types.MsgRegisterModel{Authority: testutil.Creator}
	err := keeper.CheckPermission(ms, wctx, msg, keeper.GovernancePermission)
	require.Error(t, err)

	// Authority should pass
	ok := &types.MsgRegisterModel{Authority: k.GetAuthority()}
	err = keeper.CheckPermission(ms, wctx, ok, keeper.GovernancePermission)
	require.NoError(t, err)
}

func TestMsgServer_RegisterModel_StoresTapeThresholds(t *testing.T) {
	k, ms, ctx := setupMsgServer(t)
	flipRate, endGapLimit := &types.Decimal{Value: 5, Exponent: -2}, &types.Decimal{Value: 12, Exponent: 0}

	_, err := ms.RegisterModel(ctx, &types.MsgRegisterModel{
		Authority: k.GetAuthority(), Id: "model", TapeFlipRate: flipRate, TapeEndGapLimit: endGapLimit,
	})
	require.NoError(t, err)

	model, found := k.GetGovernanceModel(ctx, "model")
	require.True(t, found)
	require.Equal(t, flipRate, model.TapeFlipRate)
	require.Equal(t, endGapLimit, model.TapeEndGapLimit)
}

func TestMsgServer_RegisterModel_StoresUsageAllowance(t *testing.T) {
	k, ctx, mocks := keepertest.InferenceKeeperReturningMocks(t)
	ms := keeper.NewMsgServerImpl(k)
	const modelID = "model"
	const epochIndex = uint64(1)
	allowance := &types.UsageAllowance{
		ServiceTokens:  8,
		ToolCallHeader: 3,
		ArgumentHeader: 2,
		PromptTemplate: 64,
		InputSpread:    38,
		ThinkingKwarg:  "thinking",
	}

	msg := &types.MsgRegisterModel{
		Authority:      k.GetAuthority(),
		ProposedBy:     testutil.Bech32Addr(1),
		Id:             modelID,
		UsageAllowance: allowance,
	}
	_, err := ms.RegisterModel(ctx, msg)
	require.NoError(t, err)
	model, found := k.GetGovernanceModel(ctx, modelID)
	require.True(t, found)
	assert.Equal(t, allowance, model.UsageAllowance)

	mocks.ExpectCreateGroupWithPolicyCall(ctx, 1)
	parent, err := k.CreateEpochGroup(ctx, 100, epochIndex)
	require.NoError(t, err)
	require.NoError(t, parent.CreateGroup(ctx))
	mocks.ExpectCreateGroupWithPolicyCall(ctx, 2)
	_, err = parent.CreateSubGroup(ctx, model)
	require.NoError(t, err)

	snapshot, err := k.GetEpochModelForEpoch(ctx, epochIndex, modelID)
	require.NoError(t, err)
	assert.Equal(t, allowance, snapshot.UsageAllowance)

	msg.UsageAllowance = nil
	_, err = ms.RegisterModel(ctx, msg)
	require.NoError(t, err)
	model, found = k.GetGovernanceModel(ctx, modelID)
	require.True(t, found)
	require.Nil(t, model.UsageAllowance)
	snapshot, err = k.GetEpochModelForEpoch(ctx, epochIndex, modelID)
	require.NoError(t, err)
	require.Equal(t, allowance, snapshot.UsageAllowance)
}
