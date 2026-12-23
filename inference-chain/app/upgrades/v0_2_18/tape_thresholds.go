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
func setTapeThresholds(ctx context.Context, k keeper.Keeper) error {
	n := 0
	for _, t := range tapeThresholds {
		model, err := k.LookupGovernanceModel(ctx, t.modelID)
		if err != nil {
			return err
		}
		if model == nil {
			k.LogWarn("skipping tape thresholds: model not found", types.Upgrades, "model", t.modelID)
			continue
		}
		model.TapeFlipRate = &types.Decimal{Value: t.flipRate, Exponent: -2}
		model.TapeEndGapLimit = &types.Decimal{Value: 10, Exponent: 0}
		if err := k.SetModel(ctx, model); err != nil {
			return err
		}
		n++
	}
	k.LogInfo("stamped tape thresholds", types.Upgrades, "count", n)
	return nil
}
