package types

// UsageAllowance is how far an honest answer of a model may count past what the gateway and the
// voters can see of it. The numbers come from answers recorded through vLLM's own serving code on the ML node builds
// the network runs (3.0.16, 3.1.0, 4.0.0). The zero value stands for a model without an allowance.
type UsageAllowance struct {
	// ServiceTokens are generated tokens no client sees: the stop token that closes the turn and the
	// markup the template puts around it.
	ServiceTokens uint64
	// ToolCallHeader is the markup a tool parser strips from each call before the client gets its
	// name and arguments.
	ToolCallHeader uint64
	// ArgumentHeader is the markup a tool parser strips from each top-level argument of a call, past
	// what the argument's own bytes cover. DeepSeek-V4 writes each argument as a DSML parameter
	// block of about 16 tokens; a short non-string argument (`"a":0,`) is 6 bytes, and the bound's
	// factor of 2 leaves 4 tokens of it uncovered.
	ArgumentHeader uint64
	// PromptTemplate bounds the prompt tokens the chat template adds to a request of a few bytes:
	// role markers, a default system prompt, a reasoning preamble.
	PromptTemplate uint64
	// InputSpread is how many prompt tokens honest builds may differ by on one request. DeepSeek-V4
	// on 3.1.0 and 4.0.0 adds a reasoning-effort preamble of 79 tokens that 3.0.16 does not,
	// so a voter's render of another build can be that far from an honest claim. MiniMax-M2.7
	// counts a tool loop 30 tokens longer on a reconstruction of 3.0.14 than on the later builds,
	// and every further call adds two to four.
	InputSpread uint64
	// ThinkingKwarg is the chat template option that turns the model's reasoning on, for a model
	// whose builds differ in the mode they default to. DeepSeek-V4 reasons by default on 3.1.0 and
	// 4.0.0 and answers in chat mode on 3.0.16, whose template then drops the reasoning of a turn.
	ThinkingKwarg string
}

// Known reports an allowance a model can be counted with: every turn ends in a stop token, so a
// real one has service tokens.
func (a UsageAllowance) Known() bool { return a.ServiceTokens != 0 }

var usageAllowances = map[string]UsageAllowance{
	"deepseek-ai/DeepSeek-V4-Flash-0731": {ServiceTokens: 8, ToolCallHeader: 14, ArgumentHeader: 3, PromptTemplate: 128, InputSpread: 96, ThinkingKwarg: "thinking"},
	"MiniMaxAI/MiniMax-M2.7":             {ServiceTokens: 8, ToolCallHeader: 9, PromptTemplate: 64, InputSpread: 38},
	"zai-org/GLM-5.3-Flash":              {ServiceTokens: 8, PromptTemplate: 32, InputSpread: 8},
}

// UsageAllowanceFor is the allowance of a model; a model the table does not know has none, and
// the checks that need it are not applied to it.
func UsageAllowanceFor(model string) (UsageAllowance, bool) {
	allowance, ok := usageAllowances[model]
	return allowance, ok
}
