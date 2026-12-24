package inference

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"net/http"

	"common/completionapi"
	"common/storage/payloads"
	devshardpkg "devshard"
	"devshard/logging"
	"devshard/observability"
)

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
	processed, err := answerRequest(ctx, req, execute, chainParams.LogprobsMode(), logprobsOptimizationEnabled, vocabularySize)
	if err != nil {
		return nil, err
	}
	observability.ObserveTokens(observability.PathExecute, "", observability.TokenKindPrompt, processed.inputTokens)
	observability.ObserveTokens(observability.PathExecute, "", observability.TokenKindCompletion, processed.outputTokens)

	return storeAnswer(ctx, req, store, payloadEpoch, processed)
}

// storeAnswer keeps the answer for the validators and builds the result the finish commits to.
func storeAnswer(
	ctx context.Context,
	req devshardpkg.ExecuteRequest,
	store PayloadStore,
	payloadEpoch uint64,
	processed *processedExecutionResponse,
) (*devshardpkg.ExecuteResult, error) {
	err := store.Store(ctx, req.EscrowID, req.InferenceID, payloadEpoch, req.Prompt, processed.responseBody)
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

func answerRequest(
	ctx context.Context,
	req devshardpkg.ExecuteRequest,
	execute mlRequestExecutor,
	logprobsMode string,
	logprobsOptimizationEnabled bool,
	vocabularySize func() int,
) (*processedExecutionResponse, error) {
	modified, err := prepareNodeRequest(req.Prompt, req.Model, req.InferenceID, logprobsMode, vocabularySize)
	if errors.Is(err, errRequestRefused) {
		return refuseRequest(req, err)
	}
	if err != nil {
		return nil, observability.Classify(observability.ReasonModifyRequestErr, observability.WhereRuntimeExecute, err)
	}

	resp, err := execute(ctx, req.Model, modified.NewBody)
	if errors.Is(err, errEngineFailed) && hasFiles(req.Prompt) {
		logging.Warn("the ML node failed on a request with files, finishing the inference at zero cost",
			"escrow_id", req.EscrowID, "inference_id", req.InferenceID, "error", err)
		return answerWithError(req, engineFailureAnswer)
	}
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()

	inferenceID := fmt.Sprintf("devshard-%s-%d", req.EscrowID, req.InferenceID)
	processor := completionapi.NewExecutorResponseProcessor(inferenceID, modified.AsksForLogprobs)
	processor.SetLogprobsOptimization(req.LogprobsOptimizationOverride, logprobsOptimizationEnabled)

	processed, err := processExecutionHTTPResponse(req, resp, inferenceID, processor)
	if err != nil {
		return nil, observability.Classify(observability.ReasonProcessResponseErr, observability.WhereRuntimeExecute, err)
	}
	return processed, nil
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

	// A stored stream with an error proves a miss, and a refusal is none. A stream of one error line still binds to these hashes at the gateway.
	if refusal, ok := completionapi.StreamedRefusal(bodyBytes); ok {
		return refusedResponse(refusal)
	}

	// The processor slimmed each chunk as it parsed it, so what it hands back is already what is stored.
	hash := sha256.Sum256(bodyBytes)
	servedHash, err := processor.GetServedHash()
	if err != nil {
		return nil, fmt.Errorf("get served hash: %w", err)
	}
	usage, err := finishUsage(bodyBytes, processor.GetUsage)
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

// finishUsage is what the finish claims: nothing for a refused request, whatever the error body reports.
func finishUsage(response []byte, reported func() (*completionapi.Usage, error)) (*completionapi.Usage, error) {
	if completionapi.IsRequestRefusal(response) {
		return &completionapi.Usage{}, nil
	}
	return reported()
}
