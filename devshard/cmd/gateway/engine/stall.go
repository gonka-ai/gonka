package engine

import "time"

const midAnswerStallCountingThreshold = 30 * time.Second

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

func (c *raceCoordinator) judgeStall(attempt *liveAttempt, outcome AttemptOutcome) {
	attempt.slowTripped = attempt.slowTripped || outcome.SlowOutput
	silence := attempt.meter.read(attempt.completed)
	cause := stallCauseOf(silence.longest, attempt.slowTripped, c.deps.Policy.stallThreshold())
	if cause == StallNone || pocGenerating(c.deps.Snapshots.Snapshot(), c.deps.Modes) || excusedByPoCStart(silence, cause) {
		return
	}
	if c.phaseAborted(attempt, outcome) || outcome.StateDivergent || outcome.LocalFault || outcome.GatewayPressure {
		return
	}
	if c.request.ToolsCallable && !silence.sawLogprobs {
		attempt.stall = StallToolsWithoutLogprobs
		return
	}
	attempt.stall = cause
	attempt.stallCharged = c.deps.Policy.MidAnswerStall > 0
}

func excusedByPoCStart(silence silenceReading, cause StallCause) bool {
	return silence.beganInPoC && (cause == StallSilence || silence.longest >= midAnswerStallCountingThreshold)
}

func (attempt *liveAttempt) recordStall(outcome *AttemptOutcome) {
	outcome.Stall = attempt.stall
	outcome.StallCharged = attempt.stallCharged
	outcome.LongestSilence = attempt.meter.read(attempt.completed).longest
}
