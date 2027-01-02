package inference

import (
	"errors"
	"math"
	"strings"
	"testing"

	"cosmossdk.io/collections"
	mathsdk "cosmossdk.io/math"
	sdk "github.com/cosmos/cosmos-sdk/types"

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
	ordinary, rows, err := wc.ComputeConsensusWeights([]string{"light", "base"}, modelLimits(models))
	require.NoError(t, err)
	got, err := limitModelWeights(rows, ordinary, nil)
	require.NoError(t, err)
	require.Equal(t, map[string]int64{"a": 450, "b": 450, "c": 100}, got.Weights)
	require.EqualValues(t, 2000, wc.Groups["light"].MemberPocWeights["c"])
	for _, disabled := range []uint32{0, 10_000} {
		models[1].MaxWeightShareBps = disabled
		require.Empty(t, modelLimits(models))
	}
}

func TestSoleLimitedModelRetriesPreviousMeasurement(t *testing.T) {
	for _, seedless := range []bool{false, true} {
		name := "fresh light model only"
		if seedless {
			name = "preserved base host without a new seed"
		}
		t.Run(name, func(t *testing.T) {
			f := newFormationRecoveryFixture(t, noopCollateralKeeper{}, 1, 2)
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
			if seedless {
				root, found := f.keeper.GetEpochGroupData(f.ctx, 1, "")
				require.True(t, found)
				root.ValidationWeights[1].MemberAddress = f.newcomer
				f.keeper.SetEpochGroupData(f.ctx, root)
				require.NoError(t, f.keeper.SetHardwareNodes(f.ctx, &types.HardwareNodes{
					Participant:   f.newcomer,
					HardwareNodes: []*types.HardwareNode{{LocalId: f.newcomer + "-node", Models: []string{f.modelID}}},
				}))
				require.NoError(t, f.keeper.SetPreservedNodesSnapshot(f.ctx, types.PreservedNodesSnapshot{
					EpisodeAnchorHeight: 200,
					ModelPreservedNodes: []*types.ModelPreservedNodes{{ModelId: baseID,
						Participants: []*types.ParticipantPreservedNodes{{ParticipantId: f.veteran, NodeIds: []string{"veteran-node"}}}}},
				}))
				addr, err := sdk.AccAddressFromBech32(f.veteran)
				require.NoError(t, err)
				require.NoError(t, f.keeper.RandomSeeds.Remove(f.ctx, collections.Join(uint64(2), addr)))
			}
			f.addFreshPoC(t, 100)
			require.NoError(t, f.keeper.LatestPocStageRecipe.Set(f.ctx, types.PocStageRecipe{StageHeight: 200, Models: params.PocParams.Models}))
			require.NoError(t, f.module.onEndOfPoCValidationStage(f.ctx, 250, 1000))
			stored, ok := f.keeper.GetActiveParticipants(f.ctx, 2)
			require.True(t, ok)
			require.Equal(t, int64(100), stored.PocStartBlockHeight)
			require.NotEmpty(t, stored.Participants)
			require.Equal(t, f.veteran, stored.Participants[0].Index)
			require.NotNil(t, stored.Participants[0].Seed)
			require.Positive(t, stored.Participants[0].CapWeight)
			root, found := f.keeper.GetEpochGroupData(f.ctx, 2, "")
			require.True(t, found)
			require.Len(t, root.ValidationWeights, len(stored.Participants))
			require.Equal(t, f.veteran, root.ValidationWeights[0].MemberAddress)
			require.Positive(t, root.ValidationWeights[0].Weight)
			for _, scale := range root.ConfirmationWeightScales {
				require.Nil(t, scale.CreditScale)
			}
		})
	}
}

// Test flow:
// 1. Enable a limit while the uncapped model has a live confirmed host.
// 2. Freeze the recipe, then remove that host's confirmed weight.
// 3. Run formation and verify neither the fresh round nor recovery seats a group.
func TestAcceptedModelLimitStillAppliesAfterConfirmationLoss(t *testing.T) {
	fixture := newFormationRecoveryFixture(t, noopCollateralKeeper{}, 1, 2)
	params, err := fixture.keeper.GetParams(fixture.ctx)
	require.NoError(t, err)
	const lightModel = "light"
	base := types.DefaultPoCModelConfig()
	base.ModelId = fixture.modelID
	base.Schemes[0].DynamicCoefficient.TargetShareBps = 8500
	light := types.DefaultPoCModelConfig()
	light.ModelId = lightModel
	light.Schemes[0].DynamicCoefficient.TargetShareBps = 1500
	light.MaxWeightShareBps = 1500
	params.PocParams.Models = []*types.PoCModelConfig{base, light}
	fixture.keeper.SetModel(fixture.ctx, &types.Model{Id: lightModel, ProposedBy: "genesis"})
	root, found := fixture.keeper.GetEpochGroupData(fixture.ctx, fixture.currentEpoch.Index, "")
	require.True(t, found)
	root.SubGroupModels = append(root.SubGroupModels, lightModel)
	root.ConfirmationWeightScales = append(root.ConfirmationWeightScales, &types.ConfirmationWeightScale{ModelId: lightModel})
	fixture.keeper.SetEpochGroupData(fixture.ctx, root)
	fixture.keeper.SetEpochGroupData(fixture.ctx, types.EpochGroupData{
		EpochIndex: fixture.currentEpoch.Index,
		ModelId:    lightModel,
		ValidationWeights: []*types.ValidationWeight{{
			MemberAddress: fixture.delegator,
			MlNodes:       []*types.MLNodeInfo{{NodeId: fixture.delegator + "-node", PocWeight: 49}},
		}},
	})
	_, err = keeper.NewMsgServerImpl(fixture.keeper).UpdateParams(fixture.ctx, &types.MsgUpdateParams{
		Authority: fixture.keeper.GetAuthority(),
		Params:    params,
	})
	require.NoError(t, err)
	setFrozenCoefficientConfig(t, fixture.keeper, fixture.ctx, fixture.upcomingEpoch.Index, params.PocParams)
	require.NoError(t, fixture.keeper.LatestPocStageRecipe.Set(fixture.ctx, types.PocStageRecipe{
		StageHeight: fixture.upcomingEpoch.PocStartBlockHeight,
		Models:      params.PocParams.Models,
	}))

	for _, weight := range root.ValidationWeights {
		if weight.MemberAddress == fixture.veteran {
			weight.ConfirmationWeight = 0
		}
	}
	fixture.keeper.SetEpochGroupData(fixture.ctx, root)
	fixture.modelID = lightModel
	require.NoError(t, fixture.keeper.SetHardwareNodes(fixture.ctx, &types.HardwareNodes{
		Participant: fixture.newcomer,
		HardwareNodes: []*types.HardwareNode{{
			LocalId: fixture.newcomer + "-node",
			Models:  []string{lightModel},
		}},
	}))
	fixture.addFreshPoC(t, 100)

	err = fixture.module.onEndOfPoCValidationStage(fixture.ctx, 250, 1000)
	require.ErrorContains(t, err, "fallback participants have no positive final weight")
	requireNoFormationOutput(t, fixture)
}

func TestModelLimitRejectsUncappedCarry(t *testing.T) {
	for _, tc := range []struct {
		name     string
		fresh    bool
		minHosts int64
		grace    uint64
	}{
		{"failed fresh round", true, 1, 2},
		{"no fresh round", false, 1, 2},
		{"insufficient hosts", true, 3, 2},
		{"insufficient collateral", false, 1, 0},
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
			require.ErrorContains(t, err, "fallback participants have no positive final weight")
			requireNoFormationOutput(t, f)
			for _, event := range f.ctx.EventManager().Events() {
				require.NotEqual(t, "model_weight_limited", event.Type)
			}
			frozen, ok, err := f.keeper.GetPocStageRecipe(f.ctx, 200)
			require.NoError(t, err)
			require.True(t, ok)
			require.Equal(t, uint32(1500), frozen.Models[1].MaxWeightShareBps)
		})
	}
}

func TestLimitedFormationCanonicalizesStoredKeys(t *testing.T) {
	for _, fresh := range []bool{true, false} {
		for _, size := range []int{255, 256} {
			f := newFormationRecoveryFixture(t, noopCollateralKeeper{}, 0, 2)
			recipe := types.PocStageRecipe{StageHeight: 200, Models: []*types.PoCModelConfig{{ModelId: f.modelID}, {ModelId: "light", MaxWeightShareBps: 1500}}}
			require.NoError(t, f.keeper.LatestPocStageRecipe.Set(f.ctx, recipe))
			host := f.veteran
			if fresh {
				host = f.newcomer
				f.addFreshPoC(t, 100)
			}
			p, found := f.keeper.GetParticipant(f.ctx, host)
			require.True(t, found)
			key := p.ValidatorKey
			p.ValidatorKey += strings.Repeat("\n", size-len(key))
			require.NoError(t, f.keeper.SetParticipant(f.ctx, p))
			require.NoError(t, f.module.onEndOfPoCValidationStage(f.ctx, 250, 1000))
			active, found := f.keeper.GetActiveParticipants(f.ctx, 2)
			require.True(t, found)
			require.NotEmpty(t, active.Participants)
			require.Equal(t, host, active.Participants[0].Index)
			require.Equal(t, key, active.Participants[0].ValidatorKey)
		}
	}
	require.Empty(t, eligibleLimitParticipants([]*types.ActiveParticipant{{Seed: &types.RandomSeed{}, ValidatorKey: "invalid"}}))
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

func TestNonbindingLimitPreservesZeroTrustRecovery(t *testing.T) {
	f := newFormationRecoveryFixture(t, noopCollateralKeeper{}, 0, 2)
	params, err := f.keeper.GetParams(f.ctx)
	require.NoError(t, err)
	prev := &previousConfirmedWeights{epochIndex: 1, totalWeight: 100, weights: map[string]int64{f.veteran: 100}}
	wc := &DelegationWeightCalculator{Groups: map[string]*GroupData{
		"base":  {IsInitialGroup: true, Members: []string{f.newcomer}, MemberPocWeights: map[string]int64{f.newcomer: 90}, ConsensusKoeff: mathsdk.LegacyOneDec()},
		"light": {Members: []string{f.newcomer}, MemberPocWeights: map[string]int64{f.newcomer: 1000}, ConsensusKoeff: mathsdk.LegacyOneDec()},
	}, TotalNetworkWeight: 100, Params: WeightParams{CapFactor: mathsdk.LegacyMustNewDecFromStr("0.1")}}
	state := &epochParticipationState{calculator: wc, eligibleModels: []string{"base", "light"}}
	for _, bps := range []uint32{0, 1500} {
		ps := []*types.ActiveParticipant{{Index: f.newcomer}}
		a := modelLimits([]*types.PoCModelConfig{{ModelId: "light", MaxWeightShareBps: bps}})
		result, err := f.module.calculateEpochWeights(f.ctx, ps, params, f.upcomingEpoch, prev, state, a)
		require.NoError(t, err)
		require.NoError(t, result.collateralErr)
		require.True(t, result.usableAfter(false))
		require.False(t, result.usableAfter(true))
		require.Equal(t, int64(100), result.participants[0].Weight)
		require.Equal(t, int64(100), result.participants[0].CapWeight)
		if bps == 0 {
			require.Empty(t, result.scales)
		} else {
			// The existing group cap alone cuts 1,000 to 10, below 15%.
			require.EqualValues(t, 10, result.scales["light"].MulInt64(1000).TruncateInt64())
			require.EqualValues(t, 90, result.scales["base"].MulInt64(90).TruncateInt64())
		}
	}
}

func TestModelWeightOverflow(t *testing.T) {
	g := &GroupData{Members: []string{"a", "b"}, MemberPocWeights: map[string]int64{"a": math.MaxInt64, "b": 1}, ConsensusKoeff: mathsdk.LegacyOneDec()}
	wc := DelegationWeightCalculator{Groups: map[string]*GroupData{"base": g}}
	_, _, err := wc.ComputeConsensusWeights([]string{"base"}, nil)
	require.Error(t, err)
	g.Members = []string{"a"}
	g.ConsensusKoeff = mathsdk.LegacyNewDec(2)
	_, _, err = wc.ComputeConsensusWeights([]string{"base"}, nil)
	require.ErrorContains(t, err, "invalid model weight for base")

	g.ConsensusKoeff = mathsdk.LegacyOneDec()
	g.IsInitialGroup = true
	wc.Groups["other"] = g
	_, _, err = wc.ComputeConsensusWeights([]string{"base", "other"}, nil)
	require.Error(t, err)
}

func TestScaledConfirmation(t *testing.T) {
	participant := func(base, light int64) *types.ActiveParticipant {
		return &types.ActiveParticipant{Index: "host", Models: []string{"base", "light"}, MlNodes: []*types.ModelMLNodes{
			{MlNodes: []*types.MLNodeInfo{{PocWeight: base}}},
			{MlNodes: []*types.MLNodeInfo{{PocWeight: light, NodeId: "a"}}},
		}}
	}
	scales := []*types.ConfirmationWeightScale{
		{ModelId: "base", CreditScale: dec(1, 0)},
		{ModelId: "light", EffectiveCoefficient: dec(2, -1), CreditScale: dec(75, -3)},
	}
	active := []*types.ActiveParticipant{participant(85, 1000)}
	expected := types.ConfirmationWeightOfParticipant(active[0], scales)
	require.EqualValues(t, 100, expected)
	for _, tt := range []struct {
		base, light int64
		covered     int
		want        int64
	}{
		{85, 1000, 2, 80}, {85, 0, 2, 68}, {0, 100000, 2, 12}, {0, 0, 1, 12}, {85, 0, 1, 80},
	} {
		vw := &types.ValidationWeight{MemberAddress: "host", Weight: 80, ConfirmationWeight: expected}
		group := &types.EpochGroupData{ConfirmationWeightScales: scales, ValidationWeights: []*types.ValidationWeight{vw}}
		observed := []*types.ActiveParticipant{participant(tt.base, tt.light)}
		foldConfirmation(group, active, observed, nil, scales[:tt.covered], nil)
		require.Equal(t, tt.want, types.EffectiveConfirmedWeight(80, vw.ConfirmationWeight, expected))
		updated, _, _ := foldConfirmation(group, active, active, nil, scales, nil)
		require.False(t, updated)
	}
	scales[1].EffectiveCoefficient = dec(1, 0)
	scales[1].CreditScale = dec(4, -1)
	p := participant(0, 1)
	p.MlNodes[1].MlNodes = append(p.MlNodes[1].MlNodes, &types.MLNodeInfo{PocWeight: 2, NodeId: "b"})
	kept := &types.PreservedNodesSnapshot{ModelPreservedNodes: []*types.ModelPreservedNodes{{ModelId: "light", Participants: []*types.ParticipantPreservedNodes{{ParticipantId: "host", NodeIds: []string{"b"}}}}}}
	vw := &types.ValidationWeight{MemberAddress: "host", Weight: 1, ConfirmationWeight: 1}
	group := &types.EpochGroupData{ConfirmationWeightScales: scales, ValidationWeights: []*types.ValidationWeight{vw}}
	changed, ratios, _ := foldConfirmation(group, []*types.ActiveParticipant{p}, []*types.ActiveParticipant{participant(0, 1)}, kept, scales, nil)
	require.False(t, changed)
	requireRatioEqual(t, ratios["host"], 1, 1)
	scales[1].CreditScale = dec(0, 0)
	require.Zero(t, types.ConfirmationWeightOfParticipant(p, scales))
	scales[1].CreditScale = nil
	require.EqualValues(t, 3, types.ConfirmationWeightOfParticipant(p, scales))
}

// Fresh PoC has confirmed power under legacy rules. A retry whose only
// collateral-positive host has zero confirmed weight cannot inherit that trust.
func TestModelLimitCarryCannotPromoteUnconfirmedHost(t *testing.T) {
	f := newFormationRecoveryFixture(t, noopCollateralKeeper{}, 3, 0)
	params, err := f.keeper.GetParams(f.ctx)
	require.NoError(t, err)
	params.CollateralParams.BaseWeightRatio = types.DecimalFromFloat(.1)
	require.NoError(t, f.keeper.SetParams(f.ctx, params))
	require.NoError(t, f.keeper.SetGenesisOnlyParams(f.ctx, &types.GenesisOnlyParams{MaxIndividualPowerPercentage: types.DecimalFromFloat(.30)}))
	previous := &previousConfirmedWeights{totalWeight: 3, weights: map[string]int64{}}
	ids := []string{f.veteran, f.delegator, f.newcomer, sdk.AccAddress(make([]byte, 20)).String()}
	for _, addr := range ids[:3] {
		previous.weights[addr] = 1
	}
	run := func(model string, weights []int64) weightPipelineResult {
		g := &GroupData{IsInitialGroup: model == "base", ConsensusKoeff: mathsdk.LegacyOneDec(), MemberPocWeights: map[string]int64{}}
		var ps []*types.ActiveParticipant
		for i, w := range weights {
			g.Members = append(g.Members, ids[i])
			g.MemberPocWeights[ids[i]] = w
			ps = append(ps, &types.ActiveParticipant{Index: ids[i]})
		}
		wc := &DelegationWeightCalculator{Groups: map[string]*GroupData{model: g}, ConsensusWeights: previous.weights, TotalNetworkWeight: 3, Params: WeightParams{VMin: 3, WThreshold: mathsdk.LegacyZeroDec()}}
		require.Equal(t, []string{model}, wc.EligibleGroups())
		state := &epochParticipationState{calculator: wc, eligibleModels: wc.EligibleGroups()}
		var limits map[string]uint32
		if model == "light" {
			limits = map[string]uint32{"light": 1500}
		}
		result, err := f.module.calculateEpochWeights(f.ctx, ps, params, f.upcomingEpoch, previous, state, limits)
		require.NoError(t, err)
		return result
	}
	fresh := run("light", []int64{100, 100, 100})
	require.True(t, fresh.hadConfirmedBeforeLimits)
	require.False(t, fresh.usableAfter(false))
	carry := run("base", []int64{1, 1, 1, 100})
	require.True(t, carry.restoredTrust)
	require.True(t, carry.usableAfter(false))
	require.False(t, carry.usableAfter(fresh.hadConfirmedBeforeLimits))
}

func mixedModelCarry(t *testing.T) formationRecoveryFixture {
	t.Helper()
	f := newFormationRecoveryFixture(t, noopCollateralKeeper{}, 1, 2)
	params, err := f.keeper.GetParams(f.ctx)
	require.NoError(t, err)
	params.PocParams.Models = []*types.PoCModelConfig{
		dynamicModel(f.modelID, nil, dec(1, 0), dec(1, 0), dec(1, 0), 8500),
		dynamicModel("light", nil, dec(1, 0), dec(1, 0), dec(1, 0), 1500),
	}
	params.PocParams.Models[1].MaxWeightShareBps = 1500
	require.NoError(t, f.keeper.SetParams(f.ctx, params))
	f.keeper.SetModel(f.ctx, &types.Model{Id: "light", ProposedBy: "genesis"})
	require.NoError(t, f.keeper.LatestPocStageRecipe.Set(f.ctx, types.PocStageRecipe{StageHeight: 200, Models: params.PocParams.Models}))
	setFrozenCoefficientConfig(t, f.keeper, f.ctx, 1, params.PocParams)
	root, ok := f.keeper.GetEpochGroupData(f.ctx, 1, "")
	require.True(t, ok)
	root.SubGroupModels = []string{f.modelID, "light"}
	f.keeper.SetEpochGroupData(f.ctx, root)
	f.keeper.SetEpochGroupData(f.ctx, types.EpochGroupData{EpochIndex: 1, EpochGroupId: 80, ModelId: "light",
		ValidationWeights: []*types.ValidationWeight{{MemberAddress: f.veteran, Weight: 51, MlNodes: []*types.MLNodeInfo{{NodeId: "light-node", PocWeight: 51}}}},
	})
	require.NoError(t, f.keeper.SetHardwareNodes(f.ctx, &types.HardwareNodes{Participant: f.veteran, HardwareNodes: []*types.HardwareNode{
		{LocalId: "veteran-node", Models: []string{f.modelID}}, {LocalId: "light-node", Models: []string{"light"}},
	}}))
	return f
}

func TestFormationStoresDecimalCreditForConfirmation(t *testing.T) {
	f := mixedModelCarry(t)
	require.NoError(t, f.module.onEndOfPoCValidationStage(f.ctx, 250, 1000))
	root, ok := f.keeper.GetEpochGroupData(f.ctx, 2, "")
	require.True(t, ok)
	scales := root.ConfirmationWeightScales
	require.Len(t, scales, 2)
	for _, scale := range scales {
		require.NotNil(t, scale.CreditScale)
		if scale.ModelId == "light" {
			require.Equal(t, dec(313725490196078431, -18), scale.CreditScale)
		}
	}
	// The budget is 16 of 51. The stored decimal credits 15 after truncation.
	active, ok := f.keeper.GetActiveParticipants(f.ctx, 2)
	require.True(t, ok)
	require.Len(t, active.Participants, 1)
	host := active.Participants[0]
	require.EqualValues(t, 115, host.Weight)
	require.EqualValues(t, host.Weight, types.ConfirmationWeightOfParticipant(host, scales))
	require.Len(t, root.ValidationWeights, 1)
	vw := root.ValidationWeights[0]
	require.Equal(t, host.Weight, vw.ConfirmationWeight)
	for id, want := range map[string]int64{f.modelID: 100, "light": 15} {
		observed := &types.ActiveParticipant{
			Index: f.veteran, Models: []string{id},
			MlNodes: []*types.ModelMLNodes{{MlNodes: []*types.MLNodeInfo{{PocWeight: 100}}}},
		}
		vw.ConfirmationWeight = host.Weight
		foldConfirmation(&root, active.Participants, []*types.ActiveParticipant{observed}, nil, scales, nil)
		require.Equal(t, want, vw.ConfirmationWeight)
	}
}

func formTwoModelEpoch(t *testing.T, baseHosts int, baseWeight, lightWeight int64, confirmedWeights []int64, limit uint32) weightPipelineResult {
	t.Helper()
	f := newFormationRecoveryFixture(t, noopCollateralKeeper{}, 3, 2)
	params, err := f.keeper.GetParams(f.ctx)
	require.NoError(t, err)
	require.NoError(t, f.keeper.SetGenesisOnlyParams(f.ctx, &types.GenesisOnlyParams{MaxIndividualPowerPercentage: types.DecimalFromFloat(.30)}))

	base := &GroupData{IsInitialGroup: true, ConsensusKoeff: mathsdk.LegacyOneDec(), MemberPocWeights: map[string]int64{}}
	light := &GroupData{ConsensusKoeff: mathsdk.LegacyOneDec(), MemberPocWeights: map[string]int64{}}
	previous := &previousConfirmedWeights{epochIndex: 1, weights: map[string]int64{}}
	var participants []*types.ActiveParticipant
	for i, confirmed := range confirmedWeights {
		id := sdk.AccAddress(append(make([]byte, 19), byte(i))).String()
		participants = append(participants, &types.ActiveParticipant{Index: id})
		previous.weights[id] = confirmed
		previous.totalWeight += confirmed
		if i < baseHosts {
			base.Members = append(base.Members, id)
			base.MemberPocWeights[id] = baseWeight
		} else {
			light.Members = append(light.Members, id)
			light.MemberPocWeights[id] = lightWeight
		}
	}
	wc := &DelegationWeightCalculator{Groups: map[string]*GroupData{"base": base, "light": light},
		ConsensusWeights: previous.weights, TotalNetworkWeight: previous.totalWeight,
		Params: WeightParams{VMin: 3, WThreshold: mathsdk.LegacyZeroDec(), CapFactor: mathsdk.LegacyOneDec()}}
	state := &epochParticipationState{calculator: wc, eligibleModels: wc.EligibleGroups()}
	result, err := f.module.calculateEpochWeights(f.ctx, participants, params, f.upcomingEpoch, previous, state, map[string]uint32{"light": limit})
	require.NoError(t, err)
	return result
}

func TestSmallNetworkModelLimit(t *testing.T) {
	// Each base host has 17,100 units. Each of the 20 light hosts has 1,000.
	for _, tc := range []struct {
		name                     string
		baseHosts, confirmedBase int
		limit                    uint32
		realLight, trustedLight  int64 // per light host
	}{
		{"three base at 5%", 3, 3, 500, 0, 0},
		// At 10%, the adjusted share is 9.75%. Three base hosts need at least 10% on other hosts.
		{"three base at 10%", 3, 3, 1000, 0, 0},
		{"four base at 5%", 4, 4, 500, 177, 177},
		{"only three confirmed at 5%", 4, 3, 500, 177, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			confirmed := make([]int64, tc.baseHosts+20)
			for i := range confirmed {
				if i < tc.confirmedBase {
					confirmed[i] = 17_100
				} else if i >= tc.baseHosts {
					confirmed[i] = 1_000
				}
			}
			result := formTwoModelEpoch(t, tc.baseHosts, 17_100, 1_000, confirmed, tc.limit)
			require.Len(t, result.participants, len(confirmed))
			for i, p := range result.participants {
				if i < tc.baseHosts {
					require.EqualValues(t, 17_100, p.Weight)
					require.Equal(t, confirmed[i], p.CapWeight)
				} else {
					require.Equal(t, tc.realLight, p.Weight)
					require.Equal(t, tc.trustedLight, p.CapWeight)
				}
			}
		})
	}
}

func TestTrustedModelLimitPreservesRealCredit(t *testing.T) {
	result := formTwoModelEpoch(t, 4, 85, 200, []int64{42, 42, 43, 43, 20, 20, 20}, 1500)
	require.True(t, result.usableAfter(false))
	require.False(t, result.restoredTrust)
	for _, p := range result.participants[4:] {
		require.EqualValues(t, 19, p.Weight)
		require.EqualValues(t, 19, result.scales["light"].MulInt64(200).TruncateInt64())
		require.EqualValues(t, 9, p.CapWeight)
	}
}

func TestLimitedCarryRejectsDelistedModel(t *testing.T) {
	f := newFormationRecoveryFixture(t, noopCollateralKeeper{}, 1, 2)
	root, found := f.keeper.GetEpochGroupData(f.ctx, 1, "")
	require.True(t, found)
	root.ConfirmationWeightScales[0].CreditScale = dec(1, -1)
	f.keeper.SetEpochGroupData(f.ctx, root)
	require.NoError(t, f.keeper.LatestPocStageRecipe.Set(f.ctx, types.PocStageRecipe{StageHeight: 200, Models: []*types.PoCModelConfig{{ModelId: "other"}}}))
	require.ErrorContains(t, f.module.onEndOfPoCValidationStage(f.ctx, 250, 1000), "fallback participants have no positive final weight")
	requireNoFormationOutput(t, f)
}

func TestLimitedCarrySkipsDeletedGovernanceModel(t *testing.T) {
	f := mixedModelCarry(t)
	f.keeper.DeleteGovernanceModel(f.ctx, "light")
	carry := f.module.fallbackActiveParticipantsFromCurrentEpoch(f.ctx, f.upcomingEpoch)
	require.NotEmpty(t, carry)
	for _, p := range carry {
		require.NotContains(t, p.Models, "light")
	}
}

func TestModelLimitKeepsMembershipErrorsNonfatal(t *testing.T) {
	for _, tc := range []struct {
		name    string
		groupID uint64
	}{
		{"root", 79},
		{"model", 81},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := mixedModelCarry(t)
			f.keeper.SetEpochGroupData(f.ctx, types.EpochGroupData{EpochIndex: 2, EpochGroupId: 81, ModelId: f.modelID})
			f.groupStub.memberUpdateErrors = map[uint64]error{tc.groupID: errors.New("group update failed")}
			require.NoError(t, f.module.onEndOfPoCValidationStage(f.ctx, 250, 1000))
			require.Positive(t, f.groupStub.memberUpdatesByGroup[tc.groupID])
			active, found := f.keeper.GetActiveParticipants(f.ctx, 2)
			require.True(t, found)
			require.Len(t, active.Participants, 1)
			require.EqualValues(t, 115, active.Participants[0].Weight)
		})
	}
}

func TestLimitedBaseOnlyCarryRequiresCollateral(t *testing.T) {
	f := newFormationRecoveryFixture(t, noopCollateralKeeper{}, 1, 0)
	params, err := f.keeper.GetParams(f.ctx)
	require.NoError(t, err)
	params.CollateralParams.BaseWeightRatio = dec(1, -19)
	require.NoError(t, f.keeper.SetParams(f.ctx, params))
	recipe := types.PocStageRecipe{StageHeight: 200, Models: []*types.PoCModelConfig{{ModelId: f.modelID}, {ModelId: "light", MaxWeightShareBps: 1500}}}
	require.NoError(t, f.keeper.LatestPocStageRecipe.Set(f.ctx, recipe))
	require.ErrorIs(t, f.module.onEndOfPoCValidationStage(f.ctx, 250, 1000), types.ErrInvalidDecimalExponent)
	requireNoFormationOutput(t, f)
}

func TestDelistedModelCannotReturnOnSecondCarry(t *testing.T) {
	f := newFormationRecoveryFixture(t, noopCollateralKeeper{}, 1, 3)
	root, ok := f.keeper.GetEpochGroupData(f.ctx, 1, "")
	require.True(t, ok)
	root.SubGroupModels = append(root.SubGroupModels, "light")
	root.ConfirmationWeightScales[0].CreditScale = dec(1, 0)
	root.ConfirmationWeightScales = append(root.ConfirmationWeightScales, &types.ConfirmationWeightScale{ModelId: "light", EffectiveCoefficient: dec(1, 0), CreditScale: dec(1, -1)})
	f.keeper.SetEpochGroupData(f.ctx, root)
	f.keeper.SetEpochGroupData(f.ctx, types.EpochGroupData{EpochIndex: 1, EpochGroupId: 80, ModelId: "light",
		ValidationWeights: []*types.ValidationWeight{{MemberAddress: f.veteran, Weight: 100, MlNodes: []*types.MLNodeInfo{{NodeId: "light-node", PocWeight: 100}}}}})
	require.NoError(t, f.keeper.SetHardwareNodes(f.ctx, &types.HardwareNodes{Participant: f.veteran, HardwareNodes: []*types.HardwareNode{
		{LocalId: "veteran-node", Models: []string{f.modelID}}, {LocalId: "light-node", Models: []string{"light"}},
	}}))
	require.NoError(t, f.keeper.LatestPocStageRecipe.Set(f.ctx, types.PocStageRecipe{StageHeight: 200, Models: []*types.PoCModelConfig{{ModelId: f.modelID}}}))
	require.NoError(t, f.module.onEndOfPoCValidationStage(f.ctx, 250, 1000))
	stored, ok := f.keeper.GetActiveParticipants(f.ctx, 2)
	require.True(t, ok)
	require.Equal(t, []string{f.modelID}, stored.Participants[0].Models)
	require.NoError(t, f.keeper.SetEffectiveEpochIndex(f.ctx, 2))
	next := f.module.fallbackActiveParticipantsFromCurrentEpoch(f.ctx, types.Epoch{Index: 3, PocStartBlockHeight: 300})
	require.NotEmpty(t, next)
	require.Equal(t, []string{f.modelID}, next[0].Models)
}
