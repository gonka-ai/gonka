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
		// The FastAPI route miss and vLLM's disabled scale-out stub have
		// distinct shapes. The active renderer can also reject a model with 404.
		const disabled = "Scale-out endpoints are disabled. Restart vllm serve with --enable-scale-out to enable them."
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
			case status == http.StatusNotFound && reply.Detail == "Not Found" && reply.Error == nil:
				return fmt.Errorf("%w: HTTP %d", errUsageNoRender, status)
			case status == http.StatusForbidden && reply.Error != nil &&
				reply.Error.Type == "PermissionDeniedError" && reply.Error.Message == disabled:
				return fmt.Errorf("%w: HTTP %d", errUsageNoRender, status)
			case status == http.StatusNotFound && reply.Error != nil &&
				reply.Error.Type == "NotFoundError" && reply.Error.Param == "model":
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
	case errors.Is(err, errUsageNoRender):
		logging.Warn("render unavailable for usage challenge: start supported vLLM versions with --enable-scale-out",
			"model", model, "error", err)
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
