package metrics

import "testing"

type fixedReadiness map[string]string

func (f fixedReadiness) ReadinessByModel() map[string]string { return f }

// Test flow:
//  1. Register a `ReadinessCollector` over one served model and one with no routable escrow.
//  2. Assert each model's gauge matches and only the unserved model carries a reason series.
func TestTheReadinessCollectorReportsEachModelAndWhyItIsNotServed(t *testing.T) {
	telemetry := New()
	telemetry.Register(NewReadinessCollector(fixedReadiness{"qwen": readinessReasonNone, "kimi": "no_routable_escrow"}))

	expectGauge(t, telemetry, "devshard_gateway_model_ready", labels{"model": "qwen"}, 1)
	expectGauge(t, telemetry, "devshard_gateway_model_ready", labels{"model": "kimi"}, 0)
	expectGauge(t, telemetry, "devshard_gateway_model_unready", labels{"model": "kimi", "reason": "no_routable_escrow"}, 1)
	expectSeriesCount(t, telemetry, "devshard_gateway_model_unready", 1)
}

// Test flow:
//  1. Register a `ReadinessCollector` over a gateway that lists no model.
//  2. Assert neither family carries a series.
func TestTheReadinessCollectorIsSilentWithoutModels(t *testing.T) {
	telemetry := New()
	telemetry.Register(NewReadinessCollector(fixedReadiness{}))

	expectSeriesCount(t, telemetry, "devshard_gateway_model_ready", 0)
	expectSeriesCount(t, telemetry, "devshard_gateway_model_unready", 0)
}

// Test flow:
//  1. Register a `ReadinessCollector` with no source.
//  2. Assert the model gauge series count is zero.
func TestAReadinessCollectorWithNoSourceReportsNothing(t *testing.T) {
	telemetry := New()
	telemetry.Register(NewReadinessCollector(nil))

	expectSeriesCount(t, telemetry, "devshard_gateway_model_ready", 0)
}
