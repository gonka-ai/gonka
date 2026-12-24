package completionapi

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

type terminalErrorFixture struct {
	Name        string   `json:"name"`
	WantOK      bool     `json:"want_ok"`
	WantType    string   `json:"want_type"`
	WantCode    string   `json:"want_code"`
	WantMessage string   `json:"want_message"`
	Events      []string `json:"events"`
}

func payloadFromEvents(t *testing.T, events []string) []byte {
	t.Helper()
	b, err := json.Marshal(SerializedStreamedResponse{Events: events})
	require.NoError(t, err)
	return b
}

func loadTerminalErrorFixtures(t *testing.T) []terminalErrorFixture {
	t.Helper()
	path := filepath.Join("testdata", "terminal_error_fixtures.json")
	raw, err := os.ReadFile(path)
	require.NoError(t, err)
	var fixtures []terminalErrorFixture
	require.NoError(t, json.Unmarshal(raw, &fixtures))
	require.NotEmpty(t, fixtures)
	return fixtures
}

func TestIsTerminalErrorResponse_EngineCore(t *testing.T) {
	payload := payloadFromEvents(t, []string{
		`data: {"error":{"code":500,"message":"EngineCore encountered an issue. See stack trace (above) for the root cause.","param":null,"type":"InternalServerError"},"id":"devshard-57577-89"}`,
		`data: [DONE]`,
	})
	details, ok := IsTerminalErrorResponse(payload)
	require.True(t, ok)
	require.Equal(t, "InternalServerError", details.Type)
	require.Equal(t, "500", details.Code)
	require.Equal(t, "EngineCore encountered an issue. See stack trace (above) for the root cause.", details.Message)
}

func TestIsTerminalErrorResponse_ContentThenError(t *testing.T) {
	payload := payloadFromEvents(t, []string{
		`data: {"id":"devshard-1-1","object":"chat.completion.chunk","choices":[{"index":0,"delta":{"content":"hello"}}]}`,
		`data: {"error":{"code":500,"message":"boom","type":"InternalServerError"},"id":"devshard-1-1"}`,
		`data: [DONE]`,
	})
	details, ok := IsTerminalErrorResponse(payload)
	require.True(t, ok, "an error envelope on a signed Finish is a miss even after content")
	require.Equal(t, "InternalServerError", details.Type)
}

func TestIsTerminalErrorResponse_ErrorWithCompletionTokens(t *testing.T) {
	payload := payloadFromEvents(t, []string{
		`data: {"error":{"code":500,"message":"boom","type":"InternalServerError"},"id":"devshard-1-1"}`,
		`data: {"id":"devshard-1-1","object":"chat.completion.chunk","choices":[],"usage":{"prompt_tokens":12,"completion_tokens":7}}`,
		`data: [DONE]`,
	})
	_, ok := IsTerminalErrorResponse(payload)
	require.True(t, ok, "host-reported completion_tokens do not veto an error envelope")
}

func TestIsTerminalErrorResponse_EmptyStream(t *testing.T) {
	payload := payloadFromEvents(t, []string{
		`data: {"id":"devshard-1-1","object":"chat.completion.chunk","choices":[{"index":0,"delta":{"role":"assistant","content":""},"logprobs":null,"finish_reason":null}]}`,
		`data: [DONE]`,
	})
	_, ok := IsTerminalErrorResponse(payload)
	require.False(t, ok)
}

func TestIsTerminalErrorResponse_UnparseableThenError(t *testing.T) {
	payload := payloadFromEvents(t, []string{
		`data: {not json`,
		`data: {"error":{"code":500,"message":"boom","type":"InternalServerError"},"id":"devshard-1-1"}`,
		`data: [DONE]`,
	})
	details, ok := IsTerminalErrorResponse(payload)
	require.True(t, ok, "unparseable data: JSON is a miss, not a veto")
	require.Equal(t, "InternalServerError", details.Type)
}

func TestIsTerminalErrorResponse_UnparseableOnly(t *testing.T) {
	payload := payloadFromEvents(t, []string{
		`data: {not json`,
		`data: [DONE]`,
	})
	_, ok := IsTerminalErrorResponse(payload)
	require.True(t, ok, "a Finish over unparseable data: JSON is a miss")
}

func TestIsTerminalErrorResponse_GoldenFixtures(t *testing.T) {
	fixtures := loadTerminalErrorFixtures(t)
	seen := map[string]bool{}
	for _, fx := range fixtures {
		if seen[fx.Name] {
			t.Fatalf("duplicate fixture name %q", fx.Name)
		}
		seen[fx.Name] = true
		t.Run(fx.Name, func(t *testing.T) {
			payload := payloadFromEvents(t, fx.Events)
			details, ok := IsTerminalErrorResponse(payload)
			require.Equal(t, fx.WantOK, ok)
			if fx.WantType != "" {
				require.Equal(t, fx.WantType, details.Type)
			}
			if fx.WantCode != "" {
				require.Equal(t, fx.WantCode, details.Code)
			}
			if fx.WantMessage != "" {
				require.Equal(t, fx.WantMessage, details.Message)
			}
		})
	}
	required := []string{
		"enginecore",
		"content_then_error",
		"error_with_completion_tokens",
		"empty_stream_role_done",
		"unparseable_then_error",
		"unparseable_only",
		"error_then_garbage_data",
	}
	for _, name := range required {
		if !seen[name] {
			t.Fatalf("golden corpus missing required fixture %q", name)
		}
	}
}

func TestIsTerminalErrorResponse_EmptyPayload(t *testing.T) {
	_, ok := IsTerminalErrorResponse(nil)
	require.False(t, ok)
	_, ok = IsTerminalErrorResponse([]byte{})
	require.False(t, ok)
}

func TestIsTerminalErrorResponse_MalformedPayload(t *testing.T) {
	_, ok := IsTerminalErrorResponse([]byte(`not json`))
	require.False(t, ok)
}

func TestIsTerminalErrorResponse_JSONErrorBodyOutOfScope(t *testing.T) {
	body := []byte(`{"error":{"code":400,"message":"bad request","type":"BadRequestError"}}`)
	_, ok := IsTerminalErrorResponse(body)
	require.False(t, ok, "non-streamed JSON error bodies are out of scope")
}

func TestJsonErrorBodyGetUsageFails(t *testing.T) {
	body := []byte(`{"error":{"code":400,"message":"bad request","type":"BadRequestError"}}`)
	resp, err := NewCompletionResponseFromBytes(body)
	require.NoError(t, err)
	_, err = resp.GetUsage()
	require.Error(t, err, "client-fault JSON errors must fail GetUsage so no Finish is signed")
}

// Test flow:
//  1. Classify stored answers: refusals as JSON and as a stream, other errors, a completion and broken input.
//  2. Assert only an answer that is nothing but a 400 or 422 counts, whatever service lines surround it in a stream.
//  3. Assert only a refusal stored as a stream has a plain form to take out, and that it is the error object.
func TestIsRequestRefusal(t *testing.T) {
	const refusal = `{"error":{"message":"bad image","type":"BadRequestError","code":400}}`
	stream := func(lines ...string) string {
		encoded, err := json.Marshal(SerializedStreamedResponse{Events: lines})
		require.NoError(t, err)
		return string(encoded)
	}
	for name, testCase := range map[string]struct {
		stored string
		want   bool
	}{
		"400":                        {refusal, true},
		"422":                        {strings.Replace(refusal, "400", "422", 1), true},
		"404":                        {strings.Replace(refusal, "400", "404", 1), false},
		"503":                        {strings.Replace(refusal, "400", "503", 1), false},
		"a code in words":            {strings.Replace(refusal, "400", `"bad"`, 1), false},
		"a stream of one 400":        {stream("data: "+refusal, "data: [DONE]"), true},
		"service lines around a 400": {stream(": ping", "event: error", "data: "+refusal, "data: [DONE]"), true},
		"a 400 after content":        {stream(`data: {"choices":[{"index":0}]}`, "data: "+refusal), false},
		"a stream without an error":  {stream(`data: {"choices":[],"note":"no \"error\" here"}`, "data: [DONE]"), false},
		"an empty stream":            {`{"events":[],"error":"none"}`, false},
		"a completion":               {`{"choices":[{"index":0}],"error":{"code":400}}`, false},
		"broken":                     {`{"error":`, false},
	} {
		t.Run(name, func(t *testing.T) {
			require.Equal(t, testCase.want, IsRequestRefusal([]byte(testCase.stored)))

			plain, isStreamed := StreamedRefusal([]byte(testCase.stored))
			require.Equal(t, testCase.want && strings.HasPrefix(testCase.stored, `{"events"`), isStreamed)
			if isStreamed {
				require.Equal(t, refusal, string(plain))
			}
		})
	}
}
