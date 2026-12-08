package v0_2_18

import (
	"testing"

	"github.com/stretchr/testify/require"

	keepertest "github.com/productscience/inference/testutil/keeper"
	"github.com/productscience/inference/x/inference/types"
)

func TestSetTapeThresholds(t *testing.T) {
	k, ctx := keepertest.InferenceKeeper(t)
	const glm, other = "zai-org/GLM-5.3-Flash", "Qwen/Qwen3-0.6B"
	threshold := &types.Decimal{Value: 951, Exponent: -3}
	k.SetModel(ctx, &types.Model{Id: glm, ValidationThreshold: threshold})
	k.SetModel(ctx, &types.Model{Id: other})

	setTapeThresholds(ctx, k)

	model, found := k.GetGovernanceModel(ctx, glm)
	require.True(t, found)
	require.Equal(t, &types.Decimal{Value: 9, Exponent: -2}, model.TapeFlipRate)
	require.Equal(t, &types.Decimal{Value: 10, Exponent: 0}, model.TapeEndGapLimit)
	require.Equal(t, threshold, model.ValidationThreshold)

	model, _ = k.GetGovernanceModel(ctx, other)
	require.Nil(t, model.TapeFlipRate, "a model outside the list keeps devshard's built-in value")
	_, found = k.GetGovernanceModel(ctx, "MiniMaxAI/MiniMax-M2.7")
	require.False(t, found, "a model the chain does not have is not created")
}
