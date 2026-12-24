package keeper_test

import (
	"bytes"
	"encoding/base64"
	"testing"

	storetypes "github.com/cosmos/cosmos-sdk/store/v2/types"
	sdk "github.com/cosmos/cosmos-sdk/types"
	authtypes "github.com/cosmos/cosmos-sdk/x/auth/types"
	"github.com/stretchr/testify/require"

	keepertest "github.com/productscience/inference/testutil/keeper"
	"github.com/productscience/inference/testutil/storetrace"
	"github.com/productscience/inference/x/restrictions/types"
)

// Once unregistered, the per-block check no longer reads params.
func TestCheckAndUnregisterRestrictionSkipsParamsAfterUnregister(t *testing.T) {
	k, ctx := keepertest.RestrictionsKeeper(t)
	params := types.DefaultParams()
	params.RestrictionEndBlock = 1000
	require.NoError(t, k.SetParams(ctx, params))
	ctx = ctx.WithBlockHeight(2000)
	require.NoError(t, k.CheckAndUnregisterRestriction(ctx))

	var trace bytes.Buffer
	ctx = storetrace.Start(ctx, &trace)
	require.NoError(t, k.CheckAndUnregisterRestriction(ctx))
	ctx = storetrace.Stop(ctx)

	enc := base64.StdEncoding.EncodeToString(types.ParamsKey)
	require.NotContains(t, trace.String(), `"key":"`+enc+`"`)
	require.False(t, k.IsRestrictionActive(ctx))
}

// A fee payment to the fee collector is allowed without reading params.
func TestSendRestrictionFeePaymentSkipsParams(t *testing.T) {
	k, ctx := keepertest.RestrictionsKeeper(t)
	params := types.DefaultParams()
	params.RestrictionEndBlock = 1000
	require.NoError(t, k.SetParams(ctx, params))

	feeCollector := authtypes.NewModuleAddress(authtypes.FeeCollectorName)
	from := sdk.AccAddress(bytes.Repeat([]byte{1}, 20))
	coins := sdk.NewCoins(sdk.NewInt64Coin("ngonka", 1))
	for _, height := range []int64{500, 2000} {
		hctx := ctx.WithBlockHeight(height).WithGasMeter(storetypes.NewInfiniteGasMeter())
		var trace bytes.Buffer
		hctx = storetrace.Start(hctx, &trace)
		to, err := k.SendRestrictionFn(hctx, from, feeCollector, coins)
		hctx = storetrace.Stop(hctx)
		require.NoError(t, err)
		require.Equal(t, feeCollector, to)
		enc := base64.StdEncoding.EncodeToString(types.ParamsKey)
		require.NotContains(t, trace.String(), `"key":"`+enc+`"`)
		require.Zero(t, hctx.GasMeter().GasConsumed())
	}
}
