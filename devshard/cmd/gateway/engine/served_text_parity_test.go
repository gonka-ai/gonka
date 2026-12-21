package engine

import (
	"encoding/json"
	"strings"
	"testing"

	"common/completionapi"
	"github.com/stretchr/testify/require"

	"devshard/cmd/gateway/filters"
)

// Test flow:
//  1. Process a host event and rewrite it into a client stream.
//  2. Read the primary choice and compare its visible bytes with the attempt measurement.
func TestServedTextMatchesClientStream(t *testing.T) {
	t.Parallel()
	for _, testCase := range []struct {
		name    string
		payload string
		text    string
	}{
		{
			name:    "delta",
			payload: `{"choices":[{"index":0,"delta":{"content":"hi猫","reasoning_content":"é"}}]}`,
			text:    "hi猫é",
		},
		{
			name:    "whole message",
			payload: `{"choices":[{"index":0,"message":{"role":"assistant","content":"猫"},"finish_reason":"stop"}]}`,
			text:    "猫",
		},
		{
			name:    "message beside delta",
			payload: `{"choices":[{"index":0,"message":{"content":"猫"},"delta":{"content":"unused delta"}}]}`,
			text:    "猫",
		},
		{
			name:    "null message beside delta",
			payload: `{"choices":[{"index":0,"message":null,"delta":{"content":"é"}}]}`,
			text:    "é",
		},
		{
			name:    "tool call in message",
			payload: `{"choices":[{"index":0,"message":{"role":"assistant","tool_calls":[{"id":"call_1","type":"function","function":{"name":"find","arguments":"{\"query\":\"猫\"}"}}]},"finish_reason":"tool_calls"}]}`,
			text:    `find{"query":"猫"}`,
		},
		{
			name:    "role replaces delta",
			payload: `{"choices":[{"index":0,"message":{"role":"assistant"},"delta":{"content":"hello"}}]}`,
		},
		{
			name:    "empty content replaces delta",
			payload: `{"choices":[{"index":0,"message":{"content":""},"delta":{"content":"hello"}}]}`,
		},
		{
			name:    "finish replaces delta",
			payload: `{"choices":[{"index":0,"message":{},"finish_reason":"stop","delta":{"content":"hello"}}]}`,
		},
		{
			name:    "conversion of a second choice discards the first delta",
			payload: `{"choices":[{"index":0,"delta":{"content":"hello"}},{"index":1,"message":{"role":"assistant"}}]}`,
		},
		{
			name:    "empty message with nothing to convert beside delta",
			payload: `{"choices":[{"index":0,"message":{},"delta":{"content":"猫"}}]}`,
			text:    "猫",
		},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			host := completionapi.NewExecutorResponseProcessor("test", false)
			line, err := host.ProcessStreamedResponse("data: " + testCase.payload)
			require.NoError(t, err)
			event := line + "\n\n"

			rewriter := filters.NewStreamRewriter(filters.LogprobIntent{}, false, 0)
			client, err := rewriter.Write([]byte(event))
			require.NoError(t, err)
			tail, err := rewriter.Close()
			require.NoError(t, err)
			require.Empty(t, tail, "the host sent a complete event")

			var clientText strings.Builder
			var sawChoice bool
			filters.EachSSEDataPayload(client, func(payload []byte) bool {
				var event struct {
					Choices []struct {
						Index int `json:"index"`
						Delta struct {
							Content          string `json:"content"`
							ReasoningContent string `json:"reasoning_content"`
							ToolCalls        []struct {
								Function struct {
									Name      string `json:"name"`
									Arguments string `json:"arguments"`
								} `json:"function"`
							} `json:"tool_calls"`
						} `json:"delta"`
					} `json:"choices"`
				}
				require.NoError(t, json.Unmarshal(payload, &event))
				for _, choice := range event.Choices {
					sawChoice = true
					if choice.Index != primaryChoiceIndex {
						continue
					}
					clientText.WriteString(choice.Delta.Content)
					clientText.WriteString(choice.Delta.ReasoningContent)
					for _, call := range choice.Delta.ToolCalls {
						clientText.WriteString(call.Function.Name)
						clientText.WriteString(call.Function.Arguments)
					}
				}
				return false
			})
			require.True(t, sawChoice)
			require.Equal(t, testCase.text, clientText.String())

			measured := measureAttemptText(t, []string{event}, "", nil, 1<<20)
			require.True(t, measured.Measured)
			require.False(t, measured.Unmeasured)
			require.Equal(t, uint64(clientText.Len()), measured.Bytes)
		})
	}
}
