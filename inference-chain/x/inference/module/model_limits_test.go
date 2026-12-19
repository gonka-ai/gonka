package inference

import (
	"testing"

	mathsdk "cosmossdk.io/math"
	"github.com/productscience/inference/x/inference/keeper"
	"github.com/productscience/inference/x/inference/types"
	"github.com/stretchr/testify/require"
)

func TestModelLimitAggregation(t *testing.T) {
	wc := DelegationWeightCalculator{Groups: map[string]*GroupData{
		"base":  {IsInitialGroup: true, Members: []string{"a", "b"}, MemberPocWeights: map[string]int64{"a": 400, "b": 450}, ConsensusKoeff: mathsdk.LegacyOneDec()},
		"light": {Members: []string{"a", "c"}, MemberPocWeights: map[string]int64{"a": 1000, "c": 2000}, ConsensusKoeff: mathsdk.LegacyNewDec(2)},
	}, TotalNetworkWeight: 1000, Params: WeightParams{CapFactor: mathsdk.LegacyMustNewDecFromStr("0.6")}}
	models := []*types.PoCModelConfig{{ModelId: "base"}, {ModelId: "light", MaxWeightShareBps: 1500}}
	a := keeper.NewModelAllocation(models)
	weights, _ := wc.computeConsensusWeights([]string{"light", "base"}, a)
	require.Equal(t, map[string]int64{"a": 450, "b": 450, "c": 100}, weights)
	require.Equal(t, int64(2000), wc.Groups["light"].MemberPocWeights["c"])
	ps := []*types.ActiveParticipant{{Index: "a", Weight: 450, CapWeight: 0}, {Index: "b", Weight: 45, CapWeight: 45}, {Index: "c", Weight: 100, CapWeight: 100}}
	a.Adjust(ps, false, false)
	snapshot := a.Snapshot()
	require.Equal(t, int64(78), snapshot[0].Contributions[0].Weight+snapshot[0].Contributions[1].Weight)
	a.Adjust(ps, true, false)
	require.Equal(t, int64(7), ps[2].CapWeight)
	require.Equal(t, int64(52), snapshot[0].Contributions[1].Weight)
	models[1].MaxWeightShareBps = 0
	require.Nil(t, keeper.NewModelAllocation(models))
}

func TestModelLimitPreservesIndividualCap(t *testing.T) {
	for _, trust := range []bool{false, true} {
		a := keeper.NewModelAllocation([]*types.PoCModelConfig{{ModelId: "light", MaxWeightShareBps: 1500}})
		a.Rows["base"] = map[string]uint64{"a": 550, "b": 150, "c": 150}
		a.Rows["light"] = map[string]uint64{"d": 150}
		var ps []*types.ActiveParticipant
		for id, w := range map[string]int64{"a": 192, "b": 150, "c": 150, "d": 150} {
			ps = append(ps, &types.ActiveParticipant{Index: id, Weight: w, CapWeight: w})
		}
		a.Adjust(ps, trust, true)
		weights := a.Cap(0)
		total := weights["a"] + weights["b"] + weights["c"] + weights["d"]
		require.Positive(t, total)
		require.LessOrEqual(t, 100*weights["a"], 30*total)
		require.LessOrEqual(t, 100*weights["d"], 15*total)
	}
}

func TestModelLimitSlowConvergence(t *testing.T) {
	a := keeper.NewModelAllocation([]*types.PoCModelConfig{{ModelId: "light", MaxWeightShareBps: 3999}})
	a.Rows["light"] = map[string]uint64{"d": 200000, "e": 199999}
	a.Rows["base"] = map[string]uint64{"a": 300000, "b": 300000, "c": 1}
	var ps []*types.ActiveParticipant
	for id, w := range map[string]int64{"a": 300000, "b": 300000, "c": 1, "d": 200000, "e": 199999} {
		ps = append(ps, &types.ActiveParticipant{Index: id, Weight: w})
	}
	a.Adjust(ps, false, true)
	require.True(t, hasPositiveWeight(ps))
	require.Positive(t, a.Rows["light"]["d"])
}

func TestSoleLimitedModelRetriesPreviousMeasurement(t *testing.T) {
	f := newFormationRecoveryFixture(t, noopCollateralKeeper{}, 0, 2)
	baseID := f.modelID
	f.modelID = "light"
	params, err := f.keeper.GetParams(f.ctx)
	require.NoError(t, err)
	params.PocParams.Models = []*types.PoCModelConfig{
		dynamicModel(baseID, nil, dec(1, 0), dec(1, 0), dec(1, 0), 8500),
		dynamicModel(f.modelID, nil, dec(1, 0), dec(1, 0), dec(1, 0), 1500),
	}
	params.PocParams.Models[1].MaxWeightShareBps = 1500
	require.NoError(t, f.keeper.SetParams(f.ctx, params))
	f.keeper.SetModel(f.ctx, &types.Model{Id: f.modelID, ProposedBy: "genesis"})
	setFrozenCoefficientConfig(t, f.keeper, f.ctx, 2, params.PocParams)
	f.addFreshPoC(t, 100)
	require.NoError(t, f.keeper.LatestPocStageRecipe.Set(f.ctx, types.PocStageRecipe{StageHeight: 200, Models: params.PocParams.Models}))
	require.NoError(t, f.module.onEndOfPoCValidationStage(f.ctx, 250, 1000))
	stored, ok := f.keeper.GetActiveParticipants(f.ctx, 2)
	require.True(t, ok)
	require.Equal(t, int64(100), stored.PocStartBlockHeight)
	require.Equal(t, f.veteran, stored.Participants[0].Index)
	root, found := f.keeper.GetEpochGroupData(f.ctx, 2, "")
	require.True(t, found)
	require.Empty(t, root.ModelWeightLimits) // Only the uncapped base model survived.
}

func TestModelLimitLastResort(t *testing.T) {
	for _, tc := range []struct {
		name        string
		fresh       bool
		minHosts    int64
		grace       uint64
		wantFailure bool
	}{
		{"failed fresh round", true, 1, 2, false},
		{"no fresh round", false, 1, 2, false},
		{"insufficient hosts", true, 3, 2, true},
		{"insufficient collateral", false, 1, 0, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFormationRecoveryFixture(t, noopCollateralKeeper{}, tc.minHosts, tc.grace)
			params, err := f.keeper.GetParams(f.ctx)
			require.NoError(t, err)
			params.DelegationParams.InitialModelId = "base"
			params.DelegationParams.CapFactor = types.DecimalFromFloat(.5)
			params.PocParams.Models = []*types.PoCModelConfig{
				dynamicModel("base", nil, dec(1, 0), dec(1, 0), dec(1, 0), 8500),
				dynamicModel(f.modelID, nil, dec(1, 0), dec(1, 0), dec(1, 0), 1500)}
			params.PocParams.Models[1].MaxWeightShareBps = 1500
			require.NoError(t, f.keeper.SetParams(f.ctx, params))
			f.keeper.SetModel(f.ctx, &types.Model{Id: "base", ProposedBy: "genesis"})
			setFrozenCoefficientConfig(t, f.keeper, f.ctx, 2, params.PocParams)
			require.NoError(t, f.keeper.LatestPocStageRecipe.Set(f.ctx, types.PocStageRecipe{StageHeight: 200, Models: params.PocParams.Models}))
			excluded, _ := f.keeper.GetParticipant(f.ctx, f.delegator)
			excluded.Status = types.ParticipantStatus_INVALID
			require.NoError(t, f.keeper.SetParticipant(f.ctx, excluded))
			if tc.fresh {
				f.addFreshPoC(t, 10000)
			}
			err = f.module.onEndOfPoCValidationStage(f.ctx, 250, 1000)
			if tc.wantFailure {
				require.ErrorContains(t, err, "fallback participants have no positive final weight")
				requireNoFormationOutput(t, f)
				return
			}
			require.NoError(t, err)
			reason, ok := fallbackEventReason(f.ctx)
			require.True(t, ok)
			require.Equal(t, "model_limits_suspended", reason)
			stored, ok := f.keeper.GetActiveParticipants(f.ctx, 2)
			require.True(t, ok)
			require.Equal(t, int64(100), stored.PocStartBlockHeight)
			require.Len(t, stored.Participants, 1)
			host := stored.Participants[0]
			require.Equal(t, f.veteran, host.Index)
			require.Equal(t, int64(100), host.Weight)
			require.Equal(t, int64(100), host.CapWeight)
			root, ok := f.keeper.GetEpochGroupData(f.ctx, 2, "")
			require.True(t, ok)
			require.Empty(t, root.ModelWeightLimits)
			frozen, ok, err := f.keeper.GetPocStageRecipe(f.ctx, 200)
			require.NoError(t, err)
			require.True(t, ok)
			require.Equal(t, uint32(1500), frozen.Models[1].MaxWeightShareBps)
		})
	}
}

func TestUnusedModelLimitPreservesZeroTrustRecovery(t *testing.T) {
	f := newFormationRecoveryFixture(t, noopCollateralKeeper{}, 0, 2)
	f.addFreshPoC(t, 100)
	recipe := types.PocStageRecipe{StageHeight: 200, Models: []*types.PoCModelConfig{{ModelId: "unused", MaxWeightShareBps: 1500}}}
	require.NoError(t, f.keeper.LatestPocStageRecipe.Set(f.ctx, recipe))
	require.NoError(t, f.module.onEndOfPoCValidationStage(f.ctx, 250, 1000))
	stored, ok := f.keeper.GetActiveParticipants(f.ctx, 2)
	require.True(t, ok)
	require.Equal(t, int64(200), stored.PocStartBlockHeight)
	require.Equal(t, f.newcomer, stored.Participants[0].Index)
	require.Positive(t, stored.Participants[0].CapWeight)
}

func TestModelLimitMixedHostConvergence(t *testing.T) {
	a := keeper.NewModelAllocation([]*types.PoCModelConfig{{ModelId: "light", MaxWeightShareBps: 4000}})
	a.Rows["base"] = map[string]uint64{"a": 299000, "b": 300000, "c": 2500}
	a.Rows["light"] = map[string]uint64{"a": 1000, "d": 200000, "e": 200000}
	var ps []*types.ActiveParticipant
	for id, w := range map[string]int64{"a": 300000, "b": 300000, "c": 500, "d": 200000, "e": 200000} {
		ps = append(ps, &types.ActiveParticipant{Index: id, Weight: w})
	}
	a.Adjust(ps, false, true)
	var total int64
	for _, p := range ps {
		total += p.Weight
	}
	require.GreaterOrEqual(t, total, int64(500000))
	require.Positive(t, a.Rows["light"]["a"])
	for _, p := range ps {
		require.LessOrEqual(t, 10*p.Weight, 3*total)
	}
	var light uint64
	for _, w := range a.Rows["light"] {
		light += w
	}
	require.LessOrEqual(t, 10*light, 4*uint64(total))
}

func TestModelLimitRecountsPositiveHosts(t *testing.T) {
	for _, tc := range []struct {
		x             uint32
		weight, light int64
	}{{3500, 3, 1}, {3000, 300, 100}} {
		a := keeper.NewModelAllocation([]*types.PoCModelConfig{{ModelId: "x", MaxWeightShareBps: tc.x}, {ModelId: "light", MaxWeightShareBps: 900}})
		a.Rows["x"] = map[string]uint64{"a": uint64(tc.weight)}
		a.Rows["base"] = map[string]uint64{"b": uint64(tc.weight), "c": uint64(tc.weight)}
		a.Rows["light"] = map[string]uint64{"d": uint64(tc.light)}
		ps := []*types.ActiveParticipant{{Index: "a", Weight: tc.weight}, {Index: "b", Weight: tc.weight}, {Index: "c", Weight: tc.weight}, {Index: "d", Weight: tc.light}}
		a.Adjust(ps, false, true)
		require.Positive(t, ps[0].Weight)
		require.Zero(t, ps[3].Weight)
		require.LessOrEqual(t, ps[0].Weight*10000, int64(tc.x)*(ps[0].Weight+ps[1].Weight+ps[2].Weight))
	}
}
