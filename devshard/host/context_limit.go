package host

import (
	"context"
	"errors"
	"fmt"
	"sync"

	"devshard/state"
	"devshard/types"
)

// errRender means the prompt count did not happen. The host signs nothing.
var errRender = errors.New("render")

// errContextLimitAbstain means the refusal is inside the unknown build-spread
// band. The host signs nothing.
var errContextLimitAbstain = errors.New("context limit abstain")

const ChallengeCauseRenderError = "render_error"

const ChallengeCauseContextLimitAbstain = "context_limit_abstain"

type contextLimitDeps struct {
	mu       sync.Mutex
	renderer PromptRenderer
	args     func(epoch uint64, model string) []string
	cache    types.ModelLenCache
}

var contextLimits contextLimitDeps

// SetContextLimitRenderer installs the MLNode render client. A nil client
// restores the unset client: a grade then signs nothing.
func SetContextLimitRenderer(r PromptRenderer) func() {
	contextLimits.mu.Lock()
	prev := contextLimits.renderer
	contextLimits.renderer = r
	contextLimits.mu.Unlock()
	return func() {
		contextLimits.mu.Lock()
		contextLimits.renderer = prev
		contextLimits.mu.Unlock()
	}
}

// SetContextLimitArgs installs the governance model args for (epoch, model).
func SetContextLimitArgs(fn func(epoch uint64, model string) []string) func() {
	contextLimits.mu.Lock()
	prev := contextLimits.args
	contextLimits.args = fn
	contextLimits.mu.Unlock()
	return func() {
		contextLimits.mu.Lock()
		contextLimits.args = prev
		contextLimits.mu.Unlock()
	}
}

func contextLimitRenderer() PromptRenderer {
	contextLimits.mu.Lock()
	defer contextLimits.mu.Unlock()
	return contextLimits.renderer
}

func contextLimitOf(epoch uint64, model string) (uint64, bool) {
	contextLimits.mu.Lock()
	fn := contextLimits.args
	contextLimits.mu.Unlock()
	var args []string
	if fn != nil {
		args = fn(epoch, model)
	}
	return contextLimits.cache.Limit(epoch, model, args)
}

// ContextLimitFanoutAllowed is false for a private or TEE session. The
// gateway does not send the prompt to voters in that case.
func ContextLimitFanoutAllowed(private bool) bool {
	return !private
}

func contextLimitChecker(rec *types.InferenceRecord, ev *types.VerifyChallengeEvidence, _ func(string) bool, _ int) (types.ChallengeFault, error) {
	branch, ok := state.EvidenceBranch(ev)
	if !ok || rec == nil {
		return 0, fmt.Errorf("%w: context limit evidence missing", errRejectEvidence)
	}
	input, maxTokens, model := state.ContextLimitNumbers(rec)
	var request []byte
	var epoch uint64
	signed := false
	switch branch {
	case types.ContextLimitBranch_CONTEXT_LIMIT_BRANCH_RECOUNT:
		req := ev.GetRequest()
		request = req.GetRequest()
		epoch = req.GetEpoch()
		if req.GetModel() != model {
			return 0, fmt.Errorf("%w: model", errRejectEvidence)
		}
	case types.ContextLimitBranch_CONTEXT_LIMIT_BRANCH_CONTEXT_ERROR:
		got := ev.GetContextError()
		if !state.AttachedContextErrorMatches(ev, model, input, maxTokens) {
			return 0, fmt.Errorf("%w: attached values", errRejectEvidence)
		}
		if !state.SpanIsContextLength(got.GetSpan().GetSpanBytes()) {
			return 0, fmt.Errorf("%w: span is not a context-length error", errRejectEvidence)
		}
		request = got.GetRequest()
		epoch = got.GetEpoch()
		signed = true
	default:
		return 0, fmt.Errorf("%w: branch", errRejectEvidence)
	}
	if len(request) > MaxRequestEvidenceBytes {
		return 0, fmt.Errorf("%w: request", errRejectEvidence)
	}
	if !state.RequestMatchesPrompt(request, rec.PromptHash) {
		return 0, fmt.Errorf("%w: prompt hash", errRejectEvidence)
	}
	limit, known := contextLimitOf(epoch, model)
	want, selected := state.SelectContextLimitBranch(signed, input, maxTokens, limit, known)
	if !selected {
		return 0, errRender
	}
	if want != branch {
		return 0, fmt.Errorf("%w: wrong variant", errRejectEvidence)
	}
	renderer := contextLimitRenderer()
	if renderer == nil {
		return 0, errRender
	}
	n, err := renderer.CountPrompt(context.Background(), request)
	if err != nil || n < 0 {
		return 0, errRender
	}
	fault, err := state.ContextLimitFault(branch, uint64(n), input, maxTokens, limit, model)
	if errors.Is(err, state.ErrContextLimitAbstain) {
		return 0, errContextLimitAbstain
	}
	return fault, err
}
