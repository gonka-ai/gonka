package metrics

import (
	"github.com/prometheus/client_golang/prometheus"

	"devshard/user"
)

// UsageChallengeRecorder counts dispute events without identifying individual escrows or attempts.
type UsageChallengeRecorder struct {
	openings *prometheus.CounterVec
	poll     *prometheus.CounterVec
}

// NewUsageChallengeRecorder registers opening and poll counters.
func NewUsageChallengeRecorder(telemetry *Metrics) *UsageChallengeRecorder {
	recorder := &UsageChallengeRecorder{
		openings: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "devshard_gateway_usage_challenge_openings_total",
			Help: "Gateway usage challenge opening events by reason, stage and outcome.",
		}, []string{"reason", "stage", "outcome"}),
		poll: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "devshard_gateway_usage_challenge_poll_events_total",
			Help: "Gateway usage challenge poll events by reason, stage, outcome and vote reason.",
		}, []string{"reason", "stage", "outcome", "vote_reason"}),
	}
	telemetry.Register(recorder.openings, recorder.poll)
	return recorder
}

// Observed counts one opening event.
func (r *UsageChallengeRecorder) Observed(event user.UsageChallengeEvent) {
	r.openings.WithLabelValues(string(UsageChallengeReasonLabel(event.Reason)), string(event.Stage), usageChallengeDetailLabel(event.Detail)).Inc()
}

// PollObserved counts one poll event without exposing free-form details.
func (r *UsageChallengeRecorder) PollObserved(event user.UsageChallengeEvent) {
	outcome := usageChallengePollOutcomeLabel(event.Stage, event.Outcome, event.Detail)
	r.poll.WithLabelValues(string(UsageChallengeReasonLabel(event.Reason)), string(event.Stage), outcome, string(UsageChallengeVoteReasonLabel(event.VoteReason))).Inc()
}
