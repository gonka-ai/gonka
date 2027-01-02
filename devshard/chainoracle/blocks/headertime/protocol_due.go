package headertime

import (
	"math"
	"time"
)

const (
	KindRefused   = "refused"
	KindExecution = "execution"
)

const FeedPoll = 250 * time.Millisecond

type ClockDueInput struct {
	HeightsyncTimeoutClock bool
	Reason                 string
	Now                    time.Time
	Wall                   time.Time
	WallAnchor             int64
	StampTimeMs            int64
	StampMissing           bool
	StampHeight            uint64
	Interval               time.Duration
	Extra                  time.Duration
	Waited                 time.Duration
	Caller                 Caller
	LegacyZeroIsEpoch      bool
}

// See devshard/docs/header-time-map.md#active-clock.
func Due(in ClockDueInput) (deadline time.Time, kind string, armed bool) {
	kind = in.Reason
	if kind != KindExecution {
		kind = KindRefused
	}
	if in.HeightsyncTimeoutClock {
		return headerDue(in), kind, true
	}
	if !in.Wall.IsZero() {
		return in.Wall.Add(saturateExtra(in.Interval, in.Extra)), kind, true
	}
	anchor := in.WallAnchor
	if anchor == 0 && in.LegacyZeroIsEpoch {
		return time.Unix(0, 0).Add(saturateExtra(in.Interval, in.Extra)), kind, true
	}
	if anchor <= 0 {
		return time.Time{}, kind, false
	}
	return time.Unix(anchor, 0).Add(saturateExtra(in.Interval, in.Extra)), kind, true
}

func headerDue(in ClockDueInput) time.Time {
	d := Decide(in.Now, in.StampTimeMs, in.StampMissing, in.Interval, in.Waited, in.Caller)
	switch d.Outcome {
	case OutcomeDue:
		return in.Now.Add(-time.Millisecond)
	case OutcomeNotYet, OutcomeSchedule, OutcomeIgnore:
		if d.Delta <= 0 {
			return in.Now.Add(time.Millisecond)
		}
		return in.Now.Add(d.Delta)
	default:
		return in.Now.Add(FeedPoll)
	}
}

func saturateExtra(interval, extra time.Duration) time.Duration {
	if interval < 0 {
		interval = 0
	}
	if extra <= 0 {
		return interval
	}
	if interval > time.Duration(math.MaxInt64)-extra {
		return interval
	}
	return interval + extra
}
