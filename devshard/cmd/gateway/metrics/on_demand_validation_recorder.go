package metrics

import (
	"github.com/prometheus/client_golang/prometheus"

	"devshard/cmd/gateway/store"
)

// OnDemandValidationRecorder counts how on-demand validations end. See operations.md, "On-demand validation".
type OnDemandValidationRecorder struct {
	finished *prometheus.CounterVec
	invalid  *prometheus.CounterVec
}

func NewOnDemandValidationRecorder(telemetry *Metrics) *OnDemandValidationRecorder {
	recorder := &OnDemandValidationRecorder{
		finished: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "devshard_gateway_on_demand_validations_total",
			Help: "On-demand validations that reached a result, by result.",
		}, []string{"result"}),
		invalid: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "devshard_gateway_on_demand_validations_invalid_total",
			Help: "On-demand validations in which the asked host found the participant's answer invalid.",
		}, []string{"participant_key"}),
	}
	telemetry.Register(recorder.finished, recorder.invalid)
	return recorder
}

func (r *OnDemandValidationRecorder) Finished(result store.OnDemandState) {
	r.finished.WithLabelValues(metricLabel(string(result), labelUnknown)).Inc()
}

func (r *OnDemandValidationRecorder) Invalid(executor string) {
	r.invalid.WithLabelValues(metricLabel(executor, labelUnknown)).Inc()
}
