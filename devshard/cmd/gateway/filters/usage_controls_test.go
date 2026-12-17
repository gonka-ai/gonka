package filters

import (
	"net/http"
	"strings"
	"testing"
)

func TestUsageControlsRejectedByNormalization(t *testing.T) {
	tests := []struct {
		name   string
		fields string
		reason string
		anchor string
	}{
		{"positive bias", `"logit_bias":{"2":100}`, "biasing tokens is not supported", "#reject-logit-bias"},
		{"negative bias", `"logit_bias":{"2":-100}`, "biasing tokens is not supported", "#reject-logit-bias"},
		{"zero bias", `"logit_bias":{"2":0}`, "biasing tokens is not supported", "#reject-logit-bias"},
		{"out of range bias", `"logit_bias":{"2":101}`, "biasing tokens is not supported", "#reject-logit-bias"},
		{"wrong bias type", `"logit_bias":[]`, "biasing tokens is not supported", "#reject-logit-bias"},
		{"nonblank bad words", `"bad_words":["","  ","keep"]`, "banning tokens is not supported", "#reject-token-bans"},
		{"wrapped bad words", `"extra_body":{"bad_words":["keep"]}`, "banning tokens is not supported", "#reject-token-bans"},
		{"wrong bad words type", `"bad_words":{}`, "banning tokens is not supported", "#reject-token-bans"},
		{"bad words checked before bias", `"logit_bias":{"2":100},"bad_words":["keep"]`, "banning tokens is not supported", "#reject-token-bans"},
		{"allowed ids", `"allowed_token_ids":[2]`, `parameter "allowed_token_ids" is currently rejected`, ""},
		{"empty allowed ids", `"allowed_token_ids":[]`, `parameter "allowed_token_ids" is currently rejected`, ""},
		{"null allowed ids", `"allowed_token_ids":null`, `parameter "allowed_token_ids" is currently rejected`, ""},
		{"zero truncation", `"truncate_prompt_tokens":0`, `parameter "truncate_prompt_tokens" is currently rejected`, ""},
		{"null truncation", `"truncate_prompt_tokens":null`, `parameter "truncate_prompt_tokens" is currently rejected`, ""},
		{"reasoning true", `"include_reasoning":true`, `parameter "include_reasoning" is currently rejected`, ""},
		{"reasoning false", `"include_reasoning":false`, `parameter "include_reasoning" is currently rejected`, ""},
		{"reasoning null", `"include_reasoning":null`, `parameter "include_reasoning" is currently rejected`, ""},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			original := `{"model":"qwen","messages":[{"role":"user","content":"hi"}],` + test.fields + "}"
			body := []byte(original)
			_, err := NormalizeRequest(body, Options{})
			if string(body) != original {
				t.Fatalf("NormalizeRequest changed the input: %s", body)
			}
			if status := ErrorStatus(err, http.StatusOK); status != http.StatusBadRequest {
				t.Fatalf("NormalizeRequest status = %d (%v), want 400", status, err)
			}
			if !strings.Contains(err.Error(), test.reason) {
				t.Errorf("NormalizeRequest error = %q, want %q", err, test.reason)
			}
			if test.anchor != "" && !strings.Contains(err.Error(), "docs/chat-api/troubleshooting.md"+test.anchor) {
				t.Errorf("NormalizeRequest error = %q, want troubleshooting anchor %s", err, test.anchor)
			}
			if test.anchor != "" && !strings.Contains(err.Error(), "re-tokenizing the answer text") {
				t.Errorf("NormalizeRequest error = %q, want an explanation of the token count check", err)
			}
		})
	}
}

func TestEmptyUsageControlsAreDroppedByNormalization(t *testing.T) {
	for _, badWords := range []string{`[]`, `[""," \t\n"]`} {
		t.Run(badWords, func(t *testing.T) {
			original := `{"model":"qwen","messages":[{"role":"user","content":"hi"}],"logit_bias":{},"bad_words":` + badWords + "}"
			body := []byte(original)
			result, err := NormalizeRequest(body, Options{})
			if err != nil {
				t.Fatalf("NormalizeRequest() = %v, want acceptance", err)
			}
			document := parseTestDocument(t, string(result.Body))
			for _, name := range []string{"logit_bias", "bad_words"} {
				if document.Has(name) {
					t.Errorf("NormalizeRequest kept %s in %s", name, result.Body)
				}
			}
			if string(body) != original {
				t.Errorf("NormalizeRequest changed the input: %s", body)
			}
		})
	}
}
