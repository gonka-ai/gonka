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
			kind: Ignore,
		},
		{
			name: "form-feed before a JSON object is not a content token",
			ev:   "data: \x0c{\"choices\":[{\"delta\":{\"content\":\"hi\"}}]}\n\n",
			kind: Ignore,
		},
		{
			name: "top-level NaN is not a content token",
			ev:   "data: NaN\n\n",
			kind: Ignore,
		},
		{
			name: "top-level null is not a content token",
			ev:   "data: null\n\n",
			kind: Ignore,
		},
		{
			name: "top-level Infinity is not a content token",
			ev:   "data: Infinity\n\n",
			kind: Ignore,
		},
		{
			name: "a broken object is not a content token",
			ev:   "data: {not-json\n\n",
			kind: Ignore,
		},
		{
			name: "numeric error is Terminal",
			ev:   "data: {\"error\":0,\"choices\":[{\"delta\":{\"content\":\"hi\"}}]}\n\n",
			kind: Terminal,
		},
		{
			name: "object Error is Terminal",
			ev:   "data: {\"object\":\"Error\",\"choices\":[{\"delta\":{\"content\":\"hi\"}}]}\n\n",
			kind: Terminal,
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

func TestPayloadIsError(t *testing.T) {
	t.Parallel()
	errors := []string{
		`{"error":0}`,
		`{"error":true}`,
		`{"error":[]}`,
		`{"error":"  "}`,
		`{"object":"Error","message":"boom"}`,
		`{"error":{"message":"boom"},"choices":[{"delta":{"content":"hi"}}]}`,
	}
	for _, body := range errors {
		if !PayloadIsError([]byte(body)) {
			t.Errorf("%s: want an error", body)
		}
	}
	clear := []string{
		`{"error":false,"choices":[{"delta":{"content":"hi"}}]}`,
		`{"error":null}`,
		`{"error":""}`,
		`{"object":"chat.completion.chunk"}`,
		`not-json`,
		`{"devshard_receipt":{},"error":{"message":"x"}}`,
	}
	for _, body := range clear {
		if PayloadIsError([]byte(body)) {
			t.Errorf("%s: want no error", body)
		}
	}
}

// Test flow:
//  1. Ask OpensAsJSONObject on a plain object, the same object after each JSON whitespace byte, an object after form-feed, an array, empty bytes, and a bareword.
//  2. Assert only the JSON-whitespace prefixes and the plain object open as objects.
func TestOpensAsJSONObjectRequiresABraceAfterJSONWhitespace(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		in   string
		want bool
	}{
		{name: "plain object", in: `{"ok":true}`, want: true},
		{name: "space", in: ` {"ok":true}`, want: true},
		{name: "tab", in: "\t{\"ok\":true}", want: true},
		{name: "line feed", in: "\n{\"ok\":true}", want: true},
		{name: "carriage return", in: "\r{\"ok\":true}", want: true},
		{name: "mixed JSON whitespace", in: " \t\r\n{\"ok\":true}", want: true},
		{name: "form feed", in: "\f{\"ok\":true}", want: false},
		{name: "array", in: `[{"ok":true}]`, want: false},
		{name: "empty", in: ``, want: false},
		{name: "bareword", in: `NaN`, want: false},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			got := OpensAsJSONObject([]byte(testCase.in))
			if got != testCase.want {
				t.Fatalf("OpensAsJSONObject(%q) = %v, want %v", testCase.in, got, testCase.want)
			}
		})
	}
}

// Test flow:
//  1. Rewrite bodies that carry NaN, Infinity, and -Infinity outside strings, including a string that itself mentions those barewords.
//  2. Assert each bareword outside a string becomes null, the string is unchanged, and -Infinity is not read as Infinity.
//  3. Assert a body whose only NaN sits inside a string is left unchanged.
func TestReplaceNonFiniteNumbersRewritesBarewordsOutsideStrings(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		in   string
		want string
		ok   bool
	}{
		{name: "nan", in: `{"logprob":NaN}`, want: `{"logprob":null}`, ok: true},
		{name: "infinity", in: `{"logprob":Infinity}`, want: `{"logprob":null}`, ok: true},
		{name: "negative infinity", in: `{"logprob":-Infinity}`, want: `{"logprob":null}`, ok: true},
		{name: "string keeps the bareword", in: `{"note":"NaN and -Infinity","logprob":NaN}`, want: `{"note":"NaN and -Infinity","logprob":null}`, ok: true},
		{name: "only inside a string", in: `{"note":"NaN"}`, ok: false},
		{name: "none", in: `{"logprob":0}`, ok: false},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			got, ok := ReplaceNonFiniteNumbers([]byte(testCase.in))
			if ok != testCase.ok {
				t.Fatalf("ReplaceNonFiniteNumbers(%q) ok=%v, want %v", testCase.in, ok, testCase.ok)
			}
			if !ok {
				return
			}
			if string(got) != testCase.want {
				t.Fatalf("ReplaceNonFiniteNumbers(%q) = %q, want %q", testCase.in, got, testCase.want)
			}
		})
	}
}
