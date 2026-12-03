package engine

import "time"

// AttemptPhase is what the race may still expect of one attempt, derived at every plan and never stored. See race.md, "Liveness".
type AttemptPhase uint8

const (
	// PhaseAwaiting has no content yet and is inside its content deadline plus the silence window.
	PhaseAwaiting AttemptPhase = iota
	// PhaseAnswering has content: crowned, holding a claim or suppressed.
	PhaseAnswering
	// PhaseWrittenOff has no content past its deadline plus the silence window; it runs on and may still win.
	PhaseWrittenOff
	// PhaseEnded is done.
	PhaseEnded
)

// Contends reports whether the race still counts on the attempt, which is what the attempt budget limits.
func (p AttemptPhase) Contends() bool { return p == PhaseAwaiting || p == PhaseAnswering }

// Phase is pure over the attempt's facts: only content moves an attempt to answering.
func (p EscalationPolicy) Phase(attempt *EscalationAttempt, request EscalationRequest, now time.Time) AttemptPhase {
	if attempt.Done {
		return PhaseEnded
	}
	if !attempt.FirstContent.IsZero() {
		return PhaseAnswering
	}
	if writeOffAt := p.writeOffAt(attempt, request); !writeOffAt.IsZero() && !now.Before(writeOffAt) {
		return PhaseWrittenOff
	}
	return PhaseAwaiting
}

// writeOffAt is when an attempt that has sent no content stops counting, and is zero once it has content, is done or was never launched; a launched attempt not yet sent has one. A send or a receipt at or after the write-off it would otherwise have does not move it later.
func (p EscalationPolicy) writeOffAt(attempt *EscalationAttempt, request EscalationRequest) time.Time {
	if attempt.Done || !attempt.FirstContent.IsZero() || attempt.ClockStart.IsZero() {
		return time.Time{}
	}
	if unsent := attempt.UnsentClockStart; unsent.Before(attempt.ClockStart) && !unsent.IsZero() {
		unsentFacts := *attempt
		unsentFacts.ClockStart = unsent
		unsentWriteOff := p.receiptDeadline(&unsentFacts, request).Add(p.InterChunkStall)
		if !attempt.ClockStart.Before(unsentWriteOff) {
			return unsentWriteOff
		}
	}
	receiptWriteOff := p.receiptDeadline(attempt, request).Add(p.InterChunkStall)
	if attempt.ReceiptTime.IsZero() || !attempt.ReceiptTime.Before(receiptWriteOff) {
		return receiptWriteOff
	}
	return p.firstTokenDeadline(attempt, request).Add(p.InterChunkStall)
}

func (p deadlinePlan) contenders(now time.Time) int {
	count := 0
	for index := range p.Attempts {
		if p.Policy.Phase(&p.Attempts[index], p.Request, now).Contends() {
			count++
		}
	}
	return count
}

// budgetSpent is the one place the seat count and the started-attempt cap are read.
func (p deadlinePlan) budgetSpent(now time.Time) bool {
	return p.contenders(now) >= p.Budget || len(p.Attempts) >= p.Limit
}

// writeOff is the next instant a silent attempt gives up its seat, and is zero unless that could let an escalation through.
func (p deadlinePlan) writeOff(now time.Time) time.Time {
	if p.picking() || p.detached() || p.crowned() || p.RetryRuledOut || len(p.Attempts) >= p.Limit || p.contenders(now) < p.Budget {
		return time.Time{}
	}
	var earliest time.Time
	for index := range p.Attempts {
		attempt := &p.Attempts[index]
		if p.Policy.Phase(attempt, p.Request, now) != PhaseAwaiting {
			continue
		}
		if writeOffAt := p.Policy.writeOffAt(attempt, p.Request); !writeOffAt.IsZero() {
			earliest = earlierSet(earliest, writeOffAt)
		}
	}
	return earliest
}
