package inference

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"net/http"

	devshardpkg "devshard"
	"devshard/cmd/devshardd/video"
	"devshard/logging"
	"devshard/observability"
)

// UseVideos lets the engine generate videos. Without it a video request is refused like any body the chat API rejects.
func (e *Engine) UseVideos(runner *video.Runner) {
	e.videos = runner
}

// executeVideo answers a video request. The response is stored, relayed and hashed as a chat completion is; the file itself stays with the host until the owner fetches it.
func (e *Engine) executeVideo(ctx context.Context, req devshardpkg.ExecuteRequest) (*devshardpkg.ExecuteResult, error) {
	answer, err := e.videos.Generate(ctx, video.Task{
		EscrowID:           req.EscrowID,
		Nonce:              req.InferenceID,
		Model:              req.Model,
		Body:               req.Prompt,
		IsStartedElsewhere: req.Recovery == devshardpkg.RecoveryStoredOnly,
	}, func(ctx context.Context, run func(string) (*http.Response, error)) (*http.Response, error) {
		return e.doWithLockedNode(ctx, observability.PathExecute, req.Model, req.EscrowID, run)
	})
	if errors.Is(err, video.ErrNotStarted) {
		return nil, fmt.Errorf("%w: %w", devshardpkg.ErrNoStoredResponse, err)
	}
	if err != nil {
		return nil, observability.Classify(observability.ReasonExecuteErr, observability.WhereRuntimeExecute, err)
	}

	if req.ResponseWriter != nil {
		if err := writeStoredResponse(req.ResponseWriter, answer.Response); err != nil {
			logging.Debug("the caller left before its video was ready", "escrow_id", req.EscrowID, "inference_id", req.InferenceID, "error", err)
		}
	}
	responseHash := sha256.Sum256(answer.Response)
	result, err := storeAnswer(ctx, req, e.payloadStore, e.phase.EpochID(), &processedExecutionResponse{
		responseHash: responseHash[:],
		servedHash:   responseHash[:],
		outputTokens: answer.Tokens,
		responseBody: answer.Response,
	})
	if err != nil {
		return nil, err
	}
	if answer.Tokens > 0 {
		observability.ObserveTokens(observability.PathExecute, "", observability.TokenKindCompletion, answer.Tokens)
		e.earnValidationCredit(ctx, req.Model)
	}
	return result, nil
}
