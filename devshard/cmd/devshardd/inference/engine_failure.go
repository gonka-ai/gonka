package inference

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"

	devshardpkg "devshard"
	"devshard/observability"
)

// errEngineFailed marks a request that the engine of an ML node answered with an error of its own and no other node served.
var errEngineFailed = errors.New("the engine of an ML node failed on the request")

// engineFailureAnswer is what a host stores and relays instead of the engine's own text, which has no bound and can quote its internals. Hosts compare it byte for byte.
var engineFailureAnswer = []byte(`{"error":{"code":500,"message":"the ML node failed on a request with files","param":null,"type":"InternalServerError"}}`)

// isEngineFailure leaves out the statuses an ML node's proxy sends when it has no engine to ask: they say nothing about the request.
func isEngineFailure(statusCode int) bool {
	switch statusCode {
	case http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout:
		return false
	}
	return statusCode >= http.StatusInternalServerError
}

// askNodes is doWithLockedNode with errEngineFailed in the error when the engine of any node asked failed, whatever the last attempt failed on.
func (e *Engine) askNodes(
	ctx context.Context,
	path observability.Path,
	model string,
	escrowID string,
	ask func(endpoint string) (*http.Response, error),
) (*http.Response, error) {
	hasEngineFailed := false
	resp, err := e.doWithLockedNode(ctx, path, model, escrowID, func(endpoint string) (*http.Response, error) {
		resp, err := ask(endpoint)
		hasEngineFailed = hasEngineFailed || err == nil && isEngineFailure(resp.StatusCode)
		return resp, err
	})
	if err != nil && hasEngineFailed && ctx.Err() == nil {
		return nil, fmt.Errorf("%w: %w", errEngineFailed, err)
	}
	return resp, err
}

// hasFiles reports a picture, a clip or audio in a message.
func hasFiles(prompt []byte) bool {
	var request struct {
		Messages []struct {
			Content json.RawMessage `json:"content"`
		} `json:"messages"`
	}
	if err := json.Unmarshal(prompt, &request); err != nil {
		return false
	}
	for _, message := range request.Messages {
		var parts []map[string]json.RawMessage
		if err := json.Unmarshal(message.Content, &parts); err != nil {
			continue
		}
		for _, part := range parts {
			for key, value := range part {
				isFile := key == contentPartAudioKey || strings.HasSuffix(key, contentPartURLSuffix)
				if isFile && string(value) != "null" {
					return true
				}
			}
		}
	}
	return false
}

// validateEngineFailure votes on a stored engine failure as on a refusal, and lets it stand as well when this host's own engine fails.
func (v *Validator) validateEngineFailure(ctx context.Context, req devshardpkg.ValidateRequest, epochID uint64, prompt []byte) (*devshardpkg.ValidateResult, error) {
	verdict, err := v.validateRefusal(ctx, req, epochID, prompt)
	if errors.Is(err, errEngineFailed) {
		return &devshardpkg.ValidateResult{Valid: true}, nil
	}
	return verdict, err
}
