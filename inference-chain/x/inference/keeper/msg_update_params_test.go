package keeper_test

import (
	"testing"

	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/productscience/inference/testutil"
	"github.com/stretchr/testify/require"

	"github.com/productscience/inference/x/inference/types"
)

func TestMsgUpdateParams(t *testing.T) {
	k, ms, ctx := setupMsgServer(t)
	params := types.DefaultParams()
	require.NoError(t, k.SetParams(ctx, params))
	wctx := sdk.UnwrapSDKContext(ctx)

	// default params
	testCases := []struct {
		name      string
		input     *types.MsgUpdateParams
		expErr    bool
		expErrMsg string
	}{
		{
			name: "invalid authority",
			input: &types.MsgUpdateParams{
				Authority: testutil.Creator,
				Params:    params,
			},
			expErr:    true,
			expErrMsg: "expected gov account as only signer for proposal message",
		},
		{
			name: "invalid params - empty params",
			input: &types.MsgUpdateParams{
				Authority: k.GetAuthority(),
				Params:    types.Params{},
			},
			expErr:    true,
			expErrMsg: "cannot be nil",
		},
		{
			name: "all good",
			input: &types.MsgUpdateParams{
				Authority: k.GetAuthority(),
				Params:    params,
			},
			expErr: false,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := ms.UpdateParams(wctx, tc.input)

			if tc.expErr {
				require.Error(t, err)
				require.Contains(t, err.Error(), tc.expErrMsg)
			} else {
				require.NoError(t, err)
			}
		})
	}
}

// A params update replaces the whole fee tree. One that drops the WASM or IBC
// group passes Params.Validate and would switch those transactions off.
func TestMsgUpdateParamsRequiresWasmAndIbcGroups(t *testing.T) {
	k, ms, ctx := setupMsgServer(t)
	original := types.DefaultParams()
	require.NoError(t, k.SetParams(ctx, original))

	without := func(name string) types.Params {
		params := types.DefaultParams()
		kept := make([]*types.FeeGroup, 0, len(params.FeeParams.Groups))
		for _, group := range params.FeeParams.Groups {
			if group.Name != name {
				kept = append(kept, group)
			}
		}
		params.FeeParams.Groups = kept
		return params
	}
	noTree := types.DefaultParams()
	noTree.FeeParams = nil

	for _, tc := range []struct {
		name   string
		params types.Params
		want   string
	}{
		{name: "no wasm group", params: without(types.FeeGroupWasm), want: `fee_params.groups["wasm"] is required`},
		{name: "no ibc group", params: without(types.FeeGroupIBC), want: `fee_params.groups["ibc"] is required`},
		{name: "no fee tree", params: noTree, want: `fee_params.groups["wasm"] is required`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.NoError(t, tc.params.Validate(), "the tree alone is valid: old handlers and old exports still read it")
			msg := &types.MsgUpdateParams{Authority: k.GetAuthority(), Params: tc.params}
			require.ErrorContains(t, msg.ValidateBasic(), tc.want)
			_, err := ms.UpdateParams(ctx, msg)
			require.ErrorContains(t, err, tc.want)
			stored, err := k.GetParams(ctx)
			require.NoError(t, err)
			require.Equal(t, original, stored, "rejected update must not change live params")
		})
	}

	// Turning the price off keeps the group, so it is accepted.
	free := types.DefaultParams()
	free.FeeParams.EnabledFeeGroups = []string{types.FeeGroupEpoch, types.FeeGroupCosmos}
	msg := &types.MsgUpdateParams{Authority: k.GetAuthority(), Params: free}
	require.NoError(t, msg.ValidateBasic())
	_, err := ms.UpdateParams(ctx, msg)
	require.NoError(t, err)
}

func TestMsgUpdateParamsRequiresUsablePocRecipe(t *testing.T) {
	k, ms, ctx := setupMsgServer(t)
	original := types.DefaultParams()
	require.NoError(t, k.SetParams(ctx, original))

	legacy := types.DefaultParams()
	model := legacy.PocParams.Models[0]
	prefill, _ := model.SchemeParams(types.PocScheme_POC_SCHEME_PREFILL)
	model.SeqLen = prefill.SeqLen
	model.StatTest = prefill.StatTest
	model.DynamicCoefficient = prefill.DynamicCoefficient
	model.Schemes = nil
	require.NoError(t, legacy.Validate(), "legacy migration format remains readable")
	_, err := ms.UpdateParams(ctx, &types.MsgUpdateParams{Authority: k.GetAuthority(), Params: legacy})
	require.ErrorContains(t, err, "DECODE scheme block")
	stored, err := k.GetParams(ctx)
	require.NoError(t, err)
	require.Equal(t, original, stored, "rejected update must not change live params")

	require.NoError(t, k.SetEpoch(ctx, &types.Epoch{Index: 1, PocStartBlockHeight: 100}))
	require.NoError(t, k.EffectiveEpochIndex.Set(ctx, 1))
	for _, scheme := range []types.PocScheme{types.PocScheme_POC_SCHEME_PREFILL, types.PocScheme_POC_SCHEME_DECODE} {
		params := types.DefaultParams()
		params.PocParams.PocScheme = scheme
		_, err := ms.UpdateParams(ctx, &types.MsgUpdateParams{Authority: k.GetAuthority(), Params: params})
		require.NoError(t, err)
		_, err = k.FreezePocStageRecipe(ctx, 100+int64(scheme))
		require.NoError(t, err, "accepted params must support the next regular PoC")
	}
}

func TestMsgUpdateParams_RejectsSwitchChange(t *testing.T) {
	k, ms, ctx := setupMsgServer(t)
	wctx := sdk.UnwrapSDKContext(ctx)

	stored := types.DefaultParams()
	require.NoError(t, k.SetParams(ctx, stored))
	require.False(t, stored.DevshardEscrowParams.ApplySampledPassCount)

	next := types.DefaultParams()
	next.DevshardEscrowParams.ApplySampledPassCount = true
	_, err := ms.UpdateParams(wctx, &types.MsgUpdateParams{
		Authority: k.GetAuthority(),
		Params:    next,
	})
	require.Error(t, err)
	require.Contains(t, err.Error(), "apply_sampled_pass_count / heightsync_timeout_clock are set by MsgSetApplySampledPassCount / MsgSetHeightsyncTimeoutClock")

	got, err := k.GetParams(ctx)
	require.NoError(t, err)
	require.False(t, got.DevshardEscrowParams.ApplySampledPassCount)
}

func TestMsgUpdateParams_KeepsDevshardSwitchParams(t *testing.T) {
	k, ms, ctx := setupMsgServer(t)
	wctx := sdk.UnwrapSDKContext(ctx)

	stored := types.DefaultParams()
	stored.DevshardEscrowParams.DevshardRequestsEnabled = true
	stored.DevshardEscrowParams.ApplySampledPassCount = true
	stored.DevshardEscrowParams.HeightsyncTimeoutClock = true
	require.NoError(t, k.SetParams(ctx, stored))

	// A full replace that copies the stored dedicated switches may succeed.
	// A differing switch value is rejected. devshard_requests_enabled is still replaced.
	next := types.DefaultParams()
	next.DevshardEscrowParams.DevshardRequestsEnabled = false
	next.DevshardEscrowParams.ApplySampledPassCount = true
	next.DevshardEscrowParams.HeightsyncTimeoutClock = true
	_, err := ms.UpdateParams(wctx, &types.MsgUpdateParams{
		Authority: k.GetAuthority(),
		Params:    next,
	})
	require.NoError(t, err)

	got, err := k.GetParams(ctx)
	require.NoError(t, err)
	require.False(t, got.DevshardEscrowParams.DevshardRequestsEnabled)
	require.True(t, got.DevshardEscrowParams.ApplySampledPassCount)
	require.True(t, got.DevshardEscrowParams.HeightsyncTimeoutClock)
}

func TestMsgUpdateParams_RejectsOmittedDevshardEscrowParams(t *testing.T) {
	k, ms, ctx := setupMsgServer(t)
	wctx := sdk.UnwrapSDKContext(ctx)

	stored := types.DefaultParams()
	stored.DevshardEscrowParams.ApplySampledPassCount = true
	require.NoError(t, k.SetParams(ctx, stored))

	next := types.DefaultParams()
	next.DevshardEscrowParams = nil
	_, err := ms.UpdateParams(wctx, &types.MsgUpdateParams{
		Authority: k.GetAuthority(),
		Params:    next,
	})
	require.Error(t, err)
	require.Contains(t, err.Error(), "devshard escrow params are required")

	got, err := k.GetParams(ctx)
	require.NoError(t, err)
	require.NotNil(t, got.DevshardEscrowParams)
	require.True(t, got.DevshardEscrowParams.ApplySampledPassCount)
}

func TestModelLimitsRequireEstablishedHostsDuringPoC(t *testing.T) {
	k, ms, ctx := setupMsgServer(t)
	p := types.DefaultParams()
	p.PocParams.Models[0].ModelId = "base"
	p.DelegationParams.InitialModelId = "base"
	p.DelegationParams.VMin = 3
	p.DelegationParams.WThreshold = types.DecimalFromFloat(.5)
	require.NoError(t, k.SetParams(ctx, p))
	update := func() error {
		_, err := ms.UpdateParams(ctx, &types.MsgUpdateParams{Authority: k.GetAuthority(), Params: p})
		return err
	}
	require.NoError(t, update())
	require.NoError(t, k.SetEffectiveEpochIndex(ctx, 1))
	require.NoError(t, k.SetEpoch(ctx, &types.Epoch{Index: 2, PocStartBlockHeight: 100}))
	recipe := types.PocStageRecipe{StageHeight: 100, Models: []*types.PoCModelConfig{{ModelId: "base"}, {ModelId: "light", MaxWeightShareBps: 1500}}}
	require.NoError(t, k.LatestPocStageRecipe.Set(ctx, recipe))
	p.DelegationParams.VMin = 1000
	require.ErrorContains(t, update(), "eligibility thresholds")
	p.DelegationParams.VMin = 2
	require.ErrorContains(t, update(), "eligibility thresholds")
	p.DelegationParams.VMin = 3
	originalThreshold := p.DelegationParams.WThreshold
	p.DelegationParams.WThreshold = &types.Decimal{Value: 50, Exponent: -2}
	require.NoError(t, update())
	p.DelegationParams.WThreshold = types.DecimalFromFloat(.91)
	require.ErrorContains(t, update(), "eligibility thresholds")
	p.DelegationParams.WThreshold = types.DecimalFromFloat(.25)
	require.ErrorContains(t, update(), "eligibility thresholds")
	p.DelegationParams.WThreshold = originalThreshold
	orig := p.PocParams.Models[0].ModelId
	oldInitial := p.DelegationParams.InitialModelId
	p.PocParams.Models[0].ModelId = "light"
	p.DelegationParams.InitialModelId = "light"
	require.ErrorContains(t, update(), "initial model must remain uncapped")
	p.DelegationParams.InitialModelId = ""
	require.ErrorContains(t, update(), "initial model")
	p.PocParams.Models[0].ModelId = "other"
	p.DelegationParams.InitialModelId = "other"
	require.ErrorContains(t, update(), "cannot change initial model")
	p.PocParams.Models[0].ModelId = orig
	p.DelegationParams.InitialModelId = oldInitial
	require.NoError(t, update())
	p.DelegationParams.VMin = 0
	require.ErrorContains(t, update(), "positive v_min")
	got, err := k.GetParams(ctx)
	require.NoError(t, err)
	require.EqualValues(t, 3, got.DelegationParams.VMin)
	require.NoError(t, k.SetEffectiveEpochIndex(ctx, 2))
	p.DelegationParams.VMin = 4
	p.DelegationParams.WThreshold = types.DecimalFromFloat(.75)
	require.NoError(t, update())
	p.DelegationParams.VMin = 2
	p.DelegationParams.WThreshold = types.DecimalFromFloat(.25)
	require.NoError(t, update())
}
