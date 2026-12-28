package engine

import (
	"time"

	"devshard/cmd/gateway/chain"
	"devshard/cmd/gateway/config"
	"devshard/cmd/gateway/limits"
)

func (c *raceCoordinator) apply(event AttemptEvent) {
	attempt := c.byNonce[event.Nonce]
	if attempt == nil {
		return
	}
	if attempt.abandoned {
		if event.Kind == AttemptDone && event.Outcome != nil {
			event.Outcome.MissProof.releaseHeldFinish()
		}
		return
	}
	switch event.Kind {
	case AttemptDispatched:
		attempt.sendTime = event.At
		if c.feedsFleet(attempt) {
			c.deps.Fleet.recordDispatch(attempt, attempt.clockStart(), c.request.InputTokensFromBytes)
		}
	case AttemptCatchUpFaulted:
		if attempt.catchUpFault.IsZero() {
			attempt.catchUpFault = event.At
		}
	case AttemptReceipt:
		attempt.receiptTime = event.At
	case AttemptContent:
		attempt.firstContent = event.At
		attempt.touchContent(event.At)
		c.deps.Fleet.recordFirstToken(attempt, event.At)
	case AttemptChunk:
		attempt.touchContent(event.At)
		c.slideDepartedSilence(attempt)
	case AttemptUnderFloor:
		attempt.underFloorSince = event.At
		c.armDepartedSlowOutput(attempt)
	case AttemptRateOK:
		if !attempt.slowTripped {
			attempt.underFloorSince = time.Time{}
			attempt.slowOutputDue = time.Time{}
		}
	case AttemptSlowOutput:
		c.tripSlowOutput(attempt)
		c.judgeStall(attempt, event.At)
	case AttemptDone:
		if event.Outcome != nil {
			event.Outcome.MissProof.takeHeldFinish()
		}
		c.complete(attempt, event)
	}
}

func (c *raceCoordinator) complete(attempt *liveAttempt, event AttemptEvent) {
	attempt.finishWith(event, readNonceFinish(c.target, attempt.nonce))
	c.retire(attempt)

	if attempt.outcome == nil {
		c.traceUnreported(attempt, "")
		return
	}
	attempt.recordDeadlines(attempt.outcome)
	c.judgeFinishedStall(attempt, *attempt.outcome, attempt.completed)
	attempt.recordStall(attempt.outcome)
	attempt.outcome.WrittenOffAt = c.writtenOffAt(attempt)
	c.countRefusal(attempt)
	c.traceStep(RaceStep{
		Kind: RaceStepAttemptFinished, RequestID: c.request.RequestID, EscrowID: c.escrowID,
		Nonce: attempt.nonce, Participant: attempt.participant,
		Terminal: c.racedTerminal(attempt, *attempt.outcome), NonceFinished: attempt.nonceFinished,
		HasOutcome: true, PhaseAborted: c.phaseAborted(attempt, *attempt.outcome), Outcome: *attempt.outcome,
	})
	if signal := CapabilityOf(*attempt.outcome); signal.Refused() {
		RecordCapability(c.deps.Perf, attempt.participant, c.request.Model, signal)
		c.exclude(attempt.participant)
	}
	if rulesOutRetry(*attempt.outcome, c.deps.ModelContextLength, c.request.InputTokensFromBytes+c.request.OutputTokens) {
		c.retryRuledOut = true
		c.stopPicking()
	}
	if attempt.outcome.HostAbsent {
		c.deps.Picker.HostAbsent(c.escrowID, attempt.participant)
	}
	if attempt.outcome.StateDivergent {
		c.stateDiverged(attempt)
		return
	}
	if attempt.nonceFinished {
		c.deps.Picker.HostServed(c.escrowID, attempt.participant, attempt.outcome.SendTime)
	}
}

// A host rolls its diff back when its root disagrees, so replaying the retained chain costs one request to try.
func (c *raceCoordinator) stateDiverged(attempt *liveAttempt) {
	const cause = "escrow state root diverged"
	c.exclude(attempt.participant)

	if !c.deps.Picker.HostDiverged(c.escrowID, attempt.participant, attempt.completed) {
		c.traceStep(RaceStep{
			Kind: RaceStepHostBlocked, RequestID: c.request.RequestID, EscrowID: c.escrowID,
			Nonce: attempt.nonce, Participant: attempt.participant,
		})
		return
	}
	rewound := c.target != nil && c.target.RewindHostCatchUp(attempt.hostIdx, cause)
	c.traceStep(RaceStep{
		Kind: RaceStepHostRewound, RequestID: c.request.RequestID, EscrowID: c.escrowID,
		Nonce: attempt.nonce, Participant: attempt.participant, Rewound: rewound,
	})
}

// Without this an attempt the race stopped listening to leaves a spent nonce nothing downstream can see.
func (c *raceCoordinator) unreportedOutcome(attempt *liveAttempt) AttemptOutcome {
	hostLabel := ""
	if c.target != nil {
		hostLabel = c.target.HostLabel(attempt.hostIdx)
	}
	outcome := AttemptOutcome{
		Nonce:       attempt.nonce,
		Participant: attempt.participant,
		HostIdx:     attempt.hostIdx,
		HostLabel:   hostLabel,
		SendTime:    attempt.sendTime,
		ReceiptTime: attempt.receiptTime,
		Terminal:    TerminalUnclassified,
	}
	attempt.recordDeadlines(&outcome)
	attempt.recordStall(&outcome)
	outcome.WrittenOffAt = c.writtenOffAt(attempt)
	return outcome
}

// recordDeadlines marks the deadlines the host was narrowed for; an excused one charged it nothing.
func (attempt *liveAttempt) recordDeadlines(outcome *AttemptOutcome) {
	outcome.ReceiptDeadlineMissed = attempt.receiptDeadline == deadlineMissed
	outcome.FirstTokenDeadlineMissed = attempt.firstTokenDeadline == deadlineMissed
}

func (c *raceCoordinator) racedTerminal(attempt *liveAttempt, outcome AttemptOutcome) Terminal {
	terminal := outcome.Terminal
	if terminal == TerminalLost && attempt.answerTruncated(outcome) {
		terminal = TerminalStreamTruncated
	}
	// Throughput trip → Stalled even if the backstop also fired.
	switch {
	case terminal == TerminalClientCancelled && (outcome.SlowOutput || attempt.slowTripped):
		terminal = TerminalStalled
	case terminal == TerminalClientCancelled && attempt.backstopped:
		terminal = TerminalHardTimeout
	case terminal == TerminalClientCancelled && c.abandonedByHosts():
		terminal = TerminalStalled
	}
	if attempt == c.winner && terminal == TerminalLost {
		return TerminalWon
	}
	return terminal
}

// tripSlowOutput marks an under-floor trip and cancels a departed crowned winner's drain.
func (c *raceCoordinator) tripSlowOutput(attempt *liveAttempt) {
	attempt.slowTripped = true
	attempt.slowOutputDue = time.Time{}
	attempt.underFloorSince = time.Time{}
	if attempt.done || attempt.cancel == nil {
		return
	}
	if c.clientGoneAt.IsZero() || attempt != c.winner {
		return
	}
	attempt.meter.end(c.deps.Now())
	attempt.cancel()
}

// armDepartedSlowOutput schedules under-floor grace cancel only after the client left.
func (c *raceCoordinator) armDepartedSlowOutput(attempt *liveAttempt) {
	if attempt.slowTripped || c.clientGoneAt.IsZero() || attempt.underFloorSince.IsZero() {
		attempt.slowOutputDue = time.Time{}
		return
	}
	attempt.slowOutputDue = c.dueAfterClientGone(attempt.underFloorSince.Add(outputUnderFloorGrace))
}

// armSilentDepartedWinner schedules a trip when the crowned winner produced content and then went quiet after the client left.
func (c *raceCoordinator) armSilentDepartedWinner(attempt *liveAttempt) {
	if attempt.slowTripped || !attempt.slowOutputDue.IsZero() || attempt.firstContent.IsZero() {
		return
	}
	if c.clientGoneAt.IsZero() || attempt != c.winner {
		return
	}
	c.slideDepartedSilence(attempt)
}

// slideDepartedSilence keeps a departed winner's stall one quiet minute plus the grace after its last content.
// A later chunk moves that deadline. A winner already under the floor keeps the grace armDepartedSlowOutput set.
func (c *raceCoordinator) slideDepartedSilence(attempt *liveAttempt) {
	if attempt.slowTripped || c.clientGoneAt.IsZero() || attempt != c.winner || attempt.firstContent.IsZero() {
		return
	}
	if !attempt.underFloorSince.IsZero() {
		return
	}
	anchor := attempt.lastContent
	if anchor.IsZero() {
		anchor = attempt.firstContent
	}
	attempt.slowOutputDue = c.dueAfterClientGone(anchor.Add(outputRateWindow + outputUnderFloorGrace))
}

func (c *raceCoordinator) dueAfterClientGone(due time.Time) time.Time {
	if due.Before(c.clientGoneAt) {
		return c.clientGoneAt
	}
	return due
}

func (attempt *liveAttempt) slowOutputArmed() bool {
	return !attempt.done && !attempt.slowTripped && !attempt.slowOutputDue.IsZero()
}

func (attempt *liveAttempt) answerTruncated(outcome AttemptOutcome) bool {
	return !outcome.HostTerminated && !attempt.nonceFinished
}

// touchContent only moves the last content forward: a chunk offered late must not pull it behind a claim's release, since the held claim kept the host from writing and the silence window starts at the release.
func (attempt *liveAttempt) touchContent(at time.Time) {
	if at.After(attempt.lastContent) {
		attempt.lastContent = at
	}
}

// writtenOffAt is when an attempt that never sent content stopped counting for the budget, or zero when it was not written off before it ended.
func (c *raceCoordinator) writtenOffAt(attempt *liveAttempt) time.Time {
	facts := c.escalationAttempt(attempt)
	writeOffAt := c.deps.Policy.writeOffAt(&facts, c.escalationRequest())
	if writeOffAt.IsZero() || attempt.completed.Before(writeOffAt) {
		return time.Time{}
	}
	return writeOffAt
}

func (c *raceCoordinator) traceUnreported(attempt *liveAttempt, reason FailureReason) {
	c.traceStep(RaceStep{
		Kind: RaceStepAttemptFinished, RequestID: c.request.RequestID, EscrowID: c.escrowID,
		Nonce: attempt.nonce, Participant: attempt.participant, NonceFinished: attempt.nonceFinished,
		Reason: string(reason),
	})
}

func (c *raceCoordinator) feedsFleet(attempt *liveAttempt) bool {
	return attempt == c.attempts[0] && c.decision == StartPrimary
}

func (c *raceCoordinator) retire(attempt *liveAttempt) {
	c.pending--
	c.deps.Fleet.forget(attempt)
	attempt.cancel()
	c.deps.Perf.Release(attempt.participant)
}

func (c *raceCoordinator) report() RaceOutcome {
	c.markReported()
	c.releaseUnreadFinishes()
	outcome := c.outcome()
	outcome.observeCrowning(c.deps.Crown)
	if c.deps.Report != nil {
		c.deps.Report(outcome)
	}
	return outcome
}

func (c *raceCoordinator) markReported() {
	c.reportOnce.Do(func() { close(c.done) })
}

// abandon frees what a panicking coordinator launched: no attempt waits on a race that will never read it.
func (c *raceCoordinator) abandon() {
	c.markReported()
	if c.picking() {
		c.pickCancel()
		go c.releaseUnreadPick()
	}
	for _, attempt := range c.attempts {
		if attempt.cancel != nil {
			attempt.cancel()
		}
	}
}

func (c *raceCoordinator) releaseUnreadPick() {
	if result := <-c.picked; result.err == nil {
		result.assignment.ReleaseHostSlot()
		result.assignment.ReleaseEscrow()
	}
}

func (c *raceCoordinator) releaseUnreadFinishes() {
	for {
		select {
		case event := <-c.events:
			if event.Kind == AttemptDone && event.Outcome != nil {
				event.Outcome.MissProof.releaseUntakenFinish()
			}
		default:
			return
		}
	}
}

func (c *raceCoordinator) outcome() RaceOutcome {
	outcome := c.raceFacts()
	outcome.Attempts = make([]AttemptOutcome, 0, len(c.attempts))
	for _, attempt := range c.attempts {
		record := c.attemptRecord(attempt)
		if attempt == c.winner {
			outcome.WinnerNonce = attempt.nonce
			outcome.Succeeded = record.Terminal == TerminalWon
		}
		outcome.Lifecycle.EscrowMissing = outcome.Lifecycle.EscrowMissing || attempt.lifecycle.EscrowMissing
		outcome.Lifecycle.BalanceExhausted = outcome.Lifecycle.BalanceExhausted || attempt.lifecycle.BalanceExhausted
		outcome.Attempts = append(outcome.Attempts, record)
	}
	return outcome
}

func (c *raceCoordinator) raceFacts() RaceOutcome {
	departed := !c.clientGoneAt.IsZero()
	refused := departed && c.drain.replyRefused()
	return RaceOutcome{
		RequestID:            c.request.RequestID,
		EscrowID:             c.escrowID,
		Model:                c.request.Model,
		InputTokens:          c.request.InputTokens,
		InputTokensSource:    c.request.InputTokensSource,
		InputTokensFromBytes: c.request.InputTokensFromBytes,
		OutputTokens:         c.request.OutputTokens,
		ClientStream:         c.request.ClientStream,
		Decision:             c.decision,
		PoCBypassActive:      c.pocBypass,
		Lifecycle:            Lifecycle{BalanceExhausted: c.balanceExhausted, ClientGone: departed && !refused, ReplyRefused: refused},

		ModelContextLength: c.deps.ModelContextLength,
	}
}

func (c *raceCoordinator) attemptRecord(attempt *liveAttempt) AttemptOutcome {
	var record AttemptOutcome
	if attempt.outcome != nil {
		record = *attempt.outcome
	} else {
		record = c.unreportedOutcome(attempt)
	}
	record.StartedAt = c.started
	record.LaunchedAt = attempt.launchTime
	record.NonceFinished = attempt.nonceFinished
	record.FinishApplied = attempt.finishApplied
	record.PhaseTransitionAborted = c.phaseAborted(attempt, record)
	// Coordinator trip (silent departed / under-floor grace) sets slowTripped without the
	// attempt goroutine's outputWindow.tripped bit; surface it on the record.
	if attempt.slowTripped {
		record.SlowOutput = true
	}
	record.Terminal = c.racedTerminal(attempt, record)
	return record
}

func (c *raceCoordinator) countRefusal(attempt *liveAttempt) {
	if verdict, moves := c.raceFacts().Verdict(c.attemptRecord(attempt)); moves && verdict == limits.Overload {
		c.deps.Limiter.CountRefusal(attempt.participant, c.request.Model, attempt.launchTime)
	}
}

// pocBypassActive reports the gateway serving through a chain phase that refuses new inferences.
func pocBypassActive(snapshot chain.PhaseSnapshot, modes config.Modes) bool {
	return modes.PoCMode == config.PoCModeRelaxed && snapshot.RequestsBlocked
}

// The narrower phase that takes a host away mid-attempt. With the bypass off an attempt launched before it still runs into it.
func inPoCGeneration(snapshot chain.PhaseSnapshot) bool {
	return snapshot.EpochPhase == chain.EpochPhasePoCGenerate ||
		snapshot.ConfirmationPoCPhase == chain.ConfirmationPoCGeneration
}

// pocGenerating is that phase as the deadlines and the phase abort see it: under the bypass only.
func pocGenerating(snapshot chain.PhaseSnapshot, modes config.Modes) bool {
	return modes.PoCMode == config.PoCModeRelaxed && inPoCGeneration(snapshot)
}

// Asked with the phase the coordinator sees, so the log line and the ladders cannot disagree.
func (c *raceCoordinator) phaseAborted(attempt *liveAttempt, outcome AttemptOutcome) bool {
	return phaseAborted(outcome, attempt.inInference, pocGenerating(c.deps.Snapshots.Snapshot(), c.deps.Modes))
}

// A no-receipt attempt never reached the host's queue, so the transition cannot be what ended it.
func phaseAborted(a AttemptOutcome, startedInInference, pocGenerating bool) bool {
	if !startedInInference || !pocGenerating {
		return false
	}
	return !a.NonceFinished && a.ErrorSource == "" && a.Terminal != TerminalNoReceipt
}
