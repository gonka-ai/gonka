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

// The tape of a request is the noise vLLM adds to the processed logprobs when
// it samples under the request's seed: the token of a position is the argmax
// of logprob + noise, and the noise is a public function of the seed, the
// position and the token (philox.go). On the replay of the logprob comparison
// the validator recomputes the noise and counts the positions whose token is
// not the winner. The design and its measurements:
// devshard/docs/proposals/tape-validation.md.

// tapeLogprobsMode is the logprobs mode the tape is read in: the logprobs the
// engine sampled from, after the temperature, the cuts, the penalties and the
// masks of the request.
const tapeLogprobsMode = "processed_logprobs"

// maskedLogprob is at or above what the engine reports for a token its
// sampler masked out.
const maskedLogprob = -9000.0

// minTemperature: vLLM samples a temperature under 0.01 at 0.01, and only a
// temperature of 0 greedily.
const minTemperature = 0.01

// ErrTapeUnjudged marks an answer whose tape the validator cannot judge. It is
// not a verdict on the executor.
var ErrTapeUnjudged = errors.New("tape not judged")

// TapeSignals summarise one answer. Count is the number of positions whose
// token is not the argmax of logprob + noise among the tokens the replay
// returned, MaxGap the largest score gap of those positions; it is reported,
// not judged. A greedy answer has no noise: Count is the positions whose token
// is not the most likely one and the gap is in logprob.
type TapeSignals struct {
	Steps  int     `json:"steps"`
	Count  int     `json:"count"`
	MaxGap float64 `json:"max_gap"`
	// Masked positions are counted off the winner but not scored: the
	// replaying engine masked the answer's token out of its own cut.
	Masked int `json:"masked,omitempty"`
}

// TapeThresholds challenge an answer with more positions off the winner than
// the model's honest share allows for its length.
type TapeThresholds struct {
	FlipRate float64
}

// tapeThresholds: the honest share of positions off the winner by model, with
// two points for nodes that were not measured.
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

// TapeModel is an operator's setting of one model. A zero field keeps the
// built-in value.
type TapeModel struct {
	FlipRate    float64 `json:"flip_rate"`
	EndGapLimit float64 `json:"end_gap_limit"`
}

// TapeSettings are an operator's settings by model name, on top of the
// built-in table. Nil is the built-in table.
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

// Pass is the binomial bound on the positions off the winner: the honest count
// over the answer's positions is Binomial(steps, FlipRate), and an answer
// passes within the 99.5 % bound of it (normal quantile 2.576).
func (t TapeThresholds) Pass(s TapeSignals) bool {
	n := float64(s.Steps)
	bound := t.FlipRate*n + 2.576*math.Sqrt(n*t.FlipRate*(1-t.FlipRate)) + 0.5
	return s.Steps > 0 && float64(s.Count) <= bound
}

// ScoreTape scores an answer on the processed logprobs of its positions:
// logprobs[t] maps a token to its logprob at position t and includes the
// answer's own token out[t]. A greedy answer has no tape: its token must be
// the most likely one.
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

// lag is how far token x sits behind the best other candidate of its position
// under the seed's noise, zero when it is the winner, and whether the engine
// masked x out of its sampler.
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

// TapeResult holds the signals of an answer scored on its tape and what the
// request asked of the sampler: a share that drifts with one of these is seen
// in the log without the ML node's own.
type TapeResult struct {
	Signals TapeSignals
	// Temperature, TopP and TopK are the request's own, nil when it leaves
	// them to the model's defaults.
	Temperature, TopP, TopK *float64
	// Grammar is set when the request decodes under a structured-output grammar.
	Grammar bool
	// Finish is the finish_reason the executor stored, ReplayPast the number
	// of positions the replay ran past the answer: one when the answer carries
	// no end token and the engine added its own.
	Finish     string
	ReplayPast int
	// End says which token ended the answer for the validator's engine:
	// "token" when the replay stopped on the answer's own last token,
	// "appended" when the answer carried none and the engine closed it with
	// its own, empty when the replay ran to the token limit. EndGap is how far
	// that token sits behind the winner of its position, in logits.
	End    string
	EndGap float64
	// Thresholds and EndLimit are what the answer is judged by.
	Thresholds TapeThresholds
	EndLimit   float64
}

// Pass reports whether the answer stays within the model's thresholds.
func (r TapeResult) Pass() bool {
	return r.Thresholds.Pass(r.Signals)
}

// endGapLimit bounds, in logits, how far behind the winner of its position the
// token that ends an answer may sit: the share of positions cannot see an
// answer cut short.
const endGapLimit = 10.0

// endGapCeiling stands for an end token the validator's sampler masked out.
const endGapCeiling = 9000.0

// EndPasses reports whether the answer ends where its tape ends it.
func (r TapeResult) EndPasses() bool {
	return r.End == "" || r.EndGap <= r.EndLimit
}

// TapeOfReplay scores a stored answer on its tape from the response of the
// replay the logprob comparison made for it: no further call to the engine.
// replayResponse is ValidationResult.GetValidationResponseBytes, logprobsMode
// the mode the replay was made in, settings the operator's (nil for the
// built-in table). An answer the validator cannot judge returns
// ErrTapeUnjudged with the cause.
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
	// The output of these was not sampled on the tape.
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
	// The engine ends a forced answer that carries no end token with one of
	// its own, so a replay may run past the answer; the answer's positions are
	// all there, as the logprob comparison reads them. A shorter replay lost
	// positions of the answer.
	replayed := replay.ExtractLogits()
	if len(replayed) < len(enforced.Tokens) {
		return nil, unjudged("the replay returned %d of %d positions", len(replayed), len(enforced.Tokens))
	}
	past := len(replayed) - len(enforced.Tokens)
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
	// Where the answer ends is read from the validator's own engine, not from
	// the finish_reason the executor stored: the engine stops on the answer's
	// last token, or closes an answer that carries no end token with its own,
	// or runs to the token limit.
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
		// Processed logprobs are logits over the temperature the engine sampled at.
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

// storedFinishReason is the finish_reason of the stored answer: the choice's
// in a JSON body, the last non-empty one in the events of a stream.
func storedFinishReason(responsePayload []byte) string {
	var streamed completionapi.SerializedStreamedResponse
	if json.Unmarshal(responsePayload, &streamed) != nil || len(streamed.Events) == 0 {
		return finishReasonOf(responsePayload)
	}
	return lastFinishReason(streamed.Events)
}

// replayFinishReason is the finish_reason the validator's engine gave the replay.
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

// tokenID reads a token the engine wrote as its id, bare or as "token_id:N".
func tokenID(s string) (int, bool) {
	id, err := strconv.Atoi(strings.TrimPrefix(s, "token_id:"))
	return id, err == nil && id >= 0
}
