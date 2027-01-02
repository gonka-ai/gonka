package inference

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"net/http"

	"common/completionapi"
	"common/logging"
	"common/storage/payloads"
	devshardpkg "devshard"
	"devshard/observability"
	"devshard/transport"

	"github.com/productscience/inference/x/inference/types"
)

// See devshard/docs/devshardd-inference.md#an-earlier-stored-response-wins.
func recoverStoredExecution(
	ctx context.Context,
	req devshardpkg.ExecuteRequest,
	reader PayloadReader,
	phaseEpoch uint64,
) (*devshardpkg.ExecuteResult, error) {
	if reader == nil {
		return nil, nil
	}
	prompt, response, epoch, err := retrieveStoredPayload(ctx, reader, req, recoveryEpochs(req.EpochID, phaseEpoch))
	if err != nil {
		return nil, observability.Classify(observability.ReasonPayloadFetchErr, observability.WhereRuntimeExecute, fmt.Errorf("read stored payload: %w", err))
	}
	if response == nil {
		return nil, nil
	}
	if promptHash := sha256.Sum256(prompt); len(req.PromptHash) > 0 && !bytes.Equal(promptHash[:], req.PromptHash) {
		return nil, observability.Classify(observability.ReasonPayloadFetchErr, observability.WhereRuntimeExecute,
			fmt.Errorf("stored prompt at epoch %d does not match the inference: expected %x got %x", epoch, req.PromptHash, promptHash[:]))
	}
	result, err := resultFromStoredResponse(response)
	if err != nil {
		return nil, err
	}
	if req.ResponseWriter != nil {
		if err := writeStoredResponse(req.ResponseWriter, req, response); err != nil {
			logging.Warn("The caller stopped reading the stored response, finishing the inference without it", types.Inferences,
				"inference_id", req.InferenceID, "error", err)
		}
	}
	return result, nil
}

func storedExecutionResult(
	ctx context.Context,
	req devshardpkg.ExecuteRequest,
	reader PayloadReader,
	payloadEpoch uint64,
) (*devshardpkg.ExecuteResult, error) {
	if reader == nil {
		return nil, observability.Classify(observability.ReasonPayloadStoreErr, observability.WhereRuntimeExecute,
			fmt.Errorf("store payloads: %w, and the store cannot read it back", payloads.ErrAlreadyStored))
	}
	prompt, response, err := reader.Retrieve(ctx, req.EscrowID, req.InferenceID, payloadEpoch)
	if err != nil {
		return nil, observability.Classify(observability.ReasonPayloadFetchErr, observability.WhereRuntimeExecute, fmt.Errorf("read the payload stored first: %w", err))
	}
	if promptHash := sha256.Sum256(prompt); len(req.PromptHash) > 0 && !bytes.Equal(promptHash[:], req.PromptHash) {
		return nil, observability.Classify(observability.ReasonPayloadFetchErr, observability.WhereRuntimeExecute,
			fmt.Errorf("the payload stored first at epoch %d is for another prompt: expected %x got %x", payloadEpoch, req.PromptHash, promptHash[:]))
	}
	return resultFromStoredResponse(response)
}

func resultFromStoredResponse(response []byte) (*devshardpkg.ExecuteResult, error) {
	parsed, err := completionapi.NewCompletionResponseFromLinesFromResponsePayload(response)
	if err != nil {
		return nil, observability.Classify(observability.ReasonProcessResponseErr, observability.WhereRuntimeExecute, fmt.Errorf("parse stored response: %w", err))
	}
	usage, err := parsed.GetUsage()
	if err != nil {
		return nil, observability.Classify(observability.ReasonProcessResponseErr, observability.WhereRuntimeExecute, fmt.Errorf("stored response usage: %w", err))
	}
	served, err := completionapi.StripForGateway(response)
	if err != nil {
		return nil, observability.Classify(observability.ReasonProcessResponseErr, observability.WhereRuntimeExecute, fmt.Errorf("stored response served view: %w", err))
	}
	hash := sha256.Sum256(response)
	servedHash := sha256.Sum256(served)
	return &devshardpkg.ExecuteResult{
		ResponseHash: hash[:],
		ServedHash:   servedHash[:],
		InputTokens:  usage.PromptTokens,
		OutputTokens: usage.CompletionTokens,
		ResponseBody: response,
	}, nil
}

func recoveryEpochs(escrowEpoch, phaseEpoch uint64) []uint64 {
	out := make([]uint64, 0, 4)
	add := func(epoch uint64) {
		for _, seen := range out {
			if seen == epoch {
				return
			}
		}
		out = append(out, epoch)
	}
	add(escrowEpoch)
	add(escrowEpoch + 1)
	if phaseEpoch > 0 {
		add(phaseEpoch)
	}
	if escrowEpoch > 0 {
		add(escrowEpoch - 1)
	}
	return out
}

func retrieveStoredPayload(ctx context.Context, reader PayloadReader, req devshardpkg.ExecuteRequest, epochs []uint64) ([]byte, []byte, uint64, error) {
	for _, epoch := range epochs {
		prompt, response, err := reader.Retrieve(ctx, req.EscrowID, req.InferenceID, epoch)
		if errors.Is(err, payloads.ErrNotFound) {
			continue
		}
		if err != nil {
			return nil, nil, 0, err
		}
		if len(response) > 0 {
			return prompt, response, epoch, nil
		}
	}
	return nil, nil, 0, nil
}

func writeStoredResponse(w http.ResponseWriter, req devshardpkg.ExecuteRequest, response []byte) error {
	return transport.ReplaySSEBodyForRequest(w, response, transport.StripStoredReplayLogprobs(req.Prompt, req.LogprobsOptimizationOverride))
}
