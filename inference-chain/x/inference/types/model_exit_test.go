package types

import (
	"testing"

	sdkmath "cosmossdk.io/math"
	"github.com/stretchr/testify/require"
)

func exitTestParams() Params {
	params := DefaultParams()
	params.PocParams = &PocParams{
		Models: []*PoCModelConfig{
			exitTestModel("model-a", 5000),
			exitTestModel("model-b", 5000),
		},
		DynamicCoefficientParams: DefaultDynamicCoefficientParams(),
		PocScheme:                PocScheme_POC_SCHEME_PREFILL,
	}
	params.DelegationParams.InitialModelId = "model-a"
	return params
}

func exitTestModel(id string, share uint32) *PoCModelConfig {
	coeff := &DynamicCoefficientModelConfig{
		CoeffMin:           &Decimal{Value: 1, Exponent: 0},
		CoeffMax:           &Decimal{Value: 1, Exponent: 0},
		RelativeDifficulty: &Decimal{Value: 1, Exponent: 0},
		TargetShareBps:     share,
	}
	return &PoCModelConfig{
		ModelId: id,
		Schemes: []*PocSchemeParams{
			{
				Scheme:             PocScheme_POC_SCHEME_PREFILL,
				SeqLen:             128,
				DynamicCoefficient: cloneExitCoeff(coeff),
			},
			{
				Scheme:             PocScheme_POC_SCHEME_DECODE,
				SeqLen:             256,
				DecodeSteps:        256,
				StatTest:           DefaultPoCStatTestParams(),
				DynamicCoefficient: cloneExitCoeff(coeff),
			},
		},
	}
}

func cloneExitCoeff(config *DynamicCoefficientModelConfig) *DynamicCoefficientModelConfig {
	return &DynamicCoefficientModelConfig{
		CoeffMin:           cloneDecimalValue(config.CoeffMin),
		CoeffMax:           cloneDecimalValue(config.CoeffMax),
		RelativeDifficulty: cloneDecimalValue(config.RelativeDifficulty),
		TargetShareBps:     config.TargetShareBps,
	}
}

func coeffString(t *testing.T, params Params, modelID string) string {
	t.Helper()
	model, found := params.PocParams.GetModelConfig(modelID)
	require.True(t, found)
	config := model.DynamicCoefficientFor(params.PocParams.PocScheme)
	require.NotNil(t, config)
	dec, err := config.CoeffMin.ToLegacyDec()
	require.NoError(t, err)
	return dec.String()
}

// Test flow:
// 1. Store a two-model schedule with start_epoch 0 and ten steps.
// 2. Apply the first upcoming epoch and check the pinned coefficient, shares, and resolved start epoch.
// 3. Apply the last ramp epoch and check the floor share stays above the target zone.
// 4. Apply the exit epoch and check the model is gone, shares sum to 10000, and initial_model_id moved.
func TestApplyModelExitSchedulesRampsThenExits(t *testing.T) {
	params := exitTestParams()
	params.PocParams.ModelExitSchedules = []*ModelExitSchedule{{
		ModelId:                   "model-a",
		Steps:                     10,
		ReplacementInitialModelId: "model-b",
	}}
	require.NoError(t, params.Validate())

	result, err := ApplyModelExitSchedules(&params, 20)
	require.NoError(t, err)
	require.True(t, result.Changed)
	require.Empty(t, result.ExitedModelIDs)
	require.Equal(t, uint64(20), params.PocParams.ModelExitSchedules[0].StartEpoch)
	require.Equal(t, sdkmath.LegacyMustNewDecFromStr("0.9").String(), coeffString(t, params, "model-a"))
	require.Equal(t, uint32(4500), params.PocParams.Models[0].DynamicCoefficientFor(PocScheme_POC_SCHEME_PREFILL).TargetShareBps)
	require.Equal(t, uint32(5500), params.PocParams.Models[1].DynamicCoefficientFor(PocScheme_POC_SCHEME_PREFILL).TargetShareBps)

	result, err = ApplyModelExitSchedules(&params, 28)
	require.NoError(t, err)
	require.Empty(t, result.ExitedModelIDs)
	require.Equal(t, sdkmath.LegacyMustNewDecFromStr("0.1").String(), coeffString(t, params, "model-a"))
	require.Equal(t, uint32(501), params.PocParams.Models[0].DynamicCoefficientFor(PocScheme_POC_SCHEME_PREFILL).TargetShareBps)

	result, err = ApplyModelExitSchedules(&params, 29)
	require.NoError(t, err)
	require.Equal(t, []string{"model-a"}, result.ExitedModelIDs)
	require.Len(t, params.PocParams.Models, 1)
	require.Equal(t, "model-b", params.PocParams.Models[0].ModelId)
	require.Equal(t, uint32(10000), params.PocParams.Models[0].DynamicCoefficientFor(PocScheme_POC_SCHEME_PREFILL).TargetShareBps)
	require.Equal(t, "model-b", params.DelegationParams.InitialModelId)
	require.Empty(t, params.PocParams.ModelExitSchedules)
}

// Test flow:
// 1. Store a schedule whose start epoch is still in the future.
// 2. Apply an earlier upcoming epoch and check that coefficients stay unchanged.
func TestApplyModelExitSchedulesWaitsForStartEpoch(t *testing.T) {
	params := exitTestParams()
	params.PocParams.ModelExitSchedules = []*ModelExitSchedule{{
		ModelId:                   "model-a",
		StartEpoch:                30,
		Steps:                     10,
		ReplacementInitialModelId: "model-b",
	}}
	require.NoError(t, params.Validate())

	result, err := ApplyModelExitSchedules(&params, 29)
	require.NoError(t, err)
	require.False(t, result.Changed)
	require.Equal(t, sdkmath.LegacyOneDec().String(), coeffString(t, params, "model-a"))
}

// Test flow:
// 1. Build valid two-model params.
// 2. Reject a schedule that exits the initial model without a replacement.
// 3. Reject a schedule that would remove every model.
func TestModelExitScheduleValidate(t *testing.T) {
	params := exitTestParams()
	params.PocParams.ModelExitSchedules = []*ModelExitSchedule{{
		ModelId: "model-a",
		Steps:   10,
	}}
	require.ErrorContains(t, params.Validate(), "replacement_initial_model_id is required")

	params = exitTestParams()
	params.PocParams.ModelExitSchedules = []*ModelExitSchedule{
		{ModelId: "model-a", Steps: 10, ReplacementInitialModelId: "model-b"},
		{ModelId: "model-b", Steps: 10},
	}
	require.ErrorContains(t, params.Validate(), "cannot exit every model")
}

// Test flow:
// 1. Reject a schedule whose exiting model has a zero regular-scheme target share.
// 2. Reject a schedule when a remaining model has no regular-scheme coefficient config.
// 3. Clamp a late unstarted start_epoch to the upcoming epoch so the full ramp still runs.
func TestModelExitScheduleRejectsUnsafeParamsAndClampsLateStart(t *testing.T) {
	params := exitTestParams()
	params.PocParams.Models[0].Schemes[0].DynamicCoefficient.TargetShareBps = 0
	params.PocParams.Models[1].Schemes[0].DynamicCoefficient.TargetShareBps = 10000
	params.PocParams.ModelExitSchedules = []*ModelExitSchedule{{
		ModelId:                   "model-a",
		Steps:                     10,
		ReplacementInitialModelId: "model-b",
	}}
	require.ErrorContains(t, params.Validate(), "no target share to ramp")

	params = exitTestParams()
	params.PocParams.Models[0].Schemes[0].DynamicCoefficient.TargetShareBps = 10000
	params.PocParams.Models[1].Schemes[0].DynamicCoefficient = nil
	params.PocParams.Models[1].Schemes[1].DynamicCoefficient = nil
	params.PocParams.ModelExitSchedules = []*ModelExitSchedule{{
		ModelId:                   "model-a",
		Steps:                     10,
		ReplacementInitialModelId: "model-b",
	}}
	require.ErrorContains(t, params.Validate(), "no coefficient config for the regular scheme")

	params = exitTestParams()
	params.PocParams.ModelExitSchedules = []*ModelExitSchedule{{
		ModelId:                   "model-a",
		StartEpoch:                10,
		Steps:                     10,
		ReplacementInitialModelId: "model-b",
	}}
	require.NoError(t, params.Validate())
	result, err := ApplyModelExitSchedules(&params, 20)
	require.NoError(t, err)
	require.True(t, result.Changed)
	require.Empty(t, result.ExitedModelIDs)
	require.Equal(t, uint64(20), params.PocParams.ModelExitSchedules[0].StartEpoch)
	require.Equal(t, sdkmath.LegacyMustNewDecFromStr("0.9").String(), coeffString(t, params, "model-a"))
}

// Test flow:
// 1. Give the exiting model the full target share and leave two other models at share 0.
// 2. Apply the first ramp step and check that remaining shares stay valid and still sum to 10000.
func TestApplyModelExitSchedulesKeepsZeroShareModelsValid(t *testing.T) {
	params := exitTestParams()
	params.PocParams.Models = []*PoCModelConfig{
		exitTestModel("model-a", 10000),
		exitTestModel("model-b", 0),
		exitTestModel("model-c", 0),
	}
	params.DelegationParams.InitialModelId = "model-a"
	params.PocParams.ModelExitSchedules = []*ModelExitSchedule{{
		ModelId:                   "model-a",
		Steps:                     10,
		ReplacementInitialModelId: "model-b",
	}}
	require.NoError(t, params.Validate())

	result, err := ApplyModelExitSchedules(&params, 20)
	require.NoError(t, err)
	require.True(t, result.Changed)
	require.NoError(t, params.Validate())
	shareA := params.PocParams.Models[0].DynamicCoefficientFor(PocScheme_POC_SCHEME_PREFILL).TargetShareBps
	shareB := params.PocParams.Models[1].DynamicCoefficientFor(PocScheme_POC_SCHEME_PREFILL).TargetShareBps
	shareC := params.PocParams.Models[2].DynamicCoefficientFor(PocScheme_POC_SCHEME_PREFILL).TargetShareBps
	require.Equal(t, uint32(9000), shareA)
	require.Equal(t, uint32(10000), shareA+shareB+shareC)
	require.True(t, shareB == 0 || shareB > params.PocParams.DynamicCoefficientParams.TargetZoneBps)
	require.True(t, shareC == 0 || shareC > params.PocParams.DynamicCoefficientParams.TargetZoneBps)
}
