package gatewayphase

import (
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"
)

const (
	PhaseInference           = "Inference"
	PhasePoCGenerate         = "PoCGenerate"
	PhasePoCGenerateWindDown = "PoCGenerateWindDown"
	PhasePoCValidate         = "PoCValidate"
	PhasePoCValidateWindDown = "PoCValidateWindDown"

	ConfirmationPoCGracePeriod = "CONFIRMATION_POC_GRACE_PERIOD"
	ConfirmationPoCGeneration  = "CONFIRMATION_POC_GENERATION"
	ConfirmationPoCValidation  = "CONFIRMATION_POC_VALIDATION"
)

var (
	epochPhases = map[string]struct{}{
		PhaseInference: {}, PhasePoCGenerate: {}, PhasePoCGenerateWindDown: {},
		PhasePoCValidate: {}, PhasePoCValidateWindDown: {},
	}
	confirmationPhases = map[string]struct{}{
		"": {}, ConfirmationPoCGracePeriod: {}, ConfirmationPoCGeneration: {}, ConfirmationPoCValidation: {},
	}
)

type Step struct {
	At                   time.Duration
	Phase                string
	ConfirmationPoCPhase string
}

func (s Step) ConfirmationPoCActive() bool {
	return s.ConfirmationPoCPhase != ""
}

func (s Step) validate() error {
	if _, ok := epochPhases[s.Phase]; !ok {
		return fmt.Errorf("unknown phase %q", s.Phase)
	}
	if _, ok := confirmationPhases[s.ConfirmationPoCPhase]; !ok {
		return fmt.Errorf("unknown confirmation_poc_phase %q", s.ConfirmationPoCPhase)
	}
	if s.At < 0 {
		return fmt.Errorf("step at must not be negative")
	}
	return nil
}

type Schedule struct {
	mu    sync.Mutex
	now   func() time.Time
	start time.Time
	steps []Step
}

func NewSchedule(steps []Step) *Schedule {
	return NewScheduleWithClock(steps, time.Now)
}

func NewScheduleWithClock(steps []Step, now func() time.Time) *Schedule {
	s := &Schedule{now: now}
	s.Set(steps)
	return s
}

func (s *Schedule) Set(steps []Step) {
	sorted := append([]Step(nil), steps...)
	sort.SliceStable(sorted, func(i, j int) bool { return sorted[i].At < sorted[j].At })
	s.mu.Lock()
	defer s.mu.Unlock()
	s.start = s.now()
	s.steps = sorted
}

func (s *Schedule) Current() Step {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.currentLocked()
}

func (s *Schedule) currentLocked() Step {
	elapsed := s.now().Sub(s.start)
	current := Step{Phase: PhaseInference}
	for _, step := range s.steps {
		if step.At > elapsed {
			break
		}
		current = step
	}
	return current
}

type StepJSON struct {
	At                   string `json:"at"`
	Phase                string `json:"phase"`
	ConfirmationPoCPhase string `json:"confirmation_poc_phase,omitempty"`
}

func (s Step) wire() StepJSON {
	return StepJSON{At: s.At.String(), Phase: s.Phase, ConfirmationPoCPhase: s.ConfirmationPoCPhase}
}

type ScheduleSnapshot struct {
	StartedAt time.Time  `json:"started_at"`
	Current   StepJSON   `json:"current"`
	Steps     []StepJSON `json:"steps"`
}

func (s *Schedule) Snapshot() ScheduleSnapshot {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := ScheduleSnapshot{StartedAt: s.start, Current: s.currentLocked().wire(), Steps: make([]StepJSON, 0, len(s.steps))}
	for _, step := range s.steps {
		out.Steps = append(out.Steps, step.wire())
	}
	return out
}

type ScheduleRequest struct {
	Steps stepRequests `json:"steps"`
}

type stepRequests []StepJSON

func (r stepRequests) parse() ([]Step, error) {
	steps := make([]Step, 0, len(r))
	for i, raw := range r {
		at, err := time.ParseDuration(raw.At)
		if err != nil {
			return nil, fmt.Errorf("steps[%d].at: %w", i, err)
		}
		step := Step{At: at, Phase: raw.Phase, ConfirmationPoCPhase: raw.ConfirmationPoCPhase}
		if step.Phase == "" {
			step.Phase = PhaseInference
		}
		if err := step.validate(); err != nil {
			return nil, fmt.Errorf("steps[%d]: %w", i, err)
		}
		steps = append(steps, step)
	}
	return steps, nil
}

func ParseSteps(raw string) ([]Step, error) {
	var r stepRequests
	for _, part := range strings.Split(raw, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		at, phases, ok := strings.Cut(part, "=")
		if !ok {
			return nil, fmt.Errorf("invalid step %q (want at=phase)", part)
		}
		phase, confirmation, _ := strings.Cut(phases, "/")
		r = append(r, StepJSON{At: strings.TrimSpace(at), Phase: strings.TrimSpace(phase), ConfirmationPoCPhase: strings.TrimSpace(confirmation)})
	}
	return r.parse()
}
