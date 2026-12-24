package loadtest

import (
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// Test flow:
// 1. Put p3 over its peer Chat budget for the whole run, as a background marker observing host_rate_limited.
// 2. Burn p3's slots as throttled and catching-up at 9m, outside its foreground challenge window, and burn one ejected; burn an honest p1 slot as throttled.
// 3. Require the throttled and catching-up burns of p3 to be left out, and its ejected burn and p1's burn to count.
func TestGhostRateLeavesOutBudgetBurnsOfTheHostOverBudget(t *testing.T) {
	in := passingInputs()
	in.Events = append(in.Events, EventRecord{ID: "budget", Case: "host-over-peer-chat-budget", Action: "marker", Target: "versiond-4",
		Params: map[string]any{"background": true, "observe": "host_rate_limited"}, StartedAt: atPtr(0), EndedAt: atPtr(10 * time.Minute)})
	excused := burnExcuse(in)

	require.True(t, excused(gatewayBurn{At: at(9 * time.Minute), Host: "p3", Reason: "participant_throttled_no_send"}))
	require.True(t, excused(gatewayBurn{At: at(9 * time.Minute), Host: "p3", Reason: "participant_catching_up_no_send"}))
	require.False(t, excused(gatewayBurn{At: at(9 * time.Minute), Host: "p3", Reason: "participant_ejected_no_send"}))
	require.False(t, excused(gatewayBurn{At: at(9 * time.Minute), Host: "p1", Reason: "participant_throttled_no_send"}))
}

// escrowEveryMinute adds an escrow sample for a new escrow every minute from 30 s on.
func escrowEveryMinute(in *InvariantInputs) {
	for i := 0; i < 10; i++ {
		in.Metrics = append(in.Metrics, MetricsSample{At: at(time.Duration(i)*time.Minute + 30*time.Second), Phase: "workload", Target: "escrow", EscrowID: fmt.Sprint(100 + i)})
	}
}

// createdBy counts the escrows escrowEveryMinute has created by offset.
func createdBy(offset time.Duration) float64 {
	return float64(min(10, max(0, (offset-30*time.Second)/time.Minute+1)))
}

// Test flow:
// 1. Create an escrow every minute, and grow versiond-2 by 20 goroutines and one validation queue for each, as every host keeps per escrow until the epoch ends.
// 2. Require goroutines and heap_slope to pass, and the host row to count the escrows created between the windows.
// 3. Grow it by 60 goroutines and twice the queue bytes per escrow instead, and require both checks to fail.
func TestInvariantTrendsAllowEachEscrowsHostRuntime(t *testing.T) {
	grow := func(goroutines, bytes float64) InvariantInputs {
		in := passingInputs()
		escrowEveryMinute(&in)
		for i := range in.Metrics {
			s := &in.Metrics[i]
			if s.Target == "versiond-2/devshardd" {
				n := createdBy(s.At.Sub(fixtureT0))
				s.Values["go_goroutines"] = 200 + goroutines*n
				s.Values["go_memstats_heap_alloc_bytes"] = float64(80<<20) + bytes*n
			}
		}
		return in
	}

	checks, report := evaluateInvariants(grow(hostValidationWorkers, hostValidationQueueBytes))
	for _, name := range []string{"no-restarts-or-resource-growth.goroutines", "no-restarts-or-resource-growth.heap_slope"} {
		check := checksNamed(t, checks, name)[0]
		require.True(t, check.Passed, "%s: actual=%s details=%s", name, check.Actual, check.Details)
	}
	for _, row := range report.Tables["no-restarts-or-resource-growth"].([]trendRow) {
		if row.Target == "versiond-2/devshardd" {
			require.Equal(t, 8, row.EscrowsCreated)
		}
	}

	checks, _ = evaluateInvariants(grow(3*hostValidationWorkers, 2*hostValidationQueueBytes))
	for _, name := range []string{"no-restarts-or-resource-growth.goroutines", "no-restarts-or-resource-growth.heap_slope"} {
		require.False(t, checksNamed(t, checks, name)[0].Passed, name)
	}
}

// Test flow:
// 1. Keep versiond-2 idle at 40 MiB until 4m, as the second replica of an HA pair before it gets traffic, then ramp it to 120 MiB by 7m and hold it there.
// 2. Require heap_slope to fail while the host finishes requests from the start: the ramp falls in its steady samples.
// 3. Count its finished requests from 4m only, and require heap_slope to pass, with the row's steady samples starting at 6m.
func TestInvariantTrendsStartAHostWhenItServes(t *testing.T) {
	idleThenServing := func(servingFrom time.Duration) InvariantInputs {
		in := passingInputs()
		for i := range in.Metrics {
			s := &in.Metrics[i]
			if s.Target != "versiond-2/devshardd" {
				continue
			}
			offset := s.At.Sub(fixtureT0)
			ramp := min(1, max(0, (offset-4*time.Minute).Minutes()/3))
			s.Values["go_memstats_heap_alloc_bytes"] = float64(40<<20) + ramp*float64(80<<20)
			served := 0.0
			if offset >= servingFrom {
				served = 1 + offset.Seconds()
			}
			s.Domain[hostServingFamily+`{reason="ok",terminal="finished"}`] = served
		}
		return in
	}

	checks, _ := evaluateInvariants(idleThenServing(0))
	require.False(t, checksNamed(t, checks, "no-restarts-or-resource-growth.heap_slope")[0].Passed)

	checks, report := evaluateInvariants(idleThenServing(4 * time.Minute))
	check := checksNamed(t, checks, "no-restarts-or-resource-growth.heap_slope")[0]
	require.True(t, check.Passed, "actual=%s details=%s", check.Actual, check.Details)
	for _, row := range report.Tables["no-restarts-or-resource-growth"].([]trendRow) {
		if row.Target == "versiond-2/devshardd" {
			require.Equal(t, "6m0s", row.SteadyFrom)
		}
	}
}

// Test flow:
// 1. Require rotation_gap_errors and max_nonce_errors to pass on a run whose requests all completed.
// 2. Answer two requests 400 unsupported model and one 503 temporarily unavailable at 3m10s, as in the gap between an escrow's deactivation and its replacement, and one 502 nonce exceeds chain max_nonce limit at 5m.
// 3. Require both checks to fail with those counts, under their own names, although the error rate stays within its bound.
func TestInvariantRotationGapAndMaxNonceErrorsFail(t *testing.T) {
	in := passingInputs()
	checks, _ := evaluateInvariants(in)
	for _, name := range []string{"error-rate-and-latency.rotation_gap_errors", "error-rate-and-latency.max_nonce_errors"} {
		check := checksNamed(t, checks, name)[0]
		require.True(t, check.Passed, "%s actual=%s details=%s", name, check.Actual, check.Details)
	}

	failed := func(offset time.Duration, status int, message string) RequestResult {
		return RequestResult{StartedAt: at(offset), Duration: time.Millisecond, Status: status, Outcome: "error", Model: "model-a", Error: fmt.Sprintf(`{"error":{"message":%q}}`, message)}
	}
	in.Requests = append(in.Requests,
		failed(3*time.Minute+10*time.Second, 400, `unsupported model "model-a"; supported models: model-b`),
		failed(3*time.Minute+10*time.Second, 400, `unsupported model "model-a"; supported models: model-b`),
		failed(3*time.Minute+11*time.Second, 503, `model "model-a" is temporarily unavailable`),
		failed(5*time.Minute, 502, "prepare: escrow 9 nonce 1695: nonce exceeds chain max_nonce limit"))
	checks, _ = evaluateInvariants(in)

	gap := checksNamed(t, checks, "error-rate-and-latency.rotation_gap_errors")[0]
	require.False(t, gap.Passed)
	require.Equal(t, "3", gap.Actual)
	require.Contains(t, gap.Details, "400=2 503=1")
	require.Contains(t, gap.Details, "model-a=3")
	overrun := checksNamed(t, checks, "error-rate-and-latency.max_nonce_errors")[0]
	require.False(t, overrun.Passed)
	require.Equal(t, "1", overrun.Actual)
	require.True(t, checksNamed(t, checks, "error-rate-and-latency.quiet_error_rate")[0].Passed)
}
