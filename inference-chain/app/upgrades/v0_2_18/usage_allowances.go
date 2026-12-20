package v0_2_18

import (
	"context"

	"github.com/productscience/inference/x/inference/keeper"
	"github.com/productscience/inference/x/inference/types"
)

// usageAllowances are the token allowances devshard carries built in for the
// models in production.
var usageAllowances = []struct {
	modelID   string
	allowance types.UsageAllowance
}{
	{"deepseek-ai/DeepSeek-V4-Flash-0731", types.UsageAllowance{ServiceTokens: 8, ToolCallHeader: 14, ArgumentHeader: 3, PromptTemplate: 128, InputSpread: 96, ThinkingKwarg: "thinking"}},
	{"MiniMaxAI/MiniMax-M2.7", types.UsageAllowance{ServiceTokens: 8, ToolCallHeader: 9, PromptTemplate: 64, InputSpread: 38}},
	{"zai-org/GLM-5.3-Flash", types.UsageAllowance{ServiceTokens: 8, PromptTemplate: 32, InputSpread: 8}},
}

// setUsageAllowances writes the token allowances of devshard's usage checks
// into the governance models, so that devshard reads them from the chain as it
// reads validation_threshold.
func setUsageAllowances(ctx context.Context, k keeper.Keeper) {
	for _, u := range usageAllowances {
		model, found := k.GetGovernanceModel(ctx, u.modelID)
		if !found {
			continue
		}
		allowance := u.allowance
		model.UsageAllowance = &allowance
		k.SetModel(ctx, model)
	}
}
