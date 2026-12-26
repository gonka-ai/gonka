package keeper_test

import (
	"testing"

	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/productscience/inference/testutil"
	"github.com/productscience/inference/x/inference/keeper"
	"github.com/productscience/inference/x/inference/types"
	"github.com/stretchr/testify/require"
)

// Test flow:
// 1. Store an epoch whose confirmed hosts all run the limited model.
// 2. Keep the uncapped initial model registered, with no confirmed host.
// 3. Submit UpdateParams with a 15% limit on the limited model.
// 4. The message is refused and the stored params keep the limit off.
func TestUpdateParamsRefusesLimitWithoutUncappedConfirmedWeight(t *testing.T) {
	k, ms, ctx := setupMsgServer(t)
	params := limitedModelParams()
	seedLimitedEpoch(t, k, ctx, []confirmedHost{
		{address: testutil.Validator, model: "light", weight: 400},
		{address: testutil.Validator2, model: "light", weight: 300},
		{address: testutil.Executor, model: "light", weight: 300},
	})

	_, err := ms.UpdateParams(ctx, &types.MsgUpdateParams{Authority: k.GetAuthority(), Params: params})
	require.ErrorContains(t, err, "eligible uncapped model with confirmed weight")

	stored, err := k.GetParams(ctx)
	require.NoError(t, err)
	for _, model := range stored.PocParams.Models {
		require.False(t, model.HasWeightLimit())
	}
}

// Test flow:
// 1. Store an epoch whose confirmed hosts include three members of the uncapped model.
// 2. Give the uncapped model 40% of previous confirmed weight.
// 3. Submit UpdateParams with a 15% limit on the other model.
// 4. The message succeeds and the stored params keep the limit.
func TestUpdateParamsAcceptsLimitWhenUncappedModelHasConfirmedWeight(t *testing.T) {
	k, ms, ctx := setupMsgServer(t)
	params := limitedModelParams()
	seedLimitedEpoch(t, k, ctx, []confirmedHost{
		{address: testutil.Validator, model: "base", weight: 150},
		{address: testutil.Validator2, model: "base", weight: 150},
		{address: testutil.Executor, model: "base", weight: 100},
		{address: testutil.Executor2, model: "light", weight: 600},
	})

	_, err := ms.UpdateParams(ctx, &types.MsgUpdateParams{Authority: k.GetAuthority(), Params: params})
	require.NoError(t, err)

	stored, err := k.GetParams(ctx)
	require.NoError(t, err)
	require.Equal(t, uint32(1500), stored.PocParams.Models[1].MaxWeightShareBps)
}

// Test flow:
// 1. Store an epoch where the uncapped model has three confirmed hosts and 20% of weight.
// 2. Submit UpdateParams with a 15% limit and the default 30% threshold.
// 3. The message is refused.
// 4. Lower the threshold to 20% and submit again.
// 5. The message succeeds.
func TestUpdateParamsAcceptsLimitWhenUncappedShareMeetsLoweredThreshold(t *testing.T) {
	k, ms, ctx := setupMsgServer(t)
	params := limitedModelParams()
	seedLimitedEpoch(t, k, ctx, []confirmedHost{
		{address: testutil.Validator, model: "base", weight: 70},
		{address: testutil.Validator2, model: "base", weight: 70},
		{address: testutil.Executor, model: "base", weight: 60},
		{address: testutil.Executor2, model: "light", weight: 800},
	})

	_, err := ms.UpdateParams(ctx, &types.MsgUpdateParams{Authority: k.GetAuthority(), Params: params})
	require.ErrorContains(t, err, "eligible uncapped model with confirmed weight")

	params.DelegationParams.WThreshold = types.DecimalFromFloat(0.2)
	_, err = ms.UpdateParams(ctx, &types.MsgUpdateParams{Authority: k.GetAuthority(), Params: params})
	require.NoError(t, err)
}

// Test flow:
// 1. Store an epoch where the uncapped model holds 40% of weight on two confirmed hosts.
// 2. Submit UpdateParams with a 15% limit and v_min 3.
// 3. The message is refused.
func TestUpdateParamsRefusesLimitWhenUncappedModelHasTooFewHosts(t *testing.T) {
	k, ms, ctx := setupMsgServer(t)
	params := limitedModelParams()
	seedLimitedEpoch(t, k, ctx, []confirmedHost{
		{address: testutil.Validator, model: "base", weight: 200},
		{address: testutil.Validator2, model: "base", weight: 200},
		{address: testutil.Executor, model: "light", weight: 300},
		{address: testutil.Executor2, model: "light", weight: 300},
	})

	_, err := ms.UpdateParams(ctx, &types.MsgUpdateParams{Authority: k.GetAuthority(), Params: params})
	require.ErrorContains(t, err, "eligible uncapped model with confirmed weight")
}

type confirmedHost struct {
	address string
	model   string
	weight  int64
}

func limitedModelParams() types.Params {
	params := types.DefaultParams()
	params.DelegationParams.InitialModelId = "base"
	params.DelegationParams.VMin = 3
	params.DelegationParams.WThreshold = types.DecimalFromFloat(0.3)
	base := params.PocParams.Models[0]
	base.ModelId = "base"
	base.Schemes[0].DynamicCoefficient.TargetShareBps = 8500
	light := types.DefaultPoCModelConfig()
	light.ModelId = "light"
	light.MaxWeightShareBps = 1500
	light.Schemes[0].DynamicCoefficient.TargetShareBps = 1500
	params.PocParams.Models = append(params.PocParams.Models, light)
	return params
}

func seedLimitedEpoch(t *testing.T, k keeper.Keeper, ctx sdk.Context, hosts []confirmedHost) {
	t.Helper()
	require.NoError(t, k.SetParams(ctx, types.DefaultParams()))
	k.SetModel(ctx, &types.Model{Id: "base", ProposedBy: k.GetAuthority(), UnitsOfComputePerToken: 1})
	k.SetModel(ctx, &types.Model{Id: "light", ProposedBy: k.GetAuthority(), UnitsOfComputePerToken: 1})
	require.NoError(t, k.SetEffectiveEpochIndex(ctx, 1))

	weights := make([]*types.ValidationWeight, 0, len(hosts))
	for _, host := range hosts {
		weights = append(weights, &types.ValidationWeight{
			MemberAddress:      host.address,
			Weight:             host.weight,
			ConfirmationWeight: host.weight,
		})
		require.NoError(t, k.SetHardwareNodes(ctx, &types.HardwareNodes{
			Participant: host.address,
			HardwareNodes: []*types.HardwareNode{{
				LocalId: host.address + "-node",
				Models:  []string{host.model},
			}},
		}))
	}
	k.SetEpochGroupData(ctx, types.EpochGroupData{
		EpochIndex:        1,
		ValidationWeights: weights,
		SubGroupModels:    []string{"base", "light"},
	})
}
