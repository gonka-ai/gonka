package v0_2_18

import (
	"testing"

	"github.com/stretchr/testify/require"

	keepertest "github.com/productscience/inference/testutil/keeper"
	"github.com/productscience/inference/x/inference/types"
)

func TestSetUsageAllowances(t *testing.T) {
	k, ctx := keepertest.InferenceKeeper(t)
	const minimax, other = "MiniMaxAI/MiniMax-M2.7", "Qwen/Qwen3-0.6B"
	threshold := &types.Decimal{Value: 951, Exponent: -3}
	k.SetModel(ctx, &types.Model{Id: minimax, ValidationThreshold: threshold})
	k.SetModel(ctx, &types.Model{Id: other})

	setUsageAllowances(ctx, k)

	model, found := k.GetGovernanceModel(ctx, minimax)
	require.True(t, found)
	require.Equal(t, &types.UsageAllowance{ServiceTokens: 8, ToolCallHeader: 9, PromptTemplate: 64, InputSpread: 38}, model.UsageAllowance)
	require.Equal(t, threshold, model.ValidationThreshold)

	model, _ = k.GetGovernanceModel(ctx, other)
	require.Nil(t, model.UsageAllowance, "a model outside the list is left as it is")
	_, found = k.GetGovernanceModel(ctx, "zai-org/GLM-5.3-Flash")
	require.False(t, found, "a model the chain does not have is not created")
	for _, u := range usageAllowances {
		require.NoError(t, u.allowance.Validate(), u.modelID)
	}
}
