//go:build devshard_test

package inference

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	nmgen "common/nodemanager/gen"
	devshardpkg "devshard"
	"devshard/types"

	"github.com/stretchr/testify/require"
)

func TestUsageRenderRestoresStreamedAssistantTurn(t *testing.T) {
	const prompt = `{
		"model":"deepseek-ai/DeepSeek-V4-Flash-0731",
		"messages":[{"role":"user","content":"find it"}],
		"stream":true,"max_tokens":2,"logit_bias":{"7":1},
		"chat_template_kwargs":{"other_option":true},
		"tools":[{"type":"function","function":{"name":"find","parameters":{"properties":{"query":{"type":"string"}}}}}]
	}`
	response := challengeStream(t,
		`{"choices":[{"index":1,"delta":{"content":"ignore"}},{"index":0,"delta":{"reasoning":"think","reasoning_content":"duplicate","tool_calls":[{"index":0,"id":"call_1","function":{"name":"find","arguments":"{\"query\":\"Hel"}}]},"logprobs":{"content":[{"token":"x"}]}}]}`,
		`{"choices":[{"index":0,"delta":{"content":"result","reasoning_content":" twice","tool_calls":[{"index":0,"function":{"arguments":"lo "}}]},"logprobs":{"content":[{"token":"x"}]},"finish_reason":"length"}]}`)

	result, rendered := checkUsageWithRenderedCounts(t, prompt, response, usageCountTestModel, 0, 2, 12, 4)
	require.Equal(t, types.UsageChallengeOutcome_USAGE_CHALLENGE_OUTCOME_VALID, result.Outcome)
	require.Len(t, rendered, 3, "render should receive the prompt and both assistant turns")
	var gotTurn map[string]any
	for _, body := range rendered {
		require.NotContains(t, body, "logit_bias")
		require.Equal(t, true, body["include_reasoning"])
		require.Equal(t, map[string]any{"thinking": true, "other_option": true}, body["chat_template_kwargs"])
		messages := body["messages"].([]any)
		if len(messages) == 2 {
			turn := messages[1].(map[string]any)
			if turn["content"] != "" {
				gotTurn = turn
			}
		}
	}
	require.Equal(t, map[string]any{
		"role": "assistant", "content": "result", "reasoning": "think twice",
		"tool_calls": []any{map[string]any{
			"id": "call_1", "type": "function",
			"function": map[string]any{"name": "find", "arguments": `{"query":"Hello "}`},
		}},
	}, gotTurn)
}

func TestUsageRenderBoundsAndUTF8Tail(t *testing.T) {
	const prompt = `{"model":"deepseek-ai/DeepSeek-V4-Flash-0731","messages":[{"role":"user","content":"say hi"}],"max_tokens":100,"min_tokens":1,"stop":["x","zz"]}`
	// With the renderer counting two output tokens, the bound is 1 + 2*2 + 8 + 2 = 15.
	// The renderer counts 12 input tokens, so the input bound is 12 + 96 = 108.
	for _, tt := range []struct {
		name        string
		model       string
		finish      string
		inputClaim  uint64
		outputClaim uint64
		deviation   int64
	}{
		{name: "both bounds at equality", finish: "stop", inputClaim: 108, outputClaim: 15},
		{name: "input above bound", finish: "stop", inputClaim: 109, outputClaim: 15, deviation: 97},
		{name: "output above bound", finish: "stop", inputClaim: 108, outputClaim: 16, deviation: 14},
		{name: "length excludes three positions", finish: "length", inputClaim: 108, outputClaim: 18},
		{name: "length cannot exclude four positions", finish: "length", inputClaim: 108, outputClaim: 19, deviation: 17},
		// GLM has the same output terms here and an input spread of 8.
		{name: "GLM at both bounds", model: "zai-org/GLM-5.3-Flash", finish: "stop", inputClaim: 20, outputClaim: 15},
		{name: "GLM input above bound", model: "zai-org/GLM-5.3-Flash", finish: "stop", inputClaim: 21, outputClaim: 15, deviation: 9},
		{name: "GLM output above bound", model: "zai-org/GLM-5.3-Flash", finish: "stop", inputClaim: 20, outputClaim: 16, deviation: 14},
	} {
		t.Run(tt.name, func(t *testing.T) {
			model := tt.model
			if model == "" {
				model = usageCountTestModel
			}
			response := challengeStream(t,
				fmt.Sprintf(`{"choices":[{"index":0,"delta":{"content":"text"},"logprobs":{"content":[%s]}}]}`, usageTestLogprobs(16)),
				fmt.Sprintf(`{"choices":[{"index":0,"delta":{},"logprobs":{"content":[%s]},"finish_reason":%q}]}`, usageTestLogprobs(4), tt.finish))
			result, rendered := checkUsageWithRenderedCounts(t, prompt, response, model, tt.inputClaim, tt.outputClaim, 12, 2)
			if tt.deviation == 0 {
				require.Equal(t, types.UsageChallengeOutcome_USAGE_CHALLENGE_OUTCOME_VALID, result.Outcome)
				require.Len(t, rendered, 3, "the validator should render both counts at the bound")
				return
			}
			require.Equal(t, devshardpkg.UsageChallengeResult{
				Outcome:   types.UsageChallengeOutcome_USAGE_CHALLENGE_OUTCOME_VIOLATION,
				Fault:     types.UsageChallengeFault_USAGE_CHALLENGE_FAULT_USAGE_INFLATED,
				Deviation: tt.deviation,
			}, result, "render should identify an inflated claim")
		})
	}
}

func TestUsageRenderHeldArgumentPreservesInputFinding(t *testing.T) {
	const prompt = `{
		"model":"MiniMaxAI/MiniMax-M2.7","messages":[{"role":"user","content":"find it"}],"max_tokens":2,
		"tools":[{"type":"function","function":{"name":"find","parameters":{"properties":{"query":{"type":"object"}}}}}]
	}`
	const response = `{"choices":[{"index":0,"message":{"tool_calls":[{"id":"call_1","function":{"name":"find","arguments":"{\"query\":{"}}]},"logprobs":{"content":[{"token":"x"},{"token":"y"}]},"finish_reason":"length"}]}`
	const model = "MiniMaxAI/MiniMax-M2.7"
	// The limit is 12 rendered input tokens plus the model's spread of 38.
	result, rendered := checkUsageWithRenderedCounts(t, prompt, response, model, 50, 2, 12, 0)
	require.Equal(t, devshardpkg.UsageChallengeResult{
		Outcome: types.UsageChallengeOutcome_USAGE_CHALLENGE_OUTCOME_INCONCLUSIVE_RECORD,
		Reason:  types.UsageChallengeInconclusiveReason_USAGE_CHALLENGE_INCONCLUSIVE_REASON_TRUNCATED_TOOL_ARGUMENT,
	}, result, "the truncated output cannot be established at the input bound")
	require.Len(t, rendered, 1, "the held argument should leave only the prompt to count")

	result, rendered = checkUsageWithRenderedCounts(t, prompt, response, model, 51, 2, 12, 0)
	require.Equal(t, devshardpkg.UsageChallengeResult{
		Outcome:   types.UsageChallengeOutcome_USAGE_CHALLENGE_OUTCOME_VIOLATION,
		Fault:     types.UsageChallengeFault_USAGE_CHALLENGE_FAULT_USAGE_INFLATED,
		Deviation: 39,
	}, result, "a held argument does not erase the proven input inflation")
	require.Len(t, rendered, 1)
}

func TestUsageRenderCountsOnlyApplicableParts(t *testing.T) {
	const response = `{"choices":[{"index":0,"message":{"content":"text"},"logprobs":{"content":[{"token":"x"}]}}]}`
	// The object argument is cut where the claim reaches max_tokens.
	const cutPrompt = `{"messages":[{"role":"user","content":"find it"}],"max_tokens":1,%s
		"tools":[{"type":"function","function":{"name":"find","parameters":{"properties":{"query":{"type":"object"}}}}}]}`
	const cutResponse = `{"choices":[{"index":0,"message":{"tool_calls":[{"id":"call_1","function":{"name":"find","arguments":"{\"query\":{"}}]},"logprobs":{"content":[{"token":"x"}]},"finish_reason":"length"}]}`
	for _, tt := range []struct {
		name     string
		model    string
		prompt   string
		response string
		calls    int
	}{
		{
			name: "grammar leaves just the prompt", model: usageCountTestModel, calls: 1,
			prompt: `{"messages":[{"role":"user","content":"hi"}],"response_format":{"type":"json_object"}}`,
		},
		{
			name: "image leaves just the assistant turns", model: usageCountTestModel, calls: 2,
			prompt: `{"messages":[{"role":"user","content":[{"type":"image_url","image_url":{"url":"https://example.test/a.png"}}]}]}`,
		},
		{
			name: "model without allowances", model: "model-without-allowances", calls: 0,
			prompt: `{"messages":[{"role":"user","content":"hi"}]}`,
		},
		{
			name: "grammar leaves the output uncounted before the cut does", model: usageCountTestModel, calls: 1,
			prompt: fmt.Sprintf(cutPrompt, `"response_format":{"type":"json_object"},`), response: cutResponse,
		},
		{
			name: "model without allowances has no output count to cut", model: "model-without-allowances", calls: 0,
			prompt: fmt.Sprintf(cutPrompt, ""), response: cutResponse,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			body := response
			if tt.response != "" {
				body = tt.response
			}
			result, rendered := checkUsageWithRenderedCounts(t, tt.prompt, body, tt.model, 0, 1, 12, 2)
			require.Equal(t, types.UsageChallengeOutcome_USAGE_CHALLENGE_OUTCOME_VALID, result.Outcome)
			require.Len(t, rendered, tt.calls, "only applicable counts should reach render")
		})
	}
}

func TestUsageRenderRejectsBrokenEarlierCallBeforeRender(t *testing.T) {
	const prompt = `{"messages":[{"role":"user","content":"find it"}],"max_tokens":100}`
	const response = `{"choices":[{"index":0,"message":{"tool_calls":[{"id":"call_1","function":{"name":"find","arguments":"{\"a\":"}},{"id":"call_2","function":{"name":"find","arguments":"{}"}}]},"logprobs":{"content":[{"token":"x"}]}}]}`
	result, rendered := checkUsageWithRenderedCounts(t, prompt, response, usageCountTestModel, 0, 1, 12, 2)
	require.Equal(t, devshardpkg.UsageChallengeResult{
		Outcome:   types.UsageChallengeOutcome_USAGE_CHALLENGE_OUTCOME_VIOLATION,
		Fault:     types.UsageChallengeFault_USAGE_CHALLENGE_FAULT_USAGE_INFLATED,
		Deviation: 1,
	}, result, "the last argument is the only one a cut may leave unfinished")
	require.Empty(t, rendered)
}

func TestUsageChallengeUnreadableAnswerFieldIsTheExecutorsFault(t *testing.T) {
	const prompt = `{"messages":[{"role":"user","content":"hi"}]}`
	for name, field := range map[string]string{
		"reasoning":         `"reasoning":1`,
		"reasoning content": `"reasoning_content":{}`,
		"tool calls":        `"tool_calls":"find"`,
	} {
		t.Run(name, func(t *testing.T) {
			for _, response := range []string{
				`{"choices":[{"index":0,"message":{` + field + `},"logprobs":{"content":[{"token":"x"}]}}]}`,
				challengeStream(t, `{"choices":[{"index":0,"delta":{`+field+`},"logprobs":{"content":[{"token":"x"}]}}]}`),
			} {
				result, rendered := checkUsageWithRenderedCounts(t, prompt, response, usageCountTestModel, 0, 1, 12, 2)
				require.Equal(t, devshardpkg.UsageChallengeResult{
					Outcome: types.UsageChallengeOutcome_USAGE_CHALLENGE_OUTCOME_VIOLATION,
					Fault:   types.UsageChallengeFault_USAGE_CHALLENGE_FAULT_MALFORMED_PAYLOAD,
				}, result, "a signed answer no client can read is not the verifier's failure")
				require.Empty(t, rendered)
			}
		})
	}
}

const usageCountTestModel = "deepseek-ai/DeepSeek-V4-Flash-0731"

func TestUsageRenderToolCallOutput(t *testing.T) {
	const prompt = `{
		"messages":[{"role":"user","content":"find it"}],"max_tokens":40,
		"tools":[{"type":"function","function":{"name":"find","parameters":{"type":"object","properties":{
			"text":{"type":"string"},"filters":{"type":"object"},"days":{"type":"number"},"note":{"type":["string","null"]}
		}}}}]
	}`
	const glm = "zai-org/GLM-5.3-Flash"
	const minimax = "MiniMaxAI/MiniMax-M2.7"
	inconclusive := devshardpkg.UsageChallengeResult{
		Outcome: types.UsageChallengeOutcome_USAGE_CHALLENGE_OUTCOME_INCONCLUSIVE_RECORD,
		Reason:  types.UsageChallengeInconclusiveReason_USAGE_CHALLENGE_INCONCLUSIVE_REASON_TRUNCATED_TOOL_ARGUMENT,
	}
	valid := devshardpkg.UsageChallengeResult{Outcome: types.UsageChallengeOutcome_USAGE_CHALLENGE_OUTCOME_VALID}
	violation := func(deviation int64) devshardpkg.UsageChallengeResult {
		return devshardpkg.UsageChallengeResult{
			Outcome:   types.UsageChallengeOutcome_USAGE_CHALLENGE_OUTCOME_VIOLATION,
			Fault:     types.UsageChallengeFault_USAGE_CHALLENGE_FAULT_USAGE_INFLATED,
			Deviation: deviation,
		}
	}
	for _, tt := range []struct {
		name, model, arguments, repairedArguments string
		outputClaim, inputClaim                   uint64
		positions, renderCalls                    int
		want                                      devshardpkg.UsageChallengeResult
	}{
		{name: "GLM held object after text", model: glm, arguments: `{"text": "find it", "filters": `, outputClaim: 30, renderCalls: 1, want: inconclusive},
		{name: "MiniMax held object first", model: minimax, arguments: `{"filters": `, outputClaim: 30, renderCalls: 1, want: inconclusive},
		{name: "MiniMax held number", model: minimax, arguments: `{"text": "find it", "days": `, outputClaim: 30, renderCalls: 1, want: inconclusive},
		{name: "nullable string with no value", model: glm, arguments: `{"text": "find it", "note": `, outputClaim: 30, renderCalls: 1, want: inconclusive},
		{name: "DeepSeek closed object", arguments: `{"text": "find it"}`, outputClaim: 30, renderCalls: 3, want: inconclusive},
		{name: "DeepSeek empty object", arguments: `{}`, outputClaim: 30, renderCalls: 3, want: inconclusive},
		{name: "DeepSeek closed object at max tokens", arguments: `{"text": "find it"}`, outputClaim: 40, renderCalls: 3, want: inconclusive},
		{name: "tool call at output bound", arguments: `{}`, outputClaim: 26, renderCalls: 3, want: valid},
		{name: "no tool call at output bound", outputClaim: 30, renderCalls: 3, want: valid},
		{name: "no tool call above output bound", outputClaim: 31, renderCalls: 2, want: violation(29)},
		{name: "tool call above both bounds", arguments: `{}`, outputClaim: 30, inputClaim: 109, renderCalls: 3, want: violation(97)},
		{name: "tool call above positions", arguments: `{}`, outputClaim: 30, positions: 26, want: violation(4)},
		{name: "tool call above max tokens", arguments: `{}`, outputClaim: 41, want: violation(1)},
		{
			name: "repair open string", arguments: `{"text": "find it`, repairedArguments: `{"text": "find it"}`,
			outputClaim: 26, renderCalls: 3, want: valid,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			model := tt.model
			if model == "" {
				model = usageCountTestModel
			}
			positions := tt.positions
			if positions == 0 {
				positions = 40
			}
			message, finish := `{"content":"find it"}`, "stop"
			if tt.arguments != "" {
				message = fmt.Sprintf(`{"tool_calls":[{"id":"call_1","type":"function","function":{"name":"find","arguments":%q}}]}`, tt.arguments)
				finish = "tool_calls"
			}
			response := fmt.Sprintf(`{"choices":[{"index":0,"message":%s,"logprobs":{"content":[%s]},"finish_reason":%q}]}`,
				message, usageTestLogprobs(positions), finish)
			result, rendered := checkUsageWithRenderedCounts(t, prompt, response, model, tt.inputClaim, tt.outputClaim, 12, 2)
			if result != tt.want {
				t.Errorf("verdict = %s/%s/%s (deviation %d), want %s/%s/%s (deviation %d)",
					result.Outcome, result.Fault, result.Reason, result.Deviation,
					tt.want.Outcome, tt.want.Fault, tt.want.Reason, tt.want.Deviation)
			}
			require.Len(t, rendered, tt.renderCalls)
			if tt.repairedArguments != "" {
				messages := rendered[1]["messages"].([]any)
				turn := messages[len(messages)-1].(map[string]any)
				call := turn["tool_calls"].([]any)[0].(map[string]any)
				require.Equal(t, tt.repairedArguments, call["function"].(map[string]any)["arguments"])
			}
		})
	}
}

// A tool parser serves nothing of a call until its name is complete. An honest answer cut there has
// counted tokens and neither text nor a call.
func TestUsageRenderAllowsACutBeforeTheToolName(t *testing.T) {
	const withTools = `{
		"messages":[{"role":"user","content":"weather?"}],"max_tokens":100,
		"tools":[{"type":"function","function":{"name":"now"}},{"type":"function","function":{"name":"get_weather_forecast"}}]
	}`
	const withoutTools = `{"messages":[{"role":"user","content":"weather?"}],"max_tokens":100}`
	// Service tokens, three trailing positions of a length cut, one call's markup and the longest name in bytes.
	const deepSeekBound = 8 + 3 + 14 + 20
	const glmBound = 8 + 3 + 20
	for _, tt := range []struct {
		name, model, prompt string
		outputClaim         uint64
		deviation           int64
	}{
		{name: "DeepSeek at the bound", model: usageCountTestModel, prompt: withTools, outputClaim: deepSeekBound},
		{name: "DeepSeek above the bound", model: usageCountTestModel, prompt: withTools, outputClaim: deepSeekBound + 1, deviation: deepSeekBound + 1},
		{name: "GLM at the bound", model: "zai-org/GLM-5.3-Flash", prompt: withTools, outputClaim: glmBound},
		{name: "GLM above the bound", model: "zai-org/GLM-5.3-Flash", prompt: withTools, outputClaim: glmBound + 1, deviation: glmBound + 1},
		{name: "request without tools", model: usageCountTestModel, prompt: withoutTools, outputClaim: 12, deviation: 12},
	} {
		t.Run(tt.name, func(t *testing.T) {
			response := challengeStream(t, fmt.Sprintf(
				`{"choices":[{"index":0,"delta":{},"logprobs":{"content":[%s]},"finish_reason":"length"}]}`, usageTestLogprobs(60)))
			result, _ := checkUsageWithRenderedCounts(t, tt.prompt, response, tt.model, 0, tt.outputClaim, 12, 2)
			want := devshardpkg.UsageChallengeResult{Outcome: types.UsageChallengeOutcome_USAGE_CHALLENGE_OUTCOME_VALID}
			if tt.deviation != 0 {
				want = devshardpkg.UsageChallengeResult{
					Outcome:   types.UsageChallengeOutcome_USAGE_CHALLENGE_OUTCOME_VIOLATION,
					Fault:     types.UsageChallengeFault_USAGE_CHALLENGE_FAULT_USAGE_INFLATED,
					Deviation: tt.deviation,
				}
			}
			require.Equal(t, want, result)
		})
	}
}

// An empty answer does not tell which mode the executor ran in. A build in chat mode drops the reasoning of
// earlier turns, so the prompt is counted with reasoning on, and the empty turn as the request asked.
func TestUsageRenderCountsEarlierReasoningOfAnEmptyAnswer(t *testing.T) {
	const prompt = `{
		"messages":[{"role":"user","content":"weather?"},
			{"role":"assistant","content":"","reasoning":"call the tool","tool_calls":[{"id":"call_1","type":"function","function":{"name":"now","arguments":"{}"}}]},
			{"role":"tool","tool_call_id":"call_1","content":"noon"}],
		"max_tokens":100%s
	}`
	const empty = `{"choices":[{"index":0,"message":{"content":""},"logprobs":{"content":[{"token":"x"}]},"finish_reason":"stop"}]}`
	for _, tt := range []struct {
		name, model, options string
		promptKwargs, kwargs any
	}{
		{name: "request names no mode", model: usageCountTestModel, promptKwargs: map[string]any{"thinking": true}},
		{name: "request has another option", model: usageCountTestModel, options: `,"chat_template_kwargs":{"other":1}`,
			promptKwargs: map[string]any{"other": 1.0, "thinking": true}, kwargs: map[string]any{"other": 1.0}},
		{name: "request turns reasoning off", model: usageCountTestModel, options: `,"chat_template_kwargs":{"thinking":false}`,
			promptKwargs: map[string]any{"thinking": false}, kwargs: map[string]any{"thinking": false}},
		{name: "model whose builds share a default", model: "MiniMaxAI/MiniMax-M2.7"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			result, rendered := checkUsageWithRenderedCounts(t, fmt.Sprintf(prompt, tt.options), empty, tt.model, 12, 1, 12, 0)
			require.Equal(t, types.UsageChallengeOutcome_USAGE_CHALLENGE_OUTCOME_VALID, result.Outcome)
			require.Len(t, rendered, 3)
			for _, body := range rendered {
				want := tt.promptKwargs
				if body["add_generation_prompt"] == false {
					want = tt.kwargs
				}
				require.Equal(t, want, body["chat_template_kwargs"])
			}
		})
	}
}

func usageTestLogprobs(n int) string {
	return strings.Repeat(`{"token":"x"},`, n-1) + `{"token":"x"}`
}

func checkUsageWithRenderedCounts(t *testing.T, prompt, response, model string, input, output uint64, inputCount, outputCount int) (devshardpkg.UsageChallengeResult, []map[string]any) {
	t.Helper()
	validator, calls := usageCountValidator(t, prompt, response, model, inputCount, outputCount)
	req := faultReq(10)
	req.Model, req.InputTokens, req.OutputTokens = model, input, output
	result, err := validator.CheckUsageChallenge(context.Background(), req)
	require.NoError(t, err)
	observed := make([]map[string]any, 0, len(calls))
	for len(calls) > 0 {
		observed = append(observed, <-calls)
	}
	return result, observed
}

func usageCountValidator(t *testing.T, prompt, response, model string, inputCount, outputCount int) (*Validator, <-chan map[string]any) {
	t.Helper()
	calls := make(chan map[string]any, 4)
	render := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Errorf("decode render request: %v", err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		select {
		case calls <- body:
		default:
			t.Error("unexpected extra render request")
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		count := inputCount
		messages, _ := body["messages"].([]any)
		if len(messages) > 1 {
			turn, _ := messages[len(messages)-1].(map[string]any)
			if turn["content"] != "" || turn["tool_calls"] != nil {
				count += outputCount
			}
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"token_ids": make([]int, count)})
	}))
	t.Cleanup(render.Close)
	client := startEngineMLClient(t, &engineMockNM{
		acquireFunc: func(_ context.Context, req *nmgen.AcquireMLNodeRequest) (*nmgen.AcquireMLNodeResponse, error) {
			if req.GetModel() != model {
				t.Errorf("acquire model = %q, want %q", req.GetModel(), model)
			}
			return &nmgen.AcquireMLNodeResponse{Endpoint: render.URL, NodeId: "node-1", LockId: "lock-1"}, nil
		},
	})
	fetch := func(context.Context, devshardpkg.ValidateRequest, string, uint64) ([]byte, []byte, error) {
		return []byte(prompt), []byte(response), nil
	}
	validator := newFaultTestValidator(10, true, fetch, nil, nil)
	validator.engine = newTestEngine(client, nil, nil)
	return validator, calls
}
