package inference

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"

	"common/completionapi"
	"common/storage/payloads"
	devshardpkg "devshard"
	"devshard/observability"
)

// prepareExecutionPrompt keeps generated reasoning and its token metadata in
// the ML response. Only the execution copy changes; stored and signed prompts
// retain the client's original fields.
func prepareExecutionPrompt(prompt []byte) []byte {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(prompt, &fields); err != nil || fields == nil {
		return prompt
	}
	for _, field := range []string{"logit_bias", "bad_words", "allowed_token_ids", "truncate_prompt_tokens"} {
		delete(fields, field)
	}
	fields["include_reasoning"] = json.RawMessage("true")
	prepared, err := json.Marshal(fields)
	if err != nil {
		return prompt
	}
	return prepared
}

type mlRequestExecutor func(ctx context.Context, model string, body []byte) (*http.Response, error)

type processedExecutionResponse struct {
	responseHash []byte
	servedHash   []byte
	inputTokens  uint64
	outputTokens uint64
	responseBody []byte
}

func executeInference(
	ctx context.Context,
	req devshardpkg.ExecuteRequest,
	store PayloadStore,
	payloadEpoch uint64,
	execute mlRequestExecutor,
	chainParams ChainParamsProvider,
	logprobsOptimizationEnabled bool,
	vocabularySize func() int,
) (*devshardpkg.ExecuteResult, error) {
	seed := int32(req.InferenceID)
	inferenceID := fmt.Sprintf("devshard-%s-%d", req.EscrowID, req.InferenceID)

	modified, err := completionapi.ModifyRequestBodyWithLogprobsMode(prepareExecutionPrompt(req.Prompt), seed, chainParams.LogprobsMode())
	if err != nil {
		return nil, observability.Classify(observability.ReasonModifyRequestErr, observability.WhereRuntimeExecute, fmt.Errorf("modify request body: %w", err))
	}
	// The executor does not trust the gateway's check: an out-of-range stop id crashes the node.
	if err := checkStopTokenIDs(modified.NewBody, vocabularySize); err != nil {
		return nil, observability.Classify(observability.ReasonModifyRequestErr, observability.WhereRuntimeExecute, err)
	}

	resp, err := execute(ctx, req.Model, modified.NewBody)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	processor := completionapi.NewExecutorResponseProcessor(inferenceID, modified.AsksForLogprobs)
	processor.SetLogprobsOptimization(req.LogprobsOptimizationOverride, logprobsOptimizationEnabled)

	processed, err := processExecutionHTTPResponse(req, resp, inferenceID, processor)
	if err != nil {
		return nil, observability.Classify(observability.ReasonProcessResponseErr, observability.WhereRuntimeExecute, err)
	}
	observability.ObserveTokens(observability.PathExecute, "", observability.TokenKindPrompt, processed.inputTokens)
	observability.ObserveTokens(observability.PathExecute, "", observability.TokenKindCompletion, processed.outputTokens)

	promptPayload, err := devshardpkg.CanonicalizeCommittedPrompt(req.Prompt)
	if err != nil {
		return nil, observability.Classify(observability.ReasonCanonicalizePromptErr, observability.WhereRuntimeExecute, fmt.Errorf("canonicalize prompt: %w", err))
	}

	err = store.Store(
		ctx,
		req.EscrowID,
		req.InferenceID,
		payloadEpoch,
		promptPayload,
		processed.responseBody,
	)
	if errors.Is(err, payloads.ErrAlreadyStored) {
		// An earlier run of this inference stored first; validators fetch
		// those bytes, so the finish commits their hashes.
		reader, _ := store.(PayloadReader)
		return storedExecutionResult(ctx, req, reader, payloadEpoch)
	}
	if err != nil {
		return nil, observability.Classify(observability.ReasonPayloadStoreErr, observability.WhereRuntimeExecute, fmt.Errorf("store payloads: %w", err))
	}

	return &devshardpkg.ExecuteResult{
		ResponseHash: processed.responseHash,
		ServedHash:   processed.servedHash,
		InputTokens:  processed.inputTokens,
		OutputTokens: processed.outputTokens,
		ResponseBody: processed.responseBody,
	}, nil
}

func processExecutionHTTPResponse(
	req devshardpkg.ExecuteRequest,
	resp *http.Response,
	inferenceID string,
	processor *completionapi.ExecutorResponseProcessor,
) (*processedExecutionResponse, error) {
	isSSE := completionapi.IsEventStream(resp)

	if req.ResponseWriter != nil && isSSE {
		if err := proxyResponse(resp, req.ResponseWriter, true, processor, inferenceID); err != nil {
			return nil, fmt.Errorf("relay response: %w", err)
		}
	} else {
		if err := completionapi.ProcessHTTPResponse(resp, processor); err != nil {
			return nil, fmt.Errorf("process response: %w", err)
		}
	}

	bodyBytes, err := processor.GetResponseBytes()
	if err != nil {
		return nil, fmt.Errorf("get body bytes: %w", err)
	}

	if req.ResponseWriter != nil && !isSSE {
		// The stored copy is no substitute: it carries logprobs the caller may not have asked for.
		relayed := processor.GetForwardedJSONBytes()
		if relayed == nil {
			return nil, fmt.Errorf("relay response: the processor produced no forwarded body")
		}
		fmt.Fprintf(req.ResponseWriter, "data: %s\n\ndata: [DONE]\n\n", relayed)
		if f, ok := req.ResponseWriter.(http.Flusher); ok {
			f.Flush()
		}
	}

	// The processor slimmed each chunk as it parsed it, so what it hands back is already what is stored.
	hash := sha256.Sum256(bodyBytes)
	servedHash, err := processor.GetServedHash()
	if err != nil {
		return nil, fmt.Errorf("get served hash: %w", err)
	}
	usage, err := processor.GetUsage()
	if err != nil {
		return nil, fmt.Errorf("get usage: %w", err)
	}

	return &processedExecutionResponse{
		responseHash: hash[:],
		servedHash:   servedHash[:],
		inputTokens:  usage.PromptTokens,
		outputTokens: usage.CompletionTokens,
		responseBody: bodyBytes,
	}, nil
}

// checkStopTokenIDs resolves vocabularySize only for a request with stop ids: the lookup can block on the chain.
func checkStopTokenIDs(body []byte, vocabularySize func() int) error {
	var requestMap map[string]interface{}
	if err := json.Unmarshal(body, &requestMap); err != nil {
		return fmt.Errorf("modify request body: %w", err)
	}
	if !completionapi.HasStopTokenIDs(requestMap) {
		return nil
	}
	return completionapi.ValidateStopTokenIDs(requestMap, vocabularySize())
}
