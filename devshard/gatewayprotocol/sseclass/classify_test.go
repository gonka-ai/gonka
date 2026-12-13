package sseclass

import (
	"testing"

	json "github.com/goccy/go-json"
)

func TestClassify_H3Differentials(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		ev   string
		kind Kind
	}{
		{
			name: "content then DONE same event keeps Content",
			ev:   "data: {\"choices\":[{\"delta\":{\"content\":\"hi\"}}]}\ndata: [DONE]\n\n",
			kind: Content,
		},
		{
			name: "DONE then content same event still Content",
			ev:   "data: [DONE]\ndata: {\"choices\":[{\"delta\":{\"content\":\"hi\"}}]}\n\n",
			kind: Content,
		},
		{
			name: "exact DONE alone is Terminal",
			ev:   "data: [DONE]\n\n",
			kind: Terminal,
		},
		{
			name: "exact DONE with CRLF is Terminal",
			ev:   "data: [DONE]\r\n\r\n",
			kind: Terminal,
		},
		{
			name: "padded DONE is not terminal",
			ev:   "data:  [DONE]\n\n",
			kind: Content,
		},
		{
			name: "form-feed before JSON object is Content (not trim-space protocol)",
			ev:   "data: \x0c{\"choices\":[{\"delta\":{\"content\":\"hi\"}}]}\n\n",
			kind: Content,
		},
		{
			name: "top-level NaN is Content (R2)",
			ev:   "data: NaN\n\n",
			kind: Content,
		},
		{
			name: "top-level null is Content (R2)",
			ev:   "data: null\n\n",
			kind: Content,
		},
		{
			name: "top-level Infinity is Content (R2)",
			ev:   "data: Infinity\n\n",
			kind: Content,
		},
		{
			name: "object type mismatch does not force Content",
			ev:   "data: {\"object\":123}\n\n",
			kind: Protocol,
		},
		{
			name: "normal content",
			ev:   "data: {\"choices\":[{\"delta\":{\"content\":\"a\"}}]}\n\n",
			kind: Content,
		},
		{
			name: "JSON space before brace still parses",
			ev:   "data:  {\"choices\":[{\"delta\":{\"content\":\"a\"}}]}\n\n",
			kind: Content,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := Classify([]byte(tc.ev))
			if got.Kind != tc.kind {
				t.Fatalf("kind=%v want %v (done=%v failed=%v)", got.Kind, tc.kind, got.Done, got.Failed)
			}
			if ContentToken([]byte(tc.ev)) != (tc.kind == Content) {
				t.Fatalf("ContentToken mismatch for kind %v", tc.kind)
			}
		})
	}
}

func TestIsExactDonePayload(t *testing.T) {
	t.Parallel()
	if !IsExactDonePayload([]byte("[DONE]")) {
		t.Fatal("exact DONE")
	}
	if IsExactDonePayload([]byte(" [DONE]")) {
		t.Fatal("leading space must not match")
	}
	if IsExactDonePayload([]byte("[DONE] ")) {
		t.Fatal("trailing space must not match")
	}
}

func TestJSONArrayHasElements_H4EmptyToolCalls(t *testing.T) {
	t.Parallel()
	cases := []struct {
		raw  string
		want bool
	}{
		{raw: ``, want: false},
		{raw: `null`, want: false},
		{raw: `[]`, want: false},
		{raw: `[ ]`, want: false},
		{raw: `[null]`, want: false},
		{raw: `[null,null]`, want: false},
		{raw: `[{}]`, want: false},
		{raw: `[{},{}]`, want: false},
		{raw: `["x"]`, want: false},
		{raw: `[{"id":"1"}]`, want: true},
		{raw: `[{"index":0}]`, want: true},
		{raw: `[{"type":"function","function":{"name":"x"}}]`, want: true},
		{raw: `[null,{"id":"1"}]`, want: true},
	}
	for _, tc := range cases {
		t.Run(tc.raw, func(t *testing.T) {
			t.Parallel()
			if got := JSONArrayHasElements(json.RawMessage(tc.raw)); got != tc.want {
				t.Fatalf("JSONArrayHasElements(%s)=%v want %v", tc.raw, got, tc.want)
			}
		})
	}
}

func TestClassify_H4HybridAndEmptyToolCalls(t *testing.T) {
	t.Parallel()
	hybrid := []byte(`data: {"error":{"code":500,"message":"x"},"choices":[{"delta":{"content":"a"}}]}` + "\n\n")
	got := Classify(hybrid)
	if got.Kind != Terminal {
		t.Fatalf("hybrid kind=%v want Terminal", got.Kind)
	}
	if ContentToken(hybrid) {
		t.Fatal("hybrid must be c_i=0")
	}
	for _, ev := range []string{
		`data: {"choices":[{"delta":{"tool_calls":[null]}}]}` + "\n\n",
		`data: {"choices":[{"delta":{"tool_calls":[{}]}}]}` + "\n\n",
		`data: {"choices":[{"delta":{"tool_calls":[]}}]}` + "\n\n",
	} {
		if ContentToken([]byte(ev)) {
			t.Fatalf("empty tool_calls counted as content: %s", ev)
		}
	}
	real := []byte(`data: {"choices":[{"delta":{"tool_calls":[{"id":"1"}]}}]}` + "\n\n")
	if !ContentToken(real) {
		t.Fatal("real tool_calls must be c_i=1")
	}
}
