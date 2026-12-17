package validation

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"

	"common/completionapi"
)

// The tape is the sequence of sampling noise that vLLM generates from the request seed.
// See devshard/docs/proposals/tape-validation.md for the calibration data.

// Replay must use the probabilities after vLLM applies sampling filters and penalties.
const tapeLogprobsMode = "processed_logprobs"

// Treat scores at or below this value as masked.
const maskedLogprob = -9000.0

// vLLM clamps positive temperatures to at least 0.01. Zero selects greedy decoding.
const minTemperature = 0.01

// ErrTapeUnjudged tells the caller to keep the original validation result.
var ErrTapeUnjudged = errors.New("tape not judged")

// TapeSignals summarizes token mismatches in one replay.
// Count includes masked tokens. MaxGap records the largest measurable score difference.
type TapeSignals struct {
	Steps  int     `json:"steps"`
	Count  int     `json:"count"`
	MaxGap float64 `json:"max_gap"`
	Masked int     `json:"masked,omitempty"`
}

// TapeThresholds defines the expected mismatch rate for a model.
type TapeThresholds struct {
	FlipRate float64
}

// See the model measurements in section 4.4 of the tape validation proposal.
var tapeThresholds = map[string]TapeThresholds{
	"deepseek-ai/DeepSeek-V4-Flash-0731": {FlipRate: 0.08},
	"MiniMaxAI/MiniMax-M2.7":             {FlipRate: 0.08},
	"zai-org/GLM-5.3-Flash":              {FlipRate: 0.09},
	"Qwen/Qwen3-0.6B":                    {FlipRate: 0.02},
	"Qwen/Qwen3-8B":                      {FlipRate: 0.05},
	"Qwen/Qwen3-4B-Thinking-2507":        {FlipRate: 0.05},
	"Qwen/Qwen3-4B-Instruct-2507":        {FlipRate: 0.02},
	"Qwen/Qwen2.5-1.5B-Instruct":         {FlipRate: 0.02},
	"Qwen/Qwen2.5-7B-Instruct":           {FlipRate: 0.02},
}

// TapeModel overrides the thresholds for one model. Zero keeps the default for that field.
type TapeModel struct {
	FlipRate    float64 `json:"flip_rate"`
	EndGapLimit float64 `json:"end_gap_limit"`
}

// TapeSettings maps model names to operator overrides. A nil map uses the defaults.
type TapeSettings map[string]TapeModel

func (s TapeSettings) thresholds(model string) (TapeThresholds, bool) {
	if rate := s[model].FlipRate; rate > 0 {
		return TapeThresholds{FlipRate: rate}, true
	}
	t, ok := tapeThresholds[model]
	return t, ok
}

func (s TapeSettings) endLimit(model string) float64 {
	if limit := s[model].EndGapLimit; limit > 0 {
		return limit
	}
	return endGapLimit
}

// Pass compares Count with the upper bound for a binomial mismatch count.
// The normal approximation uses 2.576 standard deviations and a half-token continuity correction.
func (t TapeThresholds) Pass(s TapeSignals) bool {
	n := float64(s.Steps)
	bound := t.FlipRate*n + 2.576*math.Sqrt(n*t.FlipRate*(1-t.FlipRate)) + 0.5
	return s.Steps > 0 && float64(s.Count) <= bound
}

// ScoreTape compares out[t] with the candidate that maximizes logprob + noise in logprobs[t].
// Include out[t] in each map of processed log probabilities. A missing token counts as masked.
// Greedy decoding omits the noise.
func ScoreTape(logprobs []map[int]float64, out []int, seed uint64, greedy bool) TapeSignals {
	s := TapeSignals{Steps: len(out)}
	for t, x := range out {
		gap, masked := lag(logprobs[t], x, seed, uint32(t), greedy)
		switch {
		case masked:
			s.Count++
			s.Masked++
		case gap > 0:
			s.Count++
			s.MaxGap = math.Max(s.MaxGap, gap)
		}
	}
	return s
}

// lag returns the score deficit and reports whether the replay masked the output token.
func lag(candidates map[int]float64, x int, seed uint64, step uint32, greedy bool) (float64, bool) {
	scoreX, ok := candidates[x]
	if !ok || scoreX <= maskedLogprob {
		return 0, true
	}
	if !greedy {
		scoreX += TapeNoise(seed, step, x)
	}
	gap := 0.0
	for token, score := range candidates {
		if token == x || score <= maskedLogprob {
			continue
		}
		if !greedy {
			score += TapeNoise(seed, step, token)
		}
		gap = math.Max(gap, score-scoreX)
	}
	return gap, false
}

// TapeResult records the replay scores, sampling parameters and decision thresholds.
type TapeResult struct {
	Signals TapeSignals
	// Nil means the request omitted the parameter.
	Temperature, TopP, TopK *float64
	Grammar                 bool
	// Finish records the executor's finish_reason for diagnostics only.
	Finish string
	// ReplayPast counts tokens that the replay added after the stored answer.
	ReplayPast int
	// End is "token" for a stored stop token, "appended" for one the engine added,
	// or empty at the token limit. EndGap measures the score deficit in logits.
	End        string
	EndGap     float64
	Thresholds TapeThresholds
	EndLimit   float64
}

// Pass checks the mismatch count. EndPasses checks the stop token separately.
func (r TapeResult) Pass() bool {
	return r.Thresholds.Pass(r.Signals)
}

// A truncated prefix can match every sampled token. Limit the stop token's gap in logits.
const endGapLimit = 10.0

// Use the maximum gap for a masked stop token.
const endGapCeiling = 9000.0

// EndPasses accepts a missing stop token or a gap within the model limit.
func (r TapeResult) EndPasses() bool {
	return r.End == "" || r.EndGap <= r.EndLimit
}

// TapeOfReplay scores the stored answer with the existing logprob replay.
// It returns ErrTapeUnjudged if the replay cannot support a decision.
func TapeOfReplay(settings TapeSettings, inferenceID string, promptPayload, responsePayload, replayResponse []byte, logprobsMode string) (*TapeResult, error) {
	if !processedLogprobs(logprobsMode) {
		return nil, unjudged("logprobs mode %q is not %s", logprobsMode, tapeLogprobsMode)
	}
	modified, err := completionapi.ModifyRequestBodyWithLogprobsMode(promptPayload, validationReplaySeed(inferenceID), logprobsMode)
	if err != nil {
		return nil, unjudged("request: %v", err)
	}
	var request struct {
		Model          string   `json:"model"`
		Seed           *float64 `json:"seed"`
		Temperature    *float64 `json:"temperature"`
		TopP           *float64 `json:"top_p"`
		TopK           *float64 `json:"top_k"`
		UseBeamSearch  bool     `json:"use_beam_search"`
		EnforcedTokens any      `json:"enforced_tokens"`
		EnforcedStr    any      `json:"enforced_str"`
	}
	var requestMap map[string]interface{}
	if err := json.Unmarshal(modified.NewBody, &request); err != nil {
		return nil, unjudged("request: %v", err)
	}
	if err := json.Unmarshal(modified.NewBody, &requestMap); err != nil {
		return nil, unjudged("request: %v", err)
	}
	if request.UseBeamSearch || request.EnforcedTokens != nil || request.EnforcedStr != nil {
		return nil, unjudged("the request does not sample on the tape")
	}
	if request.Seed == nil || *request.Seed < 0 || *request.Seed >= 1<<63 || *request.Seed != math.Trunc(*request.Seed) {
		return nil, unjudged("seed is not a whole non-negative number")
	}
	thresholds, calibrated := settings.thresholds(request.Model)
	if !calibrated {
		return nil, unjudged("no thresholds for model %q", request.Model)
	}

	original, err := UnmarshalResponsePayload(responsePayload)
	if err != nil {
		return nil, unjudged("stored response: %v", err)
	}
	enforced, err := original.GetEnforcedTokens()
	if err != nil || IsEmptySentinelTokens(enforced) || len(enforced.Tokens) == 0 {
		return nil, unjudged("stored response carries no answer tokens")
	}
	if len(replayResponse) == 0 {
		return nil, unjudged("the logprob comparison kept no replay response")
	}
	replay, err := parseReplayResponse(replayResponse)
	if err != nil {
		return nil, unjudged("replay response: %v", err)
	}
	replayed := replay.ExtractLogits()
	if len(replayed) < len(enforced.Tokens) {
		return nil, unjudged("the replay returned %d of %d positions", len(replayed), len(enforced.Tokens))
	}
	past := len(replayed) - len(enforced.Tokens)
	// Count mismatches only for stored tokens. Score an appended stop token separately.
	positions := replayed[:len(enforced.Tokens)]
	out := make([]int, len(positions))
	logprobs := make([]map[int]float64, len(positions))
	for i, position := range positions {
		id, ok := tokenID(position.Token)
		if answer, known := tokenID(enforced.Tokens[i].Token); !ok || !known || id != answer {
			return nil, unjudged("position %d of the replay is not the answer's token", i)
		}
		out[i] = id
		logprobs[i] = map[int]float64{id: position.Logprob}
		for _, top := range position.TopLogprobs {
			if candidate, ok := tokenID(top.Token); ok {
				logprobs[i][candidate] = top.Logprob
			}
		}
	}
	greedy := request.Temperature != nil && *request.Temperature == 0
	result := &TapeResult{
		Signals:     ScoreTape(logprobs, out, uint64(*request.Seed), greedy),
		Temperature: request.Temperature,
		TopP:        request.TopP,
		TopK:        request.TopK,
		Grammar:     completionapi.GrammarConstrained(requestMap),
		Finish:      storedFinishReason(responsePayload),
		ReplayPast:  past,
		Thresholds:  thresholds,
		EndLimit:    settings.endLimit(request.Model),
	}
	// Use the validator's replay to determine where the answer ended.
	// The executor can report a different finish_reason.
	end, endCandidates := -1, map[int]float64(nil)
	switch {
	case past > 0:
		appended := replayed[len(enforced.Tokens)]
		if id, ok := tokenID(appended.Token); ok {
			result.End, end = "appended", id
			endCandidates = map[int]float64{id: appended.Logprob}
			for _, top := range appended.TopLogprobs {
				if candidate, ok := tokenID(top.Token); ok {
					endCandidates[candidate] = top.Logprob
				}
			}
		}
	case replayFinishReason(replayResponse) == "stop":
		result.End, end, endCandidates = "token", out[len(out)-1], logprobs[len(out)-1]
	}
	if result.End != "" {
		step := len(out) - 1
		if result.End == "appended" {
			step = len(out)
		}
		// Convert the score difference back to logits at the sampling temperature.
		scale := 1.0
		if request.Temperature != nil && !greedy {
			scale = math.Max(*request.Temperature, minTemperature)
		}
		gap, masked := lag(endCandidates, end, uint64(*request.Seed), uint32(step), greedy)
		result.EndGap = math.Min(gap*scale, endGapCeiling)
		if masked {
			result.EndGap = endGapCeiling
		}
	}
	return result, nil
}

func finishReasonOf(body []byte) string {
	var resp struct {
		Choices []struct {
			FinishReason string `json:"finish_reason"`
		} `json:"choices"`
	}
	if json.Unmarshal(body, &resp) != nil || len(resp.Choices) == 0 {
		return ""
	}
	return resp.Choices[0].FinishReason
}

func storedFinishReason(responsePayload []byte) string {
	var streamed completionapi.SerializedStreamedResponse
	if json.Unmarshal(responsePayload, &streamed) != nil || len(streamed.Events) == 0 {
		return finishReasonOf(responsePayload)
	}
	return lastFinishReason(streamed.Events)
}

func replayFinishReason(replayResponse []byte) string {
	lines, isStream := replayDataLines(replayResponse)
	if !isStream {
		return finishReasonOf(replayResponse)
	}
	return lastFinishReason(lines)
}

func lastFinishReason(events []string) string {
	finish := ""
	for _, line := range events {
		data, ok := strings.CutPrefix(line, "data:")
		if !ok || strings.TrimSpace(data) == "[DONE]" {
			continue
		}
		if f := finishReasonOf([]byte(data)); f != "" {
			finish = f
		}
	}
	return finish
}

func unjudged(format string, args ...any) error {
	return fmt.Errorf("%w: %s", ErrTapeUnjudged, fmt.Sprintf(format, args...))
}

func tokenID(s string) (int, bool) {
	id, err := strconv.Atoi(strings.TrimPrefix(s, "token_id:"))
	return id, err == nil && id >= 0
}
