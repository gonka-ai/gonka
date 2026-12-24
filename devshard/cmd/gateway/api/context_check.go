package api

import (
	"context"
	"fmt"

	"devshard/cmd/gateway/config"
	"devshard/cmd/gateway/filters"
	"devshard/cmd/gateway/modalities"
	"devshard/cmd/gateway/tokenizer"
)

// See docs/request.md, "Step 6 in detail".
const (
	chatTemplateMinimumTokens = filters.ChatTemplateMinimumTokens
)

// ContextLengthError is a request whose prompt and max_tokens a host's context cannot hold together, which the host would refuse.
type ContextLengthError struct {
	ContextLength uint64
	PromptTokens  uint64
	MaxTokens     uint64
}

func (e *ContextLengthError) Error() string {
	total := e.PromptTokens + e.MaxTokens
	message := fmt.Sprintf("This model's maximum context length is %d tokens. However, the request asks for up to %d output tokens (max_tokens) and its messages take at least %d tokens with the chat template, at least %d in all. Shorten the messages by at least %d tokens",
		e.ContextLength, e.MaxTokens, e.PromptTokens, total, total-e.ContextLength)
	if e.PromptTokens < e.ContextLength {
		message += fmt.Sprintf(", or lower max_tokens to at most %d", e.ContextLength-e.PromptTokens)
	}
	return message + "."
}

// TokenizerPrompt reads body's messages for counter, known false without a counter or without prompt text.
func TokenizerPrompt(counter *tokenizer.Counter, body []byte) (PromptText, bool) {
	if counter == nil {
		return nil, false
	}
	parts, err := filters.PromptText(body)
	if err != nil {
		return nil, false
	}
	return tokenizerPrompt{counter: counter, parts: parts}, true
}

type tokenizerPrompt struct {
	counter *tokenizer.Counter
	parts   []string
}

func (p tokenizerPrompt) MaximumTokens() uint64 { return p.counter.MaximumTokens(p.parts) }

func (p tokenizerPrompt) Count() (TokenizedPrompt, bool) {
	return toTokenizedPrompt(p.counter.EstimateTokens(p.parts))
}

func (p tokenizerPrompt) CountWithPieceCap() (TokenizedPrompt, bool) {
	return toTokenizedPrompt(p.counter.EstimateTokensWithPieceCap(p.parts))
}

func toTokenizedPrompt(estimate tokenizer.Estimate, err error) (TokenizedPrompt, bool) {
	if err != nil {
		return TokenizedPrompt{}, false
	}
	return TokenizedPrompt{Tokens: estimate.Tokens, MinimumTokens: estimate.Minimum(), Sampled: estimate.Sampled}, true
}

type promptCount struct {
	tokens  uint64
	minimum uint64
	source  filters.InputTokensSource
}

type requestPrompt struct {
	estimatedText  uint64
	estimatedMedia uint64
	text           PromptText
	count          promptCount
	counted        bool
}

func (s *Server) checkContext(ctx context.Context, configuration *config.Config, normalized filters.Result) (requestPrompt, error) {
	prompt := requestPrompt{estimatedText: normalized.EstimatedTextTokens(), estimatedMedia: normalized.EstimatedMediaTokens()}
	contextLength := configuration.For(normalized.Model).Limits.ContextLength(s.snapshots.Snapshot().Models[normalized.Model].MaxModelLen)
	if err := checkImages(contextLength, normalized); err != nil {
		return prompt, err
	}
	if s.promptTokens == nil {
		return prompt, nil
	}
	if contextLength == config.NoContextLength && !s.statsTokenizerEnabled {
		return prompt, nil
	}
	text, known := s.promptTokens.Prompt(normalized.Model, normalized.TextBody())
	if !known {
		return prompt, nil
	}
	if s.statsTokenizerEnabled {
		prompt.text = text
	}
	imageTokens := normalized.Media.ImageAreaTokens
	if contextLength == config.NoContextLength || text.MaximumTokens()+imageTokens+chatTemplateMinimumTokens+normalized.MaxTokens <= contextLength {
		return prompt, nil
	}
	count, err := s.countHoldingSlot(ctx, prompt, text.Count)
	if err != nil {
		return prompt, err
	}
	prompt.count, prompt.counted = count, true
	if !prompt.count.source.Tokenized() {
		return prompt, nil
	}
	promptTokens := prompt.count.minimum + imageTokens + chatTemplateMinimumTokens
	if promptTokens+normalized.MaxTokens <= contextLength {
		return prompt, nil
	}
	return prompt, &ContextLengthError{ContextLength: contextLength, PromptTokens: promptTokens, MaxTokens: normalized.MaxTokens}
}

func checkImages(contextLength uint64, normalized filters.Result) error {
	if contextLength == config.NoContextLength || normalized.Media.Images == 0 {
		return nil
	}
	if err := normalized.Media.FitsWindow(contextLength); err != nil {
		return filters.Reject("%v", err)
	}
	if imageTokens := normalized.Media.ImageAreaTokens; imageTokens+normalized.MaxTokens > contextLength {
		return &ContextLengthError{ContextLength: contextLength, PromptTokens: imageTokens, MaxTokens: normalized.MaxTokens}
	}
	return nil
}

func (s *Server) countPrompt(model string, prompt requestPrompt) promptCount {
	return prompt.withMedia(s.countText(model, prompt))
}

func (s *Server) countText(model string, prompt requestPrompt) promptCount {
	if prompt.counted {
		return prompt.count
	}
	if prompt.text == nil {
		return prompt.byteEstimate()
	}
	if !s.promptCounts.tryAcquire() {
		if s.statsTokenizerFallbacks != nil {
			s.statsTokenizerFallbacks.GateFull(model)
		}
		return prompt.byteEstimate()
	}
	defer s.promptCounts.release()
	return prompt.countWith(prompt.text.CountWithPieceCap)
}

func (s *Server) countHoldingSlot(ctx context.Context, prompt requestPrompt, count func() (TokenizedPrompt, bool)) (promptCount, error) {
	if err := s.promptCounts.acquire(ctx); err != nil {
		return promptCount{}, err
	}
	defer s.promptCounts.release()
	return prompt.countWith(count), nil
}

func (prompt requestPrompt) countSoFar() promptCount {
	if prompt.counted {
		return prompt.withMedia(prompt.count)
	}
	return prompt.withMedia(prompt.byteEstimate())
}

func (prompt requestPrompt) withMedia(text promptCount) promptCount {
	if prompt.estimatedMedia == modalities.NoTokens {
		return text
	}
	return promptCount{tokens: text.tokens + prompt.estimatedMedia, source: filters.InputTokensMediaEstimate}
}

func (prompt requestPrompt) countWith(count func() (TokenizedPrompt, bool)) promptCount {
	counted, known := count()
	if !known {
		return prompt.byteEstimate()
	}
	source := filters.InputTokensTokenizerExact
	if counted.Sampled {
		source = filters.InputTokensTokenizerSampled
	}
	return promptCount{tokens: counted.Tokens, minimum: counted.MinimumTokens, source: source}
}

func (prompt requestPrompt) byteEstimate() promptCount {
	return promptCount{tokens: prompt.estimatedText, source: filters.InputTokensBytesEstimate}
}

type promptCountGate chan struct{}

func newPromptCountGate(slots int64) promptCountGate {
	return make(promptCountGate, slots)
}

func (g promptCountGate) tryAcquire() bool {
	select {
	case g <- struct{}{}:
		return true
	default:
		return false
	}
}

func (g promptCountGate) acquire(ctx context.Context) error {
	select {
	case g <- struct{}{}:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (g promptCountGate) release() { <-g }
