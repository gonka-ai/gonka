package engine

import (
	"encoding/json"
	"strings"
	"testing"

	"common/completionapi"
	"github.com/stretchr/testify/require"

	"devshard/cmd/gateway/filters"
)

func TestServedTextMatchesClientStream(t *testing.T) {
	for _, tt := range []struct {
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
			name:    "empty message with nothing to convert beside delta",
			payload: `{"choices":[{"index":0,"message":{},"delta":{"content":"猫"}}]}`,
			text:    "猫",
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			host := completionapi.NewExecutorResponseProcessor("test", false)
			line, err := host.ProcessStreamedResponse("data: " + tt.payload)
			require.NoError(t, err)
			event := line + "\n\n"

			rewriter := filters.NewStreamRewriter(filters.LogprobIntent{}, false, 0)
			client, err := rewriter.Write([]byte(event))
			require.NoError(t, err)
			tail, err := rewriter.Close()
			require.NoError(t, err)
			require.Empty(t, tail, "the host sent a complete event")

			var clientText strings.Builder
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
					if choice.Index != 0 {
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
			require.Equal(t, tt.text, clientText.String())

			measured := measureAttemptText(t, []string{event}, "", nil, 1<<20)
			require.True(t, measured.Measured)
			require.False(t, measured.Unmeasured)
			require.Equal(t, uint64(clientText.Len()), measured.Bytes)
		})
	}
}
