package metrics

import (
	"github.com/prometheus/client_golang/prometheus"

	"devshard/types"
	"devshard/user"
)

// UsageChallengeRecorder counts dispute events without identifying individual escrows or attempts.
type UsageChallengeRecorder struct {
	openings *prometheus.CounterVec
	poll     *prometheus.CounterVec
}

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

func (r *UsageChallengeRecorder) Observed(reason, stage, outcome string) {
	r.openings.WithLabelValues(reason, stage, outcome).Inc()
}

func (r *UsageChallengeRecorder) PollObserved(reason string, stage user.UsageChallengeStage, outcome types.UsageChallengeOutcome, detail, voteReason string) {
	r.poll.WithLabelValues(reason, string(stage), usageChallengePollOutcomeLabel(stage, outcome, detail), voteReason).Inc()
}
