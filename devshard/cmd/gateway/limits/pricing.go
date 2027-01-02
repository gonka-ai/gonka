package limits

import (
	"math"
	"time"
)

// WindowBounds is one congestion window's floor, starting size and additive step, in tokens, and its PoC ceiling, where noCeiling means none.
type WindowBounds struct {
	Min     int64
	Initial int64
	Step    int64
	Max     int64
}

// ModelWindows is one model's two congestion windows.
type ModelWindows struct {
	Input  WindowBounds
	Output WindowBounds
}

// WindowPricing turns a model into the two windows a host gets for it. See capacity.md, "The participant limiter: IOCW".
type WindowPricing struct {
	InputTokensPer10000Weight     float64
	OutputTokensPer10000Weight    float64
	PoCInputTokensPer10000Weight  float64
	PoCOutputTokensPer10000Weight float64
	FallbackContextTokens         int64
	FallbackOutputTokens          int64
	ContextTokensByModel          map[string]int64
	OutputTokensByModel           map[string]int64
}

// ParticipantConfig's IdleEviction of zero keeps every pair for the life of the process; ByModel holds each named model's full configuration.
type ParticipantConfig struct {
	Pricing       WindowPricing
	Factors       CongestionFactors
	Slack         float64
	AfterFailures int64
	BaseOpen      time.Duration
	MaxOpen       time.Duration
	IdleEviction  time.Duration
	ByModel       map[string]ParticipantConfig
}

func (c ParticipantConfig) forModel(model string) ParticipantConfig {
	if own, named := c.ByModel[model]; named {
		return own
	}
	return c
}

func namedOr(named map[string]int64, model string, fallback int64) int64 {
	if tokens, present := named[model]; present && tokens > 0 {
		return tokens
	}
	return fallback
}

func (l *ParticipantLimiter) PricedWindows(participant, model string) (inputTokens, outputTokens int64) {
	l.mu.RLock()
	defer l.mu.RUnlock()
	windows := l.windowsForLocked(participant, model)
	return windows.Input.Initial, windows.Output.Initial
}

// windowsForLocked prices one host's model.
func (l *ParticipantLimiter) windowsForLocked(participant, model string) ModelWindows {
	pricing := l.cfg.forModel(model).Pricing
	contextTokens := namedOr(l.reportedContext, model, namedOr(pricing.ContextTokensByModel, model, namedOr(l.observedContext, model, pricing.FallbackContextTokens)))
	outputTokens := namedOr(pricing.OutputTokensByModel, model, pricing.FallbackOutputTokens)
	weight := l.observedWeights[model][participant]
	source := l.pocPhase.Source
	return ModelWindows{
		Input:  flooredWindow(tokensForWeight(weight, pricing.InputTokensPer10000Weight), contextTokens, inputStep(pricing, contextTokens, outputTokens)).cappedAt(ceilingFor(source, weight, pricing.PoCInputTokensPer10000Weight, contextTokens)),
		Output: flooredWindow(tokensForWeight(weight, pricing.OutputTokensPer10000Weight), outputTokens, outputTokens).cappedAt(ceilingFor(source, weight, pricing.PoCOutputTokensPer10000Weight, outputTokens)),
	}
}

func inputStep(pricing WindowPricing, contextTokens, outputTokens int64) int64 {
	if pricing.InputTokensPer10000Weight <= 0 || pricing.OutputTokensPer10000Weight <= 0 {
		return contextTokens
	}
	scaled := math.Round(float64(outputTokens) * pricing.InputTokensPer10000Weight / pricing.OutputTokensPer10000Weight)
	return int64(max(min(scaled, float64(contextTokens)), 1))
}

func flooredWindow(earned, fullRequest, step int64) WindowBounds {
	size := max(earned, fullRequest)
	return WindowBounds{Min: size, Initial: size, Step: step}
}
