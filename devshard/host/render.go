package host

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

const (
	renderTimeout      = 10 * time.Second
	renderMaxRespBytes = 32 << 20
)

// ErrRenderRouteMissing means the MLNode answered 404. The route is not registered.
var ErrRenderRouteMissing = errors.New("render route missing")

// ErrRenderRefused means the MLNode refused the body (400 or 422). Another node would too.
var ErrRenderRefused = errors.New("render refused the body")

// PromptRenderer counts prompt tokens for one chat request. CountPrompt posts
// the body to /v1/chat/completions/render and returns len(token_ids).
type PromptRenderer interface {
	CountPrompt(ctx context.Context, body []byte) (int, error)
}

// RenderClient posts one render to the MLNode. It does not generate, it does
// not call /tokenize, and it does not keep a fallback render-server pool.
// A 404, a 400, or a 422 signs no graded tuple.
type RenderClient struct {
	// BaseURL is the MLNode origin, without a path.
	BaseURL string
	HTTP    *http.Client
}

// CountPrompt renders body and returns the prompt token count.
func (c *RenderClient) CountPrompt(ctx context.Context, body []byte) (int, error) {
	if c == nil || c.BaseURL == "" {
		return 0, fmt.Errorf("render client has no address")
	}
	stripped, err := renderBody(body)
	if err != nil {
		return 0, err
	}
	endpoint := strings.TrimRight(c.BaseURL, "/") + "/v1/chat/completions/render"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(stripped))
	if err != nil {
		return 0, err
	}
	req.Header.Set("Content-Type", "application/json")
	client := c.HTTP
	if client == nil {
		client = &http.Client{Timeout: renderTimeout}
	}
	resp, err := client.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, renderMaxRespBytes+1))
	if err != nil {
		return 0, err
	}
	if len(raw) > renderMaxRespBytes {
		return 0, fmt.Errorf("render response exceeds %d bytes", renderMaxRespBytes)
	}
	switch resp.StatusCode {
	case http.StatusOK:
		return renderTokenCount(raw)
	case http.StatusNotFound:
		return 0, fmt.Errorf("%w: status %d", ErrRenderRouteMissing, resp.StatusCode)
	case http.StatusBadRequest, http.StatusUnprocessableEntity:
		return 0, fmt.Errorf("%w: status %d", ErrRenderRefused, resp.StatusCode)
	default:
		return 0, fmt.Errorf("render status %d", resp.StatusCode)
	}
}

// renderBody drops fields the prompt length does not depend on. The render
// route can refuse a max_tokens that does not fit beside the prompt.
func renderBody(body []byte) ([]byte, error) {
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(body, &obj); err != nil {
		return nil, fmt.Errorf("render body: %w", err)
	}
	for _, key := range []string{"stream", "stream_options", "max_tokens", "max_completion_tokens", "min_tokens", "logprobs_mode"} {
		delete(obj, key)
	}
	out, err := json.Marshal(obj)
	if err != nil {
		return nil, err
	}
	return out, nil
}

func renderTokenCount(raw []byte) (int, error) {
	var resp struct {
		TokenIDs []json.RawMessage `json:"token_ids"`
	}
	if err := json.Unmarshal(raw, &resp); err != nil {
		return 0, fmt.Errorf("render response: %w", err)
	}
	if resp.TokenIDs == nil {
		return 0, fmt.Errorf("render response has no token_ids")
	}
	return len(resp.TokenIDs), nil
}
