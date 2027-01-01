package keeper_test

import (
	"testing"

	"github.com/stretchr/testify/require"

	keepertest "github.com/productscience/inference/testutil/keeper"
	"github.com/productscience/inference/x/inference/types"
)

// Test flow:
// 1. Store two PoC models, matching governance models, and a one-step exit schedule.
// 2. Apply the schedule for the upcoming epoch.
// 3. Check that the exited model left params and the governance model store.
func TestApplyModelExitSchedulesDeletesGovernanceModel(t *testing.T) {
	k, ctx := keepertest.InferenceKeeper(t)
	params := types.DefaultParams()
	params.PocParams.Models = []*types.PoCModelConfig{
		exitKeeperModel("model-a", 5000),
		exitKeeperModel("model-b", 5000),
	}
	params.DelegationParams.InitialModelId = "model-a"
	params.PocParams.ModelExitSchedules = []*types.ModelExitSchedule{{
		ModelId:                   "model-a",
		Steps:                     1,
		ReplacementInitialModelId: "model-b",
	}}
	require.NoError(t, params.Validate())
	require.NoError(t, k.SetParams(ctx, params))
	k.SetModel(ctx, &types.Model{Id: "model-a"})
	k.SetModel(ctx, &types.Model{Id: "model-b"})

	exited, err := k.ApplyModelExitSchedules(ctx, 7)
	require.NoError(t, err)
	require.Equal(t, []string{"model-a"}, exited)

	updated, err := k.GetParams(ctx)
	require.NoError(t, err)
	require.Len(t, updated.PocParams.Models, 1)
	require.Equal(t, "model-b", updated.PocParams.Models[0].ModelId)
	require.Equal(t, "model-b", updated.DelegationParams.InitialModelId)
	_, found := k.GetGovernanceModel(ctx, "model-a")
	require.False(t, found)
	_, found = k.GetGovernanceModel(ctx, "model-b")
	require.True(t, found)
}

func exitKeeperModel(id string, share uint32) *types.PoCModelConfig {
	coeff := &types.DynamicCoefficientModelConfig{
		CoeffMin:           &types.Decimal{Value: 1, Exponent: 0},
		CoeffMax:           &types.Decimal{Value: 1, Exponent: 0},
		RelativeDifficulty: &types.Decimal{Value: 1, Exponent: 0},
		TargetShareBps:     share,
	}
	return &types.PoCModelConfig{
		ModelId: id,
		Schemes: []*types.PocSchemeParams{
			{Scheme: types.PocScheme_POC_SCHEME_PREFILL, SeqLen: 128, DynamicCoefficient: coeff},
			{Scheme: types.PocScheme_POC_SCHEME_DECODE, SeqLen: 256, DecodeSteps: 256, StatTest: types.DefaultPoCStatTestParams(), DynamicCoefficient: &types.DynamicCoefficientModelConfig{
				CoeffMin:           &types.Decimal{Value: 1, Exponent: 0},
				CoeffMax:           &types.Decimal{Value: 1, Exponent: 0},
				RelativeDifficulty: &types.Decimal{Value: 1, Exponent: 0},
				TargetShareBps:     share,
			}},
		},
	}
}
