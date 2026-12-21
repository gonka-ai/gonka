package keeper_test

import (
	"context"
	"testing"

	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/productscience/inference/testutil"
	"github.com/productscience/inference/x/inference/keeper"
	"github.com/productscience/inference/x/inference/types"
	"github.com/stretchr/testify/require"
)

func grantTestGuardian(t *testing.T, k interface {
	GetParams(ctx context.Context) (types.Params, error)
	SetParams(ctx context.Context, p types.Params) error
}, ctx context.Context, account string) {
	t.Helper()
	sdk.GetConfig().SetBech32PrefixForValidator("gonkavaloper", "gonkavaloperpub")
	acc := sdk.MustAccAddressFromBech32(account)
	params, err := k.GetParams(ctx)
	require.NoError(t, err)
	if params.GenesisGuardianParams == nil {
		params.GenesisGuardianParams = &types.GenesisGuardianParams{}
	}
	params.GenesisGuardianParams.GuardianAddresses = []string{sdk.ValAddress(acc).String()}
	require.NoError(t, k.SetParams(ctx, params))
}

func TestSetApplySampledPassCount(t *testing.T) {
	k, ms, ctx := setupMsgServer(t)
	wctx := sdk.UnwrapSDKContext(ctx)
	grantTestGuardian(t, k, wctx, testutil.Validator)

	stored, err := k.GetParams(ctx)
	require.NoError(t, err)
	require.False(t, stored.DevshardEscrowParams.ApplySampledPassCount)
	clockBefore := stored.DevshardEscrowParams.HeightsyncTimeoutClock

	_, err = ms.SetApplySampledPassCount(wctx, &types.MsgSetApplySampledPassCount{
		Authority: testutil.Creator,
		Enabled:   true,
	})
	require.ErrorIs(t, err, types.ErrInvalidSigner)

	_, err = ms.SetApplySampledPassCount(wctx, &types.MsgSetApplySampledPassCount{
		Authority: testutil.Validator,
		Enabled:   true,
	})
	require.NoError(t, err)
	got, err := k.GetParams(ctx)
	require.NoError(t, err)
	require.True(t, got.DevshardEscrowParams.ApplySampledPassCount)
	require.Equal(t, clockBefore, got.DevshardEscrowParams.HeightsyncTimeoutClock)
	events := eventsOfType(wctx, keeper.EventTypeApplySampledPassCountSet)
	require.Len(t, events, 1)
	require.Equal(t, testutil.Validator, attr(events[0], keeper.AttributeKeyDevshardSwitchAuthority))
	require.Equal(t, "true", attr(events[0], keeper.AttributeKeyDevshardSwitchEnabled))

	_, err = ms.SetApplySampledPassCount(wctx, &types.MsgSetApplySampledPassCount{
		Authority: testutil.Validator,
		Enabled:   false,
	})
	require.NoError(t, err)
	got, err = k.GetParams(ctx)
	require.NoError(t, err)
	require.False(t, got.DevshardEscrowParams.ApplySampledPassCount)
}

func TestSetHeightsyncTimeoutClock(t *testing.T) {
	k, ms, ctx := setupMsgServer(t)
	wctx := sdk.UnwrapSDKContext(ctx)
	grantTestGuardian(t, k, wctx, testutil.Validator)

	stored, err := k.GetParams(ctx)
	require.NoError(t, err)
	require.False(t, stored.DevshardEscrowParams.HeightsyncTimeoutClock)
	sampledBefore := stored.DevshardEscrowParams.ApplySampledPassCount

	_, err = ms.SetHeightsyncTimeoutClock(wctx, &types.MsgSetHeightsyncTimeoutClock{
		Authority: testutil.Creator,
		Enabled:   true,
	})
	require.ErrorIs(t, err, types.ErrInvalidSigner)

	_, err = ms.SetHeightsyncTimeoutClock(wctx, &types.MsgSetHeightsyncTimeoutClock{
		Authority: k.GetAuthority(),
		Enabled:   true,
	})
	require.ErrorIs(t, err, types.ErrInvalidSigner)

	_, err = ms.SetHeightsyncTimeoutClock(wctx, &types.MsgSetHeightsyncTimeoutClock{
		Authority: testutil.Validator,
		Enabled:   true,
	})
	require.NoError(t, err)
	got, err := k.GetParams(ctx)
	require.NoError(t, err)
	require.True(t, got.DevshardEscrowParams.HeightsyncTimeoutClock)
	require.Equal(t, sampledBefore, got.DevshardEscrowParams.ApplySampledPassCount)
	events := eventsOfType(wctx, keeper.EventTypeHeightsyncTimeoutClockSet)
	require.Len(t, events, 1)
	require.Equal(t, testutil.Validator, attr(events[0], keeper.AttributeKeyDevshardSwitchAuthority))
	require.Equal(t, "true", attr(events[0], keeper.AttributeKeyDevshardSwitchEnabled))

	_, err = ms.SetHeightsyncTimeoutClock(wctx, &types.MsgSetHeightsyncTimeoutClock{
		Authority: testutil.Validator,
		Enabled:   false,
	})
	require.NoError(t, err)
	got, err = k.GetParams(ctx)
	require.NoError(t, err)
	require.False(t, got.DevshardEscrowParams.HeightsyncTimeoutClock)
}
