package inference

import (
	"maps"
	"math"
	"slices"

	mathsdk "cosmossdk.io/math"
	"github.com/productscience/inference/x/inference/keeper"
	"github.com/productscience/inference/x/inference/modelshare"
	"github.com/productscience/inference/x/inference/types"
)

// Keep the host/model split only while forming a limited epoch. Raw node
// weights still measure compute for the controller and confirmation PoC.
type modelAllocation struct {
	combined uint64
	reduced  bool
	limits   map[string]uint32
	rows     map[string]map[string]uint64 // model -> host -> credited weight
}

func newModelAllocation(models []*types.PoCModelConfig) *modelAllocation {
	limits := map[string]uint32{}
	for _, m := range models {
		if b := m.GetMaxWeightShareBps(); b > 0 && b < modelshare.Basis {
			limits[m.ModelId] = b
		}
	}
	if len(limits) == 0 {
		return nil
	}
	return &modelAllocation{limits: limits, rows: make(map[string]map[string]uint64)}
}

// addGroup applies the existing absolute group cap before model share limits.
func (a *modelAllocation) addGroup(id string, g *GroupData, cap int64) (int64, mathsdk.LegacyDec, bool) {
	row := make(map[string]uint64, len(g.Members))
	var sum uint64
	scale := mathsdk.LegacyOneDec()
	for _, host := range g.Members {
		value := g.ConsensusKoeff.MulInt64(g.MemberPocWeights[host]).TruncateInt()
		if !value.IsUint64() {
			return 0, scale, false
		}
		row[host] = value.Uint64()
		if row[host] > math.MaxInt64-sum {
			return 0, scale, false
		}
		sum += row[host]
	}
	if cap >= 0 && sum > uint64(cap) {
		scale = mathsdk.LegacyNewDec(cap).Quo(mathsdk.LegacyNewDec(int64(sum)))
		for host, w := range row {
			row[host] = uint64(scale.MulInt64(int64(w)).TruncateInt64())
		}
	}
	for _, w := range row {
		if w > math.MaxInt64-a.combined {
			return 0, scale, false
		}
		a.combined += w
	}
	a.rows[id] = row
	return int64(sum), scale, true
}

func (a *modelAllocation) modelTotal() uint64 {
	totals := map[string]uint64{}
	for id, row := range a.rows {
		for _, w := range row {
			totals[id] += w
		}
	}
	return modelshare.Total(totals, a.limits)
}

func (a *modelAllocation) capModels(total uint64) (map[string]int64, map[string]uint32) {
	weights := map[string]int64{}
	cut := map[string]uint32{}
	for id, row := range a.rows {
		if b := a.limits[id]; b != 0 {
			budget := modelshare.Fraction(total, uint64(b), modelshare.Basis)
			if modelshare.Reduce(row, budget) {
				cut[id] = b
				a.reduced = true
			}
		}
		for host, w := range row {
			weights[host] += int64(w)
		}
	}
	return weights, cut
}

// A host cut and a model cut can alternate for thousands of rounds near
// complementary ceilings. Bound the next total by counting each unit once:
// either against a model just reduced, or against its host.
func (a *modelAllocation) nextTotal(cut map[string]uint32, positive int) uint64 {
	if len(cut) == 0 {
		return a.modelTotal()
	}
	hostLimit := keeper.IndividualPowerBps(positive)
	totals := map[string]uint64{}
	limits := map[string]uint32{}
	for id, row := range a.rows {
		for host, w := range row {
			key, b := "m"+id, cut[id]
			if b == 0 {
				key, b = "h"+host, hostLimit
			}
			totals[key] += w
			limits[key] = b
		}
	}
	if total := modelshare.Total(totals, limits); total > 0 {
		return total
	}
	// Removing the tightest binding models can reduce the host count
	// and relax the individual ceiling for the surviving hosts.
	tightest := slices.Min(slices.Collect(maps.Values(cut)))
	for id, b := range cut {
		if b == tightest {
			clear(a.rows[id])
		}
	}
	return a.modelTotal()
}

// Share collateral and trust reductions proportionally. For a subsequent
// individual cap, spend the cut on overlapping limited work first.
func (a *modelAllocation) capHosts(ps []*types.ActiveParticipant, cut map[string]uint32) {
	for _, p := range ps {
		budget := uint64(max(p.Weight, 0))
		row, overlap := map[string]uint64{}, map[string]uint64{}
		for id, contributions := range a.rows {
			w := contributions[p.Index]
			if w == 0 {
				continue
			}
			if cut[id] != 0 {
				overlap[id] = w
			} else {
				row[id] = w
				budget -= min(budget, w)
			}
		}
		modelshare.Reduce(overlap, budget)
		modelshare.Reduce(row, uint64(max(p.Weight, 0)))
		maps.Copy(row, overlap)
		for id, w := range row {
			a.rows[id][p.Index] = w
		}
	}
}

func (a *modelAllocation) adjust(ps []*types.ActiveParticipant, checkPower bool) {
	powers := ps
	// Every pass either finishes or removes at least one unit. A host
	// cut can tighten a model ceiling and vice versa.
	var cut map[string]uint32
	for {
		a.capHosts(powers, cut)
		positive := 0
		for _, p := range powers {
			if p.Weight > 0 {
				positive++
			}
		}
		weights, reduced := a.capModels(a.nextTotal(cut, positive))
		changed := false
		for _, p := range powers {
			changed = changed || p.Weight != weights[p.Index]
			p.Weight = weights[p.Index]
		}
		if !checkPower || !changed {
			break
		}
		powers, _ = keeper.ApplyPowerCappingForWeights(powers)
		cut = reduced
	}
	for i, p := range ps {
		p.Weight = powers[i].Weight
	}
}

func (a *modelAllocation) snapshot() []*types.ModelWeightLimit {
	if a == nil {
		return nil
	}
	var result []*types.ModelWeightLimit
	for _, id := range slices.Sorted(maps.Keys(a.limits)) {
		limit := &types.ModelWeightLimit{ModelId: id, ShareBps: a.limits[id]}
		row := a.rows[id]
		for _, host := range slices.Sorted(maps.Keys(row)) {
			if row[host] > 0 {
				limit.Contributions = append(limit.Contributions, &types.ModelWeightContribution{Participant: host, Weight: int64(row[host])})
			}
		}
		result = append(result, limit)
	}
	return result
}
