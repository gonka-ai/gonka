package metrics

import (
	"context"
	"errors"
	"testing"
	"time"

	"common/probe"
)

const hostClockDivergenceFamily = "devshard_gateway_host_clock_divergence_seconds"

var probedAt = time.Unix(1_700_000_000, 0)

func divergenceReading(key string, source probe.Kind, divergence time.Duration) probe.Result {
	return probe.Result{Key: key, Up: true, Kind: source, At: probedAt, Divergence: divergence, HasDivergence: true, DivergenceSource: source}
}

// Test flow:
//  1. Build a recorder and observe `gonka1other` and then `gonka1host`, both with a reading from the same source.
//  2. Observe `gonka1host` again with a reading from the other source.
//  3. Assert `gonka1host` exports only the new source, at the new reading, and `gonka1other` keeps its series.
func TestAHostWhoseDivergenceSourceChangesExportsOnlyTheCurrentSource(t *testing.T) {
	t.Parallel()
	testCases := []struct {
		name   string
		before probe.Kind
		after  probe.Kind
	}{
		{name: "date then clock", before: probe.KindDate, after: probe.KindClock},
		{name: "clock then date", before: probe.KindClock, after: probe.KindDate},
	}
	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()
			telemetry := New()
			recorder := NewHostPingRecorder(telemetry)
			recorder.Observe(divergenceReading("gonka1other", testCase.before, 3*time.Second))
			recorder.Observe(divergenceReading("gonka1host", testCase.before, 2*time.Second))

			recorder.Observe(divergenceReading("gonka1host", testCase.after, time.Millisecond))

			expectGauge(t, telemetry, hostClockDivergenceFamily, labels{"participant_key": "gonka1host", "source": testCase.after.String()}, 0.001)
			if stale := matching(family(t, telemetry, hostClockDivergenceFamily).GetMetric(), labels{"participant_key": "gonka1host", "source": testCase.before.String()}); stale != nil {
				t.Errorf("Observe(%s after %s) source=%s = %v, want no series", testCase.after, testCase.before, testCase.before, stale.GetGauge().GetValue())
			}
			expectGauge(t, telemetry, hostClockDivergenceFamily, labels{"participant_key": "gonka1other", "source": testCase.before.String()}, 3)
		})
	}
}

// Test flow:
//  1. Build a recorder and observe `gonka1other` and then `gonka1host`, both with a reading from the same source.
//  2. Observe `gonka1host` again with a result that carries no divergence, shaped as the prober returns it.
//  3. Assert `gonka1host` exports no divergence series and `gonka1other` keeps its own.
func TestAHostWithoutADivergenceReadingExportsNoDivergence(t *testing.T) {
	t.Parallel()
	answeredClockWithoutTimestamp := probe.Result{Key: "gonka1host", Up: true, Kind: probe.KindClock, At: probedAt, Err: errors.New("no usable clock timestamp")}
	answeredHealthWithoutDate := probe.Result{Key: "gonka1host", Up: true, Kind: probe.KindHealth, At: probedAt}
	notAnswered := probe.Result{Key: "gonka1host", Kind: probe.KindClock, At: probedAt, Err: context.DeadlineExceeded}
	testCases := []struct {
		name   string
		source probe.Kind
		next   probe.Result
	}{
		{name: "clock, then a clock answer without a usable timestamp", source: probe.KindClock, next: answeredClockWithoutTimestamp},
		{name: "clock, then a health answer without a Date header", source: probe.KindClock, next: answeredHealthWithoutDate},
		{name: "clock, then no answer", source: probe.KindClock, next: notAnswered},
		{name: "date, then a clock answer without a usable timestamp", source: probe.KindDate, next: answeredClockWithoutTimestamp},
		{name: "date, then a health answer without a Date header", source: probe.KindDate, next: answeredHealthWithoutDate},
		{name: "date, then no answer", source: probe.KindDate, next: notAnswered},
	}
	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()
			telemetry := New()
			recorder := NewHostPingRecorder(telemetry)
			recorder.Observe(divergenceReading("gonka1other", testCase.source, 3*time.Second))
			recorder.Observe(divergenceReading("gonka1host", testCase.source, time.Millisecond))

			recorder.Observe(testCase.next)

			expectSeriesCount(t, telemetry, hostClockDivergenceFamily, 1)
			expectGauge(t, telemetry, hostClockDivergenceFamily, labels{"participant_key": "gonka1other", "source": testCase.source.String()}, 3)
		})
	}
}
