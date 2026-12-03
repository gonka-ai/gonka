package engine

import "time"

// AttemptPhase is what the race may still expect of one attempt, derived at every plan and never stored. See race.md, "Liveness".
type AttemptPhase uint8

const (
	PhaseAwaiting AttemptPhase = iota
	PhaseAnswering
	PhaseWrittenOff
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

// writeOffAt is when an attempt that has sent no content stops counting, and is zero once it has content or was never launched; a launched attempt not yet sent has one. A send or a receipt at or after the write-off it would otherwise have does not move it later.
func (p EscalationPolicy) writeOffAt(attempt *EscalationAttempt, request EscalationRequest) time.Time {
	if !attempt.FirstContent.IsZero() || attempt.ClockStart.IsZero() {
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

func (p deadlinePlan) seatsFull(now time.Time) bool { return p.contenders(now) >= p.Budget }

func (p deadlinePlan) capReached() bool { return len(p.Attempts) >= p.Limit }

// budgetSpent reports whether no further attempt may start: every seat is held or the started-attempt cap is reached.
func (p deadlinePlan) budgetSpent(now time.Time) bool { return p.seatsFull(now) || p.capReached() }

// writeOff is the next instant a silent attempt gives up its seat, and is zero unless that could let an escalation through.
func (p deadlinePlan) writeOff(now time.Time) time.Time {
	if p.disarmedOutsideBudget() || p.capReached() || !p.seatsFull(now) {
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
