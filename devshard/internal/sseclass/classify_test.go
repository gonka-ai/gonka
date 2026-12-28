package sseclass

import (
	"testing"

	json "github.com/goccy/go-json"
)

// Test flow:
//  1. Classify events that mix content with [DONE], pad [DONE], prefix a content object with form-feed, send a bareword or a broken object, carry an error beside content, or prefix a content object with JSON space.
//  2. Assert each event's Kind matches the table.
//  3. Assert ContentToken is true only when that Kind is Content.
func TestClassifyDifferentialRows(t *testing.T) {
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
		{
			name: "content without a space after data is Content",
			ev:   "data:{\"choices\":[{\"delta\":{\"content\":\"a\"}}]}\n\n",
			kind: Content,
		},
		{
			name: "DONE without a space after data is Terminal",
			ev:   "data:[DONE]\n\n",
			kind: Terminal,
		},
		{
			name: "receipt without a space after data is Protocol",
			ev:   "data:{\"devshard_receipt\":{}}\n\n",
			kind: Protocol,
		},
		{
			name: "error without a space after data is Terminal",
			ev:   "data:{\"error\":{\"message\":\"boom\"}}\n\n",
			kind: Terminal,
		},
		{
			name: "database field is not a data line",
			ev:   "database:{\"choices\":[{\"delta\":{\"content\":\"a\"}}]}\n\n",
			kind: Ignore,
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

// Test flow:
//  1. Ask IsExactDonePayload on the bytes [DONE].
//  2. Assert they match.
//  3. Ask the same check on [DONE] with a leading space and with a trailing space.
//  4. Assert neither padded payload matches.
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

// Test flow:
//  1. Ask JSONArrayHasElements on empty input, null, empty arrays, arrays of null or empty objects, and arrays of strings.
//  2. Assert those arrays have no elements.
//  3. Ask the same check on arrays whose objects carry id, index, or a function name, including an array that also holds null.
//  4. Assert those arrays have elements.
func TestJSONArrayHasElementsRejectsEmptyToolCalls(t *testing.T) {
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

// Test flow:
//  1. Classify an event that carries an error object beside content.
//  2. Assert the kind is Terminal and ContentToken is false.
//  3. Classify tool_calls arrays that are empty, hold null, or hold an empty object.
//  4. Assert none of those count as a content token.
//  5. Classify a tool_calls array whose object carries an id.
//  6. Assert that event is a content token.
func TestClassifyHybridErrorPayloadsAndEmptyToolCalls(t *testing.T) {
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

// Test flow:
//  1. Cut payloads from data lines with a space, without a space, with two spaces, with an empty payload, and from a line that is not a data field.
//  2. Assert the cut strips one optional space and rejects a line that does not start with data:.
func TestCutDataPayloadStripsOneOptionalSpace(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name    string
		line    string
		payload string
		ok      bool
	}{
		{name: "space", line: `data: {"ok":true}`, payload: `{"ok":true}`, ok: true},
		{name: "no space", line: `data:{"ok":true}`, payload: `{"ok":true}`, ok: true},
		{name: "two spaces", line: `data:  {"ok":true}`, payload: ` {"ok":true}`, ok: true},
		{name: "empty with space", line: `data: `, payload: ``, ok: true},
		{name: "empty without space", line: `data:`, payload: ``, ok: true},
		{name: "done without space", line: `data:[DONE]`, payload: `[DONE]`, ok: true},
		{name: "other field", line: `event: message`, ok: false},
		{name: "database", line: `database: x`, ok: false},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()
			got, ok := CutDataPayload([]byte(testCase.line))
			if ok != testCase.ok {
				t.Fatalf("CutDataPayload(%q) ok=%v, want %v", testCase.line, ok, testCase.ok)
			}
			if ok && string(got) != testCase.payload {
				t.Fatalf("CutDataPayload(%q) = %q, want %q", testCase.line, got, testCase.payload)
			}
		})
	}
}

// Test flow:
//  1. Classify a missing-space content line, a missing-space empty tool_calls line, a missing-space real tool call, and a hybrid error with content.
//  2. Assert content and the real tool call count, and the empty tool calls and the hybrid do not.
//  3. Classify ten missing-space content lines packed into one finished event.
//  4. Assert that event is still one content token.
func TestClassifyAcceptsDataLinesWithoutASpace(t *testing.T) {
	t.Parallel()
	if !ContentToken([]byte(`data:{"choices":[{"delta":{"content":"a"}}]}` + "\n\n")) {
		t.Fatal("missing-space content must count")
	}
	if ContentToken([]byte(`data:{"choices":[{"delta":{"tool_calls":[]}}]}` + "\n\n")) {
		t.Fatal("missing-space empty tool_calls must not count")
	}
	if !ContentToken([]byte(`data:{"choices":[{"delta":{"tool_calls":[{"id":"1"}]}}]}` + "\n\n")) {
		t.Fatal("missing-space real tool_calls must count")
	}
	hybrid := []byte(`data:{"error":{"code":500,"message":"x"},"choices":[{"delta":{"content":"a"}}]}` + "\n\n")
	if Classify(hybrid).Kind != Terminal || ContentToken(hybrid) {
		t.Fatal("missing-space hybrid must be Terminal")
	}
	line := `data:{"choices":[{"delta":{"content":"a"}}]}` + "\n"
	packed := ""
	for range 10 {
		packed += line
	}
	packed += "\n"
	if !ContentToken([]byte(packed)) {
		t.Fatal("packed missing-space content must still count once")
	}
}

// Test flow:
//  1. Ask PayloadIsError on objects whose error value is a number, true, an array, a blank string, or an object, and on an object spelled object Error.
//  2. Assert each of those is an error.
//  3. Ask the same check on error false, error null, an empty error string, a chat chunk, a non-JSON payload, and a receipt object that also carries an error.
//  4. Assert none of those is an error.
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
