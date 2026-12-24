package types

// UsageAllowance bounds model-specific token differences. See devshard/docs/upgrade.md.
type UsageAllowance struct {
	// ServiceTokens covers the stop token and hidden turn markup.
	ServiceTokens uint64
	// ToolCallHeader covers markup removed from each call.
	ToolCallHeader uint64
	// ArgumentHeader covers hidden markup per top-level argument.
	ArgumentHeader uint64
	// PromptTemplate bounds the overhead of the chat template.
	PromptTemplate uint64
	// InputSpread bounds the difference in prompt counts across builds.
	InputSpread uint64
	// ThinkingKwarg names the template option that enables reasoning.
	ThinkingKwarg string
}

// Known reports whether the model has an allowance for token counting.
func (a UsageAllowance) Known() bool { return a.ServiceTokens != 0 }

var usageAllowances = map[string]UsageAllowance{
	"deepseek-ai/DeepSeek-V4-Flash-0731": {ServiceTokens: 8, ToolCallHeader: 14, ArgumentHeader: 3, PromptTemplate: 128, InputSpread: 96, ThinkingKwarg: "thinking"},
	"MiniMaxAI/MiniMax-M2.7":             {ServiceTokens: 8, ToolCallHeader: 9, PromptTemplate: 64, InputSpread: 38},
	"zai-org/GLM-5.3-Flash":              {ServiceTokens: 8, PromptTemplate: 32, InputSpread: 8},
}

// UsageAllowanceFor returns the built-in allowance and reports whether the model is listed.
func UsageAllowanceFor(model string) (UsageAllowance, bool) {
	allowance, ok := usageAllowances[model]
	return allowance, ok
}
