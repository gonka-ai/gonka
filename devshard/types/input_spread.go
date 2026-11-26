package types

// Model ids whose prompt counts honest MLNode builds can disagree on.
// The spreads are measured on the builds the network runs (vLLM 3.0.16, 3.1.0, 4.0.0).
const (
	DeepSeekV4FlashModelID = "deepseek-ai/DeepSeek-V4-Flash-0731"
	MiniMaxM27ModelID      = "MiniMaxAI/MiniMax-M2.7"
	GLM53FlashModelID      = "zai-org/GLM-5.3-Flash"
)

// InputSpreadFor is how many prompt tokens honest builds of model may differ by
// on one request. DeepSeek-V4 on 3.1.0 and 4.0.0 adds a reasoning preamble that
// 3.0.16 does not. A model outside the table has no measured spread.
func InputSpreadFor(model string) (uint64, bool) {
	switch model {
	case DeepSeekV4FlashModelID:
		return 96, true
	case MiniMaxM27ModelID, GLM53FlashModelID:
		return 8, true
	default:
		return 0, false
	}
}

// MaxTabulatedInputSpread is the largest spread in the table. A model with no
// measured spread abstains on a refusal inside this band of the limit.
func MaxTabulatedInputSpread() uint64 {
	return 96
}
