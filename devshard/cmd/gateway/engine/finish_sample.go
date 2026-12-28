package engine

import "sync"

type heldFinishKey struct {
	escrowID string
	nonce    uint64
}

type heldFinish struct {
	outcome RaceOutcome
	attempt AttemptOutcome
}

type heldFinishes struct {
	mu       sync.Mutex
	finishes map[heldFinishKey]heldFinish
}

func newHeldFinishes() *heldFinishes {
	return &heldFinishes{finishes: map[heldFinishKey]heldFinish{}}
}

func (h *heldFinishes) hold(key heldFinishKey, finish heldFinish) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.finishes[key] = finish
}

func (h *heldFinishes) take(key heldFinishKey) (heldFinish, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	finish, held := h.finishes[key]
	delete(h.finishes, key)
	return finish, held
}

// OnFinishApplied decides a held won/lost attempt as finished. See race.md, "A won or lost attempt's sample waits for its finish".
func (e *Engine) OnFinishApplied(escrowID string, nonce uint64) {
	if finish, held := e.heldFinishes.take(heldFinishKey{escrowID: escrowID, nonce: nonce}); held {
		e.decideHeldFinish(finish, true)
	}
}

func (e *Engine) recordSample(outcome RaceOutcome, attempt AttemptOutcome, registration *raceRegistration) {
	if !outcome.FinishAwaited(attempt) {
		e.recordJudgedSample(outcome, attempt)
		return
	}
	e.heldFinishes.hold(heldFinishKey{escrowID: outcome.EscrowID, nonce: attempt.Nonce}, heldFinish{outcome: outcome, attempt: attempt})
	if registration.nonceFinished(attempt.Nonce) {
		e.OnFinishApplied(outcome.EscrowID, attempt.Nonce)
	}
}

func (e *Engine) recordJudgedSample(outcome RaceOutcome, attempt AttemptOutcome) {
	if sample, exemption := outcome.Sample(attempt); exemption == SampleRecorded {
		e.deps.Perf.RecordSample(sample)
	}
}

func (e *Engine) decideHeldFinishes(escrowID string, steps []TimeoutStep, registration *raceRegistration) {
	for _, step := range steps {
		if finish, held := e.heldFinishes.take(heldFinishKey{escrowID: escrowID, nonce: step.Nonce}); held {
			e.decideHeldFinish(finish, registration.nonceFinished(step.Nonce))
		}
	}
}

func (e *Engine) decideHeldFinish(finish heldFinish, finished bool) {
	finish.attempt.NonceFinished = finished
	e.recordJudgedSample(finish.outcome, finish.attempt)
	if e.deps.Metrics != nil {
		e.deps.Metrics.RecordAwaitedFinish(finish.outcome, finish.attempt)
	}
	if finished && e.deps.Journal != nil {
		e.deps.Journal.RecordStep(RaceStep{
			Kind: RaceStepFinishLanded, RequestID: finish.outcome.RequestID, EscrowID: finish.outcome.EscrowID,
			Nonce: finish.attempt.Nonce, Participant: finish.attempt.Participant,
			FinishLag: e.settles.now().Sub(finish.attempt.Completed),
		})
	}
}
