package filters

import "time"

// Options carries NormalizeRequest's per-call configuration. See README.md, "Output token limits".
type Options struct {
	Admin               bool
	KeepClientStream    func(model string) bool
	DefaultMaxTokens    uint64
	MaxTokensCap        uint64
	RoutedModel         string
	Profiles            *ProfileSet
	ModelTokenLimits    func(model string) (defaultMaxTokens, maxTokensCap uint64)
	StopTokenVocabulary func(model string) int
}

// VocabularySizeUnknown is what Options.StopTokenVocabulary answers for a model whose vocabulary it cannot resolve.
const VocabularySizeUnknown = 0

// Result is the normalized body plus the typed fields callers need without re-parsing it.
type Result struct {
	Body                    []byte
	Model                   string
	ClientStream            bool
	ClientUsage             bool
	MaxTokens               uint64
	MaxCompletionTokens     uint64
	Logprobs                LogprobIntent
	EmptyAnswerCountsTokens bool
	Shape                   Shape
	// NormalizeTime is set by the caller that timed NormalizeRequest, on the clock it journals with.
	NormalizeTime time.Duration
}

// NormalizeRequest returns the Result's Shape counted so far even when it rejects the request.
func NormalizeRequest(body []byte, options Options) (Result, error) {
	document, shape, err := parseDocument(body)
	if err != nil {
		return Result{Shape: shape}, err
	}
	result, err := runPipeline(document, options)
	result.Shape = document.shape
	return result, err
}
