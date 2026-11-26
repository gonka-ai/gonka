package host

import (
	"context"
	"errors"
	"fmt"
	"sync"

	"devshard/state"
	"devshard/types"
)

// errEmptyCancel means the response has no content tokens. The gateway
// queues MsgEmptyResponse. The host does not sign a vote and does not run ML.
var errEmptyCancel = errors.New("empty response")

// errValidationAck means the body has tokens. The gateway runs MsgValidation.
// The host does not sign a ChallengeVote.
var errValidationAck = errors.New("validation ack")

// errLegalRefusal means a zero-token body is an honest over-limit refusal.
var errLegalRefusal = errors.New("legal refusal")

const ChallengeCauseEmptyResponse = "empty_response"
const ChallengeCauseLegalRefusal = "legal_refusal"

type validationRun struct {
	mu sync.Mutex
	fn func(*types.InferenceRecord) error
}

var validationRunner validationRun

// SetValidationRunner installs the ML validator used when a VALIDATION body
// has content tokens. A nil runner restores the unset runner. An empty body
// never calls it.
func SetValidationRunner(fn func(*types.InferenceRecord) error) func() {
	validationRunner.mu.Lock()
	prev := validationRunner.fn
	validationRunner.fn = fn
	validationRunner.mu.Unlock()
	return func() {
		validationRunner.mu.Lock()
		validationRunner.fn = prev
		validationRunner.mu.Unlock()
	}
}

func currentValidationRunner() func(*types.InferenceRecord) error {
	validationRunner.mu.Lock()
	defer validationRunner.mu.Unlock()
	return validationRunner.fn
}

func validationChecker(rec *types.InferenceRecord, ev *types.VerifyChallengeEvidence, _ func(string) bool, _ int) (types.ChallengeFault, error) {
	if rec == nil {
		return 0, fmt.Errorf("%w: no record", errRejectEvidence)
	}
	var payload, request []byte
	var epoch uint64
	if got := ev.GetValidation(); got != nil {
		payload = got.GetResponse()
		request = got.GetRequest()
		epoch = got.GetEpoch()
	}
	if state.ResponseHasNoTokens(payload) {
		if err := zeroTokenOutcome(rec, request, epoch); err != nil {
			return 0, err
		}
		return 0, errEmptyCancel
	}
	if fn := currentValidationRunner(); fn != nil {
		if err := fn(rec); err != nil {
			return 0, err
		}
	}
	return 0, errValidationAck
}

// zeroTokenOutcome returns nil when the empty body should cancel. A rendered
// prompt that does not fit the limit is a legal refusal. An unknown limit,
// a near-limit unknown model, and a render error stop without a cancel.
func zeroTokenOutcome(rec *types.InferenceRecord, request []byte, epoch uint64) error {
	if len(request) == 0 {
		return nil
	}
	if !state.RequestMatchesPrompt(request, rec.PromptHash) {
		return fmt.Errorf("%w: prompt hash", errRejectEvidence)
	}
	renderer := contextLimitRenderer()
	if renderer == nil {
		return errRender
	}
	n, err := renderer.CountPrompt(context.Background(), request)
	if err != nil || n < 0 {
		return errRender
	}
	limit, known := contextLimitOf(epoch, rec.Model)
	if !known || limit == 0 {
		return errContextLimitAbstain
	}
	rendered := uint64(n)
	spread, _ := types.InputSpreadFor(rec.Model)
	if contextLimitNearLimit(rec.Model, rendered, rec.MaxTokens, limit) {
		return errContextLimitAbstain
	}
	if state.ContextLimitErrorStrike(rendered, spread, rec.MaxTokens, limit) {
		return nil
	}
	if rec.OutputTokens == 0 {
		return errLegalRefusal
	}
	return nil
}

func contextLimitNearLimit(model string, rendered, maxTokens, limit uint64) bool {
	if _, known := types.InputSpreadFor(model); known {
		return false
	}
	if state.ContextLimitErrorStrike(rendered, 0, maxTokens, limit) &&
		!state.ContextLimitErrorStrike(rendered, types.MaxTabulatedInputSpread(), maxTokens, limit) {
		return true
	}
	return false
}
