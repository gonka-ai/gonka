package v0_2_18

import (
	"context"

	"github.com/productscience/inference/x/inference/keeper"
	"github.com/productscience/inference/x/inference/types"
)

// tapeThresholds are the values devshard carries built in for the models in
// production: the flip rate in hundredths, and the end limit of 10 logits.
var tapeThresholds = []struct {
	modelID  string
	flipRate int64
}{
	{"deepseek-ai/DeepSeek-V4-Flash-0731", 8},
	{"MiniMaxAI/MiniMax-M2.7", 8},
	{"zai-org/GLM-5.3-Flash", 9},
}

// setTapeThresholds writes the thresholds of devshard's seeded-sampling
// validation into the governance models, so that devshard reads them from the
// chain as it reads validation_threshold.
func setTapeThresholds(ctx context.Context, k keeper.Keeper) {
	for _, t := range tapeThresholds {
		model, found := k.GetGovernanceModel(ctx, t.modelID)
		if !found {
			continue
		}
		model.TapeFlipRate = &types.Decimal{Value: t.flipRate, Exponent: -2}
		model.TapeEndGapLimit = &types.Decimal{Value: 10, Exponent: 0}
		k.SetModel(ctx, model)
	}
}
