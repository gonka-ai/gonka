package ssedata

import "testing"

// Test flow:
//  1. Cut the same data lines as strings and as bytes.
//  2. Assert both cuts agree on whether the line is a data line and on the payload.
func TestCutDataPayloadStripsOneOptionalSpace(t *testing.T) {
	t.Parallel()
	cases := []struct {
		line    string
		payload string
		ok      bool
	}{
		{line: `data: {"ok":true}`, payload: `{"ok":true}`, ok: true},
		{line: `data:{"ok":true}`, payload: `{"ok":true}`, ok: true},
		{line: `data:  {"ok":true}`, payload: ` {"ok":true}`, ok: true},
		{line: `data:[DONE]`, payload: `[DONE]`, ok: true},
		{line: `data: [DONE]`, payload: `[DONE]`, ok: true},
		{line: `data:  [DONE]`, payload: ` [DONE]`, ok: true},
		{line: `event: message`},
		{line: ``},
	}
	for _, testCase := range cases {
		got, ok := CutDataPayload(testCase.line)
		if ok != testCase.ok || got != testCase.payload {
			t.Errorf("CutDataPayload(%q) = %q, %v, want %q, %v", testCase.line, got, ok, testCase.payload, testCase.ok)
		}
		bytePayload, byteOK := CutDataPayloadBytes([]byte(testCase.line))
		if byteOK != ok || string(bytePayload) != got {
			t.Errorf("CutDataPayloadBytes(%q) = %q, %v, want %q, %v", testCase.line, bytePayload, byteOK, got, ok)
		}
	}
}

// Test flow:
//  1. Ask the exact [DONE] check on the unpadded marker and on a padded marker.
//  2. Trim JSON whitespace from a padded object, then from a form-feed-prefixed object.
//  3. Assert only the unpadded marker matches, JSON whitespace is stripped, and form-feed stays.
func TestExactDoneAndJSONSpace(t *testing.T) {
	t.Parallel()
	if !IsExactDonePayload([]byte("[DONE]")) || IsExactDonePayload([]byte(" [DONE]")) {
		t.Fatal("exact [DONE] must match only the unpadded marker")
	}
	if got := string(TrimJSONSpace([]byte(" \t{\"a\":1}\r\n"))); got != `{"a":1}` {
		t.Fatalf("TrimJSONSpace = %q", got)
	}
	if got := string(TrimJSONSpace([]byte("\f{\"a\":1}"))); got != "\f{\"a\":1}" {
		t.Fatalf("form-feed must stay, got %q", got)
	}
}
