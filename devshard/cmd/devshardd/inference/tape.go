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

// judgeTape reuses the logprob replay. If scoring fails, keep the original verdict.
func (v *Validator) judgeTape(req devshardpkg.ValidateRequest, inferenceID string, promptPayload, responsePayload []byte,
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

	tape, err := commonvalidation.TapeOfReplay(v.tapeSettings, inferenceID, promptPayload, responsePayload,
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
