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

// contextLimitGrade is one host's rendered tuple. DecideChallenge signs it
// when the fault is a strike.
type contextLimitGrade struct {
	fault    types.ChallengeFault
	branch   types.ContextLimitBranch
	rendered uint64
	limit    uint64
}

// finishByEvidence and gradeByEvidence pass the withheld Finish into the
// checker and the graded tuple back out. The evidence pointer is the call.
var finishByEvidence sync.Map
var gradeByEvidence sync.Map

func contextLimitChecker(rec *types.InferenceRecord, ev *types.VerifyChallengeEvidence, _ func(string) bool, _ int) (types.ChallengeFault, error) {
	var finish *types.MsgFinishInference
	if ev != nil {
		if v, ok := finishByEvidence.Load(ev); ok {
			finish, _ = v.(*types.MsgFinishInference)
		}
	}
	graded, err := evaluateContextLimit(rec, ev, finish)
	if ev != nil && err == nil {
		gradeByEvidence.Store(ev, graded)
	}
	return graded.fault, err
}

func evaluateContextLimit(rec *types.InferenceRecord, ev *types.VerifyChallengeEvidence, finish *types.MsgFinishInference) (contextLimitGrade, error) {
	branch, ok := state.EvidenceBranch(ev)
	if !ok || rec == nil {
		return contextLimitGrade{}, fmt.Errorf("%w: context limit evidence missing", errRejectEvidence)
	}
	input, maxTokens, model := state.ContextLimitNumbers(rec)
	if finish != nil && rec.Status == types.StatusStarted {
		input = finish.InputTokens
	}
	var request []byte
	var epoch uint64
	signed := false
	switch branch {
	case types.ContextLimitBranch_CONTEXT_LIMIT_BRANCH_RECOUNT:
		req := ev.GetRequest()
		request = req.GetRequest()
		epoch = req.GetEpoch()
		if req.GetModel() != model {
			return contextLimitGrade{}, fmt.Errorf("%w: model", errRejectEvidence)
		}
	case types.ContextLimitBranch_CONTEXT_LIMIT_BRANCH_CONTEXT_ERROR:
		got := ev.GetContextError()
		if !state.AttachedContextErrorMatches(ev, model, input, maxTokens) {
			return contextLimitGrade{}, fmt.Errorf("%w: attached values", errRejectEvidence)
		}
		if !state.SpanIsContextLength(got.GetSpan().GetSpanBytes()) {
			return contextLimitGrade{}, fmt.Errorf("%w: span is not a context-length error", errRejectEvidence)
		}
		request = got.GetRequest()
		epoch = got.GetEpoch()
		signed = true
	default:
		return contextLimitGrade{}, fmt.Errorf("%w: branch", errRejectEvidence)
	}
	if len(request) > MaxRequestEvidenceBytes {
		return contextLimitGrade{}, fmt.Errorf("%w: request", errRejectEvidence)
	}
	if !state.RequestMatchesPrompt(request, rec.PromptHash) {
		return contextLimitGrade{}, fmt.Errorf("%w: prompt hash", errRejectEvidence)
	}
	limit, known := contextLimitOf(epoch, model)
	want, selected := state.SelectContextLimitBranch(signed, input, maxTokens, limit, known)
	if !selected {
		return contextLimitGrade{}, errRender
	}
	if want != branch {
		return contextLimitGrade{}, fmt.Errorf("%w: wrong variant", errRejectEvidence)
	}
	renderer := contextLimitRenderer()
	if renderer == nil {
		return contextLimitGrade{}, errRender
	}
	n, err := renderer.CountPrompt(context.Background(), request)
	if err != nil || n < 0 {
		return contextLimitGrade{}, errRender
	}
	fault, err := state.ContextLimitFault(branch, uint64(n), input, maxTokens, limit, model)
	if errors.Is(err, state.ErrContextLimitAbstain) {
		return contextLimitGrade{}, errContextLimitAbstain
	}
	if err != nil {
		return contextLimitGrade{}, err
	}
	return contextLimitGrade{fault: fault, branch: branch, rendered: uint64(n), limit: limit}, nil
}
