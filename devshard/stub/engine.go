package stub

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/http"

	"common/completionapi"

	"devshard"
)

type InferenceEngine struct {
	ResponseHash          []byte
	ServedHash            []byte
	InputTokens           uint64
	OutputTokens          uint64
	ResponseBody          []byte
	BlockUntilContextDone bool

	EchoRequest bool
}

func echoedRequestBody(prompt []byte) []byte {
	content, err := json.Marshal(string(prompt))
	if err != nil {
		content = []byte(`""`)
	}
	return []byte(`{"choices":[{"message":{"content":` + string(content) + `},"finish_reason":"stop"}],"usage":{"prompt_tokens":80,"completion_tokens":40}}`)
}

func NewInferenceEngine() *InferenceEngine {
	body := []byte(`{"choices":[{"message":{"content":"stub"},"finish_reason":"stop"}],"usage":{"prompt_tokens":80,"completion_tokens":40}}`)
	h := sha256.Sum256(body)
	return &InferenceEngine{
		ResponseHash: h[:],
		ServedHash:   mustHashServedView(body),
		InputTokens:  80,
		OutputTokens: 40,
		ResponseBody: body,
	}
}

func (e *InferenceEngine) Execute(ctx context.Context, req devshard.ExecuteRequest) (*devshard.ExecuteResult, error) {
	if e.BlockUntilContextDone {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	if req.Recovery == devshard.RecoveryStoredOnly {
		return nil, devshard.ErrNoStoredResponse
	}

	body, responseHash, servedHash := e.ResponseBody, e.ResponseHash, e.ServedHash
	if e.EchoRequest {
		body = echoedRequestBody(req.Prompt)
		sum := sha256.Sum256(body)
		responseHash = sum[:]
		servedHash = mustHashServedView(body)
	}

	if req.ResponseWriter != nil {
		if rw, ok := req.ResponseWriter.(http.Flusher); ok {
			fmt.Fprintf(req.ResponseWriter, "data: %s\n\n", body)
			rw.Flush()
			fmt.Fprintf(req.ResponseWriter, "data: [DONE]\n\n")
			rw.Flush()
		}
	}

	return &devshard.ExecuteResult{
		ResponseHash: responseHash,
		ServedHash:   servedHash,
		InputTokens:  e.InputTokens,
		OutputTokens: e.OutputTokens,
		ResponseBody: body,
	}, nil
}

func HashServedView(body []byte) ([]byte, error) {
	served, err := completionapi.StripForGateway(body)
	if err != nil {
		return nil, fmt.Errorf("strip the stub body for the gateway: %w", err)
	}
	sum := sha256.Sum256(served)
	return sum[:], nil
}

func mustHashServedView(body []byte) []byte {
	sum, err := HashServedView(body)
	if err != nil {
		panic(err)
	}
	return sum
}

type ConfigurableEngine struct {
	Default  devshard.ExecuteResult
	Override map[uint64]devshard.ExecuteResult
}

func (e *ConfigurableEngine) Execute(_ context.Context, req devshard.ExecuteRequest) (*devshard.ExecuteResult, error) {
	if r, ok := e.Override[req.InferenceID]; ok {
		cp := r
		return &cp, nil
	}
	cp := e.Default
	return &cp, nil
}

type FailingEngine struct {
	Err error
}

func NewFailingEngine(err error) *FailingEngine {
	return &FailingEngine{Err: err}
}

func (e *FailingEngine) Execute(_ context.Context, _ devshard.ExecuteRequest) (*devshard.ExecuteResult, error) {
	return nil, e.Err
}

type ValidationEngine struct {
	Valid bool
}

func NewValidationEngine() *ValidationEngine {
	return &ValidationEngine{Valid: true}
}

func (e *ValidationEngine) Validate(_ context.Context, _ devshard.ValidateRequest) (*devshard.ValidateResult, error) {
	return &devshard.ValidateResult{Valid: e.Valid}, nil
}
