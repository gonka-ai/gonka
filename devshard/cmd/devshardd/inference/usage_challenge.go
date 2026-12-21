package inference

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strconv"
	"syscall"

	"common/completionapi"
	commonvalidation "common/validation"
	devshardpkg "devshard"
	"devshard/logging"
	"devshard/types"
)

// CheckUsageChallenge verifies the committed payload using the escrow epoch, including epoch zero. See devshard/docs/inference-lifecycle.md.
func (v *Validator) CheckUsageChallenge(ctx context.Context, req devshardpkg.ValidateRequest) (result devshardpkg.UsageChallengeResult, err error) {
	if err := ctx.Err(); err != nil {
		return devshardpkg.UsageChallengeResult{}, err
	}
	var positions, renderInput, renderOutput uint64
	defer func() {
		if result.Outcome == 0 {
			return
		}
		ratio := func(claim, counted uint64) float64 {
			if counted == 0 {
				return 0
			}
			return float64(claim) / float64(counted)
		}
		logging.InfoCtx(ctx, "checked inference usage", "subsystem", "inference",
			"escrow_id", req.EscrowID, "inference_id", req.InferenceID, "model", req.Model,
			"claimed_input", req.InputTokens, "claimed_output", req.OutputTokens, "positions", positions,
			"rendered_input", renderInput, "rendered_output", renderOutput,
			"ratio_input", ratio(req.InputTokens, renderInput), "ratio_output", ratio(req.OutputTokens, renderOutput),
			"outcome", result.Outcome.String(), "fault", result.Fault.String(),
			"inconclusive_reason", result.Reason.String(), "deviation", result.Deviation)
	}()
	inferenceID := strconv.FormatUint(req.InferenceID, 10)
	epochID := req.EpochID
	payloads := req.Verified
	if payloads == nil {
		payloads = new(devshardpkg.VerifiedPayloads)
	}
	if payloads.Response == nil {
		prompt, response, err := v.fetchPayloadsFor(ctx, req, inferenceID, epochID)
		if err != nil {
			return v.usageChallengeFetchFailure(ctx, epochID, err)
		}
		*payloads = devshardpkg.VerifiedPayloads{Prompt: prompt, Response: response}
	}
	prompt, response := payloads.Prompt, payloads.Response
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
	answer, err := summarizeUsageAnswer(body)
	if ctx.Err() == context.Canceled {
		return devshardpkg.UsageChallengeResult{}, context.Canceled
	}
	positions = answer.positions
	if err != nil {
		return v.usageChallengePayloadFault(types.UsageChallengeFault_USAGE_CHALLENGE_FAULT_MALFORMED_PAYLOAD), nil
	}
	if positions == 0 {
		return usageChallengeViolation(types.UsageChallengeFault_USAGE_CHALLENGE_FAULT_EMPTY_STREAM), nil
	}
	if commonvalidation.TokenCountInflated(req.OutputTokens, positions) {
		return inflatedUsageChallenge(req.OutputTokens, positions), nil
	}
	// A negative limit comes back as a huge uint64; like zero, it sets no bound here.
	if limit, err := completionapi.EffectiveMaxTokens(prompt); err == nil && int64(limit) > 0 && req.OutputTokens > limit {
		return inflatedUsageChallenge(req.OutputTokens, limit), nil
	}
	if answer.hasIncompleteEarlierCall() {
		return inflatedUsageChallenge(req.OutputTokens, 0), nil
	}
	// The deadline keeps a verdict the body already proves and stops only the calls below.
	if err := ctx.Err(); err != nil {
		return devshardpkg.UsageChallengeResult{}, err
	}
	allowance, err := v.allowances.resolve(ctx, epochID, req.Model)
	if err != nil {
		return devshardpkg.UsageChallengeResult{
			Outcome: types.UsageChallengeOutcome_USAGE_CHALLENGE_OUTCOME_INCONCLUSIVE_VERIFIER,
			Reason:  types.UsageChallengeInconclusiveReason_USAGE_CHALLENGE_INCONCLUSIVE_REASON_ALLOWANCE_UNAVAILABLE,
		}, err
	}
	plan, err := prepareUsageRender(prompt, answer, allowance)
	if err != nil {
		return usageRenderFailure(req.Model, err)
	}
	if plan.fullTurn != nil {
		_, renderOutput, err = v.engine.renderUsage(ctx, req.Model, req.EscrowID, nil, plan.emptyTurn, plan.fullTurn)
		if err != nil {
			return usageRenderFailure(req.Model, err)
		}
		if req.OutputTokens-min(req.OutputTokens, answer.countExcludedPositions()) > plan.calculateOutputLimit(renderOutput) {
			if len(answer.calls) == 0 {
				return inflatedUsageChallenge(req.OutputTokens, renderOutput), nil
			}
			// A tool parser can drop an unfinished argument and still return a complete JSON object.
			plan.cutToolArgument = true
		}
	}
	if plan.prompt != nil {
		renderInput, _, err = v.engine.renderUsage(ctx, req.Model, req.EscrowID, plan.prompt, nil, nil)
		if err != nil {
			return usageRenderFailure(req.Model, err)
		}
		if req.InputTokens > plan.calculateInputLimit(renderInput) {
			return inflatedUsageChallenge(req.InputTokens, renderInput), nil
		}
	}
	if plan.cutToolArgument {
		return devshardpkg.UsageChallengeResult{
			Outcome: types.UsageChallengeOutcome_USAGE_CHALLENGE_OUTCOME_INCONCLUSIVE_RECORD,
			Reason:  types.UsageChallengeInconclusiveReason_USAGE_CHALLENGE_INCONCLUSIVE_REASON_TRUNCATED_TOOL_ARGUMENT,
		}, nil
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
	verifierFailure := devshardpkg.UsageChallengeResult{
		Outcome: types.UsageChallengeOutcome_USAGE_CHALLENGE_OUTCOME_INCONCLUSIVE_VERIFIER,
		Reason:  types.UsageChallengeInconclusiveReason_USAGE_CHALLENGE_INCONCLUSIVE_REASON_VERIFIER_FETCH,
	}
	if isLocalChallengeFetchFailure(err) {
		return verifierFailure, fmt.Errorf("fetch challenge payloads: %w", err)
	}
	reason, expired := classifyExecutorPayloadFailure(v.phase, epochID, err)
	if expired {
		return devshardpkg.UsageChallengeResult{
			Outcome: types.UsageChallengeOutcome_USAGE_CHALLENGE_OUTCOME_INCONCLUSIVE_RECORD,
			Reason:  types.UsageChallengeInconclusiveReason_USAGE_CHALLENGE_INCONCLUSIVE_REASON_PAYLOAD_EXPIRED,
		}, nil
	}
	if reason == noExecutorPayloadFault {
		return verifierFailure, fmt.Errorf("fetch challenge payloads: %w", err)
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

func inflatedUsageChallenge(claim, counted uint64) devshardpkg.UsageChallengeResult {
	result := usageChallengeViolation(types.UsageChallengeFault_USAGE_CHALLENGE_FAULT_USAGE_INFLATED)
	result.Deviation = int64(min(claim-min(claim, counted), uint64(math.MaxInt64)))
	return result
}

var _ devshardpkg.UsageChallengeEngine = (*Validator)(nil)

// UsageChallengeEngine returns the CPU checker when the wrapped validator supports it.
func (c *LeaseValidator) UsageChallengeEngine() devshardpkg.UsageChallengeEngine {
	engine, _ := c.validator.(devshardpkg.UsageChallengeEngine)
	return engine
}
