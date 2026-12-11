package mockopenai_test

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"common/completionapi"
	"common/validation"
	"devshard/testenv/mockopenai"

	"github.com/stretchr/testify/require"
)

func newTestServer(t *testing.T) *httptest.Server {
	t.Helper()
	return httptest.NewServer(mockopenai.NewServer(mockopenai.DefaultConfig()).Handler())
}

func TestChatCompletions_JSONDeterministic(t *testing.T) {
	srv := newTestServer(t)
	defer srv.Close()

	body := []byte(`{"model":"test-model","messages":[{"role":"user","content":"hello"}]}`)
	var firstContent string
	for i := 0; i < 2; i++ {
		resp, err := http.Post(srv.URL+"/v1/chat/completions", "application/json", bytes.NewReader(body))
		require.NoError(t, err)
		require.Equal(t, http.StatusOK, resp.StatusCode)
		raw, err := io.ReadAll(resp.Body)
		require.NoError(t, err)
		_ = resp.Body.Close()

		var out map[string]any
		require.NoError(t, json.Unmarshal(raw, &out))
		choices, ok := out["choices"].([]any)
		require.True(t, ok)
		require.Len(t, choices, 1)
		choice := choices[0].(map[string]any)
		msg := choice["message"].(map[string]any)
		content := msg["content"].(string)
		if i == 0 {
			firstContent = content
			require.True(t, strings.HasPrefix(content, "mock-openai:"))
		} else {
			require.Equal(t, firstContent, content)
		}
	}
}

func TestChatCompletions_ReplaysCapturedResponseByFingerprint(t *testing.T) {
	path := filepath.Join(t.TempDir(), "samples.jsonl")
	body := `{"model":"replay-model","messages":[{"role":"user","content":"captured prompt"}],"response":{"role":"assistant","content":"captured answer"}}
`
	require.NoError(t, os.WriteFile(path, []byte(body), 0o644))
	srv, err := mockopenai.NewServerWithError(mockopenai.Config{ReplayFile: path})
	require.NoError(t, err)
	httpServer := httptest.NewServer(srv.Handler())
	defer httpServer.Close()

	requestBody := `{"model":"replay-model","messages":[{"role":"user","content":"captured prompt"}]}`
	response, err := http.Post(httpServer.URL+"/v1/chat/completions", "application/json", strings.NewReader(requestBody))
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, response.StatusCode)
	var payload struct {
		Choices []struct {
			Message struct {
				Content string `json:"content"`
			} `json:"message"`
		} `json:"choices"`
	}
	require.NoError(t, json.NewDecoder(response.Body).Decode(&payload))
	_ = response.Body.Close()
	require.Len(t, payload.Choices, 1)
	require.Equal(t, "captured answer", payload.Choices[0].Message.Content)

	response, err = http.Post(httpServer.URL+"/v1/chat/completions", "application/json", strings.NewReader(`{"model":"unknown","messages":[{"role":"user","content":"missing"}]}`))
	require.NoError(t, err)
	require.Equal(t, http.StatusNotFound, response.StatusCode)
	_ = response.Body.Close()

	var stats mockopenai.Stats
	response, err = http.Get(httpServer.URL + "/testenv/stats")
	require.NoError(t, err)
	require.NoError(t, json.NewDecoder(response.Body).Decode(&stats))
	_ = response.Body.Close()
	require.Equal(t, uint64(1), stats.ReplayHits)
	require.Equal(t, uint64(1), stats.ReplayMisses)
}

func TestModelStatus_Downloaded(t *testing.T) {
	srv := newTestServer(t)
	defer srv.Close()

	resp, err := http.Post(srv.URL+"/api/v1/models/status", "application/json", strings.NewReader(`{"hf_repo":"Qwen/Qwen2.5-7B-Instruct"}`))
	require.NoError(t, err)
	defer resp.Body.Close()
	require.Equal(t, http.StatusOK, resp.StatusCode)

	var result map[string]string
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&result))
	require.Equal(t, "DOWNLOADED", result["status"])
}

func TestChatCompletions_HangRecordsTimeoutOnCancellation(t *testing.T) {
	baseCtx, cancelBase := context.WithCancel(context.Background())
	defer cancelBase()
	srv := httptest.NewUnstartedServer(mockopenai.NewServer(mockopenai.Config{
		Faults: mockopenai.FaultConfig{Hang: true},
	}).Handler())
	srv.Config.BaseContext = func(net.Listener) context.Context { return baseCtx }
	srv.Start()
	defer srv.Close()

	request, err := http.NewRequest(http.MethodPost, srv.URL+"/v1/chat/completions", strings.NewReader(`{"model":"test-model"}`))
	require.NoError(t, err)
	request.Header.Set("Content-Type", "application/json")
	requestDone := make(chan error, 1)
	go func() {
		_, requestErr := http.DefaultClient.Do(request)
		requestDone <- requestErr
	}()

	var stats mockopenai.Stats
	deadline := time.Now().Add(1 * time.Second)
	for time.Now().Before(deadline) {
		statsResponse, statsErr := http.Get(srv.URL + "/testenv/stats")
		if statsErr == nil {
			stats = mockopenai.Stats{}
			statsErr = json.NewDecoder(statsResponse.Body).Decode(&stats)
			_ = statsResponse.Body.Close()
			require.NoError(t, statsErr)
			if stats.RequestsReceived == 1 {
				break
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	require.Equal(t, uint64(1), stats.RequestsReceived)
	cancelBase()
	<-requestDone

	deadline = time.Now().Add(1 * time.Second)
	for time.Now().Before(deadline) {
		statsResponse, statsErr := http.Get(srv.URL + "/testenv/stats")
		if statsErr == nil {
			stats = mockopenai.Stats{}
			statsErr = json.NewDecoder(statsResponse.Body).Decode(&stats)
			_ = statsResponse.Body.Close()
			require.NoError(t, statsErr)
			if stats.Timeouts == 1 {
				break
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	require.Equal(t, uint64(1), stats.Timeouts)
}

func TestChatCompletions_StreamCompletionAPI(t *testing.T) {
	srv := newTestServer(t)
	defer srv.Close()

	body := []byte(`{"model":"test-model","stream":true,"messages":[{"role":"user","content":"stream me"}]}`)
	resp, err := http.Post(srv.URL+"/v1/chat/completions", "application/json", bytes.NewReader(body))
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	require.Contains(t, resp.Header.Get("Content-Type"), "text/event-stream")

	var lines []string
	sc := bufio.NewScanner(resp.Body)
	for sc.Scan() {
		lines = append(lines, sc.Text())
	}
	require.NoError(t, sc.Err())
	_ = resp.Body.Close()
	require.NotEmpty(t, lines)

	proc := completionapi.NewExecutorResponseProcessor("inference-test", false)
	var streamed []string
	for _, line := range lines {
		updated, err := proc.ProcessStreamedResponse(line)
		require.NoError(t, err)
		streamed = append(streamed, updated)
	}
	cr, err := proc.GetResponse()
	require.NoError(t, err)
	content, err := cr.GetEnforcedStr()
	require.NoError(t, err)
	require.True(t, strings.HasPrefix(content, "mock-openai:"))
}

func TestChatCompletions_MaxTokensPadsDeterministicContent(t *testing.T) {
	srv := newTestServer(t)
	defer srv.Close()

	n := 64
	body := []byte(fmt.Sprintf(`{"model":"test-model","max_tokens":%d,"messages":[{"role":"user","content":"pad me"}]}`, n))
	resp, err := http.Post(srv.URL+"/v1/chat/completions", "application/json", bytes.NewReader(body))
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	raw, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	_ = resp.Body.Close()
	var out map[string]any
	require.NoError(t, json.Unmarshal(raw, &out))
	content := out["choices"].([]any)[0].(map[string]any)["message"].(map[string]any)["content"].(string)
	require.True(t, strings.HasPrefix(content, "mock-openai:"))
	require.Equal(t, n, len([]rune(content)))
}

func TestChatCompletions_EmitsLogprobsWhenRequested(t *testing.T) {
	srv := newTestServer(t)
	defer srv.Close()

	body := []byte(`{"model":"test-model","logprobs":true,"top_logprobs":3,"messages":[{"role":"user","content":"lp"}]}`)
	resp, err := http.Post(srv.URL+"/v1/chat/completions", "application/json", bytes.NewReader(body))
	require.NoError(t, err)
	raw, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	_ = resp.Body.Close()
	require.Equal(t, http.StatusOK, resp.StatusCode)
	var out map[string]any
	require.NoError(t, json.Unmarshal(raw, &out))
	lp := out["choices"].([]any)[0].(map[string]any)["logprobs"].(map[string]any)
	content := lp["content"].([]any)
	require.NotEmpty(t, content)
	entry := content[0].(map[string]any)
	requireNumericTokenID(t, entry["token"])
	tops := entry["top_logprobs"].([]any)
	require.Len(t, tops, 3)
	for _, top := range tops {
		requireNumericTokenID(t, top.(map[string]any)["token"])
	}
	bytesField, ok := entry["bytes"].([]any)
	require.True(t, ok, "bytes must be a JSON array of ints, not base64: %#v", entry["bytes"])
	require.NotEmpty(t, bytesField)

	cr, err := completionapi.NewCompletionResponseFromBytes(raw)
	require.NoError(t, err)
	enforced, err := cr.GetEnforcedTokens()
	require.NoError(t, err)
	require.False(t, validation.HasNonNumericTokens(enforced),
		"validators reject decoded-text logprobs before ML replay: %+v", enforced)
}

// Test flow:
// 1. Request a completion with logprobs and top_logprobs=5, as the executor does.
// 2. Require every alternative's bytes to be the ASCII of its token id.
// 3. Compress the response and require it to slim instead of being refused.
func TestChatCompletions_LogprobsCompressLikeVLLM(t *testing.T) {
	srv := newTestServer(t)
	defer srv.Close()

	body := []byte(`{"model":"test-model","logprobs":true,"top_logprobs":5,"messages":[{"role":"user","content":"compress me"}]}`)
	resp, err := http.Post(srv.URL+"/v1/chat/completions", "application/json", bytes.NewReader(body))
	require.NoError(t, err)
	raw, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	_ = resp.Body.Close()
	require.Equal(t, http.StatusOK, resp.StatusCode)

	cr, err := completionapi.NewCompletionResponseFromBytes(raw)
	require.NoError(t, err)
	logprobs := cr.ExtractLogits()
	require.NotEmpty(t, logprobs)
	for _, position := range logprobs {
		require.Len(t, position.TopLogprobs, 5)
		for _, alternative := range position.TopLogprobs {
			require.Equal(t, alternative.Token, string(intsToBytes(alternative.Bytes)))
		}
	}

	compressed, err := completionapi.CompressResponsePayload(raw)
	require.NoError(t, err)
	require.Less(t, len(compressed), len(raw))
}

func intsToBytes(values []int) []byte {
	out := make([]byte, len(values))
	for i, value := range values {
		out[i] = byte(value)
	}
	return out
}

func TestChatCompletions_HonestReplayPassesValidation(t *testing.T) {
	srv := newTestServer(t)
	defer srv.Close()

	prompt := []byte(`{"model":"test-model","stream":false,"max_tokens":16,"messages":[{"role":"user","content":"replay me"}]}`)
	executorRequest, err := completionapi.ModifyRequestBody(prompt, 1)
	require.NoError(t, err)
	executorResponse, err := http.Post(srv.URL+"/v1/chat/completions", "application/json", bytes.NewReader(executorRequest.NewBody))
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, executorResponse.StatusCode)
	storedResponse, err := io.ReadAll(executorResponse.Body)
	require.NoError(t, err)
	_ = executorResponse.Body.Close()

	completion, err := completionapi.NewCompletionResponseFromBytes(storedResponse)
	require.NoError(t, err)
	usage, err := completion.GetUsage()
	require.NoError(t, err)

	result, err := validation.ExecuteValidation(
		context.Background(),
		"1",
		prompt,
		storedResponse,
		func(_ context.Context, body []byte) (*http.Response, error) {
			return http.Post(srv.URL+"/v1/chat/completions", "application/json", bytes.NewReader(body))
		},
		usage.PromptTokens,
		usage.CompletionTokens,
		"",
		0,
	)
	require.NoError(t, err)
	require.True(t, result.IsSuccessful(), "honest mock replay must validate successfully: %#v", result)
}

func TestChatCompletions_HonestStreamedReplayPassesValidation(t *testing.T) {
	srv := newTestServer(t)
	defer srv.Close()

	prompt := []byte(`{"model":"test-model","stream":true,"stream_options":{"include_usage":true},"max_tokens":16,"messages":[{"role":"user","content":"streamed replay me"}]}`)
	executorRequest, err := completionapi.ModifyRequestBody(prompt, 1)
	require.NoError(t, err)
	executorResponse, err := http.Post(srv.URL+"/v1/chat/completions", "application/json", bytes.NewReader(executorRequest.NewBody))
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, executorResponse.StatusCode)
	processor := completionapi.NewExecutorResponseProcessor("inference-1", false)
	require.NoError(t, completionapi.ProcessHTTPResponse(executorResponse, processor))
	storedResponse, err := processor.GetResponseBytes()
	require.NoError(t, err)
	var serialized completionapi.SerializedStreamedResponse
	require.NoError(t, json.Unmarshal(storedResponse, &serialized))
	completion, err := completionapi.NewCompletionResponseFromLines(serialized.Events)
	require.NoError(t, err)
	usage, err := completion.GetUsage()
	require.NoError(t, err)

	result, err := validation.ExecuteValidation(
		context.Background(),
		"1",
		prompt,
		storedResponse,
		func(_ context.Context, body []byte) (*http.Response, error) {
			return http.Post(srv.URL+"/v1/chat/completions", "application/json", bytes.NewReader(body))
		},
		usage.PromptTokens,
		usage.CompletionTokens,
		"",
		0,
	)
	require.NoError(t, err)
	require.True(t, result.IsSuccessful(), "honest streamed mock replay must validate successfully: %#v", result)
}

func TestChatCompletions_StreamLogprobTokensAreNumericIDs(t *testing.T) {
	srv := newTestServer(t)
	defer srv.Close()

	body := []byte(`{"model":"test-model","stream":true,"logprobs":true,"top_logprobs":5,"messages":[{"role":"user","content":"stream lp"}]}`)
	resp, err := http.Post(srv.URL+"/v1/chat/completions", "application/json", bytes.NewReader(body))
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, resp.StatusCode)

	var lines []string
	sc := bufio.NewScanner(resp.Body)
	for sc.Scan() {
		lines = append(lines, sc.Text())
	}
	require.NoError(t, sc.Err())
	_ = resp.Body.Close()

	proc := completionapi.NewExecutorResponseProcessor("inference-stream-lp", true)
	for _, line := range lines {
		_, err := proc.ProcessStreamedResponse(line)
		require.NoError(t, err)
	}
	cr, err := proc.GetResponse()
	require.NoError(t, err)
	enforced, err := cr.GetEnforcedTokens()
	require.NoError(t, err)
	require.NotEmpty(t, enforced.Tokens)
	require.False(t, validation.HasNonNumericTokens(enforced),
		"streamed logprobs must be token IDs: %+v", enforced)
}

// readDataLine returns the next SSE data line, skipping the blank line between events.
func readDataLine(t *testing.T, scanner *bufio.Scanner, which string) string {
	t.Helper()
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		require.Truef(t, strings.HasPrefix(line, "data: "), "%s line = %q, want a data line", which, line)
		return line
	}
	t.Fatalf("stream ended before the %s data line: %v", which, scanner.Err())
	return ""
}

func requireNumericTokenID(t *testing.T, raw any) {
	t.Helper()
	s, ok := raw.(string)
	require.True(t, ok, "token must be a JSON string, got %#v", raw)
	n, err := strconv.Atoi(s)
	require.NoError(t, err, "token %q is not a numeric id", s)
	require.GreaterOrEqual(t, n, 0)
}

func TestChatCompletions_StreamPauseCanBeReleased(t *testing.T) {
	srv := httptest.NewServer(mockopenai.NewServer(mockopenai.Config{
		Faults: mockopenai.FaultConfig{
			PauseStream:      true,
			StreamChunkDelay: time.Millisecond,
		},
	}).Handler())
	defer srv.Close()

	body := []byte(`{"model":"test-model","stream":true,"messages":[{"role":"user","content":"pause"}]}`)
	resp, err := http.Post(srv.URL+"/v1/chat/completions", "application/json", bytes.NewReader(body))
	require.NoError(t, err)
	defer resp.Body.Close()

	scanner := bufio.NewScanner(resp.Body)
	readDataLine(t, scanner, "first")
	readDataLine(t, scanner, "second")
	done := make(chan error, 1)
	go func() {
		for scanner.Scan() {
		}
		done <- scanner.Err()
	}()

	select {
	case err := <-done:
		t.Fatalf("paused stream completed before release: %v", err)
	case <-time.After(50 * time.Millisecond):
	}

	release, err := http.Post(srv.URL+"/testenv/stream/release", "application/json", nil)
	require.NoError(t, err)
	_ = release.Body.Close()
	require.Equal(t, http.StatusOK, release.StatusCode)
	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(time.Second):
		t.Fatal("stream did not complete after release")
	}
}

func TestChatCompletions_StreamPauseCanBeRearmed(t *testing.T) {
	srv := httptest.NewServer(mockopenai.NewServer(mockopenai.Config{
		Faults: mockopenai.FaultConfig{
			PauseStream:      true,
			StreamChunkDelay: time.Millisecond,
		},
	}).Handler())
	defer srv.Close()

	body := []byte(`{"model":"test-model","stream":true,"messages":[{"role":"user","content":"pause"}]}`)
	startPausedStream := func() (*http.Response, <-chan error) {
		resp, err := http.Post(srv.URL+"/v1/chat/completions", "application/json", bytes.NewReader(body))
		require.NoError(t, err)
		require.Equal(t, http.StatusOK, resp.StatusCode)
		scanner := bufio.NewScanner(resp.Body)
		readDataLine(t, scanner, "first")
		readDataLine(t, scanner, "second")
		done := make(chan error, 1)
		go func() {
			for scanner.Scan() {
			}
			done <- scanner.Err()
		}()
		return resp, done
	}
	assertPaused := func(done <-chan error) {
		select {
		case err := <-done:
			t.Fatalf("paused stream completed before release: %v", err)
		case <-time.After(50 * time.Millisecond):
		}
	}
	release := func() {
		resp, err := http.Post(srv.URL+"/testenv/stream/release", "application/json", nil)
		require.NoError(t, err)
		_ = resp.Body.Close()
		require.Equal(t, http.StatusOK, resp.StatusCode)
	}
	waitReleased := func(resp *http.Response, done <-chan error) {
		select {
		case err := <-done:
			require.NoError(t, err)
		case <-time.After(time.Second):
			t.Fatal("stream did not complete after release")
		}
		_ = resp.Body.Close()
	}

	firstResp, firstDone := startPausedStream()
	assertPaused(firstDone)
	release()
	waitReleased(firstResp, firstDone)

	patch, err := http.Post(
		srv.URL+"/testenv/fault",
		"application/json",
		strings.NewReader(`{"pause_stream":true}`),
	)
	require.NoError(t, err)
	_ = patch.Body.Close()
	require.Equal(t, http.StatusOK, patch.StatusCode)

	secondResp, secondDone := startPausedStream()
	assertPaused(secondDone)
	release()
	waitReleased(secondResp, secondDone)
}

func TestChatCompletions_FaultHTTPStatus(t *testing.T) {
	srv := httptest.NewServer(mockopenai.NewServer(mockopenai.Config{
		Faults: mockopenai.FaultConfig{HTTPStatus: 503},
	}).Handler())
	defer srv.Close()

	resp, err := http.Post(srv.URL+"/v1/chat/completions", "application/json",
		bytes.NewReader([]byte(`{"messages":[{"role":"user","content":"x"}]}`)))
	require.NoError(t, err)
	require.Equal(t, 503, resp.StatusCode)
	raw, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	_ = resp.Body.Close()
	var out map[string]any
	require.NoError(t, json.Unmarshal(raw, &out))
	errObj, ok := out["error"].(map[string]any)
	require.True(t, ok, "expected nested OpenAI/vLLM error body, got %s", raw)
	require.Equal(t, float64(503), errObj["code"])
	require.Equal(t, "InternalServerError", errObj["type"])
}

func TestChatCompletions_SSEError(t *testing.T) {
	srv := httptest.NewServer(mockopenai.NewServer(mockopenai.Config{
		Faults: mockopenai.FaultConfig{SSEErrorMessage: "TimeoutError"},
	}).Handler())
	defer srv.Close()

	resp, err := http.Post(srv.URL+"/v1/chat/completions", "application/json",
		bytes.NewReader([]byte(`{"stream":true,"messages":[{"role":"user","content":"x"}]}`)))
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	raw, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	_ = resp.Body.Close()
	text := string(raw)
	require.Contains(t, text, `"error"`)
	require.Contains(t, text, "TimeoutError")
	require.Contains(t, text, "data: [DONE]")
}

func TestChatCompletions_PartialStreamOmitsDONE(t *testing.T) {
	srv := httptest.NewServer(mockopenai.NewServer(mockopenai.Config{
		Faults: mockopenai.FaultConfig{
			PartialStream:    true,
			StreamChunkDelay: 0,
		},
	}).Handler())
	defer srv.Close()

	resp, err := http.Post(srv.URL+"/v1/chat/completions", "application/json",
		bytes.NewReader([]byte(`{"stream":true,"messages":[{"role":"user","content":"partial stream body please"}]}`)))
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	raw, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	_ = resp.Body.Close()
	text := string(raw)
	require.Contains(t, text, "data: ")
	require.NotContains(t, text, "data: [DONE]")
	require.Greater(t, len(raw), 0)
}

func TestChatCompletions_DeterministicFailureRate(t *testing.T) {
	srv := httptest.NewServer(mockopenai.NewServer(mockopenai.Config{
		Faults: mockopenai.FaultConfig{FailureRate: 1, HTTPStatus: 503},
	}).Handler())
	defer srv.Close()

	resp, err := http.Post(srv.URL+"/v1/chat/completions", "application/json",
		bytes.NewReader([]byte(`{"messages":[{"role":"user","content":"x"}]}`)))
	require.NoError(t, err)
	require.Equal(t, 503, resp.StatusCode)
	_ = resp.Body.Close()
}

func TestChatCompletions_FaultPatch(t *testing.T) {
	srv := newTestServer(t)
	defer srv.Close()

	patch, _ := json.Marshal(map[string]int{"http_status": 500})
	resp, err := http.Post(srv.URL+"/testenv/fault", "application/json", bytes.NewReader(patch))
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	_ = resp.Body.Close()

	resp, err = http.Post(srv.URL+"/v1/chat/completions", "application/json",
		bytes.NewReader([]byte(`{"messages":[{"role":"user","content":"fail"}]}`)))
	require.NoError(t, err)
	require.Equal(t, 500, resp.StatusCode)
	_ = resp.Body.Close()
}

func TestChatCompletions_FaultStreamErrorEnvelope(t *testing.T) {
	on := true
	srv := httptest.NewServer(mockopenai.NewServer(mockopenai.DefaultConfig()).Handler())
	defer srv.Close()

	patch, err := json.Marshal(map[string]bool{"stream_error_envelope": on})
	require.NoError(t, err)
	resp, err := http.Post(srv.URL+"/testenv/fault", "application/json", bytes.NewReader(patch))
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	_ = resp.Body.Close()

	for _, body := range [][]byte{
		[]byte(`{"messages":[{"role":"user","content":"x"}]}`),
		[]byte(`{"stream":true,"messages":[{"role":"user","content":"x"}]}`),
	} {
		resp, err = http.Post(srv.URL+"/v1/chat/completions", "application/json", bytes.NewReader(body))
		require.NoError(t, err)
		require.Equal(t, http.StatusOK, resp.StatusCode)
		require.Contains(t, resp.Header.Get("Content-Type"), "text/event-stream")

		var lines []string
		sc := bufio.NewScanner(resp.Body)
		for sc.Scan() {
			if text := sc.Text(); text != "" {
				lines = append(lines, text)
			}
		}
		require.NoError(t, sc.Err())
		_ = resp.Body.Close()
		require.GreaterOrEqual(t, len(lines), 2)

		payload, err := json.Marshal(completionapi.SerializedStreamedResponse{Events: lines})
		require.NoError(t, err)
		require.Contains(t, string(payload), "error", "mock-openai error envelope must be a terminal error body")
	}
}

func TestLatencyAppliesToJSONNotStream(t *testing.T) {
	srv := newTestServer(t)
	defer srv.Close()

	latency := 400
	patch, err := json.Marshal(map[string]int{"latency_ms": latency})
	require.NoError(t, err)
	resp, err := http.Post(srv.URL+"/testenv/fault", "application/json", bytes.NewReader(patch))
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	_ = resp.Body.Close()

	streamBody := []byte(`{"model":"test-model","stream":true,"messages":[{"role":"user","content":"fast"}]}`)
	start := time.Now()
	resp, err = http.Post(srv.URL+"/v1/chat/completions", "application/json", bytes.NewReader(streamBody))
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	sc := bufio.NewScanner(resp.Body)
	require.True(t, sc.Scan(), "stream must emit a first chunk immediately")
	require.True(t, strings.HasPrefix(sc.Text(), "data: "))
	firstChunkAt := time.Since(start)
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
	require.Less(t, firstChunkAt, 200*time.Millisecond,
		"latency_ms must not delay the first stream chunk (got %s)", firstChunkAt)

	jsonBody := []byte(`{"model":"test-model","messages":[{"role":"user","content":"slow"}]}`)
	start = time.Now()
	resp, err = http.Post(srv.URL+"/v1/chat/completions", "application/json", bytes.NewReader(jsonBody))
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	_, _ = io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	require.GreaterOrEqual(t, time.Since(start), 350*time.Millisecond, "non-stream Validate must honor latency_ms")
}

func TestValidationReplayStreamHonorsLatencyWithoutStreamFaults(t *testing.T) {
	srv := newTestServer(t)
	defer srv.Close()

	patch, err := json.Marshal(map[string]any{"latency_ms": 400, "drop_first_chunk": true, "sse_error_message": "boom"})
	require.NoError(t, err)
	resp, err := http.Post(srv.URL+"/testenv/fault", "application/json", bytes.NewReader(patch))
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	_ = resp.Body.Close()

	replayBody := []byte(`{"model":"test-model","stream":true,"logprobs":true,"top_logprobs":2,"messages":[{"role":"user","content":"replay"}],"enforced_tokens":{"tokens":[{"token":"1","top_tokens":["1"]}]}}`)
	start := time.Now()
	resp, err = http.Post(srv.URL+"/v1/chat/completions", "application/json", bytes.NewReader(replayBody))
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	raw, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	_ = resp.Body.Close()
	require.GreaterOrEqual(t, time.Since(start), 350*time.Millisecond, "an enforced-token replay is Validate and honors latency_ms")
	require.NotContains(t, string(raw), "boom")
	require.Contains(t, string(raw), "data: [DONE]")
	require.Contains(t, string(raw), `"usage"`)

	executorBody := []byte(`{"model":"test-model","stream":true,"messages":[{"role":"user","content":"replay"}]}`)
	resp, err = http.Post(srv.URL+"/v1/chat/completions", "application/json", bytes.NewReader(executorBody))
	require.NoError(t, err)
	raw, err = io.ReadAll(resp.Body)
	require.NoError(t, err)
	_ = resp.Body.Close()
	require.Contains(t, string(raw), "boom", "executor streams keep their stream faults")
}

func TestStreamTTFTDelaysFirstChunkOnly(t *testing.T) {
	srv := newTestServer(t)
	defer srv.Close()

	ttft := 300
	patch, err := json.Marshal(map[string]int{"stream_ttft_ms": ttft})
	require.NoError(t, err)
	resp, err := http.Post(srv.URL+"/testenv/fault", "application/json", bytes.NewReader(patch))
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	_ = resp.Body.Close()

	streamBody := []byte(`{"model":"test-model","stream":true,"messages":[{"role":"user","content":"ttft"}]}`)
	start := time.Now()
	resp, err = http.Post(srv.URL+"/v1/chat/completions", "application/json", bytes.NewReader(streamBody))
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	sc := bufio.NewScanner(resp.Body)
	require.True(t, sc.Scan(), "stream did not publish its first chunk")
	require.GreaterOrEqual(t, time.Since(start), 250*time.Millisecond, "stream_ttft_ms must delay the first chunk")
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
}

func TestStreamChunkDelayAfterFirstChunk(t *testing.T) {
	srv := httptest.NewServer(mockopenai.NewServer(mockopenai.Config{
		Faults: mockopenai.FaultConfig{StreamChunkDelay: 80 * time.Millisecond},
	}).Handler())
	defer srv.Close()

	body := []byte(`{"model":"test-model","stream":true,"messages":[{"role":"user","content":"abcdefghij"}]}`)
	start := time.Now()
	resp, err := http.Post(srv.URL+"/v1/chat/completions", "application/json", bytes.NewReader(body))
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	sc := bufio.NewScanner(resp.Body)
	require.True(t, sc.Scan(), "first chunk must flush before StreamChunkDelay")
	require.Less(t, time.Since(start), 60*time.Millisecond, "first chunk must be immediate")
	for sc.Scan() {
	}
	require.NoError(t, sc.Err())
	_ = resp.Body.Close()
	require.GreaterOrEqual(t, time.Since(start), 150*time.Millisecond, "later chunks honor stream_chunk_delay_ms")
}
