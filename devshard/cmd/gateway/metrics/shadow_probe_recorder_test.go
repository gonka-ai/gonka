package metrics

import (
	"testing"
	"time"
)

// Test flow:
//  1. Build a `ShadowProbeRecorder` and record one answered streamed probe, one answered probe with no streamed byte and one unanswered probe for the same participant and model, and one unanswered probe on another model.
//  2. Assert the probe counter counts each outcome and model separately, the first-token histogram holds only the streamed probe, the duration histogram both answered ones, and the output tokens are summed.
func TestTheShadowProbeRecorderSeparatesOutcomesAndTimings(t *testing.T) {
	telemetry := New()
	recorder := NewShadowProbeRecorder(telemetry)

	recorder.ShadowProbeAnswered("gonka1shadow", "qwen", "served", true, 300*time.Millisecond, time.Second, 5)
	recorder.ShadowProbeAnswered("gonka1shadow", "qwen", "served", false, 0, 2*time.Second, 7)
	recorder.ShadowProbeUnanswered("gonka1shadow", "qwen", "failed")
	recorder.ShadowProbeUnanswered("gonka1shadow", "other", "failed")

	expectCounter(t, telemetry, "devshard_gateway_shadow_probes_total", labels{"participant": "gonka1shadow", "model": "qwen", "outcome": "served"}, 2)
	expectCounter(t, telemetry, "devshard_gateway_shadow_probes_total", labels{"participant": "gonka1shadow", "model": "qwen", "outcome": "failed"}, 1)
	expectCounter(t, telemetry, "devshard_gateway_shadow_probes_total", labels{"participant": "gonka1shadow", "model": "other", "outcome": "failed"}, 1)
	expectCounter(t, telemetry, "devshard_gateway_shadow_probe_output_tokens_total", labels{"participant": "gonka1shadow", "model": "qwen"}, 12)
	expectHistogram(t, telemetry, "devshard_gateway_shadow_probe_first_token_seconds", labels{"participant": "gonka1shadow", "model": "qwen"}, 1, 0.3)
	expectHistogram(t, telemetry, "devshard_gateway_shadow_probe_duration_seconds", labels{"participant": "gonka1shadow", "model": "qwen"}, 2, 3)
}

// Test flow:
//  1. Build a `ShadowProbeRecorder`, set the owed-vote count of one model to 5 and then to 2, and record two refusals at the cap on it and one on another model.
//  2. Assert the gauge holds the last count for the model and the refusal counter counts each model separately.
func TestTheShadowProbeRecorderReportsOwedVotesAndRefusalsPerModel(t *testing.T) {
	telemetry := New()
	recorder := NewShadowProbeRecorder(telemetry)

	recorder.ShadowVotesOwed("qwen", 5)
	recorder.ShadowVotesOwed("qwen", 2)
	recorder.ShadowVoteBacklogRefused("qwen")
	recorder.ShadowVoteBacklogRefused("qwen")
	recorder.ShadowVoteBacklogRefused("other")

	expectGauge(t, telemetry, "devshard_gateway_shadow_owed_votes", labels{"model": "qwen"}, 2)
	expectCounter(t, telemetry, "devshard_gateway_shadow_vote_backlog_refusals_total", labels{"model": "qwen"}, 2)
	expectCounter(t, telemetry, "devshard_gateway_shadow_vote_backlog_refusals_total", labels{"model": "other"}, 1)
}
