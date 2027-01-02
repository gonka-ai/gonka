package harness

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

const (
	gatewayChatTimeout  = 3 * time.Minute
	TestenvAdminAPIKey  = "testenv-citest-admin"
	GatewayEscrowKeyEnv = "GATEWAY_ESCROW_KEY"
)

func GatewayChatClient() *http.Client {
	return &http.Client{Timeout: gatewayChatTimeout}
}

type ChatCompletionRequest struct {
	Model         string             `json:"model"`
	Messages      []ChatMessage      `json:"messages"`
	MaxTokens     int                `json:"max_tokens,omitempty"`
	Stream        bool               `json:"stream,omitempty"`
	StreamOptions *ChatStreamOptions `json:"stream_options,omitempty"`
	Logprobs      *bool              `json:"logprobs,omitempty"`
	TopLogprobs   *int               `json:"top_logprobs,omitempty"`
	Seed          *int               `json:"seed,omitempty"`
}

type ChatStreamOptions struct {
	IncludeUsage bool `json:"include_usage"`
}

type ChatMessage struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

type ChatCompletionResponse struct {
	Object  string `json:"object"`
	Model   string `json:"model"`
	Choices []struct {
		Message struct {
			Content string `json:"content"`
			Role    string `json:"role"`
		} `json:"message"`
		FinishReason string          `json:"finish_reason"`
		Logprobs     json.RawMessage `json:"logprobs"`
	} `json:"choices"`
	Usage map[string]any `json:"usage"`
}

type GatewayChatHTTPResult struct {
	Status      int
	ContentType string
	Body        []byte
	Header      http.Header
}

func LogprobsAsk(asked bool) *bool { return &asked }

func TopLogprobsWidth(width int) *int { return &width }

func PostGatewayChatCompletion(t *testing.T, client *http.Client, gatewayURL, adminAPIKey string, req ChatCompletionRequest) ChatCompletionResponse {
	t.Helper()
	if client == nil {
		client = GatewayChatClient()
	}
	var resp ChatCompletionResponse
	require.NoError(t, PostGatewayJSON(client, gatewayURL+"/v1/chat/completions", adminAPIKey, req, &resp))
	require.NotEmpty(t, resp.Choices, "gateway chat returned no choices")
	require.NotEmpty(t, resp.Choices[0].Message.Content, "empty assistant content")
	return resp
}

func TryPostGatewayChatCompletion(client *http.Client, gatewayURL, adminAPIKey string, req ChatCompletionRequest) (ChatCompletionResponse, error) {
	if client == nil {
		client = GatewayChatClient()
	}
	var resp ChatCompletionResponse
	if err := PostGatewayJSON(client, gatewayURL+"/v1/chat/completions", adminAPIKey, req, &resp); err != nil {
		return resp, err
	}
	if len(resp.Choices) == 0 {
		return resp, fmt.Errorf("gateway chat returned no choices")
	}
	if resp.Choices[0].Message.Content == "" {
		return resp, fmt.Errorf("empty assistant content")
	}
	return resp, nil
}

func GatewayCapacityGone(err error) bool {
	if err == nil {
		return false
	}
	msg := err.Error()
	return strings.Contains(msg, "no devshard runtimes available") ||
		strings.Contains(msg, "insufficient escrow balance")
}

func PostGatewayChatCompletionEventually(t *testing.T, client *http.Client, gatewayURL, adminAPIKey string, req ChatCompletionRequest, timeout time.Duration) ChatCompletionResponse {
	t.Helper()
	if timeout <= 0 {
		timeout = 2 * time.Minute
	}
	deadline := time.Now().Add(timeout)
	var last error
	for time.Now().Before(deadline) {
		resp, err := TryPostGatewayChatCompletion(client, gatewayURL, adminAPIKey, req)
		if err == nil {
			return resp
		}
		last = err
		msg := err.Error()
		if !strings.Contains(msg, "no live host capacity") && !strings.Contains(msg, "503") {
			require.NoError(t, err)
		}
		t.Logf("citest: waiting for live host capacity: %v", err)
		time.Sleep(2 * time.Second)
	}
	require.NoError(t, last, "gateway chat did not recover after %s", timeout)
	return ChatCompletionResponse{}
}

func PostGatewayChatCompletionStream(t *testing.T, client *http.Client, gatewayURL, adminAPIKey string, req ChatCompletionRequest) (content string, sawDone bool) {
	t.Helper()
	if client == nil {
		client = GatewayChatClient()
	}
	req.Stream = true
	data, err := json.Marshal(req)
	require.NoError(t, err)

	httpReq, err := http.NewRequest(http.MethodPost, gatewayURL+"/v1/chat/completions", bytes.NewReader(data))
	require.NoError(t, err)
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Accept", "text/event-stream")
	setAdminBearer(httpReq, adminAPIKey)

	resp, err := client.Do(httpReq)
	require.NoError(t, err)
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, resp.StatusCode, "stream chat: %s", string(body))

	ct := resp.Header.Get("Content-Type")
	require.True(t, strings.Contains(ct, "text/event-stream") || strings.Contains(ct, "event-stream"),
		"expected SSE content-type, got %q", ct)

	var assembled strings.Builder
	scanner := bufio.NewScanner(bytes.NewReader(body))
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "data: [DONE]" {
			sawDone = true
			continue
		}
		if !strings.HasPrefix(line, "data: ") {
			continue
		}
		payload := strings.TrimPrefix(line, "data: ")
		var chunk map[string]any
		if err := json.Unmarshal([]byte(payload), &chunk); err != nil {
			continue
		}
		choices, _ := chunk["choices"].([]any)
		if len(choices) == 0 {
			continue
		}
		choice, _ := choices[0].(map[string]any)
		delta, _ := choice["delta"].(map[string]any)
		if delta == nil {
			continue
		}
		if s, ok := delta["content"].(string); ok {
			assembled.WriteString(s)
		}
	}
	require.NoError(t, scanner.Err())
	require.True(t, sawDone, "stream missing data: [DONE]")
	content = assembled.String()
	require.NotEmpty(t, content, "stream assembled empty content")
	return content, sawDone
}

type StreamChatTimed struct {
	Content    string
	FirstToken time.Duration
	SawDone    bool
}

const GatewayFirstTokenFloor = time.Second

func TryPostGatewayChatCompletionStream(client *http.Client, gatewayURL, adminAPIKey string, req ChatCompletionRequest) (content string, err error) {
	res, err := TryPostGatewayChatCompletionStreamTimed(client, gatewayURL, adminAPIKey, req)
	return res.Content, err
}

func TryPostGatewayChatCompletionStreamTimed(client *http.Client, gatewayURL, adminAPIKey string, req ChatCompletionRequest) (StreamChatTimed, error) {
	var out StreamChatTimed
	if client == nil {
		client = GatewayChatClient()
	}
	req.Stream = true
	data, err := json.Marshal(req)
	if err != nil {
		return out, err
	}
	httpReq, err := http.NewRequest(http.MethodPost, gatewayURL+"/v1/chat/completions", bytes.NewReader(data))
	if err != nil {
		return out, err
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Accept", "text/event-stream")
	setAdminBearer(httpReq, adminAPIKey)
	start := time.Now()
	resp, err := client.Do(httpReq)
	if err != nil {
		return out, err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		body, _ := io.ReadAll(resp.Body)
		return out, fmt.Errorf("POST %s: %d %s", gatewayURL+"/v1/chat/completions", resp.StatusCode, string(body))
	}
	var assembled strings.Builder
	scanner := bufio.NewScanner(resp.Body)
	scanner.Buffer(make([]byte, 0, 64*1024), 2*1024*1024)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "data: [DONE]" {
			out.SawDone = true
			continue
		}
		if !strings.HasPrefix(line, "data: ") {
			continue
		}
		payload := strings.TrimPrefix(line, "data: ")
		var chunk map[string]any
		if err := json.Unmarshal([]byte(payload), &chunk); err != nil {
			continue
		}
		choices, _ := chunk["choices"].([]any)
		if len(choices) == 0 {
			continue
		}
		choice, _ := choices[0].(map[string]any)
		delta, _ := choice["delta"].(map[string]any)
		if delta == nil {
			continue
		}
		if s, ok := delta["content"].(string); ok && s != "" {
			if out.FirstToken == 0 {
				out.FirstToken = time.Since(start)
			}
			assembled.WriteString(s)
		}
	}
	if err := scanner.Err(); err != nil {
		return out, err
	}
	out.Content = assembled.String()
	if !out.SawDone {
		return out, fmt.Errorf("stream missing data: [DONE]")
	}
	if out.Content == "" {
		return out, fmt.Errorf("stream assembled empty content")
	}
	if out.FirstToken == 0 {
		return out, fmt.Errorf("stream completed without a content delta")
	}
	return out, nil
}

func PostGatewayChatHTTP(t *testing.T, client *http.Client, gatewayURL, adminAPIKey string, req ChatCompletionRequest) GatewayChatHTTPResult {
	t.Helper()
	result, err := postGatewayChatHTTP(client, gatewayURL, adminAPIKey, req)
	require.NoError(t, err)
	return result
}

func postGatewayChatHTTP(client *http.Client, gatewayURL, adminAPIKey string, req ChatCompletionRequest) (GatewayChatHTTPResult, error) {
	if client == nil {
		client = GatewayChatClient()
	}
	data, err := json.Marshal(req)
	if err != nil {
		return GatewayChatHTTPResult{}, err
	}
	httpReq, err := http.NewRequest(http.MethodPost, gatewayURL+"/v1/chat/completions", bytes.NewReader(data))
	if err != nil {
		return GatewayChatHTTPResult{}, err
	}
	httpReq.Header.Set("Content-Type", "application/json")
	if req.Stream {
		httpReq.Header.Set("Accept", "text/event-stream")
	}
	setAdminBearer(httpReq, adminAPIKey)
	resp, err := client.Do(httpReq)
	if err != nil {
		return GatewayChatHTTPResult{}, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return GatewayChatHTTPResult{}, err
	}
	return GatewayChatHTTPResult{
		Status:      resp.StatusCode,
		ContentType: resp.Header.Get("Content-Type"),
		Body:        body,
		Header:      resp.Header.Clone(),
	}, nil
}

func ParseSSEDataChunks(body []byte) ([]map[string]any, bool) {
	var chunks []map[string]any
	sawDone := false
	scanner := bufio.NewScanner(bytes.NewReader(body))
	scanner.Buffer(make([]byte, 0, 64*1024), 2*1024*1024)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "data: [DONE]" {
			sawDone = true
			continue
		}
		if !strings.HasPrefix(line, "data: ") {
			continue
		}
		payload := strings.TrimPrefix(line, "data: ")
		var chunk map[string]any
		if err := json.Unmarshal([]byte(payload), &chunk); err != nil {
			continue
		}
		chunks = append(chunks, chunk)
	}
	return chunks, sawDone
}

func AssembleSSEContent(chunks []map[string]any) string {
	var assembled strings.Builder
	for _, chunk := range chunks {
		choices, _ := chunk["choices"].([]any)
		if len(choices) == 0 {
			continue
		}
		choice, _ := choices[0].(map[string]any)
		delta, _ := choice["delta"].(map[string]any)
		if delta == nil {
			continue
		}
		if s, ok := delta["content"].(string); ok {
			assembled.WriteString(s)
		}
	}
	return assembled.String()
}

func RequireMockOpenAIContent(t *testing.T, content string) {
	t.Helper()
	require.True(t, content != "" && (strings.HasPrefix(content, "mock-openai:") || strings.HasPrefix("mock-openai:", content)),
		"expected mock-openai echo, got %q", content)
}

func PostGatewayJSON(client *http.Client, url, adminAPIKey string, payload, dest any) error {
	data, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	req, err := http.NewRequest(http.MethodPost, url, bytes.NewReader(data))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	setAdminBearer(req, adminAPIKey)
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return err
	}
	if resp.StatusCode >= http.StatusMultipleChoices {
		return &GatewayStatusError{Method: http.MethodPost, URL: url, StatusCode: resp.StatusCode, Body: string(body)}
	}
	if dest == nil {
		return nil
	}
	return json.Unmarshal(body, dest)
}

func WaitGatewayChatReady(t *testing.T, client *http.Client, gatewayURL string, timeout time.Duration, stack ...*Stack) {
	t.Helper()
	if client == nil {
		client = GatewayChatClient()
	}
	if timeout == 0 {
		timeout = 3 * time.Minute
	}
	if len(stack) > 0 && stack[0] != nil {
		WaitRouterCatalogAdmitted(t, stack[0], timeout)
	}
	t.Logf("citest: waiting for a routable gateway escrow → %s/v1/status", gatewayURL)
	var attempts int
	var lastDetail string
	ok := assertEventually(t, timeout, 2*time.Second, func() bool {
		attempts++
		escrows, err := GetGatewayStatusEscrows(client, gatewayURL)
		if err != nil {
			lastDetail = err.Error()
			maybeLogWaitAttempt(t, "routable gateway escrow", attempts, lastDetail)
			return false
		}
		if !gatewayStatusListsRoutableEscrow(escrows) {
			lastDetail = fmt.Sprintf("no routable escrow in status: %+v", escrows)
			maybeLogWaitAttempt(t, "routable gateway escrow", attempts, lastDetail)
			return false
		}
		return true
	})
	if !ok {
		if len(stack) > 0 && stack[0] != nil {
			DumpComposeLogs(t, stack[0], "gateway", "mock-chain", "versiond-0", "versiond-1")
		}
		t.Fatalf("citest: gateway lists no routable escrow after %d attempts: %s", attempts, lastDetail)
	}
}

func WaitRouterCatalogAdmitted(t *testing.T, stack *Stack, timeout time.Duration) {
	t.Helper()
	if stack == nil {
		return
	}
	if timeout <= 0 {
		timeout = 5 * time.Minute
	}
	cfg := stack.LoadConfig(t)
	ver := strings.TrimSpace(cfg.Versiond.VersionName)
	if ver == "" {
		return
	}
	routerHTTP := stack.RouterHTTP(t)
	WaitGETOK(t, HTTPClient(), routerCatalogHealthzURL(routerHTTP, ver), timeout, "devshardd health via router (catalog)", stack)
}

func routerCatalogHealthzURL(routerHTTP, version string) string {
	return strings.TrimRight(routerHTTP, "/") + "/" + version + "/healthz"
}

func gatewayStatusListsRoutableEscrow(escrows []gatewayStatusEscrow) bool {
	for _, escrow := range escrows {
		if escrow.EscrowID != noEscrowID {
			return true
		}
	}
	return false
}
