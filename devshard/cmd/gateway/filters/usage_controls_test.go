package filters

import (
	"net/http"
	"strings"
	"testing"
)

// Test flow:
//  1. Normalize requests with unsupported token bans or biases.
//  2. Check the refusal status, reason and troubleshooting link and verify input preservation.
func TestUsageControlsRejectedByNormalization(t *testing.T) {
	t.Parallel()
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
	}

	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			original := `{"model":"qwen","messages":[{"role":"user","content":"hi"}],` + testCase.fields + "}"
			body := []byte(original)
			_, err := NormalizeRequest(body, Options{})
			if string(body) != original {
				t.Fatalf("NormalizeRequest changed the input: %s", body)
			}
			if status := ErrorStatus(err, http.StatusOK); status != http.StatusBadRequest {
				t.Fatalf("NormalizeRequest status = %d (%v), want 400", status, err)
			}
			if !strings.Contains(err.Error(), testCase.reason) {
				t.Errorf("NormalizeRequest error = %q, want %q", err, testCase.reason)
			}
			if testCase.anchor != "" && !strings.Contains(err.Error(), "docs/chat-api/troubleshooting.md"+testCase.anchor) {
				t.Errorf("NormalizeRequest error = %q, want troubleshooting anchor %s", err, testCase.anchor)
			}
			if testCase.anchor != "" && !strings.Contains(err.Error(), "re-tokenizing the answer text") {
				t.Errorf("NormalizeRequest error = %q, want an explanation of the token count check", err)
			}
		})
	}
}

// Test flow:
//  1. Normalize requests with an empty bias map and empty or blank banned strings.
//  2. Check that the result omits both fields and the original body stays intact.
func TestEmptyUsageControlsAreDroppedByNormalization(t *testing.T) {
	t.Parallel()
	for _, testCase := range []string{`[]`, `[""," \t\n"]`} {
		t.Run(testCase, func(t *testing.T) {
			original := `{"model":"qwen","messages":[{"role":"user","content":"hi"}],"logit_bias":{},"bad_words":` + testCase + "}"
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
