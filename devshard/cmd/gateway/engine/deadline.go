package engine

import (
	"cmp"
	"time"

	"devshard/cmd/gateway/limits"
)

// raceTimer is the coordinator's one timer, re-armed to whatever nextDeadline chose.
type raceTimer interface {
	Reset(delay time.Duration)
	Stop()
	Fired() <-chan time.Time
}

// deadlineTrigger is what fires at a deadline; the declaration order is the tie-break precedence. See race.md, "Deadlines".
type (
	deadlineTrigger int
	deadlineArm     struct {
		At         time.Time
		Trigger    deadlineTrigger
		Escalation ArmedEscalation
	}
)

// deadlineJudgement is what became of a receipt or first-token deadline a running attempt owed; an excused one passed inside a proof-of-compute phase.
type deadlineJudgement uint8

const (
	deadlineOwed deadlineJudgement = iota
	deadlineMissed
	deadlineExcused
)

// Pick is when an unanswered pick stops being worth waiting for, and is zero while none is running.
type deadlinePlan struct {
	Policy    EscalationPolicy
	Request   EscalationRequest
	Attempts  []EscalationAttempt
	Budget    int
	Limit     int
	Drain     time.Time
	Pick      time.Time
	Cancelled bool

	PickStopped   bool
	RetryRuledOut bool
	SlowOutputDue []time.Time // per live attempt under-floor grace deadlines
	ProgressDue   time.Time
}

// nextDeadline is the earliest armed deadline and what fires there, precedence breaking exact ties. See race.md, "Deadlines".
func nextDeadline(now time.Time, plan deadlinePlan) deadlineArm {
	var arm deadlineArm
	consider := func(at time.Time, trigger deadlineTrigger) {
		if at.IsZero() {
			return
		}
		if arm.Trigger == triggerNone || at.Before(arm.At) || (at.Equal(arm.At) && trigger < arm.Trigger) {
			arm.At, arm.Trigger = at, trigger
		}
	}
	if plan.Cancelled {
		return arm
	}
	consider(plan.hardTimeout(), triggerHardTimeout)
	consider(plan.slowOutputDeadline(), triggerSlowOutput)
	if armed, ok := plan.escalation(now); ok {
		consider(armed.Deadline, triggerEscalation)
		if arm.Trigger == triggerEscalation {
			arm.Escalation = armed
		}
	}
	consider(plan.latencyDeadline(), triggerMissedDeadline)
	consider(plan.ProgressDue, triggerStall)
	consider(plan.Pick, triggerPick)
	consider(plan.writeOff(now), triggerWriteOff)
	if arm.Trigger != triggerEscalation {
		arm.Escalation = ArmedEscalation{}
	}
	return arm
}

func (p deadlinePlan) escalation(now time.Time) (ArmedEscalation, bool) {
	if p.escalationDisarmed(now) {
		return ArmedEscalation{}, false
	}
	return p.Policy.NextEscalation(now, p.Attempts, p.Request)
}

func (p deadlinePlan) hardTimeout() time.Time {
	var earliest time.Time
	consider := func(at time.Time) { earliest = earlierSet(earliest, at) }
	if p.detached() {
		consider(p.Drain)
	}
	for index := range p.Attempts {
		attempt := &p.Attempts[index]
		switch {
		case attempt.Done:
			if attempt.Crowned && !attempt.Completed.IsZero() && p.Policy.LoserGrace > 0 {
				consider(attempt.Completed.Add(p.Policy.LoserGrace))
			}
		case !attempt.LaunchTime.IsZero():
			consider(attempt.LaunchTime.Add(p.Policy.HardTimeoutOrDefault()))
		}
	}
	return earliest
}

// slowOutputDeadline is the earliest under-floor grace due on a live attempt.
func (p deadlinePlan) slowOutputDeadline() time.Time {
	var earliest time.Time
	for _, at := range p.SlowOutputDue {
		earliest = earlierSet(earliest, at)
	}
	return earliest
}

func (p deadlinePlan) latencyDeadline() time.Time {
	var earliest time.Time
	for index := range p.Attempts {
		if _, deadline, owed := p.Policy.owedDeadline(&p.Attempts[index], p.Request); owed {
			earliest = earlierSet(earliest, deadline)
		}
	}
	return earliest
}

func earlierSet(earliest, candidate time.Time) time.Time {
	if earliest.IsZero() || candidate.Before(earliest) {
		return candidate
	}
	return earliest
}
func (p deadlinePlan) detached() bool { return !p.Drain.IsZero() }
func (p deadlinePlan) crowned() bool {
	for index := range p.Attempts {
		if p.Attempts[index].Crowned {
			return true
		}
	}
	return false
}

// picking is true while a pick runs and until a stopped pick returns, so no escalation fires into a pick that startPick would refuse.
func (p deadlinePlan) picking() bool { return !p.Pick.IsZero() || p.PickStopped }

// disarmedOutsideBudget reports whether a pick, a departed client, a crown or a ruled-out retry disarms escalation whatever the budget holds.
func (p deadlinePlan) disarmedOutsideBudget() bool {
	return p.picking() || p.detached() || p.crowned() || p.RetryRuledOut
}

// escalationDisarmed lists every reason no escalation arms. See README.md, "Escalation and the deadline ladder".
func (p deadlinePlan) escalationDisarmed(now time.Time) bool {
	return p.disarmedOutsideBudget() || p.budgetSpent(now)
}

type wallTimer struct{ timer *time.Timer }

func newWallTimer() raceTimer {
	timer := time.NewTimer(time.Hour)
	timer.Stop()
	return &wallTimer{timer: timer}
}

func (t *wallTimer) Reset(delay time.Duration) {
	t.timer.Stop()
	t.timer.Reset(delay)
}
func (t *wallTimer) Stop()                   { t.timer.Stop() }
func (t *wallTimer) Fired() <-chan time.Time { return t.timer.C }

func (c *raceCoordinator) expire(arm deadlineArm) {
	c.catchUp()
	c.fire(arm)
}

func (c *raceCoordinator) rearm(arm deadlineArm) {
	if arm.Trigger == triggerNone {
		c.timer.Stop()
		return
	}
	c.timer.Reset(arm.At.Sub(c.deps.Now()))
}

func (c *raceCoordinator) fire(arm deadlineArm) {
	switch arm.Trigger {
	case triggerEscalation:
		c.escalate(arm.Escalation)
	case triggerMissedDeadline:
		c.judgeMissedDeadlines()
	case triggerStall:
		c.judgeStalls()
	case triggerPick:
		c.stopPicking()
	case triggerWriteOff:
		// Nothing to do: the next plan sees the freed seat.
	case triggerHardTimeout:
		c.cancelAll()
	case triggerSlowOutput:
		c.fireSlowOutput()
	}
}

// fireSlowOutput trips under-floor on the attempt whose grace elapsed and cancels a departed crowned drain.
func (c *raceCoordinator) fireSlowOutput() {
	now := c.deps.Now()
	for _, attempt := range c.attempts {
		if !attempt.slowOutputArmed() {
			continue
		}
		if now.Before(attempt.slowOutputDue) {
			continue
		}
		c.tripSlowOutput(attempt)
	}
}

// escalate starts the pick an armed escalation asks for. A trigger the plan no longer arms when it fires, because the catch-up applied a receipt, content or a crown or a pick is still outstanding, stays unconsumed so the next plan can arm it again.
func (c *raceCoordinator) escalate(armed ArmedEscalation) {
	now, plan := c.deps.Now(), c.plan()
	if plan.escalationDisarmed(now) {
		return
	}
	confirmed, ok := c.deps.Policy.Confirm(armed, now, plan.Attempts, c.escalationRequest())
	if !ok {
		return
	}
	// Consumed before the pick is started, so a pick that finds no host cannot retry the same trigger.
	c.attempts[confirmed.Attempt].escalated = true
	c.startPick(confirmed.Stage.Reason(), c.request.Params)
}

// missedDeadlineVerdict names the verdict each deadline carries. See race.md, "Deadlines".
func missedDeadlineVerdict(stage EscalationStage) limits.Verdict {
	if stage == StageReceiptTimeout {
		return limits.MissedReceiptDeadline
	}
	return limits.MissedFirstTokenDeadline
}

// judgeMissedDeadlines narrows the window of every host past a deadline it owed and leaves its attempt running. See race.md, "Deadlines".
func (c *raceCoordinator) judgeMissedDeadlines() {
	now := c.deps.Now()
	plan := c.plan()
	judgement := deadlineMissed
	if pocGenerating(c.deps.Snapshots.Snapshot(), c.deps.Modes) {
		judgement = deadlineExcused
	}
	for index := range plan.Attempts {
		stage, deadline, owed := c.deps.Policy.owedDeadline(&plan.Attempts[index], plan.Request)
		if !owed || now.Before(deadline) {
			continue
		}
		attempt := c.attempts[index]
		attempt.judgeDeadline(stage, judgement)
		if judgement == deadlineMissed {
			c.deps.Limiter.OnResult(limits.Result{
				Participant: attempt.participant,
				Model:       c.request.Model,
				Verdict:     missedDeadlineVerdict(stage),
				LaunchedAt:  attempt.launchTime,
			})
		}
	}
}

func (attempt *liveAttempt) judgeDeadline(stage EscalationStage, judgement deadlineJudgement) {
	switch stage {
	case StageReceiptTimeout:
		attempt.receiptDeadline = judgement
	case StageFirstToken:
		attempt.firstTokenDeadline = judgement
	}
}

func (c *raceCoordinator) cancelAll() {
	c.cancelled = true
	c.stopPicking()
	now := c.deps.Now()
	if c.abandonAfter == nil {
		c.abandonAfter = time.After(cmp.Or(c.deps.CancelGrace, cancelledAttemptGrace))
	}
	for _, attempt := range c.attempts {
		if attempt.done {
			continue
		}
		if !attempt.launchTime.IsZero() && !now.Before(attempt.launchTime.Add(c.deps.Policy.HardTimeoutOrDefault())) {
			attempt.backstopped = true
		}
		attempt.meter.end(now)
		attempt.cancel()
	}
}

func (c *raceCoordinator) plan() deadlinePlan {
	c.scratch = c.scratch[:0]
	for _, attempt := range c.attempts {
		c.scratch = append(c.scratch, c.escalationAttempt(attempt))
	}
	var slowDue []time.Time
	var progressDue time.Time
	for _, attempt := range c.attempts {
		if !attempt.done && !attempt.stallJudged {
			if due := attempt.meter.due(c.deps.Now(), c.deps.Policy.stallThreshold()); !due.IsZero() {
				progressDue = earlierSet(progressDue, due)
			}
		}
		if !attempt.slowOutputArmed() {
			continue
		}
		slowDue = append(slowDue, attempt.slowOutputDue)
	}
	return deadlinePlan{
		Policy:    c.deps.Policy,
		Request:   c.escalationRequest(),
		Attempts:  c.scratch,
		Budget:    c.budget,
		Limit:     c.attemptLimit,
		Drain:     c.drain.deadline(c.clientGoneAt),
		Pick:      c.pickDeadline(),
		Cancelled: c.cancelled,

		PickStopped:   c.picking() && c.pickStopped,
		RetryRuledOut: c.retryRuledOut,
		SlowOutputDue: slowDue,
		ProgressDue:   progressDue,
	}
}

func (c *raceCoordinator) escalationAttempt(attempt *liveAttempt) EscalationAttempt {
	return EscalationAttempt{
		Suspicious:       attempt.suspicious,
		Escalated:        attempt.escalated,
		Done:             attempt.done,
		Crowned:          attempt == c.winner,
		NonceFinished:    attempt.nonceFinished,
		EmptyStream:      attempt.outcome != nil && attempt.outcome.Terminal == TerminalEmptyStream,
		ErrorBlamesHost:  attempt.outcome != nil && errorBlamesHost(*attempt.outcome),
		LaunchTime:       attempt.launchTime,
		ClockStart:       attempt.clockStart(),
		UnsentClockStart: attempt.unsentClockStart(),
		ReceiptTime:      attempt.receiptTime,
		FirstContent:     attempt.firstContent,
		Completed:        attempt.completed,

		FirstContentP75: attempt.observedFirst,
		FleetHedgeScale: attempt.fleetScale,

		ReceiptDeadlineJudged:    attempt.receiptDeadline != deadlineOwed,
		FirstTokenDeadlineJudged: attempt.firstTokenDeadline != deadlineOwed,
	}
}

// clockStart is the send, or while the catch-up runs the first time it found the host unreachable, a minute after launch at the latest. See race.md, "Deadlines".
func (attempt *liveAttempt) clockStart() time.Time {
	if !attempt.sendTime.IsZero() {
		return attempt.sendTime
	}
	return attempt.unsentClockStart()
}

// unsentClockStart is the clock start the attempt had before its send, and is zero until it is launched.
func (attempt *liveAttempt) unsentClockStart() time.Time {
	if attempt.launchTime.IsZero() {
		return time.Time{}
	}
	latest := attempt.launchTime.Add(maxCatchUpBeforeSend)
	if !attempt.catchUpFault.IsZero() && attempt.catchUpFault.Before(latest) {
		return attempt.catchUpFault
	}
	return latest
}

func (c *raceCoordinator) escalationRequest() EscalationRequest {
	return EscalationRequest{InputTokens: c.request.InputTokensFromBytes}
}

func (c *raceCoordinator) abandonCancelled() {
	c.catchUp()
	now := c.deps.Now()
	for _, attempt := range c.attempts {
		if attempt.done {
			continue
		}
		attempt.abandon(now, readNonceFinish(c.target, attempt.nonce))
		attempt.meter.end(now)
		c.judgeFinishedStall(attempt, AttemptOutcome{}, now)
		c.retire(attempt)
		c.traceUnreported(attempt, ReasonAbandonedAfterCancel)
	}
}
