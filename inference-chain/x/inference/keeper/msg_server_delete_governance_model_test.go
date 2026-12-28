package keeper_test

import (
	"testing"

	"github.com/productscience/inference/x/inference/types"
	"github.com/stretchr/testify/require"
)

func TestMsgServer_DeleteGovernanceModel_DoesNotAffectCurrentEpochSnapshot(t *testing.T) {
	k, ms, ctx := setupMsgServer(t)

	epochIndex := uint64(1)
	require.NoError(t, k.SetEffectiveEpochIndex(ctx, epochIndex))

	modelID := "model1"
	model := types.Model{
		ProposedBy:             k.GetAuthority(),
		Id:                     modelID,
		UnitsOfComputePerToken: 1,
	}
	k.SetModel(ctx, &model)

	k.SetEpochGroupData(ctx, types.EpochGroupData{
		EpochIndex:     epochIndex,
		ModelId:        "",
		SubGroupModels: []string{modelID},
	})
	k.SetEpochGroupData(ctx, types.EpochGroupData{
		EpochIndex:     epochIndex,
		ModelId:        modelID,
		ModelSnapshot:  &model,
		SubGroupModels: nil,
	})

	currentGroup, err := k.GetCurrentEpochGroup(ctx)
	require.NoError(t, err)
	subGroup, err := currentGroup.GetSubGroup(ctx, modelID)
	require.NoError(t, err)
	require.NotNil(t, subGroup.GroupData)
	require.NotNil(t, subGroup.GroupData.ModelSnapshot)

	_, err = ms.DeleteGovernanceModel(ctx, &types.MsgDeleteGovernanceModel{
		Authority: k.GetAuthority(),
		Id:        modelID,
	})
	require.NoError(t, err)

	_, found := k.GetGovernanceModel(ctx, modelID)
	require.False(t, found)

	currentGroup, err = k.GetCurrentEpochGroup(ctx)
	require.NoError(t, err)
	subGroup, err = currentGroup.GetSubGroup(ctx, modelID)
	require.NoError(t, err)
	require.NotNil(t, subGroup.GroupData)
	require.NotNil(t, subGroup.GroupData.ModelSnapshot)

	snapshot, err := k.GetEpochModel(ctx, modelID)
	require.NoError(t, err)
	require.NotNil(t, snapshot)
	require.Equal(t, modelID, snapshot.Id)
}

func TestInitialModelRequiredWhileLimitsApply(t *testing.T) {
	k, ms, ctx := setupMsgServer(t)
	p := limitedModelParams()
	light := p.PocParams.Models[1]
	update := func() error {
		_, err := ms.UpdateParams(ctx, &types.MsgUpdateParams{Authority: k.GetAuthority(), Params: p})
		return err
	}
	remove := func() error {
		_, err := ms.DeleteGovernanceModel(ctx, &types.MsgDeleteGovernanceModel{Authority: k.GetAuthority(), Id: "base"})
		return err
	}
	require.NoError(t, k.SetParams(ctx, types.DefaultParams()))
	require.ErrorContains(t, update(), "initial model must exist")
	require.NoError(t, k.SetModel(ctx, &types.Model{Id: "base", ProposedBy: k.GetAuthority(), UnitsOfComputePerToken: 1}))
	require.NoError(t, update())
	require.ErrorContains(t, remove(), "remove model from PoC parameters")
	require.NoError(t, k.SetEffectiveEpochIndex(ctx, 1))
	require.NoError(t, k.SetEpoch(ctx, &types.Epoch{Index: 2, PocStartBlockHeight: 100}))
	require.NoError(t, k.LatestPocStageRecipe.Set(ctx, types.PocStageRecipe{StageHeight: 100, Models: p.PocParams.Models}))
	light.MaxWeightShareBps = 0
	require.NoError(t, update())
	require.ErrorContains(t, remove(), "remove model from PoC parameters")
	require.NoError(t, k.SetEffectiveEpochIndex(ctx, 2))
	require.ErrorContains(t, remove(), "remove model from PoC parameters")
	p.PocParams.Models = []*types.PoCModelConfig{light}
	light.Schemes[0].DynamicCoefficient.TargetShareBps = 10000
	p.DelegationParams.InitialModelId = light.ModelId
	require.NoError(t, k.SetModel(ctx, &types.Model{Id: light.ModelId, ProposedBy: k.GetAuthority(), UnitsOfComputePerToken: 1}))
	require.NoError(t, update())
	require.NoError(t, remove())
}

func TestDeleteModelDuringLimitedPoC(t *testing.T) {
	k, ms, ctx := setupMsgServer(t)
	params := limitedModelParams()
	extra := types.DefaultPoCModelConfig()
	extra.ModelId = "extra"
	extra.Schemes[0].DynamicCoefficient.TargetShareBps = 1500
	params.PocParams.Models[0].Schemes[0].DynamicCoefficient.TargetShareBps = 7000
	params.PocParams.Models = append(params.PocParams.Models, extra)
	for _, model := range params.PocParams.Models {
		require.NoError(t, k.SetModel(ctx, &types.Model{Id: model.ModelId, ProposedBy: k.GetAuthority(), UnitsOfComputePerToken: 1}))
	}
	require.NoError(t, k.SetParams(ctx, params))
	remove := func(id string) error {
		_, err := ms.DeleteGovernanceModel(ctx, &types.MsgDeleteGovernanceModel{Authority: k.GetAuthority(), Id: id})
		return err
	}
	require.ErrorContains(t, remove(extra.ModelId), "remove model from PoC parameters")
	require.NoError(t, k.SetEffectiveEpochIndex(ctx, 1))
	require.NoError(t, k.SetEpoch(ctx, &types.Epoch{Index: 2, PocStartBlockHeight: 100}))
	require.NoError(t, k.LatestPocStageRecipe.Set(ctx, types.PocStageRecipe{StageHeight: 100, Models: params.PocParams.Models}))

	next := limitedModelParams()
	next.PocParams.Models = next.PocParams.Models[:1]
	next.PocParams.Models[0].Schemes[0].DynamicCoefficient.TargetShareBps = 10000
	_, err := ms.UpdateParams(ctx, &types.MsgUpdateParams{Authority: k.GetAuthority(), Params: next})
	require.NoError(t, err)
	require.ErrorContains(t, remove("light"), "cannot delete model during limited PoC")
	require.ErrorContains(t, remove(extra.ModelId), "cannot delete model during limited PoC")
	require.NoError(t, k.SetEffectiveEpochIndex(ctx, 2))
	require.NoError(t, remove("light"))
	require.NoError(t, remove(extra.ModelId))
}
