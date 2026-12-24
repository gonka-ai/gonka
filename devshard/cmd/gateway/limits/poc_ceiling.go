package limits

import (
	"cmp"
	"slices"
)

const noCeiling int64 = 0

// PoCPhase is the PoC state the ceilings are priced from; its zero value arms none. See capacity.md, "The PoC ceiling".
type PoCPhase struct {
	Source PoCCeilingSource
}

// PoCPhaseOff is the phase that prices no ceiling.
var PoCPhaseOff = PoCPhase{Source: PoCCeilingOff}

// Armed reports whether the phase prices a ceiling.
func (p PoCPhase) Armed() bool {
	return p.Source == PoCCeilingPreserved || p.Source == PoCCeilingFloorOnly
}

// PoCCeilingSource is the source the current PoC phase prices ceilings from, PoCCeilingOff when it arms none.
func (l *ParticipantLimiter) PoCCeilingSource() PoCCeilingSource {
	l.mu.RLock()
	defer l.mu.RUnlock()

	if !l.pocPhase.Armed() {
		return PoCCeilingOff
	}
	return l.pocPhase.Source
}

// AtPoCCeiling reports whether a window of the host equals its PoC ceiling.
func (w HostWindow) AtPoCCeiling() bool {
	return (w.PoCCeilingInputTokens > noCeiling && w.InputWindowTokens >= float64(w.PoCCeilingInputTokens)) ||
		(w.PoCCeilingOutputTokens > noCeiling && w.OutputWindowTokens >= float64(w.PoCCeilingOutputTokens))
}

type refusalKey struct {
	model string
	path  PoCPath
}

// PoCRefusal counts the requests one model's hosts refused at their PoC ceiling on one path.
type PoCRefusal struct {
	Model string
	Path  PoCPath
	Count int64
}

func (b WindowBounds) armed() bool {
	return b.Max > noCeiling
}

func ceilingFor(source PoCCeilingSource, weight, per10000 float64, fullRequest int64) int64 {
	if nonPositiveOrNotFinite(per10000) {
		return noCeiling
	}
	switch source {
	case PoCCeilingPreserved:
		return max(tokensForWeight(weight, per10000), fullRequest)
	case PoCCeilingFloorOnly:
		return fullRequest
	}
	return noCeiling
}

func (b WindowBounds) cappedAt(ceiling int64) WindowBounds {
	if ceiling == noCeiling {
		return b
	}
	b.Max = ceiling
	b.Min = min(b.Min, ceiling)
	b.Initial = min(b.Initial, ceiling)
	return b
}

func (s *hostState) lowerToCeiling() {
	if s.bounds.Input.armed() {
		s.input.lowerTo(s.bounds.Input.Max)
	}
	if s.bounds.Output.armed() {
		s.output.lowerTo(s.bounds.Output.Max)
	}
}

func (s *hostState) passesCeiling(cost TokenCost) bool {
	return (!s.bounds.Input.armed() || fits(s.input.inflight, cost.Input, float64(s.bounds.Input.Max))) &&
		(!s.bounds.Output.armed() || fits(s.output.inflight, cost.Output, float64(s.bounds.Output.Max)))
}

func (s *hostState) ceilingSource(phase PoCPhase) PoCCeilingSource {
	if s.bounds.Input.armed() || s.bounds.Output.armed() {
		return phase.Source
	}
	return PoCCeilingOff
}

func (l *ParticipantLimiter) countCeilingRefusalLocked(model string, overFullWindow bool) {
	path := PoCPathAcquire
	if overFullWindow {
		path = PoCPathOverdraft
	}
	if l.ceilingRefusals == nil {
		l.ceilingRefusals = make(map[refusalKey]int64)
	}
	l.ceilingRefusals[refusalKey{model: model, path: path}]++
}

func (l *ParticipantLimiter) refusalAtFullWindowLocked(state *hostState, model string, cost TokenCost, overFullWindow bool) Admission {
	pastCeiling := !state.passesCeiling(cost)
	if pastCeiling {
		l.countCeilingRefusalLocked(model, overFullWindow)
	}
	switch {
	case !overFullWindow:
		return AdmissionWindowFull
	case pastCeiling:
		return AdmissionPoCCeiling
	}
	return AdmissionOpen
}

func (l *ParticipantLimiter) refusalOfOpenHostLocked(state *hostState, model string, cost TokenCost, overFullWindow bool) Admission {
	if state.idle() || state.passesCeiling(cost) {
		return AdmissionOpen
	}
	l.countCeilingRefusalLocked(model, overFullWindow)
	return AdmissionPoCCeiling
}

// PoCRefusals returns how many requests each model's hosts refused at their PoC ceiling, in model and path order.
func (l *ParticipantLimiter) PoCRefusals() []PoCRefusal {
	l.mu.RLock()
	defer l.mu.RUnlock()

	refusals := make([]PoCRefusal, 0, len(l.ceilingRefusals))
	for tracked, count := range l.ceilingRefusals {
		refusals = append(refusals, PoCRefusal{Model: tracked.model, Path: tracked.path, Count: count})
	}
	slices.SortFunc(refusals, func(first, second PoCRefusal) int {
		return cmp.Or(cmp.Compare(first.Model, second.Model), cmp.Compare(first.Path, second.Path))
	})
	return refusals
}
