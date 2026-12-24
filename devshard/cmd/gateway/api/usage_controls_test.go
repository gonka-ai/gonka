package api

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"devshard/cmd/gateway/filters"
	"devshard/user"
)

// Test flow:
//  1. Submit token bans and biases to the chat handler.
//  2. Check the refusal and troubleshooting link and verify that no race starts.
func TestChatRejectsUsageControlsBeforeDispatch(t *testing.T) {
	t.Parallel()
	for _, testCase := range []struct {
		name   string
		fields string
		reason string
		link   string
	}{
		{"logit bias", `"logit_bias":{"2":100}`, "biasing tokens is not supported", "docs/chat-api/troubleshooting.md#reject-logit-bias"},
		{"bad words", `"bad_words":["  ","keep"]`, "banning tokens is not supported", "docs/chat-api/troubleshooting.md#reject-token-bans"},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			live := newHarness(t)
			body := `{"model":"qwen","messages":[{"role":"user","content":"hi"}],` + testCase.fields + "}"
			reply := live.request(t, http.MethodPost, "/v1/chat/completions", body, nil)
			if reply.Code != http.StatusBadRequest {
				t.Fatalf("chat status = %d, want 400", reply.Code)
			}
			if got := live.inference.runs.Load(); got != 0 {
				t.Errorf("inference runs = %d, want 0", got)
			}
			var envelope errorEnvelope
			if err := json.Unmarshal(reply.Body.Bytes(), &envelope); err != nil {
				t.Fatalf("decode refusal: %v", err)
			}
			if message := envelope.Error.Message; !strings.Contains(message, testCase.reason) || !strings.Contains(message, testCase.link) {
				t.Errorf("chat rejection = %q, want reason %q and link %q", message, testCase.reason, testCase.link)
			}
		})
	}
}

// Test flow:
//  1. Submit empty token controls through the chat handler.
//  2. Verify the dispatched prompt omits the controls and the client receives the reply.
func TestChatDispatchesWithoutEmptyUsageControls(t *testing.T) {
	t.Parallel()
	for _, testCase := range []string{`[]`, `[""," \t\n"]`} {
		t.Run(testCase, func(t *testing.T) {
			live := newHarness(t)
			body := `{"model":"qwen","messages":[{"role":"user","content":"hi"}],"logit_bias":{},"bad_words":` + testCase + "}"
			reply := live.request(t, http.MethodPost, "/v1/chat/completions", body, nil)
			if reply.Code != http.StatusOK || !strings.Contains(reply.Body.String(), `"id":"resp"`) {
				t.Fatalf("chat response = %d %s, want 200 with the executor reply", reply.Code, reply.Body.String())
			}
			if got := live.inference.runs.Load(); got != 1 {
				t.Fatalf("inference runs = %d, want 1", got)
			}
			prompt := live.inference.raced.Load().Params.(user.InferenceParams).Prompt
			document, err := filters.ParseDocument(prompt)
			if err != nil {
				t.Fatalf("parse dispatched prompt: %v", err)
			}
			if document.Has("logit_bias") || document.Has("bad_words") {
				t.Errorf("dispatched prompt retained an empty control: %s", prompt)
			}
		})
	}
}
