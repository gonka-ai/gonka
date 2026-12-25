package inference

import (
	"maps"
	"math"
	"math/big"
	"math/rand"
	"slices"
	"testing"

	mathsdk "cosmossdk.io/math"
	"github.com/productscience/inference/x/inference/keeper"
	"github.com/productscience/inference/x/inference/types"
	"github.com/stretchr/testify/require"
)

func capTestHosts(weights map[string]int64) {
	var ps []*types.ActiveParticipant
	for id, w := range weights {
		ps = append(ps, &types.ActiveParticipant{Index: id, Weight: w})
	}
	capped, _ := keeper.ApplyPowerCappingForWeights(ps)
	for _, p := range capped {
		weights[p.Index] = p.Weight
	}
}

func testModelLimits(groups []GroupSummary, adjust func(string, int64) int64, capHosts func(map[string]int64)) (modelLimitResult, error) {
	weights := map[string]int64{}
	for i, g := range groups {
		groups[i].RawTotal = 0
		for id, w := range g.WeightByParticipant {
			groups[i].RawTotal += w
			weights[id] += g.Scale.MulInt64(w).TruncateInt64()
		}
	}
	if adjust == nil {
		return limitModelWeights(groups, weights, nil)
	}
	apply := func(ws map[string]int64) error {
		for id, w := range ws {
			ws[id] = adjust(id, w)
		}
		capHosts(ws)
		return nil
	}
	_ = apply(weights)
	return limitModelWeights(groups, weights, apply)
}

func positive(weights map[string]int64) int {
	n := 0
	for _, w := range weights {
		if w > 0 {
			n++
		}
	}
	return n
}

func tier(n int) uint32                { return []uint32{10000, 10000, 5000, 4000, 3000}[min(n, 4)] }
func identity(_ string, w int64) int64 { return w }

func row(bps uint32, w ...int64) GroupSummary {
	m := GroupSummary{MaxWeightShareBps: bps, Scale: mathsdk.LegacyOneDec(), WeightByParticipant: map[string]int64{}}
	for i, v := range w {
		m.WeightByParticipant[string(rune('a'+i))] = v
	}
	return m
}

func TestStages(t *testing.T) {
	m := []GroupSummary{row(0, 85, 85, 85, 85), row(1500, 0, 0, 0, 0, 200, 200, 200)}
	poc, err := testModelLimits(m, nil, nil)
	require.NoError(t, err)
	require.EqualValues(t, 400, poc.Total)
	real, err := testModelLimits(poc.Models, identity, capTestHosts)
	require.NoError(t, err)
	require.True(t, real.Reduced)
	calls := 0
	caps := row(0, 42, 42, 43, 43, 20, 20, 20)
	trust, err := testModelLimits(real.Models, func(id string, w int64) int64 { calls++; return min(w, caps.WeightByParticipant[id]) }, capTestHosts)
	require.NoError(t, err)
	require.Equal(t, 3*7, calls)
	require.EqualValues(t, 227, trust.Ordinary)
	require.EqualValues(t, 170, trust.Base)
	require.EqualValues(t, 197, trust.Total)
	require.EqualValues(t, 9, trust.Weights["e"])
	require.EqualValues(t, 19, real.Models[1].Scale.MulInt64(200).TruncateInt64())
	require.EqualValues(t, 19, real.Weights["e"])
	require.EqualValues(t, 200, m[1].WeightByParticipant["e"])
}

func TestSmallBase(t *testing.T) {
	for _, tc := range []struct {
		base, light GroupSummary
		total       int64
	}{
		{row(0, 100, 100, 100), row(1500, 0, 0, 0, 1), 300},
		{row(0, 1000000, 1000000, 1), row(1500, 0, 0, 0, 1000000, 1000000, 1000000, 1000000, 1000000), 5},
		{row(0, 300000, 300000, 1), row(3999, 0, 0, 0, 200000, 199999), 5},
		{row(0), row(1500, 100), 0},
		{row(0, 1), row(1500, 0, 100), 1},
		{row(5000, 100), row(5000, 0, 100), 200},
	} {
		result, err := testModelLimits([]GroupSummary{tc.base, tc.light}, identity, capTestHosts)
		require.NoError(t, err)
		require.Equal(t, tc.total, result.Total)
	}
}

func TestZeroBaseMixedHosts(t *testing.T) {
	// Each host retains one unit. Each model receives 1/3 + 2/3.
	got, err := testModelLimits([]GroupSummary{row(5000, 1, 2), row(5000, 2, 1)},
		func(_ string, w int64) int64 { return min(1, w) }, capTestHosts)
	require.NoError(t, err)
	require.EqualValues(t, 2, got.Total)

	// A fraction less than 10^-18 above the limit must still fail.
	got, err = testModelLimits([]GroupSummary{row(5000, 1<<60+1), row(5000, 1<<60)},
		func(_ string, w int64) int64 { return min(1, w) }, capTestHosts)
	require.NoError(t, err)
	require.Zero(t, got.Total)
}

func TestBoundaries(t *testing.T) {
	// Both budgets can exceed int64 before the scale is clamped.
	for _, adjusted := range []bool{false, true} {
		budget := modelWeightBudget(math.MaxInt64-2, 9999, adjusted)
		require.True(t, budget.GT(mathsdk.NewInt(math.MaxInt64)))
	}
	got, err := testModelLimits([]GroupSummary{row(0, math.MaxInt64-2), row(9999, 1), row(1, 1)}, nil, nil)
	require.NoError(t, err)
	require.EqualValues(t, math.MaxInt64, got.Total)
	// Nine contributions of 1/3 meet 15% of 20 exactly.
	m := []GroupSummary{row(0), row(1500)}
	for i := range 20 {
		id := string(rune('a' + i))
		m[0].WeightByParticipant[id] = 4
		if i < 9 {
			m[0].WeightByParticipant[id] = 2
			m[1].WeightByParticipant[id] = 1
		}
	}
	weights := make(map[string]int64)
	for id := range m[0].WeightByParticipant {
		weights[id] = 1
	}
	ordinary := modelLimitResult{Models: m, Weights: weights, Total: 20}
	require.True(t, ordinary.withinLimits())
	r, err := testModelLimits(m, func(_ string, w int64) int64 { return min(w, 1) }, capTestHosts)
	require.NoError(t, err)
	require.True(t, r.Reduced)
	require.EqualValues(t, 20, r.Total)
}

func TestHostCeilingExhaustive(t *testing.T) {
	weights := map[string]int64{}
	var walk func(int, int64)
	walk = func(n int, start int64) {
		if n > 0 {
			b := tier(positive(weights))
			c := maps.Clone(weights)
			capTestHosts(c)
			var brute int64
			for i := int64(0); i <= 7; i++ {
				var total int64
				for _, w := range weights {
					total += min(w, i)
				}
				if i*10000 <= int64(b)*total {
					brute = i
				}
			}
			for id, w := range weights {
				require.Equal(t, min(w, brute), c[id])
			}
		}
		if n >= 7 {
			return
		}
		id := string(rune('a' + n))
		for w := start; w <= 7; w++ {
			weights[id] = w
			walk(n+1, w)
		}
		delete(weights, id)
	}
	walk(0, 0)
}

// Exact fractions are an independent oracle for the fixed-precision check.
func TestRandomLimits(t *testing.T) {
	rng := rand.New(rand.NewSource(2541))
	for range 3000 {
		n := rng.Intn(13) + 1
		m := make([]GroupSummary, 2+rng.Intn(4))
		ceilings := row(0)
		for i := range m {
			m[i] = row(uint32(1 + rng.Intn(9999)))
			for j := range n {
				id := string(rune('a' + j))
				if rng.Intn(3) != 0 {
					m[i].WeightByParticipant[id] = rng.Int63n(1000000)
				}
				ceilings.WeightByParticipant[id] = rng.Int63n(500000)
			}
		}
		m[0].MaxWeightShareBps = 0
		for stage := range 3 {
			calls := 0
			var adjust func(string, int64) int64
			var hostLimit func(map[string]int64)
			if stage > 0 {
				adjust = func(id string, w int64) int64 { calls++; return min(w, ceilings.WeightByParticipant[id]) }
				hostLimit = capTestHosts
			}
			got, err := testModelLimits(m, adjust, hostLimit)
			require.NoError(t, err)
			require.LessOrEqual(t, calls, 3*n)
			require.GreaterOrEqual(t, got.Total, got.Base)
			if stage > 0 {
				base, err := testModelLimits(m[:1], adjust, hostLimit)
				require.NoError(t, err)
				for id, w := range base.Weights {
					require.GreaterOrEqual(t, got.Weights[id], w)
				}
			}
			sums := make([]big.Rat, len(m))
			for id, w := range got.Weights {
				if stage > 0 {
					require.LessOrEqual(t, w*10000, int64(tier(positive(got.Weights)))*got.Total)
				}
				if w == 0 {
					continue
				}
				var total int64
				for _, model := range got.Models {
					total += model.Scale.MulInt64(model.WeightByParticipant[id]).TruncateInt64()
				}
				require.LessOrEqual(t, w, total)
				for j, model := range got.Models {
					v := model.Scale.MulInt64(model.WeightByParticipant[id]).TruncateInt64()
					sums[j].Add(&sums[j], big.NewRat(v*w, total))
				}
			}
			for j, model := range got.Models {
				if model.MaxWeightShareBps > 0 {
					require.LessOrEqual(t, sums[j].Cmp(big.NewRat(int64(model.MaxWeightShareBps)*got.Total, 10000)), 0)
				}
			}
			slices.Reverse(m)
			onceMore, err := testModelLimits(m, adjust, hostLimit)
			require.NoError(t, err)
			require.Equal(t, got.Weights, onceMore.Weights)
			m = got.Models
			if stage == 1 {
				ceilings.WeightByParticipant = got.Weights
			}
		}
	}
}

func TestCreditScaleRoundsDownBeforeHostCredit(t *testing.T) {
	// The 15% budget is 9. Truncating 9/27 to 18 decimals gives 2 per host.
	got, err := testModelLimits([]GroupSummary{row(0, 51), row(1500, 9, 9, 9)}, nil, nil)
	require.NoError(t, err)
	s := got.Models[1].Scale
	require.True(t, mathsdk.LegacyOneDec().QuoInt64(3).Equal(s))
	require.EqualValues(t, 0, s.MulInt64(3).TruncateInt64())
	require.EqualValues(t, 2, s.MulInt64(9).TruncateInt64())
	require.EqualValues(t, 57, got.Total)

	// A one-unit budget may be smaller than the lowest representable scale.
	got, err = testModelLimits([]GroupSummary{row(0, 6), row(1500, math.MaxInt64-6)}, nil, nil)
	require.NoError(t, err)
	require.True(t, got.Models[1].Scale.IsZero())
	require.EqualValues(t, 6, got.Total)
}

func TestRealModelLimitAfterBaseCut(t *testing.T) {
	for _, tc := range []struct{ base, light, cut, wantLight int64 }{
		// Each row starts at 15% with four base hosts and three light hosts.
		{85, 20, 0, 19},
		{85, 20, 1, 19},
		{850_000, 200_000, 0, 191_234},
		{850_000, 200_000, 1, 191_234},
	} {
		b, l := tc.base, tc.light
		models := []GroupSummary{row(0, b, b, b, b), row(1500, 0, 0, 0, 0, l, l, l)}
		real, err := testModelLimits(models, func(id string, w int64) int64 {
			if id == "a" {
				return w - tc.cut
			}
			return w
		}, capTestHosts)
		require.NoError(t, err)
		want := row(0, b-tc.cut, b, b, b, tc.wantLight, tc.wantLight, tc.wantLight)
		require.Equal(t, want.WeightByParticipant, real.Weights)
		require.Equal(t, 4*b-tc.cut+3*tc.wantLight, real.Total)
	}
}

func TestSmallNetworkKeepsMixedHostCredit(t *testing.T) {
	models := []GroupSummary{row(0, 95, 95, 95), row(500, 5, 5, 5)}
	real, err := testModelLimits(models, identity, capTestHosts)
	require.NoError(t, err)
	require.Equal(t, row(0, 99, 99, 99).WeightByParticipant, real.Weights)
	require.True(t, real.Reduced)
}

func TestHostFloorEvenWhenTotalIncreases(t *testing.T) {
	// Six hosts trigger the 30% cap. Each base host drops from 100 to 99
	// even though the total grows from 300 to 330.
	groups := []GroupSummary{row(0, 100, 100, 100), row(1500, 0, 0, 0, 11, 11, 11)}
	got, err := testModelLimits(groups, identity, capTestHosts)
	require.NoError(t, err)
	require.EqualValues(t, 330, got.Ordinary)
	require.Equal(t, row(0, 100, 100, 100, 0, 0, 0).WeightByParticipant, got.Weights)
	require.True(t, got.Models[1].Scale.IsZero())
}

func TestMixedHostsWithTwoLimits(t *testing.T) {
	// Host a has no room for more weight. Other hosts can add weight.
	groups := []GroupSummary{row(0, 100, 100, 100, 100), row(1500, 100, 0, 0, 0, 100), row(1000, 100, 0, 0, 0, 0, 100)}
	got, err := testModelLimits(groups, func(id string, w int64) int64 {
		if id == "a" {
			return min(w, 100)
		}
		return w
	}, capTestHosts)
	require.NoError(t, err)
	require.Equal(t, row(0, 100, 100, 100, 100, 33, 21).WeightByParticipant, got.Weights)
	require.True(t, got.withinLimits())
}
