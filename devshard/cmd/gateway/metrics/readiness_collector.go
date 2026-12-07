package metrics

import (
	"maps"
	"slices"

	"github.com/prometheus/client_golang/prometheus"
)

// ReadinessSource is the reason each model is not served, empty for one that is; plain strings avoid an import cycle with api.
type ReadinessSource interface {
	ReadinessByModel() map[string]string
}

type ReadinessCollector struct {
	readiness ReadinessSource

	modelReady   *prometheus.Desc
	modelUnready *prometheus.Desc
}

func NewReadinessCollector(readiness ReadinessSource) *ReadinessCollector {
	return &ReadinessCollector{
		readiness:    readiness,
		modelReady:   gaugeDesc("devshard_gateway_model_ready", "Whether /readyz?model= answers 200 for the model.", "model"),
		modelUnready: gaugeDesc("devshard_gateway_model_unready", "1 for the reason the model is not served; no series while it is.", "model", "reason"),
	}
}

func (c *ReadinessCollector) Describe(ch chan<- *prometheus.Desc) {
	ch <- c.modelReady
	ch <- c.modelUnready
}

func (c *ReadinessCollector) Collect(ch chan<- prometheus.Metric) {
	if c.readiness == nil {
		return
	}
	byModel := c.readiness.ReadinessByModel()
	for _, model := range slices.Sorted(maps.Keys(byModel)) {
		reason := byModel[model]
		gauge(ch, c.modelReady, boolGauge(reason == readinessReasonNone), metricLabel(model, labelUnknown))
		if reason != readinessReasonNone {
			gauge(ch, c.modelUnready, boolGauge(true), metricLabel(model, labelUnknown), reason)
		}
	}
}
