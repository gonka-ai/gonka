package inference

import (
	"fmt"

	commonvalidation "common/validation"
	devshardpkg "devshard"
	"devshard/logging"
)

const (
	// TapeVote can override the logprob distance verdict.
	TapeVote = "vote"
	// TapeShadow logs the score and keeps the original verdict.
	TapeShadow = "shadow"
	// TapeOff skips scoring.
	TapeOff = "off"
)

// TapeSettings holds the per-model threshold overrides.
type TapeSettings = commonvalidation.TapeSettings

// SetTapeSettings configures the overrides before validation starts.
func (v *Validator) SetTapeSettings(settings TapeSettings) { v.tapeSettings = settings }

// TapeChain returns the model thresholds for an epoch. Zero means unset.
type TapeChain interface {
	GetTapeModel(epochID uint64, modelID string) (flipRate, endGapLimit float64, err error)
}

// SetTapeChain configures the source of model snapshots.
func (v *Validator) SetTapeChain(chain TapeChain) { v.tapeChain = chain }

// Cache each model snapshot for its epoch. Operator overrides take precedence.
// After two failed reads, defer a vote. Shadow mode can still log a local score.
func (v *Validator) tapeSettingsOf(epochID uint64, model string) (TapeSettings, error) {
	own := v.tapeSettings[model]
	if v.tapeChain == nil || (v.tapeMode != TapeVote && v.tapeMode != TapeShadow) || (own.FlipRate > 0 && own.EndGapLimit > 0) {
		return v.tapeSettings, nil
	}
	key := thresholdCacheKey{epochID: epochID, model: model}
	chain, ok := v.tapeChainModels.Load(key)
	if !ok {
		flipRate, endGapLimit, err := v.tapeChain.GetTapeModel(epochID, model)
		if err != nil {
			flipRate, endGapLimit, err = v.tapeChain.GetTapeModel(epochID, model)
		}
		if err != nil {
			logging.Warn("tape thresholds not read from the chain", "subsystem", "validation", "model", model, "epoch", epochID, "mode", v.tapeMode, "error", err)
			if v.tapeMode == TapeVote {
				return nil, err
			}
			return v.tapeSettings, nil
		}
		if flipRate >= 1 {
			flipRate = 0
		}
		chain = commonvalidation.TapeModel{FlipRate: flipRate, EndGapLimit: endGapLimit}
		v.tapeChainModels.Store(key, chain)
	}
	merged := chain.(commonvalidation.TapeModel)
	if own.FlipRate > 0 {
		merged.FlipRate = own.FlipRate
	}
	if own.EndGapLimit > 0 {
		merged.EndGapLimit = own.EndGapLimit
	}
	settings := TapeSettings{model: merged}
	for name, other := range v.tapeSettings {
		if name != model {
			settings[name] = other
		}
	}
	return settings, nil
}

// judgeTape reuses the logprob replay. If scoring fails, keep the original verdict.
func (v *Validator) judgeTape(req devshardpkg.ValidateRequest, settings TapeSettings, inferenceID string, promptPayload, responsePayload []byte,
	logprobsMode string, result commonvalidation.ValidationResult, verdict *devshardpkg.ValidateResult) {
	if v.tapeMode != TapeVote && v.tapeMode != TapeShadow {
		return
	}
	fields := []any{"subsystem", "validation", "inferenceId", inferenceID, "executor", req.ExecutorAddress,
		"model", req.Model, "mode", v.tapeMode, "comparison", verdict.Valid}
	defer func() {
		if r := recover(); r != nil {
			fields = append(fields, "tape", "error", "cause", fmt.Sprintf("panic: %v", r))
		}
		logging.Info("tape validation", append(fields, "voted", verdict.Valid)...)
	}()

	tape, err := commonvalidation.TapeOfReplay(settings, inferenceID, promptPayload, responsePayload,
		result.GetValidationResponseBytes(), logprobsMode)
	if err != nil {
		fields = append(fields, "tape", "unjudged", "cause", err.Error())
		return
	}
	outcome := "pass"
	switch {
	case !tape.Pass():
		outcome = "fail"
	case !tape.EndPasses():
		outcome = "end"
	}
	signals := tape.Signals
	details := []any{"steps", signals.Steps, "count", signals.Count, "max_gap", signals.MaxGap}
	if signals.Masked > 0 {
		details = append(details, "masked", signals.Masked)
	}
	for _, setting := range []struct {
		name  string
		value *float64
	}{{"temperature", tape.Temperature}, {"top_p", tape.TopP}, {"top_k", tape.TopK}} {
		if setting.value != nil {
			details = append(details, setting.name, *setting.value)
		}
	}
	if tape.Grammar {
		details = append(details, "grammar", true)
	}
	if tape.Finish != "" {
		details = append(details, "finish", tape.Finish)
	}
	if tape.ReplayPast > 0 {
		details = append(details, "replay_past", tape.ReplayPast)
	}
	if tape.End != "" {
		details = append(details, "end", tape.End, "end_gap", tape.EndGap)
	}
	fields = append(fields, "tape", outcome)
	fields = append(fields, details...)
	// Keep rejections for invalid usage, token counts and output constraints.
	_, distanceVerdict := result.(*commonvalidation.SimilarityValidationResult)
	if valid := outcome == "pass"; v.tapeMode == TapeVote && distanceVerdict && verdict.Valid != valid {
		verdict.Valid = valid
		if !valid {
			verdict.Reason = "tape_" + outcome
			verdict.Details = details
		}
	}
}
