package engine

import (
	"time"

	"devshard/cmd/gateway/limits"
	"devshard/cmd/gateway/perf"
)

const (
	midAnswerStallCountingThreshold = 30 * time.Second
	minimumStallRecheck             = time.Second
)

func (p EscalationPolicy) stallThreshold() time.Duration {
	if p.MidAnswerStall > 0 {
		return p.MidAnswerStall
	}
	return midAnswerStallCountingThreshold
}

func stallCauseOf(longest time.Duration, slow bool, threshold time.Duration) StallCause {
	switch {
	case longest >= threshold:
		return StallSilence
	case slow:
		return StallRate
	}
	return StallNone
}

func (c *raceCoordinator) judgeStalls() {
	now := c.deps.Now()
	for _, attempt := range c.attempts {
		if !attempt.done {
			c.judgeStall(attempt, now)
		}
	}
}

func (c *raceCoordinator) judgeFinishedStall(attempt *liveAttempt, outcome AttemptOutcome, at time.Time) {
	attempt.slowTripped = attempt.slowTripped || outcome.SlowOutput
	if c.phaseAborted(attempt, outcome) || outcome.StateDivergent || outcome.LocalFault || outcome.GatewayPressure {
		return
	}
	c.judgeStall(attempt, at)
}

func (c *raceCoordinator) judgeStall(attempt *liveAttempt, at time.Time) {
	if attempt.stallJudged {
		return
	}
	silence := attempt.meter.read(at)
	cause := stallCauseOf(silence.longest, attempt.slowTripped, c.deps.Policy.stallThreshold())
	if cause == StallNone {
		return
	}
	attempt.stallJudged = true
	if pocGenerating(c.deps.Snapshots.Snapshot(), c.deps.Modes) || excusedByPoCStart(silence, cause) {
		return
	}
	if c.request.ToolsCallable && !silence.sawLogprobs {
		attempt.stall = StallToolsWithoutLogprobs
		return
	}
	attempt.stall = cause
	if c.deps.Policy.MidAnswerStall <= 0 {
		return
	}
	attempt.stallCharged = true
	c.deps.Limiter.OnResult(limits.Result{
		Participant: attempt.participant,
		Model:       c.request.Model,
		Verdict:     limits.DecodeStalled,
		LaunchedAt:  attempt.launchTime,
	})
	c.deps.Perf.RecordSample(perf.Sample{ParticipantKey: attempt.participant, Model: c.request.Model, LaunchedAt: attempt.launchTime})
}

func excusedByPoCStart(silence silenceReading, cause StallCause) bool {
	return silence.beganInPoC && (cause == StallSilence || silence.longest >= midAnswerStallCountingThreshold)
}

func (attempt *liveAttempt) recordStall(outcome *AttemptOutcome) {
	outcome.Stall = attempt.stall
	outcome.StallCharged = attempt.stallCharged
	outcome.LongestSilence = attempt.meter.read(attempt.completed).longest
}
