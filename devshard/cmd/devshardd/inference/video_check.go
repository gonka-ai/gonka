package inference

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"time"

	"connectrpc.com/connect"
	"github.com/productscience/inference/x/inference/types"

	devshardpkg "devshard"
	"devshard/cmd/devshardd/video"
	"devshard/logging"
	"devshard/observability"
	"devshard/transport"
	"devshard/transport/rpcpb"
)

// videoCheckTime counts from the start of Validate and stays below the 32 minutes of a validation lease.
const videoCheckTime = 30 * time.Minute

// VideoChecks is what the validator needs to check videos. Randomness is this host's own value for an inference. Without IsInvalidVoted a video that fails its check is only logged.
type VideoChecks struct {
	Checker        *video.Checker
	Randomness     func(escrowID string, inferenceID uint64) ([]byte, error)
	IsInvalidVoted bool
}

// UseVideoChecks lets the validator check videos. Without it a video's token claim is all it judges.
func (v *Validator) UseVideoChecks(checks VideoChecks) {
	v.videoChecks = checks
}

// validateVideo judges a video by its claim and, on this host's own ML node, by one of its steps.
func (v *Validator) validateVideo(ctx context.Context, req devshardpkg.ValidateRequest, inferenceID string, promptPayload, responsePayload []byte) (*devshardpkg.ValidateResult, error) {
	if err := video.CheckClaim(promptPayload, responsePayload, req.InputTokens, req.OutputTokens); err != nil {
		logging.Warn("a finish claims what its video does not cost",
			types.Validation, "inference_id", inferenceID, "executor", req.ExecutorAddress, "error", truncateCause(err.Error()))
		return &devshardpkg.ValidateResult{Reason: falseVideoClaimReason}, nil
	}
	if v.videoChecks.Checker == nil {
		return nil, fmt.Errorf("%w: this host checks no videos", devshardpkg.ErrValidationNotComparable)
	}
	randomness, err := v.videoChecks.Randomness(req.EscrowID, req.InferenceID)
	if err != nil {
		return nil, fmt.Errorf("find the random value of a video's check: %w", err)
	}
	// Before the check: a chain query of our own that fails must not count against the executor.
	ask, err := v.askExecutor(req)
	if err != nil {
		return nil, fmt.Errorf("reach the executor of a video: %w", err)
	}
	verdict, err := v.videoChecks.Checker.Check(ctx, video.CheckTask{
		Model: req.Model, Prompt: promptPayload, Response: responsePayload,
		Randomness: randomness, Ask: ask,
	}, func(ctx context.Context, run func(string) (*http.Response, error)) (*http.Response, error) {
		return v.engine.doWithLockedNode(ctx, observability.PathValidate, req.Model, req.EscrowID, run)
	})
	switch {
	case errors.Is(err, video.ErrCheckRunning):
		return nil, fmt.Errorf("%w: %w", devshardpkg.ErrValidationDeferred, err)
	case errors.Is(err, video.ErrNotOpened):
		return v.judgeUnopenedVideo(ctx, req, err)
	case errors.Is(err, video.ErrCannotCheck):
		return nil, fmt.Errorf("%w: %w", devshardpkg.ErrValidationNotComparable, err)
	case err != nil:
		return nil, fmt.Errorf("check a video: %w", err)
	case !verdict.IsValid && !v.videoChecks.IsInvalidVoted:
		logging.Warn("a video failed its check, and no vote follows",
			append([]any{types.Validation, "inference_id", inferenceID, "executor", req.ExecutorAddress, "model", req.Model}, verdict.Details...)...)
		return nil, fmt.Errorf("%w: a failed check of a video is only logged", devshardpkg.ErrValidationNotComparable)
	case !verdict.IsValid:
		return &devshardpkg.ValidateResult{Reason: falseVideoReason, Details: verdict.Details}, nil
	default:
		return &devshardpkg.ValidateResult{Valid: true, Details: verdict.Details}, nil
	}
}

// judgeUnopenedVideo votes against an executor that did not hand over its video, by the rule for a missing text payload. An honest executor may answer with another random value, that the video is too old to open, or that it has not seen the finish yet.
func (v *Validator) judgeUnopenedVideo(ctx context.Context, req devshardpkg.ValidateRequest, err error) (*devshardpkg.ValidateResult, error) {
	if code := connect.CodeOf(err); code != connect.CodePermissionDenied && code != connect.CodeOutOfRange && code != connect.CodeFailedPrecondition {
		cause := classifyPayloadFetchError(ctx, err)
		verdict := executorFaultVerdict(ctx, v.phase, req, resolveValidationEpoch(v.phase, req.EpochID), cause, v.voteFalseOnFetchFailure)
		if verdict != nil {
			verdict.Reason = videoNotOpenedReason
			return verdict, nil
		}
	}
	return nil, fmt.Errorf("%w: %w", devshardpkg.ErrValidationNotComparable, err)
}

// askExecutor reaches the executor at its address on the chain, over the signed connection its payloads come through.
func (v *Validator) askExecutor(req devshardpkg.ValidateRequest) (video.ExecutorStep, error) {
	executor, err := v.bridge.GetHostInfo(req.ExecutorAddress)
	if err != nil {
		return nil, fmt.Errorf("get executor info: %w", err)
	}
	rpc := v.payloadRPC(executor.URL, req.ExecutorAddress, req.EscrowID)
	if rpc == nil {
		return nil, fmt.Errorf("%w: no connection to the executor", devshardpkg.ErrValidationNotComparable)
	}
	return func(ctx context.Context, randomness, answerHash []byte, write func(piece []byte) error) error {
		err := rpc.OpenVideo(ctx, &rpcpb.OpenVideoRequest{InferenceId: req.InferenceID, Randomness: randomness, AnswerHash: answerHash}, write)
		if isExecutorNotReady(err) {
			return fmt.Errorf("%w: %w", video.ErrTryAgain, err)
		}
		return err
	}, nil
}

func isExecutorNotReady(err error) bool {
	if transport.IsRetryableNonInference(err) || errors.Is(err, transport.ErrPeerNotReady) {
		return true
	}
	code := connect.CodeOf(err)
	return code == connect.CodeFailedPrecondition || code == connect.CodeUnauthenticated
}
