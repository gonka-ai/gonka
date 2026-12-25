package types

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestModelShareParameter(t *testing.T) {
	p := DefaultPocParams()
	base := p.Models[0]
	base.ModelId = "base"
	light := DefaultPoCModelConfig()
	light.ModelId = "light"
	p.Models = append(p.Models, light)
	base.Schemes[0].DynamicCoefficient.TargetShareBps = 8500
	light.Schemes[0].DynamicCoefficient.TargetShareBps = 1500
	for _, b := range []uint32{0, 1, 800, 10000} {
		light.MaxWeightShareBps = b
		require.NoError(t, p.Validate())
	}
	light.MaxWeightShareBps = 10001
	require.Error(t, p.Validate())
	light.MaxWeightShareBps = 800
	recipe, err := SnapshotPocStageRecipe(p, 100)
	require.NoError(t, err)
	light.MaxWeightShareBps = 900
	require.Equal(t, uint32(800), recipe.Models[1].MaxWeightShareBps)
	base.MaxWeightShareBps = 8000
	require.Error(t, p.Validate())
	base.MaxWeightShareBps = 0
	light.ModelId = ""
	require.Error(t, p.Validate())
}

func TestModelLimitRequiresPositiveVMin(t *testing.T) {
	p := DefaultParams()
	base := p.PocParams.Models[0]
	base.ModelId = "base"
	p.DelegationParams.InitialModelId = base.ModelId
	light := DefaultPoCModelConfig()
	light.ModelId = "light"
	p.PocParams.Models = append(p.PocParams.Models, light)
	base.Schemes[0].DynamicCoefficient.TargetShareBps = 8500
	light.Schemes[0].DynamicCoefficient.TargetShareBps = 1500
	light.MaxWeightShareBps = 1500
	p.DelegationParams.VMin = 3
	require.NoError(t, p.Validate())
	p.DelegationParams.InitialModelId = ""
	require.ErrorContains(t, p.Validate(), "initial model")
	p.DelegationParams.VMin = 0
	require.ErrorContains(t, p.Validate(), "positive v_min")
	p.DelegationParams = nil
	require.ErrorContains(t, p.Validate(), "positive v_min")
}
