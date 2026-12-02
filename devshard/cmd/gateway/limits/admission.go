package limits

import (
	"math"

	"devshard/cmd/gateway/internal/safemath"
)

type bound struct {
	limit     int64
	isLimited bool
}

func (b bound) exceededBy(held, requested int64) bool {
	return b.isLimited && held+requested > b.limit
}

func (b bound) isZero() bool {
	return b.isLimited && b.limit == 0
}

func tighter(first, second bound) bound {
	switch {
	case first.isLimited && second.isLimited:
		return bound{limit: min(first.limit, second.limit), isLimited: true}
	case first.isLimited:
		return first
	}
	return second
}

type admission struct {
	concurrency    bound
	inputCeiling   bound
	weightedInput  bound
	weightedOutput bound
	noLiveWeight   bool
	requested      TokenCost
}

func newAdmission(maxConcurrent, maxInputTokens int64, cost TokenCost, capacity ModelCapacity) admission {
	admitted := admission{
		concurrency:    concurrencyBound(maxConcurrent, capacity),
		inputCeiling:   ceilingBound(maxInputTokens, capacity),
		weightedInput:  weightedBound(capacity.InputTokensPer10000Weight, capacity, capacity.HostRoom.Input),
		weightedOutput: weightedBound(capacity.OutputTokensPer10000Weight, capacity, capacity.HostRoom.Output),
		requested:      cost,
	}
	admitted.noLiveWeight = capacity.weightLimited() && (admitted.weightedInput.isZero() || admitted.weightedOutput.isZero())
	return admitted
}

func (a admission) blockedReason(inFlight int64, held TokenCost) string {
	if a.concurrency.exceededBy(inFlight, 1) {
		return reasonTooManyConcurrentRequests
	}
	if a.inputCeiling.exceededBy(held.Input, a.requested.Input) {
		return reasonTooManyInputTokens
	}
	if inFlight == 0 {
		return admissionOpen
	}
	if a.weightedInput.exceededBy(held.Input, a.requested.Input) {
		return reasonTooManyInputTokens
	}
	if a.weightedOutput.exceededBy(held.Output, a.requested.Output) {
		return reasonTooManyOutputTokens
	}
	return admissionOpen
}

func (a admission) impossible() string {
	return a.blockedReason(0, TokenCost{})
}

func (a admission) enforced() Enforced {
	return Enforced{
		MaxConcurrentRequests:   a.concurrency.limit,
		MaxInputTokensInFlight:  tighter(a.inputCeiling, a.weightedInput).limit,
		MaxOutputTokensInFlight: a.weightedOutput.limit,
	}
}

func (a admission) queueTooDeep(queued int64, waiting TokenCost, perSlot int64) bool {
	reached := func(held int64, limit bound) bool {
		return limit.isLimited && limit.limit > 0 && held >= safemath.MulSaturating(limit.limit, perSlot)
	}
	return reached(queued, a.concurrency) || reached(waiting.Input, a.weightedInput) || reached(waiting.Output, a.weightedOutput)
}

func concurrencyBound(maxConcurrent int64, capacity ModelCapacity) bound {
	if maxConcurrent <= 0 {
		return bound{}
	}
	if capacity.BaselineWeight > 0 {
		return bound{limit: maxConcurrent, isLimited: true}
	}
	return bound{limit: scaleClamp(maxConcurrent, capacity.ScaleFactor), isLimited: true}
}

func ceilingBound(maxInputTokens int64, capacity ModelCapacity) bound {
	if maxInputTokens <= 0 {
		return bound{}
	}
	return bound{limit: scaleClamp(maxInputTokens, capacity.ScaleFactor), isLimited: true}
}

func weightedBound(per10000 float64, capacity ModelCapacity, hostWindowTokens int64) bound {
	if per10000 > 0 && capacity.BaselineWeight > 0 {
		earned := min(tokensForWeight(capacity.CurrentWeight, per10000), tokensForWeight(capacity.BaselineWeight, per10000))
		return bound{limit: max(earned, hostWindowTokens), isLimited: true}
	}
	return bound{limit: hostWindowTokens, isLimited: hostWindowTokens > 0}
}

func scaleClamp(base int64, scale float64) int64 {
	if base <= 0 {
		return 0
	}
	return min(int64(math.Round(float64(base)*clampUnit(scale))), base)
}

func clampUnit(scale float64) float64 {
	switch {
	case math.IsNaN(scale): // fail closed: a corrupted scale must not grant unlimited capacity
		return 0
	case scale < 0:
		return 0
	case scale > 1:
		return 1
	default:
		return scale
	}
}
