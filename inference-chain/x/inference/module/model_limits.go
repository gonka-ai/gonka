package inference

import (
	"context"
	"encoding/base64"
	"fmt"
	"slices"
	"strconv"

	mathsdk "cosmossdk.io/math"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/productscience/inference/x/inference/types"
	"github.com/productscience/inference/x/inference/utils"
)

func (am AppModule) formationRecipe(ctx context.Context, epoch types.Epoch) (types.PocStageRecipe, error) {
	recipe, found, err := am.keeper.GetPocStageRecipe(ctx, epoch.PocStartBlockHeight)
	if err != nil || found {
		return recipe, err
	}
	params, err := am.keeper.GetParams(ctx)
	if err != nil {
		return recipe, err
	}
	recipe.Models = params.GetPocParams().GetModels()
	return recipe, nil
}

func modelLimits(models []*types.PoCModelConfig) map[string]uint32 {
	limits := map[string]uint32{}
	for _, m := range models {
		if m.HasWeightLimit() {
			limits[m.ModelId] = m.MaxWeightShareBps
		}
	}
	return limits
}

// The group stores the validator key as bounded metadata. Re-encode stored
// keys before seating so line breaks cannot cause a late membership failure.
func eligibleLimitParticipants(participants []*types.ActiveParticipant) []*types.ActiveParticipant {
	return slices.DeleteFunc(participants, func(p *types.ActiveParticipant) bool {
		if p == nil || p.Seed == nil {
			return true
		}
		key, err := utils.SafeCreateED25519ValidatorKey(p.ValidatorKey)
		if err != nil {
			return true
		}
		p.ValidatorKey = base64.StdEncoding.EncodeToString(key.Bytes())
		return false
	})
}

func emitModelLimit(ctx context.Context, epoch uint64, stage string, result modelLimitResult) {
	if !result.Reduced {
		return
	}
	sdk.UnwrapSDKContext(ctx).EventManager().EmitEvent(sdk.NewEvent("model_weight_limited",
		sdk.NewAttribute("epoch", strconv.FormatUint(epoch, 10)),
		sdk.NewAttribute("stage", stage),
		sdk.NewAttribute("ordinary", fmt.Sprint(result.Ordinary)),
		sdk.NewAttribute("unrestricted", fmt.Sprint(result.Base)),
		sdk.NewAttribute("selected", fmt.Sprint(result.Total))))
}

// Each stage can tighten a model's scale, never increase it.
type modelLimitResult struct {
	Models                []GroupSummary
	Weights               map[string]int64
	Total, Ordinary, Base int64
	Reduced               bool
}

// The budget is floor(base * p / (1-p)). For aggregate PoC, p = q.
// Host adjustments can reduce the denominator. Reserve q^2/4 for that loss.
func modelWeightBudget(base, bps int64, adjusted bool) mathsdk.Int {
	const d = types.ModelWeightShareBpsScale
	numerator, denominator := bps, int64(d)
	if adjusted {
		// p = q - q^2/4, with q = bps/d. Keep the fraction exact.
		numerator = bps * (4*d - bps)
		denominator = 4 * d * d
	}
	return mathsdk.NewInt(base).MulRaw(numerator).QuoRaw(denominator - numerator)
}

// Evaluate the incoming weights, the unrestricted models and at most one reduction.
func limitModelWeights(groups []GroupSummary, ordinaryWeights map[string]int64, adjust func(map[string]int64) error) (modelLimitResult, error) {
	evaluate := func(models []GroupSummary) (modelLimitResult, error) {
		r := modelLimitResult{Models: models, Weights: map[string]int64{}}
		for _, g := range models {
			for id, w := range g.WeightByParticipant {
				r.Weights[id] += g.Scale.MulInt64(w).TruncateInt64()
			}
		}
		if adjust != nil {
			if err := adjust(r.Weights); err != nil {
				return r, err
			}
		}
		for _, w := range r.Weights {
			r.Total += w
		}
		return r, nil
	}
	ordinary := modelLimitResult{Models: groups, Weights: ordinaryWeights}
	for _, w := range ordinaryWeights {
		ordinary.Total += w
	}
	unrestricted := slices.Clone(groups)
	for i, g := range unrestricted {
		if g.MaxWeightShareBps != 0 {
			unrestricted[i].Scale = mathsdk.LegacyZeroDec()
		}
	}
	base, err := evaluate(unrestricted)
	if err != nil {
		return base, err
	}
	ordinary.Ordinary, ordinary.Base = ordinary.Total, base.Total
	// A zero base has no budget. Keep the incoming allocation only if it
	// already satisfies every limit. PoC can also accept it directly.
	if (adjust == nil || base.Total == 0) && ordinary.withinLimits() {
		return ordinary, nil
	}
	base.Ordinary, base.Base, base.Reduced = ordinary.Total, base.Total, true
	if base.Total == 0 {
		return base, nil
	}

	reduced := slices.Clone(groups)
	changed := false
	for i, g := range groups {
		bps := int64(g.MaxWeightShareBps)
		if bps == 0 || g.RawTotal == 0 {
			continue
		}
		budget := modelWeightBudget(base.Total, bps, adjust != nil)
		scale := mathsdk.LegacyNewDecFromInt(budget).QuoInt64(g.RawTotal)
		if scale.LT(g.Scale) {
			reduced[i].Scale = scale
			changed = true
		}
	}
	candidate := ordinary
	if changed {
		candidate, err = evaluate(reduced)
		if err != nil {
			return candidate, err
		}
		candidate.Ordinary, candidate.Base, candidate.Reduced = ordinary.Total, base.Total, true
	}
	// The budget proof requires this floor for each host. Adding a host
	// can lower the individual cap even when the total increases.
	for id, weight := range base.Weights {
		if candidate.Weights[id] < weight {
			return base, nil
		}
	}
	return candidate, nil
}

// Attribute each host's final weight proportionally. Rounding up prevents
// an ordinary allocation just above the limit from passing.
func (r modelLimitResult) withinLimits() bool {
	raw := map[string]int64{}
	for _, g := range r.Models {
		for id, w := range g.WeightByParticipant {
			raw[id] += g.Scale.MulInt64(w).TruncateInt64()
		}
	}
	for _, g := range r.Models {
		if g.MaxWeightShareBps == 0 {
			continue
		}
		// Add equal denominators before rounding so 1/3 + 2/3 stays 1.
		numerators := map[int64]mathsdk.LegacyDec{}
		for id, w := range g.WeightByParticipant {
			if raw[id] == 0 || r.Weights[id] == 0 {
				continue
			}
			credit := g.Scale.MulInt64(w).TruncateDec()
			term := credit.MulInt64(r.Weights[id])
			if sum, ok := numerators[raw[id]]; ok {
				term = term.Add(sum)
			}
			numerators[raw[id]] = term
		}
		used := mathsdk.LegacyZeroDec()
		for denominator, sum := range numerators {
			used = used.Add(sum.QuoRoundUp(mathsdk.LegacyNewDec(denominator)))
		}
		if used.MulInt64(types.ModelWeightShareBpsScale).GT(mathsdk.LegacyNewDec(r.Total).MulInt64(int64(g.MaxWeightShareBps))) {
			return false
		}
	}
	return true
}

// Only retry candidates need temporary participants. The ordinary result
// comes directly from the epoch pipeline, including its host cap.
func (am AppModule) limitParticipantWeights(ctx context.Context, epoch uint64, groups []GroupSummary, participants []*types.ActiveParticipant, ceiling map[string]int64) (modelLimitResult, error) {
	stage := "real"
	ordinary := make(map[string]int64, len(participants))
	for _, p := range participants {
		ordinary[p.Index] = p.Weight
		if ceiling != nil {
			stage = "trusted"
			ordinary[p.Index] = p.CapWeight
		}
	}
	result, err := limitModelWeights(groups, ordinary, func(weights map[string]int64) error {
		candidate := make([]*types.ActiveParticipant, len(participants))
		for i, p := range participants {
			candidate[i] = &types.ActiveParticipant{Index: p.Index, Weight: weights[p.Index]}
		}
		if err := am.keeper.AdjustWeightsByCollateral(ctx, candidate); err != nil {
			return err
		}
		if ceiling != nil {
			for _, p := range candidate {
				p.Weight = min(p.Weight, ceiling[p.Index])
			}
		}
		for _, p := range ApplyPowerCapping(ctx, am.keeper, candidate).CappedParticipants {
			weights[p.Index] = p.Weight
		}
		return nil
	})
	if err != nil {
		return result, err
	}
	emitModelLimit(ctx, epoch, stage, result)
	for _, p := range participants {
		if ceiling == nil {
			p.Weight = result.Weights[p.Index]
		} else {
			p.CapWeight = result.Weights[p.Index]
		}
	}
	return result, nil
}

// A cut that removes all confirmed power must not promote unconfirmed hosts.
func (am AppModule) hadConfirmedBeforeLimits(ctx context.Context, r weightPipelineResult, previous *previousConfirmedWeights) (bool, error) {
	var prior []*types.ActiveParticipant
	for _, p := range r.participants {
		if p.CapWeight > 0 {
			return true, nil
		}
		if previous.weights[p.Index] > 0 && r.consensusWeights[p.Index] > 0 {
			prior = append(prior, &types.ActiveParticipant{Index: p.Index, Weight: r.consensusWeights[p.Index]})
		}
	}
	if len(prior) == 0 {
		return false, nil
	}
	if err := am.keeper.AdjustWeightsByCollateral(ctx, prior); err != nil {
		return false, err
	}
	return slices.ContainsFunc(prior, func(p *types.ActiveParticipant) bool { return p.Weight > 0 }), nil
}
