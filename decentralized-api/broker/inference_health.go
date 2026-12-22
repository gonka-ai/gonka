package broker

import "time"

// A serving node is marked FAILED after inferenceHealthFailureLimit failed health checks in a row, each counted at least inferenceHealthFailureSpacing after the previous one.
const (
	inferenceHealthFailureLimit   = 3
	inferenceHealthFailureSpacing = 30 * time.Second
)

// inferenceHealthStreak is the run of failed health checks of a serving node.
type inferenceHealthStreak struct {
	failures      int
	lastCountedAt time.Time
}

// afterFailure returns the streak with a failure observed at now, which is not counted when it follows the previous one too closely.
func (s inferenceHealthStreak) afterFailure(now time.Time) inferenceHealthStreak {
	if s.failures > 0 && now.Sub(s.lastCountedAt) < inferenceHealthFailureSpacing {
		return s
	}
	return inferenceHealthStreak{failures: s.failures + 1, lastCountedAt: now}
}

// reachedLimit reports whether the node has failed often enough to be marked FAILED.
func (s inferenceHealthStreak) reachedLimit() bool {
	return s.failures >= inferenceHealthFailureLimit
}
