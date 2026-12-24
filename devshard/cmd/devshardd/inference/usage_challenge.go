package inference

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"syscall"

	"common/completionapi"
	commonvalidation "common/validation"
	devshardpkg "devshard"
	"devshard/types"
)

// CheckUsageChallenge verifies the committed payload using the escrow epoch, including epoch zero. See devshard/docs/inference-lifecycle.md.
func (v *Validator) CheckUsageChallenge(ctx context.Context, req devshardpkg.ValidateRequest) (devshardpkg.UsageChallengeResult, error) {
	if err := ctx.Err(); err != nil {
		return devshardpkg.UsageChallengeResult{}, err
	}
	inferenceID := strconv.FormatUint(req.InferenceID, 10)
	epochID := req.EpochID
	_, response, err := v.fetchPayloadsFor(ctx, req, inferenceID, epochID)
	if err != nil {
		return v.usageChallengeFetchFailure(ctx, epochID, err)
	}
	if ctx.Err() == context.Canceled {
		return devshardpkg.UsageChallengeResult{}, context.Canceled
	}

	if req.InputTokens == 0 && req.OutputTokens == 0 {
		if _, terminal := completionapi.IsTerminalErrorResponse(response); terminal {
			if ctx.Err() == context.Canceled {
				return devshardpkg.UsageChallengeResult{}, context.Canceled
			}
			return devshardpkg.UsageChallengeResult{
				Outcome: types.UsageChallengeOutcome_USAGE_CHALLENGE_OUTCOME_INCONCLUSIVE_RECORD,
				Reason:  types.UsageChallengeInconclusiveReason_USAGE_CHALLENGE_INCONCLUSIVE_REASON_TERMINAL_ERROR,
			}, nil
		}
	}
	body, err := commonvalidation.UnmarshalResponsePayload(response)
	if ctx.Err() == context.Canceled {
		return devshardpkg.UsageChallengeResult{}, context.Canceled
	}
	if err != nil {
		return v.usageChallengePayloadFault(types.UsageChallengeFault_USAGE_CHALLENGE_FAULT_MALFORMED_PAYLOAD), nil
	}
	if !hasChoiceZeroPositions(body) {
		return usageChallengeViolation(types.UsageChallengeFault_USAGE_CHALLENGE_FAULT_EMPTY_STREAM), nil
	}
	return devshardpkg.UsageChallengeResult{Outcome: types.UsageChallengeOutcome_USAGE_CHALLENGE_OUTCOME_VALID}, nil
}

func (v *Validator) usageChallengeFetchFailure(ctx context.Context, epochID uint64, err error) (devshardpkg.UsageChallengeResult, error) {
	ctxErr := ctx.Err()
	if ctxErr == context.Canceled {
		return devshardpkg.UsageChallengeResult{}, ctxErr
	}
	var verificationError payloadVerificationError
	verificationFailed := errors.As(err, &verificationError)
	hashMismatch := errors.Is(err, commonvalidation.ErrHashMismatch)
	if ctxErr == context.DeadlineExceeded && !verificationFailed && !hashMismatch &&
		!errors.Is(err, commonvalidation.ErrPayloadGone) && !errors.Is(err, commonvalidation.ErrPayloadTooLarge) {
		var interrupted payloadFetchInterruptedError
		if !isLocalChallengeFetchFailure(err) {
			if errors.Is(err, errExecutorPayloadFault) {
				return v.usageChallengePayloadFault(types.UsageChallengeFault_USAGE_CHALLENGE_FAULT_PAYLOAD_UNAVAILABLE), nil
			}
			if errors.As(err, &interrupted) && !isLocalChallengeFetchFailure(interrupted.priorRefusal) {
				if interrupted.priorRefusal != nil {
					return v.usageChallengePayloadFault(types.UsageChallengeFault_USAGE_CHALLENGE_FAULT_PAYLOAD_UNAVAILABLE), nil
				}
				return devshardpkg.UsageChallengeResult{}, &devshardpkg.UsageChallengeRetryError{Cause: ctxErr}
			}
		}
		return devshardpkg.UsageChallengeResult{}, ctxErr
	}
	if isLocalChallengeFetchFailure(err) {
		return devshardpkg.UsageChallengeResult{}, fmt.Errorf("fetch challenge payloads: %w", err)
	}
	reason, expired := classifyExecutorPayloadFailure(v.phase, epochID, err)
	if expired {
		return devshardpkg.UsageChallengeResult{
			Outcome: types.UsageChallengeOutcome_USAGE_CHALLENGE_OUTCOME_INCONCLUSIVE_RECORD,
			Reason:  types.UsageChallengeInconclusiveReason_USAGE_CHALLENGE_INCONCLUSIVE_REASON_PAYLOAD_EXPIRED,
		}, nil
	}
	if reason == noExecutorPayloadFault {
		return devshardpkg.UsageChallengeResult{}, fmt.Errorf("fetch challenge payloads: %w", err)
	}
	switch {
	case verificationFailed:
		return v.usageChallengePayloadFault(verificationError.fault), nil
	case hashMismatch:
		return v.usageChallengePayloadFault(types.UsageChallengeFault_USAGE_CHALLENGE_FAULT_HASH_MISMATCH), nil
	case errors.Is(err, commonvalidation.ErrPayloadGone), errors.Is(err, commonvalidation.ErrPayloadTooLarge):
		return v.usageChallengePayloadFault(types.UsageChallengeFault_USAGE_CHALLENGE_FAULT_PAYLOAD_UNAVAILABLE), nil
	default:
		return devshardpkg.UsageChallengeResult{}, &devshardpkg.UsageChallengeRetryError{
			Cause:        err,
			CutoffResult: v.usageChallengePayloadFault(types.UsageChallengeFault_USAGE_CHALLENGE_FAULT_PAYLOAD_UNAVAILABLE),
		}
	}
}

func isLocalChallengeFetchFailure(err error) bool {
	return errors.Is(err, context.Canceled) || errors.Is(err, syscall.ENETDOWN) || errors.Is(err, syscall.ENETUNREACH) ||
		errors.Is(err, syscall.EMFILE) || errors.Is(err, syscall.ENFILE)
}

func (v *Validator) usageChallengePayloadFault(fault types.UsageChallengeFault) devshardpkg.UsageChallengeResult {
	if !v.voteFalseOnFetchFailure {
		return devshardpkg.UsageChallengeResult{
			Outcome: types.UsageChallengeOutcome_USAGE_CHALLENGE_OUTCOME_INCONCLUSIVE_VERIFIER,
			Reason:  types.UsageChallengeInconclusiveReason_USAGE_CHALLENGE_INCONCLUSIVE_REASON_FETCH_BLAME_DISABLED,
		}
	}
	return usageChallengeViolation(fault)
}

func usageChallengeViolation(fault types.UsageChallengeFault) devshardpkg.UsageChallengeResult {
	return devshardpkg.UsageChallengeResult{
		Outcome: types.UsageChallengeOutcome_USAGE_CHALLENGE_OUTCOME_VIOLATION,
		Fault:   fault,
	}
}

func hasChoiceZeroPositions(response completionapi.CompletionResponse) bool {
	switch body := response.(type) {
	case *completionapi.JsonCompletionResponse:
		return choiceZeroHasPositions(body.Resp.Choices)
	case *completionapi.StreamedCompletionResponse:
		for _, chunk := range body.Resp.Data {
			if choiceZeroHasPositions(chunk.Choices) {
				return true
			}
		}
	}
	return false
}

func choiceZeroHasPositions(choices []completionapi.Choice) bool {
	for _, choice := range choices {
		if choice.Index == 0 && len(choice.Logprobs.Content) != 0 {
			return true
		}
	}
	return false
}

var _ devshardpkg.UsageChallengeEngine = (*Validator)(nil)

// UsageChallengeEngine returns the CPU checker when the wrapped validator supports it.
func (c *LeaseValidator) UsageChallengeEngine() devshardpkg.UsageChallengeEngine {
	engine, _ := c.validator.(devshardpkg.UsageChallengeEngine)
	return engine
}
