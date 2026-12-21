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
	"testing/synctest"

	nmgen "common/nodemanager/gen"
	devshardpkg "devshard"
	"devshard/types"

	"github.com/stretchr/testify/require"
)

// Test flow:
//  1. Stream split reasoning, content and a cut string argument alongside another choice.
//  2. Inspect all three requests for the signed controls, template options and reconstructed primary turn.
func TestUsageRenderRestoresStreamedAssistantTurn(t *testing.T) {
	const prompt = `{
		"model":"deepseek-ai/DeepSeek-V4-Flash-0731",
		"messages":[{"role":"user","content":"find it"}],
		"stream":true,"max_tokens":2,"logit_bias":{},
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
		require.Equal(t, map[string]any{}, body["logit_bias"])
		require.NotContains(t, body, "include_reasoning")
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

// Test flow:
//  1. Store a complete message or a pair of message and delta fields on the same streamed choice.
//  2. Verify that matching text, reasoning and tool fragments reach the rendered turn once.
//  3. Require a malformed payload verdict before render if any visible part differs.
func TestUsageRenderChecksStreamedMessageAgainstDelta(t *testing.T) {
	const prompt = `{"messages":[{"role":"user","content":"hi"}]}`
	const message = `"message":{"role":"assistant","content":"answer","reasoning":"why","tool_calls":[{"function":{"name":"find","arguments":"{}"}}]}`
	const delta = `,"delta":{"content":"answer","reasoning_content":"why","tool_calls":[{"index":0,"function":{"arguments":"{}","name":"find"}}]}`
	for _, testCase := range []struct {
		name, change string
		malformed    bool
	}{
		{"message alone", "", false},
		{"matching parts", delta, false},
		{"different content", strings.Replace(delta, "answer", "other", 1), true},
		{"different reasoning", strings.Replace(delta, "why", "other", 1), true},
		{"different arguments", strings.Replace(delta, "{}", "[]", 1), true},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			response := challengeStream(t, `{"choices":[{"index":0,`+message+testCase.change+`,"logprobs":{"content":[{"token":"x"}]}}]}`)
			result, rendered := checkUsageWithRenderedCounts(t, prompt, response, usageCountTestModel, 0, 1, 12, 1)
			if testCase.malformed {
				require.Equal(t, types.UsageChallengeOutcome_USAGE_CHALLENGE_OUTCOME_VIOLATION, result.Outcome)
				require.Equal(t, types.UsageChallengeFault_USAGE_CHALLENGE_FAULT_MALFORMED_PAYLOAD, result.Fault)
				require.Empty(t, rendered)
				return
			}
			require.Equal(t, types.UsageChallengeOutcome_USAGE_CHALLENGE_OUTCOME_VALID, result.Outcome)
			require.Len(t, rendered, 3)
			turn := rendered[1]["messages"].([]any)[1].(map[string]any)
			require.Equal(t, "answer", turn["content"])
			require.Equal(t, "why", turn["reasoning"])
			calls := turn["tool_calls"].([]any)
			require.Len(t, calls, 1)
			require.Equal(t, map[string]any{"name": "find", "arguments": "{}"}, calls[0].(map[string]any)["function"])
		})
	}
}

// Test flow:
//  1. Render two output tokens for a bound of 1 + 2*2 + 8 + 2 = 15 and twelve input tokens with spreads of 96 or 8.
//  2. Vary claims and trailing empty positions, including a final visible delta without logprobs.
//  3. Check equality, deviation and the three-position discount only for a trailing length cut.
func TestUsageRenderBoundsAndUTF8Tail(t *testing.T) {
	const prompt = `{"model":"deepseek-ai/DeepSeek-V4-Flash-0731","messages":[{"role":"user","content":"say hi"}],"max_tokens":100,"min_tokens":1,"stop":["x","zz"]}`
	for _, testCase := range []struct {
		name        string
		model       string
		finish      string
		visibleTail bool
		inputClaim  uint64
		outputClaim uint64
		deviation   int64
	}{
		{name: "both bounds at equality", finish: "stop", inputClaim: 108, outputClaim: 15},
		{name: "input above bound", finish: "stop", inputClaim: 109, outputClaim: 15, deviation: 97},
		{name: "output above bound", finish: "stop", inputClaim: 108, outputClaim: 16, deviation: 14},
		{name: "length excludes three positions", finish: "length", inputClaim: 108, outputClaim: 18},
		{name: "visible final delta without logprobs", finish: "length", visibleTail: true, inputClaim: 108, outputClaim: 16, deviation: 14},
		{name: "length cannot exclude four positions", finish: "length", inputClaim: 108, outputClaim: 19, deviation: 17},
		{name: "GLM at both bounds", model: "zai-org/GLM-5.3-Flash", finish: "stop", inputClaim: 20, outputClaim: 15},
		{name: "GLM input above bound", model: "zai-org/GLM-5.3-Flash", finish: "stop", inputClaim: 21, outputClaim: 15, deviation: 9},
		{name: "GLM output above bound", model: "zai-org/GLM-5.3-Flash", finish: "stop", inputClaim: 20, outputClaim: 16, deviation: 14},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			model := testCase.model
			if model == "" {
				model = usageCountTestModel
			}
			finish := testCase.finish
			if testCase.visibleTail {
				finish = ""
			}
			events := []string{
				fmt.Sprintf(`{"choices":[{"index":0,"delta":{"content":"text"},"logprobs":{"content":[%s]}}]}`, usageTestLogprobs(16)),
				fmt.Sprintf(`{"choices":[{"index":0,"delta":{},"logprobs":{"content":[%s]},"finish_reason":%q}]}`, usageTestLogprobs(4), finish),
			}
			if testCase.visibleTail {
				events = append(events, `{"choices":[{"index":0,"delta":{"content":"end"},"finish_reason":"length"}]}`)
			}
			response := challengeStream(t, events...)
			result, rendered := checkUsageWithRenderedCounts(t, prompt, response, model, testCase.inputClaim, testCase.outputClaim, 12, 2)
			if testCase.deviation == 0 {
				require.Equal(t, types.UsageChallengeOutcome_USAGE_CHALLENGE_OUTCOME_VALID, result.Outcome)
				require.Len(t, rendered, 3, "the validator should render both counts at the bound")
				return
			}
			require.Equal(t, devshardpkg.UsageChallengeResult{
				Outcome:   types.UsageChallengeOutcome_USAGE_CHALLENGE_OUTCOME_VIOLATION,
				Fault:     types.UsageChallengeFault_USAGE_CHALLENGE_FAULT_USAGE_INFLATED,
				Deviation: testCase.deviation,
			}, result, "render should identify an inflated claim")
		})
	}
}

// Test flow:
//  1. Cut an object argument and vary the input claim at and above the bound of 12 + 38 tokens.
//  2. Check only the prompt is counted and proven input inflation survives an inconclusive output.
func TestUsageRenderHeldArgumentPreservesInputFinding(t *testing.T) {
	const prompt = `{
		"model":"MiniMaxAI/MiniMax-M2.7","messages":[{"role":"user","content":"find it"}],"max_tokens":2,
		"tools":[{"type":"function","function":{"name":"find","parameters":{"properties":{"query":{"type":"object"}}}}}]
	}`
	const response = `{"choices":[{"index":0,"message":{"tool_calls":[{"id":"call_1","function":{"name":"find","arguments":"{\"query\":{"}}]},"logprobs":{"content":[{"token":"x"},{"token":"y"}]},"finish_reason":"length"}]}`
	const model = "MiniMaxAI/MiniMax-M2.7"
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

// Test flow:
//  1. Vary grammar, image input, missing model allowance and an object cut at the token limit.
//  2. Check the verdict and the exact number of applicable render calls.
func TestUsageRenderCountsOnlyApplicableParts(t *testing.T) {
	const response = `{"choices":[{"index":0,"message":{"content":"text"},"logprobs":{"content":[{"token":"x"}]}}]}`
	const cutPrompt = `{"messages":[{"role":"user","content":"find it"}],"max_tokens":1,%s
		"tools":[{"type":"function","function":{"name":"find","parameters":{"properties":{"query":{"type":"object"}}}}}]}`
	const cutResponse = `{"choices":[{"index":0,"message":{"tool_calls":[{"id":"call_1","function":{"name":"find","arguments":"{\"query\":{"}}]},"logprobs":{"content":[{"token":"x"}]},"finish_reason":"length"}]}`
	for _, testCase := range []struct {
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
		t.Run(testCase.name, func(t *testing.T) {
			body := response
			if testCase.response != "" {
				body = testCase.response
			}
			result, rendered := checkUsageWithRenderedCounts(t, testCase.prompt, body, testCase.model, 0, 1, 12, 2)
			require.Equal(t, types.UsageChallengeOutcome_USAGE_CHALLENGE_OUTCOME_VALID, result.Outcome)
			require.Len(t, rendered, testCase.calls, "only applicable counts should reach render")
		})
	}
}

// Test flow:
//  1. Leave the first of two tool calls unfinished.
//  2. Check the verifier records inflation before contacting a renderer.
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

// Test flow:
//  1. Put invalid reasoning or tool fragments in a complete answer and a streamed delta.
//  2. Check each malformed payload is rejected before render.
func TestUsageChallengeUnreadableAnswerFieldIsTheExecutorsFault(t *testing.T) {
	const prompt = `{"messages":[{"role":"user","content":"hi"}]}`
	for name, field := range map[string]string{
		"reasoning":         `"reasoning":1`,
		"reasoning content": `"reasoning_content":{}`,
		"negative index":    `"tool_calls":[{"index":-1,"function":{"arguments":"{}"}}]`,
		"null arguments":    `"tool_calls":[{"function":{"arguments":null}}]`,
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

// Test flow:
//  1. Vary call completeness, schema, escaped tails, claim and model.
//  2. Check render counts, repaired arguments and verdicts for each case.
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
	for _, testCase := range []struct {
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
		{name: "unfinished long Unicode escape", arguments: `{"text":"a\U0001F60`, repairedArguments: `{"text":"a"}`, outputClaim: 1, renderCalls: 3, want: valid},
		{name: "unfinished hex escape", arguments: `{"text":"a\x4`, repairedArguments: `{"text":"a"}`, outputClaim: 1, renderCalls: 3, want: valid},
		{name: "terminal backslash", arguments: `{"text":"a\`, repairedArguments: `{"text":"a"}`, outputClaim: 1, renderCalls: 3, want: valid},
		{name: "escaped prefix", arguments: `{"text":"a\\u12`, repairedArguments: `{"text":"a\\u12"}`, outputClaim: 1, renderCalls: 3, want: valid},
		{name: "escaped quote", arguments: `{"text":"a\"b`, repairedArguments: `{"text":"a\"b"}`, outputClaim: 1, renderCalls: 3, want: valid},
		{name: "complete invalid escape", arguments: `{"text":"a\uZZZZ`, outputClaim: 1, renderCalls: 1, want: inconclusive},
		{name: "invalid escape before closing quote", arguments: `{"text":"a\q"`, outputClaim: 1, renderCalls: 1, want: inconclusive},
		{
			name: "repair open string", arguments: `{"text": "find it`, repairedArguments: `{"text": "find it"}`,
			outputClaim: 26, renderCalls: 3, want: valid,
		},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			model := testCase.model
			if model == "" {
				model = usageCountTestModel
			}
			positions := testCase.positions
			if positions == 0 {
				positions = 40
			}
			message, finish := `{"content":"find it"}`, "stop"
			if testCase.arguments != "" {
				message = fmt.Sprintf(`{"tool_calls":[{"id":"call_1","type":"function","function":{"name":"find","arguments":%q}}]}`, testCase.arguments)
				finish = "tool_calls"
			}
			response := fmt.Sprintf(`{"choices":[{"index":0,"message":%s,"logprobs":{"content":[%s]},"finish_reason":%q}]}`,
				message, usageTestLogprobs(positions), finish)
			result, rendered := checkUsageWithRenderedCounts(t, prompt, response, model, testCase.inputClaim, testCase.outputClaim, 12, 2)
			if result != testCase.want {
				t.Errorf("verdict = %s/%s/%s (deviation %d), want %s/%s/%s (deviation %d)",
					result.Outcome, result.Fault, result.Reason, result.Deviation,
					testCase.want.Outcome, testCase.want.Fault, testCase.want.Reason, testCase.want.Deviation)
			}
			require.Len(t, rendered, testCase.renderCalls)
			if testCase.repairedArguments != "" {
				messages := rendered[1]["messages"].([]any)
				turn := messages[len(messages)-1].(map[string]any)
				call := turn["tool_calls"].([]any)[0].(map[string]any)
				require.Equal(t, testCase.repairedArguments, call["function"].(map[string]any)["arguments"])
			}
		})
	}
}

// Test flow:
//  1. Cut an empty turn before the longest tool name can be served.
//  2. Check the bound includes service tokens, three trailing positions, one withheld header and the name in bytes when tools are offered.
func TestUsageRenderAllowsACutBeforeTheToolName(t *testing.T) {
	const withTools = `{
		"messages":[{"role":"user","content":"weather?"}],"max_tokens":100,
		"tools":[{"type":"function","function":{"name":"now"}},{"type":"function","function":{"name":"get_weather_forecast"}}]
	}`
	const withoutTools = `{"messages":[{"role":"user","content":"weather?"}],"max_tokens":100}`
	const deepSeekBound = 8 + 3 + 14 + 20
	const glmBound = 8 + 3 + 20
	for _, testCase := range []struct {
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
		t.Run(testCase.name, func(t *testing.T) {
			response := challengeStream(t, fmt.Sprintf(
				`{"choices":[{"index":0,"delta":{},"logprobs":{"content":[%s]},"finish_reason":"length"}]}`, usageTestLogprobs(60)))
			result, _ := checkUsageWithRenderedCounts(t, testCase.prompt, response, testCase.model, 0, testCase.outputClaim, 12, 2)
			want := devshardpkg.UsageChallengeResult{Outcome: types.UsageChallengeOutcome_USAGE_CHALLENGE_OUTCOME_VALID}
			if testCase.deviation != 0 {
				want = devshardpkg.UsageChallengeResult{
					Outcome:   types.UsageChallengeOutcome_USAGE_CHALLENGE_OUTCOME_VIOLATION,
					Fault:     types.UsageChallengeFault_USAGE_CHALLENGE_FAULT_USAGE_INFLATED,
					Deviation: testCase.deviation,
				}
			}
			require.Equal(t, want, result)
		})
	}
}

// Test flow:
//  1. Render an empty reply following earlier reasoning under several template settings.
//  2. Check the prompt retains earlier reasoning while the turn follows the requested mode.
func TestUsageRenderCountsEarlierReasoningOfAnEmptyAnswer(t *testing.T) {
	const prompt = `{
		"messages":[{"role":"user","content":"weather?"},
			{"role":"assistant","content":"","reasoning":"call the tool","tool_calls":[{"id":"call_1","type":"function","function":{"name":"now","arguments":"{}"}}]},
			{"role":"tool","tool_call_id":"call_1","content":"noon"}],
		"max_tokens":100%s
	}`
	const empty = `{"choices":[{"index":0,"message":{"content":""},"logprobs":{"content":[{"token":"x"}]},"finish_reason":"stop"}]}`
	for _, testCase := range []struct {
		name, model, options       string
		promptOptions, turnOptions any
	}{
		{name: "request names no mode", model: usageCountTestModel, promptOptions: map[string]any{"thinking": true}},
		{name: "request has another option", model: usageCountTestModel, options: `,"chat_template_kwargs":{"other":1}`,
			promptOptions: map[string]any{"other": 1.0, "thinking": true}, turnOptions: map[string]any{"other": 1.0}},
		{name: "request turns reasoning off", model: usageCountTestModel, options: `,"chat_template_kwargs":{"thinking":false}`,
			promptOptions: map[string]any{"thinking": false}, turnOptions: map[string]any{"thinking": false}},
		{name: "model whose builds share a default", model: "MiniMaxAI/MiniMax-M2.7"},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			result, rendered := checkUsageWithRenderedCounts(t, fmt.Sprintf(prompt, testCase.options), empty, testCase.model, 12, 1, 12, 0)
			require.Equal(t, types.UsageChallengeOutcome_USAGE_CHALLENGE_OUTCOME_VALID, result.Outcome)
			require.Len(t, rendered, 3)
			for _, body := range rendered {
				want := testCase.promptOptions
				if body["add_generation_prompt"] == false {
					want = testCase.turnOptions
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
	var result devshardpkg.UsageChallengeResult
	var observed []map[string]any
	synctest.Test(t, func(t *testing.T) {
		validator, calls := usageCountValidator(t, prompt, response, model, inputCount, outputCount)
		request := faultReq(10)
		request.Model, request.InputTokens, request.OutputTokens = model, input, output
		var err error
		result, err = validator.CheckUsageChallenge(t.Context(), request)
		require.NoError(t, err)
		observed = make([]map[string]any, 0, len(calls))
		for len(calls) > 0 {
			observed = append(observed, <-calls)
		}
	})
	return result, observed
}

func usageCountValidator(t *testing.T, prompt, response, model string, inputCount, outputCount int) (*Validator, <-chan map[string]any) {
	t.Helper()
	calls := make(chan map[string]any, 4)
	render := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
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
	})
	client := newUsageNodeClient(&engineMockNM{
		acquireFunc: func(_ context.Context, request *nmgen.AcquireMLNodeRequest) (*nmgen.AcquireMLNodeResponse, error) {
			if request.GetModel() != model {
				t.Errorf("acquire model = %q, want %q", request.GetModel(), model)
			}
			return &nmgen.AcquireMLNodeResponse{Endpoint: "http://render.invalid", NodeId: "node-1", LockId: "lock-1"}, nil
		},
	})
	fetch := func(context.Context, devshardpkg.ValidateRequest, string, uint64) ([]byte, []byte, error) {
		return []byte(prompt), []byte(response), nil
	}
	validator := newFaultTestValidator(10, true, fetch, nil, nil)
	validator.engine = newTestEngine(client, nil, nil)
	validator.engine.httpClient = &http.Client{Transport: usageRenderTestTransport(func(request *http.Request) (*http.Response, error) {
		recorder := httptest.NewRecorder()
		render.ServeHTTP(recorder, request)
		return recorder.Result(), nil
	})}
	return validator, calls
}
