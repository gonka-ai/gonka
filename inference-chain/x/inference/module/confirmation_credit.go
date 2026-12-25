package inference

import (
	"math"
	"slices"

	"github.com/productscience/inference/x/inference/keeper"
	"github.com/productscience/inference/x/inference/types"
)

func hasCreditScales(scales []*types.ConfirmationWeightScale) bool {
	return slices.ContainsFunc(scales, func(s *types.ConfirmationWeightScale) bool { return s.GetCreditScale() != nil })
}

// confirmationTally reports the per-participant credit the fold computed so a
// caller can judge whether the event is void without recomputing weights.
// measured is credit from measured nodes only (preserved excluded); preserved is
// credit from preserved nodes; expected is the total expected credit.
type confirmationTally struct {
	measured  map[string]int64
	preserved map[string]int64
	expected  map[string]int64
}

// Confirmation events and individual challenges must use the same model weights.
// Epochs without frozen scales retain the legacy sum and rounding order.
func foldConfirmation(group *types.EpochGroupData, active, measured []*types.ActiveParticipant, preserved *types.PreservedNodesSnapshot, covered []*types.ConfirmationWeightScale, skip map[string]struct{}) (bool, map[string]*types.Decimal, confirmationTally) {
	if !hasCreditScales(group.ConfirmationWeightScales) {
		measured = restrictToEpochModels(measured, active)
		tally := confirmationTally{
			measured:  weightByParticipant(measured, covered),
			preserved: preservedWeightByParticipant(active, preserved, covered),
			expected:  weightByParticipant(active, covered),
		}
		updated, ratios := foldEventReadings(group, tally.measured, tally.preserved, tally.expected, nil, skip)
		return updated, ratios, tally
	}
	scales := types.ConfirmationWeightCoefficients(covered)
	all := types.ConfirmationWeightCoefficients(group.ConfirmationWeightScales)
	var preservedByModel map[string]map[string]map[string]struct{}
	if preserved != nil {
		preservedByModel = make(map[string]map[string]map[string]struct{}, len(scales))
		for id := range scales {
			preservedByModel[id] = keeper.PreservedNodeSetByModel(preserved, id)
		}
	}
	readings := make(map[string]*types.ActiveParticipant, len(measured))
	for _, p := range measured {
		if p != nil {
			readings[p.Index] = p
		}
	}
	expected, confirmed, untested := map[string]int64{}, map[string]int64{}, map[string]int64{}
	measuredOnly, preservedCredit := map[string]int64{}, map[string]int64{}
	for _, p := range active {
		if p == nil {
			continue
		}
		originalWeights := rawByModel(p, nil)
		observed := rawByModel(readings[p.Index], nil)
		var kept map[string]int64
		if preserved != nil {
			kept = rawByModel(p, preservedByModel)
		}
		for id, raw := range originalWeights {
			c, ok := scales[id]
			if !ok {
				if original, found := all[id]; found {
					untested[p.Index] += original.Credit(raw)
				}
				continue
			}
			// Saturate before addition. Overproduction on one model must
			// never replace another model's missing credit.
			vMeasured := min(raw, observed[id])
			vPreserved := min(raw-vMeasured, kept[id])
			expected[p.Index] += c.Credit(raw)
			confirmed[p.Index] += c.Credit(vMeasured + vPreserved)
			measuredOnly[p.Index] += c.Credit(vMeasured)
			preservedCredit[p.Index] += c.Credit(vPreserved)
		}
	}
	updated, ratios := foldEventReadings(group, confirmed, nil, expected, untested, skip)
	return updated, ratios, confirmationTally{measured: measuredOnly, preserved: preservedCredit, expected: expected}
}

func rawByModel(p *types.ActiveParticipant, preserved map[string]map[string]map[string]struct{}) map[string]int64 {
	out := map[string]int64{}
	if p == nil {
		return out
	}
	for i, id := range p.Models {
		if i >= len(p.MlNodes) || p.MlNodes[i] == nil {
			continue
		}
		for _, n := range p.MlNodes[i].MlNodes {
			if n == nil || n.PocWeight <= 0 || preserved != nil && !keeper.IsPreservedNode(preserved[id], p.Index, n.NodeId) {
				continue
			}
			out[id] += min(math.MaxInt64-out[id], n.PocWeight)
		}
	}
	return out
}
