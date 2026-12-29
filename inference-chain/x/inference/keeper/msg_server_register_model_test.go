package keeper_test

import (
	"testing"

	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/productscience/inference/testutil"
	"github.com/productscience/inference/x/inference/keeper"
	"github.com/productscience/inference/x/inference/types"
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

func TestMsgServer_RegisterModel_KeepsOmittedTapeThresholds(t *testing.T) {
	k, ms, ctx := setupMsgServer(t)
	flipRate, endGapLimit := &types.Decimal{Value: 8, Exponent: -2}, &types.Decimal{Value: 10, Exponent: 0}

	_, err := ms.RegisterModel(ctx, &types.MsgRegisterModel{
		Authority: k.GetAuthority(), Id: "m", TapeFlipRate: flipRate, TapeEndGapLimit: endGapLimit,
	})
	require.NoError(t, err)

	threshold := &types.Decimal{Value: 9, Exponent: -1}
	_, err = ms.RegisterModel(ctx, &types.MsgRegisterModel{
		Authority: k.GetAuthority(), Id: "m", ValidationThreshold: threshold,
	})
	require.NoError(t, err)

	model, found := k.GetGovernanceModel(ctx, "m")
	require.True(t, found)
	require.Equal(t, flipRate, model.TapeFlipRate)
	require.Equal(t, endGapLimit, model.TapeEndGapLimit)
	require.Equal(t, threshold, model.ValidationThreshold)
}

func TestMsgServer_RegisterModel_KeepsOneOmittedTapeThreshold(t *testing.T) {
	k, ms, ctx := setupMsgServer(t)
	flipRate, endGapLimit := &types.Decimal{Value: 8, Exponent: -2}, &types.Decimal{Value: 10, Exponent: 0}

	_, err := ms.RegisterModel(ctx, &types.MsgRegisterModel{
		Authority: k.GetAuthority(), Id: "m", TapeFlipRate: flipRate, TapeEndGapLimit: endGapLimit,
	})
	require.NoError(t, err)

	_, err = ms.RegisterModel(ctx, &types.MsgRegisterModel{
		Authority: k.GetAuthority(), Id: "m", TapeFlipRate: flipRate,
	})
	require.NoError(t, err)

	model, found := k.GetGovernanceModel(ctx, "m")
	require.True(t, found)
	require.Equal(t, flipRate, model.TapeFlipRate)
	require.Equal(t, endGapLimit, model.TapeEndGapLimit)
}

func TestMsgServer_RegisterModel_NewModelOmittedTapeThresholdsStayNil(t *testing.T) {
	k, ms, ctx := setupMsgServer(t)

	_, err := ms.RegisterModel(ctx, &types.MsgRegisterModel{
		Authority: k.GetAuthority(), Id: "fresh",
	})
	require.NoError(t, err)

	model, found := k.GetGovernanceModel(ctx, "fresh")
	require.True(t, found)
	require.Nil(t, model.TapeFlipRate)
	require.Nil(t, model.TapeEndGapLimit)
}
