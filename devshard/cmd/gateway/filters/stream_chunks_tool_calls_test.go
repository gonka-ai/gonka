package filters

import (
	"bytes"
	"encoding/json"
	"testing"
)

// Test flow:
//  1. Rewrite an SSE-wrapped chat.completion whose message carries two tool calls, shaped as a non-streamed reply shapes them: no `index` on either.
//  2. Decode every emitted chunk the way an OpenAI streaming client does.
//  3. Assert each streamed tool call carries the numeric `index` a client merges deltas by, 0 and 1 in message order, and that ids, arguments, finish_reason and usage survive.
func TestStreamRewriter_WrappedToolCallsGetStreamIndexes(t *testing.T) {
	event := `data: {"id":"chatcmpl-tc1","object":"chat.completion","created":13,"model":"model-a","choices":[{"index":0,` +
		`"message":{"role":"assistant","content":null,"tool_calls":[` +
		`{"id":"call_a","type":"function","function":{"name":"get_weather","arguments":"{\"city\":\"Paris\"}"}},` +
		`{"id":"call_b","type":"function","function":{"name":"get_time","arguments":"{\"tz\":\"UTC\"}"}}]},` +
		`"finish_reason":"tool_calls"}],"usage":{"prompt_tokens":3,"completion_tokens":2,"total_tokens":5}}` + "\n\n"

	got := rewriteWholeStream(t, []byte(event))

	type streamedToolCall struct {
		Index    *int   `json:"index"`
		ID       string `json:"id"`
		Function struct {
			Name      string `json:"name"`
			Arguments string `json:"arguments"`
		} `json:"function"`
	}
	var calls []streamedToolCall
	var finishReason string
	var usageSeen bool
	for _, raw := range splitCompleteEvents(t, got) {
		payload, ok := bytes.CutPrefix(bytes.TrimSpace(raw), []byte("data: "))
		if !ok {
			t.Fatalf("not a data event: %q", raw)
		}
		var chunk struct {
			Object  string `json:"object"`
			Choices []struct {
				Delta struct {
					ToolCalls []streamedToolCall `json:"tool_calls"`
				} `json:"delta"`
				FinishReason *string `json:"finish_reason"`
			} `json:"choices"`
			Usage json.RawMessage `json:"usage"`
		}
		if err := json.Unmarshal(payload, &chunk); err != nil {
			t.Fatalf("chunk does not decode: %v: %s", err, payload)
		}
		if chunk.Object != chunkObject {
			t.Fatalf("object = %q, want %q: %s", chunk.Object, chunkObject, payload)
		}
		for _, choice := range chunk.Choices {
			calls = append(calls, choice.Delta.ToolCalls...)
			if choice.FinishReason != nil {
				finishReason = *choice.FinishReason
			}
		}
		usageSeen = usageSeen || len(chunk.Usage) > 0
	}

	if len(calls) != 2 {
		t.Fatalf("streamed %d tool calls, want 2: %s", len(calls), got)
	}
	for position, call := range calls {
		if call.Index == nil {
			t.Fatalf("tool call %d (%s) has no index, so a streaming client cannot tell the calls apart: %s", position, call.ID, got)
		}
		if *call.Index != position {
			t.Errorf("tool call %s has index %d, want %d", call.ID, *call.Index, position)
		}
	}
	if calls[0].ID != "call_a" || calls[0].Function.Name != "get_weather" || calls[0].Function.Arguments != `{"city":"Paris"}` ||
		calls[1].ID != "call_b" || calls[1].Function.Name != "get_time" || calls[1].Function.Arguments != `{"tz":"UTC"}` {
		t.Errorf("tool calls changed in the conversion: %+v", calls)
	}
	if finishReason != "tool_calls" {
		t.Errorf("finish_reason = %q, want tool_calls", finishReason)
	}
	if !usageSeen {
		t.Errorf("usage was lost: %s", got)
	}
}

// Test flow:
//  1. Convert completions whose tool calls already carry an index, are not a list, or hold a non-object entry.
//  2. Assert each still converts, the indexes a host sent are kept, and a shape the conversion cannot index is forwarded as the host sent it.
func TestCompletionAsChunksLeavesToolCallsItCannotIndexAsSent(t *testing.T) {
	for _, testCase := range []struct {
		name      string
		toolCalls string
		want      string
	}{
		{name: "indexes_the_host_sent", toolCalls: `[{"index":5,"id":"call_a"},{"id":"call_b"}]`, want: `"tool_calls":[{"index":5,"id":"call_a"},{"index":1,"id":"call_b"}]`},
		{name: "spacing_and_an_empty_call", toolCalls: `[ { "id" : "call_a" } , { } ]`, want: `"tool_calls":[{"index":0,"id":"call_a"},{"index":1}]`},
		{name: "not_a_list", toolCalls: `{"id":"call_a"}`, want: `"tool_calls":{"id":"call_a"}`},
		{name: "a_non_object_entry", toolCalls: `[{"id":"call_a"},7]`, want: `"tool_calls":[{"id":"call_a"},7]`},
		{name: "null", toolCalls: `null`, want: `"tool_calls":null`},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			body := `{"id":"x","object":"chat.completion","choices":[{"index":0,"message":{"role":"assistant","tool_calls":` +
				testCase.toolCalls + `},"finish_reason":"tool_calls"}]}`

			chunks, converted := completionAsChunks([]byte(body))

			if !converted {
				t.Fatalf("completionAsChunks() did not convert %s", body)
			}
			if !bytes.Contains(chunks, []byte(testCase.want)) {
				t.Errorf("chunks\n got:  %s\n want: %s", chunks, testCase.want)
			}
		})
	}
}
