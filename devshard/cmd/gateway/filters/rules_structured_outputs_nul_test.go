package filters

import (
	"strings"
	"testing"
)

// Test flow:
//  1. Run table cases of `validStructuredOutputs(bounds)` against `regex` and `whitespace_pattern` values with and without a NUL character.
//  2. Assert a NUL anywhere in either pattern is rejected with the field named, and patterns without one are accepted.
func TestValidStructuredOutputsRejectsNULInPattern(t *testing.T) {
	rule := validStructuredOutputs(testStructuredOutputsBounds())
	tests := []struct {
		name    string
		body    string
		wantErr string
	}{
		{"lone NUL regex", `{"structured_outputs":{"regex":"\u0000"}}`, "structured_outputs.regex: must not contain a NUL character"},
		{"embedded NUL regex", `{"structured_outputs":{"regex":"[0-9]\u0000"}}`, "structured_outputs.regex: must not contain a NUL character"},
		{"NUL then control chars", `{"structured_outputs":{"regex":"\u0000\u0001\u0002\u001f"}}`, "structured_outputs.regex: must not contain a NUL character"},
		{"NUL whitespace_pattern", `{"structured_outputs":{"json_object":true,"whitespace_pattern":"[ \u0000]*"}}`, "structured_outputs.whitespace_pattern: must not contain a NUL character"},
		{"plain regex accepted", `{"structured_outputs":{"regex":"[0-9]+"}}`, ""},
		{"escaped NUL text accepted", `{"structured_outputs":{"regex":"\\x00"}}`, ""},
		{"control char regex accepted", `{"structured_outputs":{"regex":"a\u0001b"}}`, ""},
		{"plain whitespace_pattern accepted", `{"structured_outputs":{"json_object":true,"whitespace_pattern":"[ \\t]*"}}`, ""},
	}
	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			document := parseTestDocument(t, testCase.body)
			err := runRule(t, document, "structured_outputs", rule)
			if testCase.wantErr == "" {
				if err != nil {
					t.Fatalf("validStructuredOutputs() = %v, want nil", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), testCase.wantErr) {
				t.Fatalf("validStructuredOutputs() = %v, want it to contain %q", err, testCase.wantErr)
			}
		})
	}
}
