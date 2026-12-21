package metrics

import "github.com/prometheus/client_golang/prometheus"

// ServedBindingRecorder counts Finish comparisons and challenge triggers.
type ServedBindingRecorder struct {
	bindings *prometheus.CounterVec
}

func NewServedBindingRecorder(telemetry *Metrics) *ServedBindingRecorder {
	recorder := &ServedBindingRecorder{
		bindings: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "devshard_gateway_served_bindings_total",
			Help: "Served binding events by verdict or challenge trigger. Filter by bound and mismatch to count comparisons.",
		}, []string{"model", "verdict"}),
	}
	telemetry.Register(recorder.bindings)
	return recorder
}

func (r *ServedBindingRecorder) Observed(model, verdict string) {
	if r == nil {
		return
	}
	r.bindings.WithLabelValues(metricLabel(model, labelUnknown), metricLabel(verdict, labelUnknown)).Inc()
}
