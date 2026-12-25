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
	p := types.DefaultParams()
	p.DelegationParams.InitialModelId = "base"
	p.DelegationParams.VMin = 3
	base := p.PocParams.Models[0]
	base.ModelId = "base"
	light := types.DefaultPoCModelConfig()
	light.ModelId = "light"
	light.MaxWeightShareBps = 1500
	base.Schemes[0].DynamicCoefficient.TargetShareBps = 8500
	light.Schemes[0].DynamicCoefficient.TargetShareBps = 1500
	p.PocParams.Models = append(p.PocParams.Models, light)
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
	require.ErrorContains(t, remove(), "cannot delete initial model")
	require.NoError(t, k.SetEffectiveEpochIndex(ctx, 1))
	require.NoError(t, k.SetEpoch(ctx, &types.Epoch{Index: 2, PocStartBlockHeight: 100}))
	require.NoError(t, k.LatestPocStageRecipe.Set(ctx, types.PocStageRecipe{StageHeight: 100, Models: p.PocParams.Models}))
	light.MaxWeightShareBps = 0
	require.NoError(t, update())
	require.ErrorContains(t, remove(), "cannot delete initial model")
	require.NoError(t, k.SetEffectiveEpochIndex(ctx, 2))
	require.NoError(t, remove())
}
