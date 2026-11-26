package state

import (
	"bytes"
	"crypto/sha256"
	"errors"
	"fmt"
	"math/bits"

	"devshard/sseclass"
	"devshard/types"
)

// ErrContextLimitAbstain means the model has no measured prompt spread and the
// refusal sits inside that unknown band of the limit. The host signs nothing.
var ErrContextLimitAbstain = errors.New("context limit abstain")

// ContextLimitRecountStrike is Finish.InputTokens above the rendered length
// plus the model's measured build spread. Equal is honest. Below is
// underbilled and is not a strike. spread is 0 for a model outside the table.
func ContextLimitRecountStrike(input, rendered, spread uint64) bool {
	allowed, carry := bits.Add64(rendered, spread, 0)
	if carry != 0 {
		return false
	}
	return input > allowed
}

// ContextLimitErrorStrike is a signed context-length refusal whose rendered
// prompt, measured build spread, and effective max_tokens still fit the limit.
func ContextLimitErrorStrike(rendered, spread, maxTokens, limit uint64) bool {
	return contextLimitFits(rendered, spread, maxTokens, limit)
}

func contextLimitFits(rendered, spread, maxTokens, limit uint64) bool {
	sum, carry := bits.Add64(rendered, spread, 0)
	if carry != 0 {
		return false
	}
	sum, carry = bits.Add64(sum, maxTokens, 0)
	if carry != 0 {
		return false
	}
	return sum <= limit
}

// promptSpread is the measured build spread, or 0 when the model is not in the table.
func promptSpread(model string) (spread uint64, known bool) {
	return types.InputSpreadFor(model)
}

// contextLimitNearLimitUnknown is a refusal that fits at spread 0 and does not
// fit at the largest tabulated spread, for a model with no measured spread.
func contextLimitNearLimitUnknown(model string, rendered, maxTokens, limit uint64) bool {
	if _, known := promptSpread(model); known {
		return false
	}
	if !contextLimitFits(rendered, 0, maxTokens, limit) {
		return false
	}
	return !contextLimitFits(rendered, types.MaxTabulatedInputSpread(), maxTokens, limit)
}

// ContextLimitSumOverLimit is the Branch A trigger: the claimed input plus
// effective max_tokens exceeds the governance limit.
func ContextLimitSumOverLimit(input, maxTokens, limit uint64) bool {
	sum, carry := bits.Add64(input, maxTokens, 0)
	if carry != 0 {
		return true
	}
	return sum > limit
}

// SelectContextLimitBranch chooses the evidence variant from the chain
// values. An unknown limit abstains. A claimed sum over the limit is the
// recount, including when the stream also carried a context-length error.
// A signed context-length error whose claimed sum fits is the legal-refusal
// check. Anything else is not Case 2.
func SelectContextLimitBranch(signedContextError bool, input, maxTokens, limit uint64, limitKnown bool) (types.ContextLimitBranch, bool) {
	if !limitKnown || limit == 0 {
		return 0, false
	}
	if ContextLimitSumOverLimit(input, maxTokens, limit) {
		return types.ContextLimitBranch_CONTEXT_LIMIT_BRANCH_RECOUNT, true
	}
	if signedContextError {
		return types.ContextLimitBranch_CONTEXT_LIMIT_BRANCH_CONTEXT_ERROR, true
	}
	return 0, false
}

// ContextLimitFault grades one branch. model selects the measured build spread.
// The caller has already checked that the request hashes to the prompt and
// that attached values match the record.
func ContextLimitFault(branch types.ContextLimitBranch, rendered, input, maxTokens, limit uint64, model string) (types.ChallengeFault, error) {
	spread, _ := promptSpread(model)
	switch branch {
	case types.ContextLimitBranch_CONTEXT_LIMIT_BRANCH_RECOUNT:
		if ContextLimitRecountStrike(input, rendered, spread) {
			return types.ChallengeFault_CHALLENGE_FAULT_STRIKE, nil
		}
		return types.ChallengeFault_CHALLENGE_FAULT_NONE, nil
	case types.ContextLimitBranch_CONTEXT_LIMIT_BRANCH_CONTEXT_ERROR:
		if limit == 0 {
			return 0, fmt.Errorf("context limit unknown")
		}
		if contextLimitNearLimitUnknown(model, rendered, maxTokens, limit) {
			return 0, ErrContextLimitAbstain
		}
		if ContextLimitErrorStrike(rendered, spread, maxTokens, limit) {
			return types.ChallengeFault_CHALLENGE_FAULT_STRIKE, nil
		}
		return types.ChallengeFault_CHALLENGE_FAULT_NONE, nil
	default:
		return 0, fmt.Errorf("context limit branch unset")
	}
}

// RequestMatchesPrompt reports that sha256(request) is the inference prompt hash.
func RequestMatchesPrompt(request, promptHash []byte) bool {
	if len(request) == 0 || len(promptHash) != sha256.Size {
		return false
	}
	sum := sha256.Sum256(request)
	return bytes.Equal(sum[:], promptHash)
}

// EvidenceBranch is the variant the attachment claims.
func EvidenceBranch(ev *types.VerifyChallengeEvidence) (types.ContextLimitBranch, bool) {
	if ev == nil {
		return 0, false
	}
	if ev.GetRequest() != nil {
		return types.ContextLimitBranch_CONTEXT_LIMIT_BRANCH_RECOUNT, true
	}
	if ev.GetContextError() != nil {
		return types.ContextLimitBranch_CONTEXT_LIMIT_BRANCH_CONTEXT_ERROR, true
	}
	return 0, false
}

// ContextLimitNumbers reads the chain values a voter grades. max_tokens is
// the record value. input is Finish.InputTokens. model is the record model.
func ContextLimitNumbers(rec *types.InferenceRecord) (input, maxTokens uint64, model string) {
	if rec == nil {
		return 0, 0, ""
	}
	return rec.InputTokens, rec.MaxTokens, rec.Model
}

// AttachedContextErrorMatches reports that the attachment repeats the chain
// values. Voters do not trust an edited input, max_tokens, or model.
func AttachedContextErrorMatches(ev *types.VerifyChallengeEvidence, model string, input, maxTokens uint64) bool {
	got := ev.GetContextError()
	if got == nil {
		return false
	}
	return got.GetModel() == model && got.GetInputTokens() == input && got.GetMaxTokens() == maxTokens
}

// SpanIsContextLength is the shared classifier's reading of a signed span.
func SpanIsContextLength(span []byte) bool {
	return sseclass.SpanContextLength(span)
}
