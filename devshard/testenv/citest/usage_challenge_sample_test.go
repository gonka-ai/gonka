package citest

import (
	"testing"

	"devshard/testenv/citest/harness"

	"github.com/stretchr/testify/require"
)

func sampleSilentUsageCompletion(calls int, floor, groupMark int64, fetchMetrics func() string, countRequests func() int) (int, bool) {
	metrics := harness.ParseMetricsText(fetchMetrics())
	finished, ok := harness.FindMetric(metrics, "devshard_gateway_usage_challenge_poll_events_total",
		map[string]string{"reason": "stream_unbound", "stage": "finished", "outcome": "no_signed_votes"})
	if ok && finished.Value > 0 && floor >= groupMark {
		return countRequests(), true
	}
	return calls, false
}

// Test flow:
//  1. Start one request short of the three assigned and three group attempts.
//  2. Deliver the last request while fetching the completion metric.
//  3. Require a fresh count only for a positive completion in the group window.
func TestUsageChallengeSilentCompletionResamplesAfterTheLastRequest(t *testing.T) {
	t.Parallel()

	const (
		groupMark     = 100
		totalRequests = 6
		priorRequests = totalRequests - 1
		finished      = `devshard_gateway_usage_challenge_poll_events_total{reason="stream_unbound",stage="finished",outcome="no_signed_votes"} `
	)
	for _, testCase := range []struct {
		name     string
		metrics  string
		floor    int64
		complete bool
	}{
		{"finished", finished + "1", groupMark, true},
		{"before group", finished + "1", groupMark - 1, false},
		{"missing", "other_metric 1", groupMark, false},
		{"no events", finished + "0", groupMark, false},
		{"negative", finished + "-1", groupMark, false},
		{"undefined", finished + "NaN", groupMark, false},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			requests := priorRequests
			sampled := false
			calls, completed := sampleSilentUsageCompletion(requests, testCase.floor, groupMark, func() string {
				requests++
				return testCase.metrics
			}, func() int {
				sampled = true
				return requests
			})
			require.Equal(t, testCase.complete, completed)
			require.Equal(t, testCase.complete, sampled)
			if testCase.complete {
				require.Equal(t, totalRequests, calls)
			} else {
				require.Equal(t, priorRequests, calls)
			}
		})
	}
}
