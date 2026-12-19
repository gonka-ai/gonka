package keeper

import (
	"context"
	"maps"
	"math"
	"slices"

	mathsdk "cosmossdk.io/math"
	"github.com/productscience/inference/x/inference/modelshare"
	"github.com/productscience/inference/x/inference/types"
)

// Keep the host/model split only while forming a limited epoch. Raw node
// weights still measure compute for the controller and confirmation PoC.
type ModelAllocation struct {
	combined int64
	limits   map[string]uint32
	Rows     map[string]map[string]uint64 // model -> host -> credited weight
}

func NewModelAllocation(models []*types.PoCModelConfig) *ModelAllocation {
	limits := map[string]uint32{}
	for _, m := range models {
		if b := m.GetMaxWeightShareBps(); b > 0 && b < modelshare.Basis {
			limits[m.ModelId] = b
		}
	}
	if len(limits) == 0 {
		return nil
	}
	return &ModelAllocation{limits: limits, Rows: make(map[string]map[string]uint64)}
}

// AddGroup applies the existing absolute group cap before model share limits.
// Both epoch formation and GPU estimates must truncate at the same points.
func (a *ModelAllocation) AddGroup(id string, raw map[string]int64, coeff mathsdk.LegacyDec, cap int64) (int64, mathsdk.LegacyDec, bool) {
	row := make(map[string]uint64, len(raw))
	var sum int64
	scale := mathsdk.LegacyOneDec()
	for host, count := range raw {
		value := coeff.MulInt64(count).TruncateInt()
		if !value.IsInt64() || value.IsNegative() || value.Int64() > math.MaxInt64-sum {
			return 0, scale, false
		}
		row[host] = value.Uint64()
		sum += value.Int64()
	}
	if cap >= 0 && sum > cap {
		scale = mathsdk.LegacyNewDec(cap).Quo(mathsdk.LegacyNewDec(sum))
		for host, w := range row {
			row[host] = uint64(scale.MulInt64(int64(w)).TruncateInt64())
		}
	}
	for _, w := range row {
		if int64(w) > math.MaxInt64-a.combined {
			return 0, scale, false
		}
		a.combined += int64(w)
	}
	a.Rows[id] = row
	return sum, scale, true
}

func (a *ModelAllocation) Cap(hostLimit uint32) map[string]int64 {
	return a.capWeights(hostLimit, nil)
}

func (a *ModelAllocation) capWeights(hostLimit uint32, binding map[string]bool) map[string]int64 {
	// Partition work into limited models and each host's remaining work.
	// Both are bounded shares of the same total. Solving these together
	// avoids slow alternating cuts when a host and a model nearly fill it.
	totals := map[string]uint64{}
	limits := map[string]uint32{}
	for id, row := range a.Rows {
		for host, w := range row {
			key, b := "m"+id, a.limits[id]
			if b == 0 || (len(binding) > 0 && !binding[id]) {
				key, b = "h"+host, hostLimit
			}
			totals[key] += w
			limits[key] = b
		}
	}
	total := modelshare.Total(totals, limits)
	if total == 0 && hostLimit > 0 {
		// Losing a host can relax the individual ceiling. Remove only the
		// tightest binding model(s) before recounting positive hosts.
		tightest := uint32(modelshare.Basis)
		for id := range binding {
			tightest = min(tightest, a.limits[id])
		}
		for id := range binding {
			if a.limits[id] == tightest {
				clear(a.Rows[id])
			}
		}
		clear(binding)
		return a.capWeights(0, binding)
	}
	clear(binding)
	result := map[string]int64{}
	for id, row := range a.Rows {
		if b := a.limits[id]; b > 0 {
			budget := modelshare.Fraction(total, uint64(b), modelshare.Basis)
			if binding != nil {
				var sum uint64
				for _, w := range row {
					sum += w
				}
				if sum > budget {
					binding[id] = true
				}
			}
			modelshare.Reduce(row, budget)
		}
		for host, w := range row {
			result[host] += int64(w)
		}
	}
	return result
}

// Spread each participant-level reduction across its models before checking
// the new denominator. No participant or model can gain from a reduction.
func (a *ModelAllocation) Reconcile(ctx context.Context, k Keeper, ps []*types.ActiveParticipant, trust bool) {
	if a == nil || len(a.limits) == 0 {
		return
	}
	limit := k.GetMaxIndividualPowerPercentage(ctx)
	a.Adjust(ps, trust, limit != nil && !limit.ToDecimal().IsZero())
}

func (a *ModelAllocation) Adjust(ps []*types.ActiveParticipant, trust, checkPower bool) {
	powers := make([]*types.ActiveParticipant, len(ps))
	for i, p := range ps {
		w := p.Weight
		if trust {
			w = p.CapWeight
		}
		powers[i] = &types.ActiveParticipant{Index: p.Index, Weight: w}
	}
	// Charge any new host cut against limited work first. The same cut
	// then helps satisfy both ceilings when they nearly sum to 100%.
	binding := map[string]bool{}
	for a.adjustOnce(powers, checkPower, binding) && checkPower {
		capped, changed := ApplyPowerCappingForWeights(powers)
		if !changed {
			// The smaller total can make a previously inactive model limit bind.
			continue
		}
		for i, p := range capped {
			cut := powers[i].Weight - p.Weight
			if cut <= 0 {
				continue
			}
			limited := map[string]uint64{}
			var total uint64
			for id := range binding {
				if w := a.Rows[id][p.Index]; w > 0 {
					limited[id] = w
					total += w
				}
			}
			modelshare.Reduce(limited, total-min(total, uint64(cut)))
			for id, w := range limited {
				a.Rows[id][p.Index] = w
			}
		}
		powers = capped
	}
	for i, p := range ps {
		if trust {
			p.CapWeight = powers[i].Weight
		} else {
			p.Weight = powers[i].Weight
		}
	}
}

func (a *ModelAllocation) adjustOnce(ps []*types.ActiveParticipant, checkPower bool, binding map[string]bool) bool {
	byHost := map[string]map[string]uint64{}
	for id, row := range a.Rows {
		for host, w := range row {
			if byHost[host] == nil {
				byHost[host] = map[string]uint64{}
			}
			byHost[host][id] = w
		}
	}
	for _, p := range ps {
		row := byHost[p.Index]
		modelshare.Reduce(row, uint64(max(p.Weight, 0)))
		for id, v := range row {
			a.Rows[id][p.Index] = v
		}
	}
	var hostLimit uint32
	if checkPower && len(binding) > 0 {
		positive := 0
		for _, p := range ps {
			if p.Weight > 0 {
				positive++
			}
		}
		hostLimit = IndividualPowerBps(positive)
	}
	weights := a.capWeights(hostLimit, binding)
	changed := false
	for _, p := range ps {
		changed = changed || p.Weight != weights[p.Index]
		p.Weight = weights[p.Index]
	}
	return changed
}

func (a *ModelAllocation) Snapshot() []*types.ModelWeightLimit {
	if a == nil {
		return nil
	}
	var result []*types.ModelWeightLimit
	for _, id := range slices.Sorted(maps.Keys(a.limits)) {
		limit := &types.ModelWeightLimit{ModelId: id, ShareBps: a.limits[id]}
		row := a.Rows[id]
		for _, host := range slices.Sorted(maps.Keys(row)) {
			if row[host] > 0 {
				limit.Contributions = append(limit.Contributions, &types.ModelWeightContribution{Participant: host, Weight: int64(row[host])})
			}
		}
		result = append(result, limit)
	}
	return result
}
