package filters

import "devshard/cmd/gateway/modalities"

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
	Media                   modalities.Usage

	textBody   []byte
	promptHash []byte
}

// EstimatedInputTokens is the input size read from the body's bytes, with an estimate in place of each media file's base64.
func (result Result) EstimatedInputTokens() uint64 {
	return result.EstimatedTextTokens() + result.EstimatedMediaTokens()
}

// EstimatedTextTokens is the part of EstimatedInputTokens read from the bytes of everything but the media.
func (result Result) EstimatedTextTokens() uint64 {
	return EstimatedPromptTokens(len(result.Body) - result.Media.EncodedBytes)
}

// EstimatedMediaTokens is the part of EstimatedInputTokens that stands for media, modalities.NoTokens without any.
func (result Result) EstimatedMediaTokens() uint64 {
	return result.Media.EstimatedTokens()
}

// NormalizeRequest returns the Result's Shape counted so far even when it rejects the request.
func NormalizeRequest(body []byte, options Options) (Result, error) {
	if cut := cutMedia(body); cut != nil {
		if result, isWhole := cut.normalize(options); isWhole {
			return result, nil
		}
	}
	return normalizeWhole(body, options)
}

func normalizeWhole(body []byte, options Options) (Result, error) {
	document, shape, err := parseDocument(body)
	if err != nil {
		return Result{Shape: shape}, err
	}
	result, err := runPipeline(document, options)
	result.Shape = document.shape
	return result, err
}
