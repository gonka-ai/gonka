package keeper_test

import (
	"testing"

	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/cosmos/cosmos-sdk/x/group"
	"github.com/productscience/inference/testutil"
	keepertest "github.com/productscience/inference/testutil/keeper"
	"github.com/productscience/inference/x/inference/keeper"
	"github.com/productscience/inference/x/inference/types"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
)

// Test flow:
// 1. Store an epoch whose confirmed hosts all run the limited model.
// 2. Keep the uncapped initial model registered, with no confirmed host.
// 3. Submit UpdateParams with a 15% limit on the limited model.
// 4. The message is refused and the stored params keep the limit off.
func TestUpdateParamsRefusesLimitWithoutUncappedConfirmedWeight(t *testing.T) {
	k, ms, ctx, mocks := setupKeeperWithMocks(t)
	params := limitedModelParams()
	seedLimitedEpoch(t, k, ctx, mocks.GroupKeeper, []confirmedHost{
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
	k, ms, ctx, mocks := setupKeeperWithMocks(t)
	params := limitedModelParams()
	seedLimitedEpoch(t, k, ctx, mocks.GroupKeeper, []confirmedHost{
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
	k, ms, ctx, mocks := setupKeeperWithMocks(t)
	params := limitedModelParams()
	seedLimitedEpoch(t, k, ctx, mocks.GroupKeeper, []confirmedHost{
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
	k, ms, ctx, mocks := setupKeeperWithMocks(t)
	params := limitedModelParams()
	seedLimitedEpoch(t, k, ctx, mocks.GroupKeeper, []confirmedHost{
		{address: testutil.Validator, model: "base", weight: 200},
		{address: testutil.Validator2, model: "base", weight: 200},
		{address: testutil.Executor, model: "light", weight: 300},
		{address: testutil.Executor2, model: "light", weight: 300},
	})

	_, err := ms.UpdateParams(ctx, &types.MsgUpdateParams{Authority: k.GetAuthority(), Params: params})
	require.ErrorContains(t, err, "eligible uncapped model with confirmed weight")
}

type confirmedHost struct {
	address      string
	model        string
	weight       int64
	withoutProof bool
	removed      bool
	rawWeight    int64
}

// Test flow:
// 1. Seed an uncapped model whose hardware and raw confirmed weight pass the old guard.
// 2. In separate cases omit its PoC, remove a host, or lower its effective confirmed share.
// 3. Propose a limit and verify each case is refused.
func TestUpdateParamsUsesLiveProvenEffectiveWeight(t *testing.T) {
	for _, scenario := range []struct {
		name   string
		change func(*confirmedHost)
	}{
		{"hardware without proof", func(host *confirmedHost) { host.withoutProof = true }},
		{"removed from root group", func(host *confirmedHost) { host.removed = true }},
		{"effective share below threshold", func(host *confirmedHost) { host.rawWeight = 4 * host.weight }},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			k, ms, ctx, mocks := setupKeeperWithMocks(t)
			hosts := []confirmedHost{
				{address: testutil.Validator, model: "base", weight: 150},
				{address: testutil.Validator2, model: "base", weight: 150},
				{address: testutil.Executor, model: "base", weight: 100},
				{address: testutil.Executor2, model: "light", weight: 600},
			}
			scenario.change(&hosts[0])
			seedLimitedEpoch(t, k, ctx, mocks.GroupKeeper, hosts)

			params := limitedModelParams()
			params.DelegationParams.WThreshold = &types.Decimal{Value: 35, Exponent: -2}
			_, err := ms.UpdateParams(ctx, &types.MsgUpdateParams{Authority: k.GetAuthority(), Params: params})
			require.ErrorContains(t, err, "eligible uncapped model with confirmed weight")
		})
	}
}

// Test flow:
// 1. Store a limit and an epoch with no proven uncapped hosts.
// 2. Change an unrelated parameter and verify it is stored.
// 3. Change each eligibility input in turn and verify it is refused.
// 4. Remove the limit and verify governance can recover.
func TestUpdateParamsRechecksOnlyModelLimitInputs(t *testing.T) {
	k, ms, ctx, mocks := setupKeeperWithMocks(t)
	seedLimitedEpoch(t, k, ctx, mocks.GroupKeeper, []confirmedHost{
		{address: testutil.Validator, model: "light", weight: 400},
	})
	params := limitedModelParams()
	require.NoError(t, k.SetParams(ctx, params))
	params.DelegationParams.DelegationShare = &types.Decimal{Value: 2, Exponent: -1}
	params.DelegationParams.WThreshold = &types.Decimal{Value: 30, Exponent: -2}
	params.PocParams.Models[0].MaxWeightShareBps = types.ModelWeightShareBpsScale
	_, err := ms.UpdateParams(ctx, &types.MsgUpdateParams{Authority: k.GetAuthority(), Params: params})
	require.NoError(t, err)
	stored, err := k.GetParams(ctx)
	require.NoError(t, err)
	require.Equal(t, params.DelegationParams.DelegationShare, stored.DelegationParams.DelegationShare)

	const alternateModel = "alternate"
	k.SetModel(ctx, &types.Model{Id: alternateModel, ProposedBy: k.GetAuthority(), UnitsOfComputePerToken: 1})
	stored.PocParams.Models[0].Schemes[0].DynamicCoefficient.TargetShareBps = 4500
	alternate := types.DefaultPoCModelConfig()
	alternate.ModelId = alternateModel
	alternate.Schemes[0].DynamicCoefficient.TargetShareBps = 4000
	stored.PocParams.Models = append(stored.PocParams.Models, alternate)
	require.NoError(t, k.SetParams(ctx, stored))

	for _, scenario := range []struct {
		name   string
		change func(*types.Params)
	}{
		{"limit", func(proposed *types.Params) { proposed.PocParams.Models[1].MaxWeightShareBps++ }},
		{"model list", func(proposed *types.Params) { proposed.PocParams.Models[2].ModelId = "another-model" }},
		{"minimum hosts", func(proposed *types.Params) { proposed.DelegationParams.VMin++ }},
		{"weight threshold", func(proposed *types.Params) { proposed.DelegationParams.WThreshold.Value++ }},
		{"initial model", func(proposed *types.Params) { proposed.DelegationParams.InitialModelId = alternateModel }},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			proposed, err := k.GetParams(ctx)
			require.NoError(t, err)
			scenario.change(&proposed)
			_, err = ms.UpdateParams(ctx, &types.MsgUpdateParams{Authority: k.GetAuthority(), Params: proposed})
			require.ErrorContains(t, err, "eligible uncapped model with confirmed weight")
		})
	}

	stored.PocParams.Models[1].MaxWeightShareBps = 0
	_, err = ms.UpdateParams(ctx, &types.MsgUpdateParams{Authority: k.GetAuthority(), Params: stored})
	require.NoError(t, err)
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

func seedLimitedEpoch(t *testing.T, k keeper.Keeper, ctx sdk.Context, groups *keepertest.MockGroupMessageKeeper, hosts []confirmedHost) {
	t.Helper()
	require.NoError(t, k.SetParams(ctx, types.DefaultParams()))
	k.SetModel(ctx, &types.Model{Id: "base", ProposedBy: k.GetAuthority(), UnitsOfComputePerToken: 1})
	k.SetModel(ctx, &types.Model{Id: "light", ProposedBy: k.GetAuthority(), UnitsOfComputePerToken: 1})
	require.NoError(t, k.SetEffectiveEpochIndex(ctx, 1))

	weights := make([]*types.ValidationWeight, 0, len(hosts))
	subgroupWeights := make(map[string][]*types.ValidationWeight)
	members := make([]*group.GroupMember, 0, len(hosts))
	scales := make([]*types.ConfirmationWeightScale, 0)
	for _, host := range hosts {
		weights = append(weights, &types.ValidationWeight{
			MemberAddress:      host.address,
			Weight:             host.weight,
			ConfirmationWeight: host.weight,
		})
		if !host.removed {
			members = append(members, &group.GroupMember{Member: &group.Member{Address: host.address}})
		}
		if !host.withoutProof {
			subgroupWeights[host.model] = append(subgroupWeights[host.model], &types.ValidationWeight{
				MemberAddress: host.address,
				MlNodes:       []*types.MLNodeInfo{{NodeId: host.address + "-node", PocWeight: max(host.weight, host.rawWeight)}},
			})
		}
		if host.rawWeight > 0 {
			scales = []*types.ConfirmationWeightScale{{ModelId: "base"}, {ModelId: "light"}}
		}
		require.NoError(t, k.SetHardwareNodes(ctx, &types.HardwareNodes{
			Participant: host.address,
			HardwareNodes: []*types.HardwareNode{{
				LocalId: host.address + "-node",
				Models:  []string{host.model},
			}},
		}))
	}
	k.SetEpochGroupData(ctx, types.EpochGroupData{
		EpochGroupId:             1,
		EpochIndex:               1,
		ValidationWeights:        weights,
		SubGroupModels:           []string{"base", "light"},
		ConfirmationWeightScales: scales,
	})
	for _, model := range []string{"base", "light"} {
		k.SetEpochGroupData(ctx, types.EpochGroupData{EpochIndex: 1, ModelId: model, ValidationWeights: subgroupWeights[model]})
	}
	groups.EXPECT().GroupMembers(gomock.Any(), gomock.Any()).Return(&group.QueryGroupMembersResponse{Members: members}, nil).AnyTimes()
}
