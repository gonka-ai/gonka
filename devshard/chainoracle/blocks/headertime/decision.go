package headertime

import (
	"math"
	"time"
)

const AnswerWait = 60 * time.Second

type Caller uint8

const (
	CallerGateway Caller = iota
	CallerVerifier
)

type Outcome uint8

const (
	OutcomeDue Outcome = iota
	OutcomeNotYet
	OutcomeSchedule
	OutcomeIgnore
	OutcomeMissing
	OutcomeWaiting
	OutcomeFeedBehind
)

func (o Outcome) String() string {
	switch o {
	case OutcomeDue:
		return "due"
	case OutcomeNotYet:
		return "not_yet"
	case OutcomeSchedule:
		return "schedule"
	case OutcomeIgnore:
		return "ignore"
	case OutcomeMissing:
		return "missing"
	case OutcomeWaiting:
		return "waiting"
	case OutcomeFeedBehind:
		return "feed_behind"
	default:
		return "unknown"
	}
}

type Decision struct {
	Outcome Outcome
	Delta   time.Duration
}

// See devshard/docs/header-time-map.md#timeout-decision.
func Decide(now time.Time, stampTimeMs int64, missing bool, interval, waited time.Duration, caller Caller) Decision {
	if missing {
		if caller == CallerVerifier {
			if waited >= AnswerWait {
				return Decision{Outcome: OutcomeFeedBehind}
			}
			return Decision{Outcome: OutcomeWaiting}
		}
		return Decision{Outcome: OutcomeMissing}
	}

	elapsed := now.Sub(time.UnixMilli(stampTimeMs))
	if elapsed > interval {
		return Decision{Outcome: OutcomeDue}
	}
	delta := timeLeft(interval, elapsed)
	if caller == CallerVerifier {
		if delta >= AnswerWait {
			return Decision{Outcome: OutcomeIgnore}
		}
		return Decision{Outcome: OutcomeSchedule, Delta: delta}
	}
	return Decision{Outcome: OutcomeNotYet, Delta: delta}
}

func timeLeft(interval, elapsed time.Duration) time.Duration {
	if elapsed >= 0 {
		return interval - elapsed
	}
	if interval > math.MaxInt64+elapsed {
		return time.Duration(math.MaxInt64)
	}
	return interval - elapsed
}
