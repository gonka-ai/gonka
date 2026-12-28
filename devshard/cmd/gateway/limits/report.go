package limits

import (
	"cmp"
	"slices"
	"time"

	"devshard/cmd/gateway/internal/safemath"
)

// ModelRoom is the input and output tokens the windows of one model's hosts can hold between them right now, "What a host's weight buys".
func (l *ParticipantLimiter) ModelRoom(model string) TokenCost {
	if l == nil {
		return TokenCost{}
	}
	l.mu.Lock()
	defer l.mu.Unlock()

	now := l.now()
	var room TokenCost
	for tracked, state := range l.states {
		if tracked.model != model || cutoffState(state, now) == CutoffOpen {
			continue
		}
		room.Input = safemath.AddSaturating(room.Input, int64(state.input.tokens))
		room.Output = safemath.AddSaturating(room.Output, int64(state.output.tokens))
	}
	return room
}

// WindowFor answers one pair without walking every tracked one, for a reader asking about a single host.
func (l *ParticipantLimiter) WindowFor(participant, model string) (HostWindow, bool) {
	l.mu.Lock()
	defer l.mu.Unlock()

	state, tracked := l.states[key{participant: participant, model: model}]
	if !tracked {
		return HostWindow{}, false
	}
	return l.windowOf(key{participant: participant, model: model}, state, l.now()), true
}

// HostWindow is one tracked participant/model pair as a reader sees it.
type HostWindow struct {
	Participant          string
	Model                string
	InputWindowTokens    float64
	OutputWindowTokens   float64
	InputFloorTokens     int64
	OutputFloorTokens    int64
	InputInitialTokens   int64
	OutputInitialTokens  int64
	InputStepTokens      int64
	OutputStepTokens     int64
	InflightRequests     int64
	InflightInputTokens  int64
	InflightOutputTokens int64
	PeakInputTokens      int64
	PeakOutputTokens     int64
	Cutoff               CutoffState
	BackoffCount         int
	Available            bool

	PoCCeilingInputTokens  int64
	PoCCeilingOutputTokens int64
	PoCCeilingSource       PoCCeilingSource
}

func (l *ParticipantLimiter) windowOf(tracked key, state *hostState, now time.Time) HostWindow {
	return HostWindow{
		Participant:          tracked.participant,
		Model:                tracked.model,
		InputWindowTokens:    state.input.tokens,
		OutputWindowTokens:   state.output.tokens,
		InputFloorTokens:     state.bounds.Input.Min,
		OutputFloorTokens:    state.bounds.Output.Min,
		InputInitialTokens:   state.bounds.Input.Initial,
		OutputInitialTokens:  state.bounds.Output.Initial,
		InputStepTokens:      state.bounds.Input.Step,
		OutputStepTokens:     state.bounds.Output.Step,
		InflightRequests:     state.requests,
		InflightInputTokens:  state.input.inflight,
		InflightOutputTokens: state.output.inflight,
		PeakInputTokens:      state.input.epochPeak,
		PeakOutputTokens:     state.output.epochPeak,
		Cutoff:               cutoffState(state, now),
		BackoffCount:         state.backoffCount,
		Available:            admissionLocked(state, smallestRequest, now) == AdmissionOpen,

		PoCCeilingInputTokens:  state.bounds.Input.Max,
		PoCCeilingOutputTokens: state.bounds.Output.Max,
		PoCCeilingSource:       state.ceilingSource(l.pocPhase),
	}
}

// Snapshot returns every tracked pair in participant/model order, copied under one lock and sorted after it releases.
func (l *ParticipantLimiter) Snapshot() []HostWindow {
	l.mu.Lock()
	now := l.now()
	windows := make([]HostWindow, 0, len(l.states))
	for tracked, state := range l.states {
		windows = append(windows, l.windowOf(tracked, state, now))
	}
	l.mu.Unlock()

	slices.SortFunc(windows, func(first, second HostWindow) int {
		return cmp.Or(cmp.Compare(first.Participant, second.Participant), cmp.Compare(first.Model, second.Model))
	})
	return windows
}
