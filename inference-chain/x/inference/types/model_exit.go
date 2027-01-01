package types

import (
	"fmt"
	"slices"
	"strings"

	sdkmath "cosmossdk.io/math"
	"github.com/shopspring/decimal"
)

// MaxModelExitSteps bounds a schedule so EndBlock work stays independent of an open-ended ramp.
const (
	MaxModelExitSteps         uint32 = 100
	modelExitShareDenominator uint32 = 10000
)

// ModelExitApplyResult reports whether params changed and which models left the PoC list.
type ModelExitApplyResult struct {
	Changed        bool
	ExitedModelIDs []string
}

// ApplyModelExitSchedules advances every due schedule for upcomingEpoch. See proposals/model-exit/README.md.
func ApplyModelExitSchedules(params *Params, upcomingEpoch uint64) (ModelExitApplyResult, error) {
	result := ModelExitApplyResult{}
	if params == nil || params.PocParams == nil || len(params.PocParams.ModelExitSchedules) == 0 {
		return result, nil
	}
	poc := params.PocParams
	schedules := append([]*ModelExitSchedule(nil), poc.ModelExitSchedules...)
	slices.SortFunc(schedules, func(a, b *ModelExitSchedule) int {
		return strings.Compare(scheduleModelID(a), scheduleModelID(b))
	})

	kept := make([]*ModelExitSchedule, 0, len(schedules))
	exiting := make([]string, 0)
	for _, schedule := range schedules {
		if schedule == nil {
			return result, fmt.Errorf("poc_params.model_exit_schedules contains a nil entry")
		}
		startEpoch := schedule.StartEpoch
		if startEpoch == 0 || (startEpoch < upcomingEpoch && schedule.InitialCoefficient == nil) {
			startEpoch = upcomingEpoch
			schedule.StartEpoch = startEpoch
			result.Changed = true
		}
		if upcomingEpoch < startEpoch {
			kept = append(kept, schedule)
			continue
		}
		step := upcomingEpoch - startEpoch + 1
		if step >= uint64(schedule.Steps) {
			exiting = append(exiting, schedule.ModelId)
			result.Changed = true
			continue
		}
		if err := snapshotModelExitSchedule(poc, schedule); err != nil {
			return result, err
		}
		if err := applyModelExitRamp(poc, schedule, uint32(step)); err != nil {
			return result, err
		}
		kept = append(kept, schedule)
		result.Changed = true
	}

	for _, modelID := range exiting {
		if err := removeExitedModel(params, modelID); err != nil {
			return result, err
		}
		result.ExitedModelIDs = append(result.ExitedModelIDs, modelID)
	}
	poc.ModelExitSchedules = kept
	if result.Changed {
		if err := params.Validate(); err != nil {
			return result, err
		}
	}
	return result, nil
}

func (p Params) validateModelExitSchedules() error {
	if p.PocParams == nil || len(p.PocParams.ModelExitSchedules) == 0 {
		return nil
	}
	if p.PocParams.DynamicCoefficientParams == nil {
		return fmt.Errorf("poc_params.dynamic_coefficient_params cannot be nil while model_exit_schedules is set")
	}
	models := modelConfigByID(p.PocParams)
	seen := make(map[string]bool, len(p.PocParams.ModelExitSchedules))
	scheduled := make(map[string]bool, len(p.PocParams.ModelExitSchedules))
	for i, schedule := range p.PocParams.ModelExitSchedules {
		prefix := fmt.Sprintf("poc_params.model_exit_schedules[%d]", i)
		if schedule == nil {
			return fmt.Errorf("%s cannot be nil", prefix)
		}
		if schedule.ModelId == "" {
			return fmt.Errorf("%s.model_id cannot be empty", prefix)
		}
		if seen[schedule.ModelId] {
			return fmt.Errorf("%s.model_id %q is duplicated", prefix, schedule.ModelId)
		}
		seen[schedule.ModelId] = true
		scheduled[schedule.ModelId] = true
		model, found := models[schedule.ModelId]
		if !found {
			return fmt.Errorf("%s.model_id %q is not in poc_params.models", prefix, schedule.ModelId)
		}
		config := model.DynamicCoefficientFor(p.PocParams.PocScheme)
		if config == nil {
			return fmt.Errorf("%s.model_id %q has no coefficient config for the regular scheme", prefix, schedule.ModelId)
		}
		if schedule.InitialTargetShareBps == 0 && config.TargetShareBps == 0 {
			return fmt.Errorf("%s.model_id %q has no target share to ramp", prefix, schedule.ModelId)
		}
		if schedule.Steps == 0 || schedule.Steps > MaxModelExitSteps {
			return fmt.Errorf("%s.steps must be in [1, %d]", prefix, MaxModelExitSteps)
		}
		if schedule.InitialCoefficient != nil {
			if _, err := validatePositiveDecimal(prefix+".initial_coefficient", schedule.InitialCoefficient); err != nil {
				return err
			}
		}
		if schedule.InitialTargetShareBps > modelExitShareDenominator {
			return fmt.Errorf("%s.initial_target_share_bps must be <= 10000", prefix)
		}
		initialModelID := ""
		if p.DelegationParams != nil {
			initialModelID = p.DelegationParams.InitialModelId
		}
		if schedule.ModelId == initialModelID {
			if schedule.ReplacementInitialModelId == "" {
				return fmt.Errorf("%s.replacement_initial_model_id is required when exiting initial_model_id", prefix)
			}
		}
		if schedule.ReplacementInitialModelId != "" {
			if schedule.ReplacementInitialModelId == schedule.ModelId {
				return fmt.Errorf("%s.replacement_initial_model_id must differ from model_id", prefix)
			}
			if _, found := models[schedule.ReplacementInitialModelId]; !found {
				return fmt.Errorf("%s.replacement_initial_model_id %q is not in poc_params.models", prefix, schedule.ReplacementInitialModelId)
			}
		}
	}
	if len(scheduled) >= len(models) {
		return fmt.Errorf("poc_params.model_exit_schedules cannot exit every model")
	}
	for _, model := range p.PocParams.Models {
		if model == nil || model.ModelId == "" || scheduled[model.ModelId] {
			continue
		}
		if model.DynamicCoefficientFor(p.PocParams.PocScheme) == nil {
			return fmt.Errorf("model %q has no coefficient config for the regular scheme", model.ModelId)
		}
	}
	for _, schedule := range p.PocParams.ModelExitSchedules {
		if schedule != nil && scheduled[schedule.ReplacementInitialModelId] {
			return fmt.Errorf("replacement_initial_model_id %q cannot itself be scheduled for exit", schedule.ReplacementInitialModelId)
		}
	}
	return nil
}

func snapshotModelExitSchedule(poc *PocParams, schedule *ModelExitSchedule) error {
	model, found := modelConfigByID(poc)[schedule.ModelId]
	if !found {
		return fmt.Errorf("model exit schedule model %q is not in poc_params.models", schedule.ModelId)
	}
	config := model.DynamicCoefficientFor(poc.PocScheme)
	if config == nil {
		return fmt.Errorf("model exit schedule model %q has no coefficient config for the regular scheme", schedule.ModelId)
	}
	if schedule.InitialCoefficient == nil {
		coeff, err := validatePositiveDecimal("coeff_min for model "+schedule.ModelId, config.CoeffMin)
		if err != nil {
			return err
		}
		encoded, err := decimalFromLegacy(coeff)
		if err != nil {
			return err
		}
		schedule.InitialCoefficient = encoded
	}
	if schedule.InitialTargetShareBps == 0 {
		schedule.InitialTargetShareBps = config.TargetShareBps
	}
	if schedule.InitialTargetShareBps == 0 {
		return fmt.Errorf("model exit schedule model %q has no target share to ramp", schedule.ModelId)
	}
	return nil
}

func applyModelExitRamp(poc *PocParams, schedule *ModelExitSchedule, step uint32) error {
	remaining := schedule.Steps - step
	initial, err := validatePositiveDecimal("initial_coefficient for model "+schedule.ModelId, schedule.InitialCoefficient)
	if err != nil {
		return err
	}
	coeff := initial.MulInt64(int64(remaining)).QuoInt64(int64(schedule.Steps))
	if !coeff.IsPositive() {
		return fmt.Errorf("model exit ramp for %q produced a non-positive coefficient", schedule.ModelId)
	}
	encoded, err := decimalFromLegacy(coeff)
	if err != nil {
		return err
	}
	model := modelConfigByID(poc)[schedule.ModelId]
	pinModelCoefficient(model, encoded)

	share := uint32((uint64(schedule.InitialTargetShareBps) * uint64(remaining)) / uint64(schedule.Steps))
	minShare := uint32(1)
	if poc.DynamicCoefficientParams != nil && poc.DynamicCoefficientParams.TargetZoneBps+1 > minShare {
		minShare = poc.DynamicCoefficientParams.TargetZoneBps + 1
	}
	if share < minShare {
		share = minShare
	}
	if share >= modelExitShareDenominator {
		share = modelExitShareDenominator - 1
	}
	setModelTargetShare(poc, model, share)
	return redistributeTargetShares(poc, schedule.ModelId, share)
}

func removeExitedModel(params *Params, modelID string) error {
	poc := params.PocParams
	kept := make([]*PoCModelConfig, 0, len(poc.Models))
	found := false
	for _, model := range poc.Models {
		if model != nil && model.ModelId == modelID {
			found = true
			continue
		}
		kept = append(kept, model)
	}
	if !found {
		return fmt.Errorf("cannot exit model %q: not in poc_params.models", modelID)
	}
	if len(kept) == 0 {
		return fmt.Errorf("cannot exit model %q: it is the last PoC model", modelID)
	}
	poc.Models = kept
	if params.DelegationParams != nil && params.DelegationParams.InitialModelId == modelID {
		replacement := replacementForModel(poc, modelID)
		if replacement == "" {
			return fmt.Errorf("cannot exit initial_model_id %q without replacement_initial_model_id", modelID)
		}
		params.DelegationParams.InitialModelId = replacement
	}
	return redistributeTargetShares(poc, "", 0)
}

func replacementForModel(poc *PocParams, modelID string) string {
	for _, schedule := range poc.ModelExitSchedules {
		if schedule != nil && schedule.ModelId == modelID {
			return schedule.ReplacementInitialModelId
		}
	}
	return ""
}

func pinModelCoefficient(model *PoCModelConfig, coeff *Decimal) {
	if model == nil {
		return
	}
	pinCoefficientConfig(model.DynamicCoefficient, coeff)
	for _, block := range model.Schemes {
		if block != nil {
			pinCoefficientConfig(block.DynamicCoefficient, coeff)
		}
	}
}

func pinCoefficientConfig(config *DynamicCoefficientModelConfig, coeff *Decimal) {
	if config == nil {
		return
	}
	config.CoeffMin = cloneDecimalValue(coeff)
	config.CoeffMax = cloneDecimalValue(coeff)
}

func setModelTargetShare(poc *PocParams, model *PoCModelConfig, share uint32) {
	if poc == nil || model == nil {
		return
	}
	config := model.DynamicCoefficientFor(poc.PocScheme)
	if config != nil {
		config.TargetShareBps = share
	}
	if poc.PocScheme == PocScheme_POC_SCHEME_PREFILL && model.DynamicCoefficient != nil && model.DynamicCoefficient != config {
		model.DynamicCoefficient.TargetShareBps = share
	}
}

func redistributeTargetShares(poc *PocParams, pinnedModelID string, pinnedShare uint32) error {
	type shareEntry struct {
		modelID string
		share   uint32
		config  *DynamicCoefficientModelConfig
	}
	entries := make([]shareEntry, 0, len(poc.Models))
	var currentTotal uint64
	for _, model := range poc.Models {
		if model == nil || model.ModelId == "" || model.ModelId == pinnedModelID {
			continue
		}
		config := model.DynamicCoefficientFor(poc.PocScheme)
		if config == nil {
			return fmt.Errorf("model %q has no coefficient config for the regular scheme", model.ModelId)
		}
		entries = append(entries, shareEntry{modelID: model.ModelId, share: config.TargetShareBps, config: config})
		currentTotal += uint64(config.TargetShareBps)
	}
	if len(entries) == 0 {
		return fmt.Errorf("cannot redistribute target shares: no remaining models")
	}
	slices.SortFunc(entries, func(a, b shareEntry) int {
		return strings.Compare(a.modelID, b.modelID)
	})
	remainingShare := modelExitShareDenominator - pinnedShare
	minPositive := minPositiveTargetShare(poc)
	if currentTotal == 0 {
		even := remainingShare / uint32(len(entries))
		assigned := uint32(0)
		shares := make([]uint32, len(entries))
		for i := range entries {
			share := even
			if i == len(entries)-1 {
				share = remainingShare - assigned
			}
			shares[i] = share
			assigned += share
		}
		legalizeTargetShares(shares, minPositive)
		for i, entry := range entries {
			setModelTargetShare(poc, modelConfigByID(poc)[entry.modelID], shares[i])
		}
		return nil
	}

	type remainder struct {
		index int
		frac  uint64
	}
	assigned := uint32(0)
	fractions := make([]remainder, 0, len(entries))
	shares := make([]uint32, len(entries))
	for i, entry := range entries {
		raw := uint64(entry.share) * uint64(remainingShare)
		shares[i] = uint32(raw / currentTotal)
		fractions = append(fractions, remainder{index: i, frac: raw % currentTotal})
		assigned += shares[i]
	}
	slices.SortFunc(fractions, func(a, b remainder) int {
		if a.frac == b.frac {
			return strings.Compare(entries[a.index].modelID, entries[b.index].modelID)
		}
		if a.frac > b.frac {
			return -1
		}
		return 1
	})
	for leftover := remainingShare - assigned; leftover > 0; leftover-- {
		shares[fractions[0].index]++
		fractions = fractions[1:]
	}
	legalizeTargetShares(shares, minPositive)
	for i, entry := range entries {
		setModelTargetShare(poc, modelConfigByID(poc)[entry.modelID], shares[i])
	}
	return nil
}

func minPositiveTargetShare(poc *PocParams) uint32 {
	minShare := uint32(1)
	if poc != nil && poc.DynamicCoefficientParams != nil && poc.DynamicCoefficientParams.TargetZoneBps+1 > minShare {
		minShare = poc.DynamicCoefficientParams.TargetZoneBps + 1
	}
	return minShare
}

func legalizeTargetShares(shares []uint32, minPositive uint32) {
	if len(shares) == 0 {
		return
	}
	var pool uint32
	best := 0
	for i, share := range shares {
		if share > 0 && share < minPositive {
			pool += share
			shares[i] = 0
		}
		if shares[i] > shares[best] {
			best = i
		}
	}
	if pool > 0 {
		shares[best] += pool
	}
}

func modelConfigByID(poc *PocParams) map[string]*PoCModelConfig {
	models := make(map[string]*PoCModelConfig)
	if poc == nil {
		return models
	}
	for _, model := range poc.Models {
		if model != nil && model.ModelId != "" {
			models[model.ModelId] = model
		}
	}
	return models
}

func scheduleModelID(schedule *ModelExitSchedule) string {
	if schedule == nil {
		return ""
	}
	return schedule.ModelId
}

func cloneDecimalValue(value *Decimal) *Decimal {
	if value == nil {
		return nil
	}
	return &Decimal{Value: value.Value, Exponent: value.Exponent}
}

func decimalFromLegacy(value sdkmath.LegacyDec) (*Decimal, error) {
	parsed, err := decimal.NewFromString(value.String())
	if err != nil {
		return nil, err
	}
	return DecimalFromDecimal(parsed), nil
}
