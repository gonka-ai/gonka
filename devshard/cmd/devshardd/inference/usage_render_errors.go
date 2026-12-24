package inference

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"

	"common/nodemanager"
	devshardpkg "devshard"
	"devshard/logging"
	"devshard/types"
)

var (
	errUsageRenderNotStarted  = errors.New("render deadline reached before acquisition")
	errUsageNoCapacity        = errors.New("no render capacity for model")
	errUsageRenderDisabled    = errors.New("scale-out render endpoint disabled")
	errUsageNoRender          = errors.New("no render route for model")
	errUsageRenderBusy        = errors.New("no ML node is free to render")
	errUsageRenderUnavailable = errors.New("node manager unavailable for render")
	errUsageRenderAmbiguous   = errors.New("ambiguous render refusal")
)

func classifyUsageRenderAcquire(err error) error {
	switch {
	case nodemanager.IsNoNodesAvailable(err):
		return fmt.Errorf("%w: %w", errUsageRenderBusy, err)
	case nodemanager.IsUnavailable(err):
		return fmt.Errorf("%w: %w", errUsageRenderUnavailable, err)
	default:
		return err
	}
}

func classifyUsageRenderResponse(status int, body []byte) error {
	switch status {
	case http.StatusOK:
		return nil
	case http.StatusForbidden, http.StatusNotFound:
		var reply struct {
			Detail string `json:"detail"`
			Error  *struct {
				Type    string `json:"type"`
				Message string `json:"message"`
				Param   string `json:"param"`
			} `json:"error"`
		}
		if json.Unmarshal(body, &reply) == nil {
			switch {
			case status == http.StatusNotFound && reply.Detail == usageMissingRoute && reply.Error == nil:
				return fmt.Errorf("%w: HTTP %d", errUsageNoRender, status)
			case status == http.StatusForbidden && reply.Error != nil &&
				reply.Error.Type == usagePermissionDenied && reply.Error.Message == usageRenderDisabledMessage:
				return fmt.Errorf("%w: HTTP %d", errUsageRenderDisabled, status)
			case status == http.StatusNotFound && reply.Error != nil &&
				reply.Error.Type == usageModelNotFound && reply.Error.Param == usageModelField:
				return fmt.Errorf("render rejected the model: HTTP %d", status)
			}
		}
		return fmt.Errorf("%w: HTTP %d", errUsageRenderAmbiguous, status)
	default:
		return fmt.Errorf("render failed: HTTP %d", status)
	}
}

func usageRenderFailure(model string, err error) (devshardpkg.UsageChallengeResult, error) {
	result := devshardpkg.UsageChallengeResult{
		Outcome: types.UsageChallengeOutcome_USAGE_CHALLENGE_OUTCOME_INCONCLUSIVE_VERIFIER,
	}
	switch {
	case errors.Is(err, errUsageRenderNotStarted):
		return devshardpkg.UsageChallengeResult{}, err
	case errors.Is(err, errUsageNoCapacity), errors.Is(err, errUsageNoRender), errors.Is(err, errUsageRenderDisabled):
		message := "render unavailable for usage challenge"
		if errors.Is(err, errUsageRenderDisabled) {
			message += ": start supported vLLM versions with --enable-scale-out"
		}
		logging.Warn(message, "model", model, "error", err)
		result.Reason = types.UsageChallengeInconclusiveReason_USAGE_CHALLENGE_INCONCLUSIVE_REASON_NO_RENDER
		return result, nil
	case errors.Is(err, errUsageRenderBusy):
		result.Reason = types.UsageChallengeInconclusiveReason_USAGE_CHALLENGE_INCONCLUSIVE_REASON_RENDER_BUSY
	case errors.Is(err, errUsageRenderUnavailable):
		result.Reason = types.UsageChallengeInconclusiveReason_USAGE_CHALLENGE_INCONCLUSIVE_REASON_RENDER_UNAVAILABLE
	case errors.Is(err, errUsageRenderAmbiguous):
		result.Reason = types.UsageChallengeInconclusiveReason_USAGE_CHALLENGE_INCONCLUSIVE_REASON_RENDER_AMBIGUOUS
	default:
		result.Reason = types.UsageChallengeInconclusiveReason_USAGE_CHALLENGE_INCONCLUSIVE_REASON_RENDER_FAILED
	}
	return result, err
}
