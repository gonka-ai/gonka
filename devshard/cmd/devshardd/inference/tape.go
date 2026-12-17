package inference

import (
	"fmt"

	commonvalidation "common/validation"
	devshardpkg "devshard"
	"devshard/logging"
)

// How the tape of an answer takes part in a validation (DEVSHARD_TAPE_VALIDATION);
// devshard/docs/proposals/tape-validation.md.
const (
	// TapeVote: the tape casts the vote in place of the logprob distance; an
	// answer it cannot judge, and a rejection that is not about the distance,
	// keep the comparison's.
	TapeVote = "vote"
	// TapeShadow: the logprob comparison votes, the tape is logged beside it.
	TapeShadow = "shadow"
	// TapeOff: the tape is not scored.
	TapeOff = "off"
)

// TapeSettings are the operator's per-model settings of the tape.
type TapeSettings = commonvalidation.TapeSettings

// SetTapeSettings replaces the built-in table's entries with the operator's.
func (v *Validator) SetTapeSettings(settings TapeSettings) { v.tapeSettings = settings }

// TapeChain reads the tape thresholds the chain carries in a model's record
// for an epoch; zero where it carries none.
type TapeChain interface {
	GetTapeModel(epochID uint64, modelID string) (flipRate, endGapLimit float64, err error)
}

// SetTapeChain puts the chain's thresholds of a model under the operator's
// settings and over the built-in table.
func (v *Validator) SetTapeChain(chain TapeChain) { v.tapeChain = chain }

// tapeSettingsOf layers the operator's settings of the model over the chain's.
// The chain's record of an epoch does not change, so it is read once. A failed
// read is retried once. In TapeVote a second failure is returned: the
// validation is deferred, not voted on other values than the chain's.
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

// judgeTape scores the answer on its tape from the replay the logprob
// comparison made, which costs the ML node nothing, and logs what it finds
// beside the comparison's verdict. In TapeVote the tape's verdict replaces the
// logprob distance verdict. An answer the tape cannot judge keeps the
// comparison's vote.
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
	// What the request asked of the sampler, to read the signals against.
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
	// How the answer ended: an answer cut short carries no end token, and the
	// replay runs one position past it.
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
	// The tape replaces only the logprob distance verdict: a rejection for usage,
	// min_tokens, a stop token or an output check stays final.
	_, distanceVerdict := result.(*commonvalidation.SimilarityValidationResult)
	if valid := outcome == "pass"; v.tapeMode == TapeVote && distanceVerdict && verdict.Valid != valid {
		verdict.Valid = valid
		if !valid {
			verdict.Reason = "tape_" + outcome
			verdict.Details = details
		}
	}
}
