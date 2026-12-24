package inference

import (
	"context"
	"errors"
	"fmt"
	"time"

	"common/completionapi"
	devshardpkg "devshard"
	"devshard/observability"
	"devshard/transport"
)

// onDemandRefetchDelay is how long an on-demand validation waits before it asks an unavailable executor once more. It outlasts a restart of the executor's process and takes a small part of the half seal grace, 30 minutes by default, that the host leaves for the validation and the vote.
const onDemandRefetchDelay = 2 * time.Minute

// fetchPayloadsWithOnDemandRetry fetches the payloads, and for an on-demand validation fetches once more when the executor was unavailable: whoever asks also picks the moment, so one missed fetch is no evidence. A sampled validation is not retried.
func (v *Validator) fetchPayloadsWithOnDemandRetry(ctx context.Context, req devshardpkg.ValidateRequest, inferenceID string, epochID uint64) ([]byte, []byte, error) {
	promptPayload, responsePayload, err := v.fetchPayloadsFor(ctx, req, inferenceID, epochID)
	if !req.OnDemand || !errors.Is(err, errExecutorUnavailable) {
		return promptPayload, responsePayload, err
	}
	observability.Log(ctx, observability.LevelWarn, "on-demand validation: executor unavailable; retrying once",
		observability.StageValidationStarted, observability.WhereRuntimeValidate, req.EscrowID, observability.ReasonPayloadFetchErr, err,
		"inference_id", req.InferenceID,
		"executor_address", req.ExecutorAddress,
		"wait", onDemandRefetchDelay.String())
	waitCtx, stop := transport.WithPayloadFetchCancel(ctx)
	waitErr := sleepPayloadFetch(waitCtx, onDemandRefetchDelay)
	stop()
	if waitErr != nil {
		return nil, nil, fmt.Errorf("on-demand validation retry wait: %w", waitErr)
	}
	return v.fetchPayloadsFor(ctx, req, inferenceID, epochID)
}

// isUnpaidError reports an answer that is an error and claims no tokens. It has no recorded tokens to replay, and whoever asks for the validation also picked the prompt that caused it, so only a sampled validation judges it.
func isUnpaidError(req devshardpkg.ValidateRequest, responsePayload []byte) bool {
	return req.InputTokens == 0 && req.OutputTokens == 0 && completionapi.IsErrorAnswer(responsePayload)
}
