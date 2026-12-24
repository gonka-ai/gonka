package inference

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"common/completionapi"
	"common/logging"
	"common/storage/payloads"
	devshardpkg "devshard"
	"devshard/cmd/devshardd/video"
	"devshard/observability"

	"github.com/productscience/inference/x/inference/types"
)

// recoverStoredExecution rebuilds an execution result from a response an
// earlier execution of this inference already stored. A nil result with a
// nil error means nothing is stored at any candidate epoch.
//
// The result reproduces the lost finish: the hash covers the exact bytes
// validators fetch, and the token counts come from the parser validators use.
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
	// The bytes are stored and the finish is owed whether or not the caller
	// is still reading.
	if req.ResponseWriter != nil {
		if err := writeStoredResponse(req.ResponseWriter, response); err != nil {
			logging.Warn("The caller stopped reading the stored response, finishing the inference without it", types.Inferences,
				"inference_id", req.InferenceID, "error", err)
		}
	}
	return result, nil
}

func executeWithRecovery(
	ctx context.Context,
	req devshardpkg.ExecuteRequest,
	reader PayloadReader,
	phaseEpoch uint64,
	run func(context.Context) (*devshardpkg.ExecuteResult, error),
) (*devshardpkg.ExecuteResult, error) {
	if req.Recovery == devshardpkg.RecoveryNone {
		return run(ctx)
	}
	result, err := recoverStoredExecution(ctx, req, reader, phaseEpoch)
	if err != nil {
		return nil, err
	}
	if result != nil {
		observability.ObserveTokens(observability.PathExecute, "", observability.TokenKindPrompt, result.InputTokens)
		observability.ObserveTokens(observability.PathExecute, "", observability.TokenKindCompletion, result.OutputTokens)
		return result, nil
	}
	if req.Recovery == devshardpkg.RecoveryStoredOnly {
		return nil, devshardpkg.ErrNoStoredResponse
	}
	return run(ctx)
}

// recoverWithoutPrompt rebuilds a result for a caller that has no prompt, and asks no ML node. PromptHash is required, because only the stored prompt ties the stored bytes to the inference.
func (e *Engine) recoverWithoutPrompt(ctx context.Context, req devshardpkg.ExecuteRequest) (*devshardpkg.ExecuteResult, error) {
	if len(req.PromptHash) == 0 {
		return nil, observability.Classify(observability.ReasonPayloadFetchErr, observability.WhereRuntimeExecute,
			errors.New("a recovery without the prompt needs its hash"))
	}
	return executeWithRecovery(ctx, req, e.payloadRead, e.phase.EpochID(), nil)
}

// storedExecutionResult is the result of a run whose Store lost to an earlier
// execution of the same inference. This run has already streamed its own
// response, so nothing is written to the client.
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

// resultFromStoredResponse derives the finish fields from the stored bytes the
// way verifyFetchedPayloadHashes checks them: the response hash over the bytes,
// the served hash over their gateway view, usage from the stored response.
func resultFromStoredResponse(response []byte) (*devshardpkg.ExecuteResult, error) {
	parsed, err := completionapi.NewCompletionResponseFromLinesFromResponsePayload(response)
	if err != nil {
		return nil, observability.Classify(observability.ReasonProcessResponseErr, observability.WhereRuntimeExecute, fmt.Errorf("parse stored response: %w", err))
	}
	reportedUsage := parsed.GetUsage
	if video.IsFailure(response) || bytes.Equal(response, engineFailureAnswer) {
		reportedUsage = func() (*completionapi.Usage, error) { return &completionapi.Usage{}, nil }
	}
	usage, err := finishUsage(response, reportedUsage)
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

// recoveryEpochs lists the epochs a stored payload can sit under. Execution
// stores under the phase epoch at the time, which is usually the escrow epoch
// or the one after it.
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

// writeStoredResponse sends a stored response as SSE. A streamed response is
// stored as its event lines and is replayed line by line; a JSON response is
// one data event.
func writeStoredResponse(w http.ResponseWriter, response []byte) error {
	var streamed completionapi.SerializedStreamedResponse
	if err := json.Unmarshal(response, &streamed); err != nil || streamed.Events == nil {
		if _, err := fmt.Fprintf(w, "%s%s\n\n", completionapi.DataPrefix, response); err != nil {
			return err
		}
		return writeSSEDone(w)
	}
	done := false
	for _, line := range streamed.Events {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		if line == completionapi.DataPrefix+"[DONE]" {
			done = true
		}
		if _, err := fmt.Fprintf(w, "%s\n\n", line); err != nil {
			return err
		}
	}
	if done {
		flushWriter(w)
		return nil
	}
	return writeSSEDone(w)
}

func writeSSEDone(w http.ResponseWriter) error {
	if _, err := fmt.Fprintf(w, "%s[DONE]\n\n", completionapi.DataPrefix); err != nil {
		return err
	}
	flushWriter(w)
	return nil
}

func flushWriter(w http.ResponseWriter) {
	if f, ok := w.(http.Flusher); ok {
		f.Flush()
	}
}
