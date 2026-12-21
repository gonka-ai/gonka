package api

import (
	"testing"

	"github.com/stretchr/testify/require"

	"devshard/cmd/gateway/engine"
	"devshard/types"
)

// Test flow:
//  1. Compare input and output claims with the request terms and each model allowance.
//  2. Check equality, excess, missing measurements and the order of reasons.
func TestCompareServedUsageBytes(t *testing.T) {
	t.Parallel()
	const (
		deepSeek   = "deepseek-ai/DeepSeek-V4-Flash-0731"
		miniMax    = "MiniMaxAI/MiniMax-M2.7"
		glm        = "zai-org/GLM-5.3-Flash"
		output     = types.UsageChallengeReason_USAGE_CHALLENGE_REASON_OUTPUT_ABOVE_BYTES
		input      = types.UsageChallengeReason_USAGE_CHALLENGE_REASON_INPUT_ABOVE_BYTES
		unmeasured = types.UsageChallengeReason_USAGE_CHALLENGE_REASON_UNMEASURED
	)
	for _, testCase := range []struct {
		name        string
		model       string
		maxTokens   uint64
		input       uint64
		output      uint64
		stopBytes   uint64
		calls       uint64
		arguments   uint64
		nonStreamed bool
		nonText     bool
		unmeasured  bool
		want        types.UsageChallengeReason
	}{
		{name: "both at equality", model: deepSeek, input: 456, output: 36},
		{name: "output wins", model: deepSeek, input: 457, output: 37, want: output},
		{name: "input above at output equality", model: deepSeek, input: 457, output: 36, want: input},
		{name: "positive max at equality", model: deepSeek, maxTokens: 24, output: 24},
		{name: "positive max exceeded by one", model: deepSeek, maxTokens: 24, output: 25, want: output},
		{name: "larger max leaves byte limit", model: deepSeek, maxTokens: 100, output: 37, want: output},
		{name: "unknown model without max", model: "other", input: 10_000, output: 10_000},
		{name: "unknown model with max at equality", model: "other", maxTokens: 24, input: 10_000, output: 24},
		{name: "unknown model with max exceeded", model: "other", maxTokens: 24, output: 25, want: output},
		{name: "unmeasured wins", model: deepSeek, input: 457, output: 37, unmeasured: true, want: unmeasured},
		{name: "unmeasured unknown model", model: "other", unmeasured: true, want: unmeasured},
		{name: "stop bytes at equality", model: deepSeek, stopBytes: 4, output: 44},
		{name: "stop bytes exceeded", model: deepSeek, stopBytes: 4, output: 45, want: output},
		{name: "tool headers at equality", model: deepSeek, calls: 1, arguments: 2, output: 76},
		{name: "tool headers exceeded", model: deepSeek, calls: 1, arguments: 2, output: 77, want: output},
		{name: "MiniMax both at equality", model: miniMax, input: 328, calls: 1, arguments: 2, output: 54},
		{name: "MiniMax output exceeded", model: miniMax, input: 328, calls: 1, arguments: 2, output: 55, want: output},
		{name: "MiniMax input exceeded", model: miniMax, input: 329, calls: 1, arguments: 2, output: 54, want: input},
		{name: "GLM both at equality", model: glm, input: 264, calls: 1, arguments: 2, output: 36},
		{name: "GLM output exceeded", model: glm, input: 264, calls: 1, arguments: 2, output: 37, want: output},
		{name: "GLM input exceeded", model: glm, input: 265, calls: 1, arguments: 2, output: 36, want: input},
		{name: "non-text request skips input", model: deepSeek, nonText: true, input: 457, output: 36},
		{name: "non-streamed executor response skips output", model: deepSeek, nonStreamed: true, output: 37},
		{name: "non-streamed response still checks text input", model: deepSeek, nonStreamed: true, input: 457, output: 37, want: input},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			record := &types.InferenceRecord{Model: testCase.model, MaxTokens: testCase.maxTokens, InputLength: 100}
			text := engine.ServedText{Measured: !testCase.unmeasured, Unmeasured: testCase.unmeasured, Bytes: 10, ToolCalls: testCase.calls, Arguments: testCase.arguments}
			terms := servedRequestTerms{stopBytes: testCase.stopBytes, streamed: !testCase.nonStreamed, textOnly: !testCase.nonText}
			allowance, _ := types.UsageAllowanceFor(testCase.model)
			got := compareServedUsageBytes(record, testCase.input, testCase.output, text, terms, allowance)
			require.Equal(t, testCase.want, got.Reason, "served usage reason for declared input %d and output %d", testCase.input, testCase.output)
		})
	}
}

// Test flow:
//  1. Read prepared requests with different stop values and message shapes.
//  2. Check the longest stop length and eligibility for each byte bound.
func TestReadRequestTextTerms(t *testing.T) {
	t.Parallel()
	for _, testCase := range []struct {
		name string
		body string
		want servedRequestTerms
	}{
		{name: "longest UTF-8 stop", body: `{"stream":true,"stop":["x","猫a"],"messages":[{"content":"hi"},{"content":[{"type":"text","text":"hello"}]},{"content":null},{}]}`,
			want: servedRequestTerms{stopBytes: 4, streamed: true, textOnly: true}},
		{name: "non-streaming request and one stop", body: `{"stream":false,"stop":"猫","messages":[{"content":"hi"}]}`,
			want: servedRequestTerms{stopBytes: 3, textOnly: true}},
		{name: "non-text content", body: `{"stream":true,"messages":[{"content":[{"type":"image_url","image_url":{"url":"https://example.test/a"}}]}]}`,
			want: servedRequestTerms{streamed: true}},
		{name: "malformed body", body: `{"stream":true,`},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			require.Equal(t, testCase.want, readRequestTextTerms([]byte(testCase.body)), "terms read from dispatched body")
		})
	}
}
