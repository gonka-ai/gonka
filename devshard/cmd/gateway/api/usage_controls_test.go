package api

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"devshard/cmd/gateway/filters"
	"devshard/user"
)

func TestChatRejectsUsageControlsBeforeDispatch(t *testing.T) {
	for _, test := range []struct {
		name   string
		fields string
		reason string
		link   string
	}{
		{"logit bias", `"logit_bias":{"2":100}`, "biasing tokens is not supported", "docs/chat-api/troubleshooting.md#reject-logit-bias"},
		{"bad words", `"bad_words":["  ","keep"]`, "banning tokens is not supported", "docs/chat-api/troubleshooting.md#reject-token-bans"},
		{"allowed ids", `"allowed_token_ids":[]`, `parameter "allowed_token_ids" is currently rejected`, "docs/chat-api/README.md"},
		{"truncation", `"truncate_prompt_tokens":null`, `parameter "truncate_prompt_tokens" is currently rejected`, "docs/chat-api/README.md"},
		{"include reasoning", `"include_reasoning":false`, `parameter "include_reasoning" is currently rejected`, "docs/chat-api/README.md"},
	} {
		t.Run(test.name, func(t *testing.T) {
			live := newHarness(t)
			body := `{"model":"qwen","messages":[{"role":"user","content":"hi"}],` + test.fields + "}"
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
			if message := envelope.Error.Message; !strings.Contains(message, test.reason) || !strings.Contains(message, test.link) {
				t.Errorf("chat rejection = %q, want reason %q and link %q", message, test.reason, test.link)
			}
		})
	}
}

func TestChatDispatchesWithoutEmptyUsageControls(t *testing.T) {
	for _, badWords := range []string{`[]`, `[""," \t\n"]`} {
		t.Run(badWords, func(t *testing.T) {
			live := newHarness(t)
			body := `{"model":"qwen","messages":[{"role":"user","content":"hi"}],"logit_bias":{},"bad_words":` + badWords + "}"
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
