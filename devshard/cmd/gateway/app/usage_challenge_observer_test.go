package app

import (
	"strings"
	"testing"

	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/stretchr/testify/require"

	"devshard/cmd/gateway/internal/logcapture"
	"devshard/cmd/gateway/internal/logkey"
	"devshard/cmd/gateway/journal"
	"devshard/cmd/gateway/metrics"
	"devshard/types"
	"devshard/user"
)

// Test flow:
//  1. Report a trigger, a refusal and a committed opening.
//  2. Check the journal diff nonce and the opening counters.
func TestUsageChallengeOpeningReportsItsTriggerAndOutcome(t *testing.T) {
	lines := &logcapture.Recorder{}
	events := journal.New(journal.Settings{Lines: lines})
	t.Cleanup(func() { require.NoError(t, events.Close()) })
	telemetry := metrics.New()
	observer := usageChallengeObservations{recorder: metrics.NewUsageChallengeRecorder(telemetry), events: events}
	trigger := user.UsageChallengeEvent{
		EscrowID: "12", Nonce: 7, Reason: types.UsageChallengeReason_USAGE_CHALLENGE_REASON_EMPTY_STREAM,
		Stage: user.UsageChallengeTriggered,
	}
	refused := trigger
	refused.Stage = user.UsageChallengeSkipped
	refused.Detail = "hold_unavailable"
	const openingDiff = uint64(9)
	applied := user.UsageChallengeEvent{
		EscrowID: "13", Nonce: 8, Reason: types.UsageChallengeReason_USAGE_CHALLENGE_REASON_STREAM_UNBOUND,
		Stage: user.UsageChallengeApplied, DiffNonce: openingDiff,
	}

	observer.report(trigger)
	observer.report(refused)
	observer.report(applied)
	events.Flush()

	require.Equal(t, []logcapture.Entry{
		{Level: "info", Msg: "usage challenge opening", Fields: []any{"escrow", "12", "nonce", uint64(7), "reason", "empty_stream", "action", "triggered"}},
		{Level: "info", Msg: "usage challenge opening", Fields: []any{"escrow", "12", "nonce", uint64(7), "reason", "empty_stream", "action", "skipped", "outcome", "hold_unavailable"}},
		{Level: "info", Msg: "usage challenge opening", Fields: []any{"escrow", "13", "nonce", uint64(8), "reason", "stream_unbound", "action", "applied", "diff_nonce", openingDiff}},
	}, lines.All())
	const expected = `
# HELP devshard_gateway_usage_challenge_openings_total Gateway usage challenge opening events by reason, stage and outcome.
# TYPE devshard_gateway_usage_challenge_openings_total counter
devshard_gateway_usage_challenge_openings_total{outcome="",reason="empty_stream",stage="triggered"} 1
devshard_gateway_usage_challenge_openings_total{outcome="",reason="stream_unbound",stage="applied"} 1
devshard_gateway_usage_challenge_openings_total{outcome="hold_unavailable",reason="empty_stream",stage="skipped"} 1
`
	require.NoError(t, testutil.GatherAndCompare(telemetry.Registry(), strings.NewReader(expected), "devshard_gateway_usage_challenge_openings_total"))
}

// Test flow:
//  1. Report each byte trigger and the end of its dispute.
//  2. Check the journal evidence and the opening, binding and poll labels.
func TestUsageChallengeByteReasonsAppearInJournalAndMetrics(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name                string
		reason              types.UsageChallengeReason
		label               string
		claimed, tokenBound uint64
	}{
		{"output_above_bytes", types.UsageChallengeReason_USAGE_CHALLENGE_REASON_OUTPUT_ABOVE_BYTES, "output_above_bytes", 37, 36},
		{"input_above_bytes", types.UsageChallengeReason_USAGE_CHALLENGE_REASON_INPUT_ABOVE_BYTES, "input_above_bytes", 457, 456},
		{"unmeasured", types.UsageChallengeReason_USAGE_CHALLENGE_REASON_UNMEASURED, "unmeasured", 0, 0},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			lines := &logcapture.Recorder{}
			events := journal.New(journal.Settings{Lines: lines})
			t.Cleanup(func() { require.NoError(t, events.Close()) })
			telemetry := metrics.New()
			observer := usageChallengeObservations{
				recorder: metrics.NewUsageChallengeRecorder(telemetry),
				bindings: metrics.NewServedBindingRecorder(telemetry),
				events:   events,
			}
			event := user.UsageChallengeEvent{
				EscrowID: "8", Nonce: 2, Model: "llama", Reason: testCase.reason,
				HasEvidence: true, ClaimedTokens: testCase.claimed, TokenBound: testCase.tokenBound,
			}
			event.Stage = user.UsageChallengeTriggered
			observer.report(event)
			event.Stage = user.UsageChallengeFinished
			event.Detail = "cpu_closed"
			observer.report(event)
			events.Flush()

			entries := lines.All()
			require.Len(t, entries, 2)
			require.Equal(t, "usage challenge opening", entries[0].Msg)
			require.Equal(t, "usage challenge poll", entries[1].Msg)
			for _, entry := range entries {
				require.Equal(t, testCase.label, logcapture.Field(entry, logkey.Reason), "journal reason label")
			}
			if testCase.claimed != 0 {
				require.Equal(t, testCase.claimed, logcapture.Field(entries[0], logkey.ClaimedTokens), "signed token claim in the opening line")
				require.Equal(t, testCase.tokenBound, logcapture.Field(entries[0], logkey.TokenBound), "compared token bound in the opening line")
			} else {
				require.Nil(t, logcapture.Field(entries[0], logkey.ClaimedTokens))
				require.Nil(t, logcapture.Field(entries[0], logkey.TokenBound))
			}
			require.Nil(t, logcapture.Field(entries[1], logkey.ClaimedTokens))
			require.Nil(t, logcapture.Field(entries[1], logkey.TokenBound))
			const expected = `
# HELP devshard_gateway_served_bindings_total Served binding events by verdict or challenge trigger. Filter by bound and mismatch to count comparisons.
# TYPE devshard_gateway_served_bindings_total counter
devshard_gateway_served_bindings_total{model="llama",verdict="REASON"} 1
# HELP devshard_gateway_usage_challenge_openings_total Gateway usage challenge opening events by reason, stage and outcome.
# TYPE devshard_gateway_usage_challenge_openings_total counter
devshard_gateway_usage_challenge_openings_total{outcome="",reason="REASON",stage="triggered"} 1
# HELP devshard_gateway_usage_challenge_poll_events_total Gateway usage challenge poll events by reason, stage, outcome and vote reason.
# TYPE devshard_gateway_usage_challenge_poll_events_total counter
devshard_gateway_usage_challenge_poll_events_total{outcome="cpu_closed",reason="REASON",stage="finished",vote_reason=""} 1
`
			want := strings.ReplaceAll(expected, "REASON", testCase.label)
			require.NoError(t, testutil.GatherAndCompare(telemetry.Registry(), strings.NewReader(want),
				"devshard_gateway_served_bindings_total", "devshard_gateway_usage_challenge_openings_total", "devshard_gateway_usage_challenge_poll_events_total"))
		})
	}
}

// Test flow:
//  1. Report a trigger, votes and terminal dispositions.
//  2. Compare journal evidence and independently gathered event counters.
func TestUsageChallengePollEventsKeepCPUOutcomesSeparateFromOpeningsAndTimeouts(t *testing.T) {
	lines := &logcapture.Recorder{}
	events := journal.New(journal.Settings{Lines: lines})
	telemetry := metrics.New()
	observer := usageChallengeObservations{
		recorder: metrics.NewUsageChallengeRecorder(telemetry),
		bindings: metrics.NewServedBindingRecorder(telemetry),
		events:   events,
	}
	base := user.UsageChallengeEvent{
		EscrowID: "8", Nonce: 2, Reason: types.UsageChallengeReason_USAGE_CHALLENGE_REASON_STREAM_UNBOUND,
	}
	report := func(stage user.UsageChallengeStage, diffNonce uint64, outcome types.UsageChallengeOutcome, cause types.UsageChallengeInconclusiveReason, detail user.UsageChallengeDetail) {
		event := base
		event.Stage, event.DiffNonce, event.Outcome, event.VoteReason, event.Detail = stage, diffNonce, outcome, cause, detail
		observer.report(event)
	}
	trigger := base
	trigger.HasEvidence = true
	trigger.Stage, trigger.Model, trigger.DeclaredOutputTokens, trigger.StreamHashes = user.UsageChallengeTriggered, "llama", 17, 1
	observer.report(trigger)
	report(user.UsageChallengeAnswered, 5, types.UsageChallengeOutcome_USAGE_CHALLENGE_OUTCOME_INCONCLUSIVE_VERIFIER, 0, "")
	report(user.UsageChallengeInconclusive, 5, types.UsageChallengeOutcome_USAGE_CHALLENGE_OUTCOME_INCONCLUSIVE_VERIFIER, types.UsageChallengeInconclusiveReason_USAGE_CHALLENGE_INCONCLUSIVE_REASON_VERIFIER_FETCH, "")
	report(user.UsageChallengeBatch, 8, 0, 0, "invalidated")
	report(user.UsageChallengeHistory, 9, 0, 0, "")
	report(user.UsageChallengeFinished, 0, 0, 0, "cpu_closed")
	report(user.UsageChallengeRefused, 0, 0, 0, "nonce_cap_reached")
	report(user.UsageChallengeRefused, 0, types.UsageChallengeOutcome_USAGE_CHALLENGE_OUTCOME_VALID, 0, "inference_sealed")
	require.NoError(t, events.Close())

	require.Equal(t, []logcapture.Entry{
		{Level: "info", Msg: "usage challenge opening", Fields: []any{"escrow", "8", "nonce", uint64(2), "reason", "stream_unbound", "action", "triggered", "output_tokens", uint64(17), "stream_hashes", 1}},
		{Level: "info", Msg: "usage challenge poll", Fields: []any{"escrow", "8", "nonce", uint64(2), "reason", "stream_unbound", "action", "answered", "diff_nonce", uint64(5), "outcome", "inconclusive_verifier"}},
		{Level: "info", Msg: "usage challenge poll", Fields: []any{"escrow", "8", "nonce", uint64(2), "reason", "stream_unbound", "action", "inconclusive", "diff_nonce", uint64(5), "outcome", "inconclusive_verifier", "vote_reason", "verifier_fetch"}},
		{Level: "info", Msg: "usage challenge poll", Fields: []any{"escrow", "8", "nonce", uint64(2), "reason", "stream_unbound", "action", "batch", "diff_nonce", uint64(8), "outcome", "invalidated"}},
		{Level: "info", Msg: "usage challenge poll", Fields: []any{"escrow", "8", "nonce", uint64(2), "reason", "stream_unbound", "action", "history", "diff_nonce", uint64(9)}},
		{Level: "info", Msg: "usage challenge poll", Fields: []any{"escrow", "8", "nonce", uint64(2), "reason", "stream_unbound", "action", "finished", "outcome", "cpu_closed"}},
		{Level: "info", Msg: "usage challenge poll", Fields: []any{"escrow", "8", "nonce", uint64(2), "reason", "stream_unbound", "action", "refused", "outcome", "nonce_cap_reached"}},
		{Level: "info", Msg: "usage challenge poll", Fields: []any{"escrow", "8", "nonce", uint64(2), "reason", "stream_unbound", "action", "refused", "outcome", "valid", "detail", "inference_sealed"}},
	}, lines.All())
	const expected = `
# HELP devshard_gateway_served_bindings_total Served binding events by verdict or challenge trigger. Filter by bound and mismatch to count comparisons.
# TYPE devshard_gateway_served_bindings_total counter
devshard_gateway_served_bindings_total{model="llama",verdict="stream_unbound"} 1
# HELP devshard_gateway_usage_challenge_openings_total Gateway usage challenge opening events by reason, stage and outcome.
# TYPE devshard_gateway_usage_challenge_openings_total counter
devshard_gateway_usage_challenge_openings_total{outcome="",reason="stream_unbound",stage="triggered"} 1
# HELP devshard_gateway_usage_challenge_poll_events_total Gateway usage challenge poll events by reason, stage, outcome and vote reason.
# TYPE devshard_gateway_usage_challenge_poll_events_total counter
devshard_gateway_usage_challenge_poll_events_total{outcome="",reason="stream_unbound",stage="history",vote_reason=""} 1
devshard_gateway_usage_challenge_poll_events_total{outcome="cpu_closed",reason="stream_unbound",stage="finished",vote_reason=""} 1
devshard_gateway_usage_challenge_poll_events_total{outcome="inconclusive_verifier",reason="stream_unbound",stage="answered",vote_reason=""} 1
devshard_gateway_usage_challenge_poll_events_total{outcome="inconclusive_verifier",reason="stream_unbound",stage="inconclusive",vote_reason="verifier_fetch"} 1
devshard_gateway_usage_challenge_poll_events_total{outcome="inference_sealed",reason="stream_unbound",stage="refused",vote_reason=""} 1
devshard_gateway_usage_challenge_poll_events_total{outcome="invalidated",reason="stream_unbound",stage="batch",vote_reason=""} 1
devshard_gateway_usage_challenge_poll_events_total{outcome="nonce_cap_reached",reason="stream_unbound",stage="refused",vote_reason=""} 1
`
	require.NoError(t, testutil.GatherAndCompare(telemetry.Registry(), strings.NewReader(expected),
		"devshard_gateway_served_bindings_total", "devshard_gateway_usage_challenge_openings_total", "devshard_gateway_usage_challenge_poll_events_total"))
}

// Test flow:
//  1. Report each inconclusive reason with its signed outcome.
//  2. Compare the journal and metric labels against the expected reason and outcome strings.
func TestUsageChallengeRenderReasonsAppearInJournalAndMetrics(t *testing.T) {
	t.Parallel()
	for _, testCase := range []struct {
		reason      types.UsageChallengeInconclusiveReason
		label       string
		wantOutcome string
	}{
		{types.UsageChallengeInconclusiveReason_USAGE_CHALLENGE_INCONCLUSIVE_REASON_NO_RENDER, "no_render", "inconclusive_verifier"},
		{types.UsageChallengeInconclusiveReason_USAGE_CHALLENGE_INCONCLUSIVE_REASON_RENDER_BUSY, "render_busy", "inconclusive_verifier"},
		{types.UsageChallengeInconclusiveReason_USAGE_CHALLENGE_INCONCLUSIVE_REASON_RENDER_UNAVAILABLE, "render_unavailable", "inconclusive_verifier"},
		{types.UsageChallengeInconclusiveReason_USAGE_CHALLENGE_INCONCLUSIVE_REASON_RENDER_AMBIGUOUS, "render_ambiguous", "inconclusive_verifier"},
		{types.UsageChallengeInconclusiveReason_USAGE_CHALLENGE_INCONCLUSIVE_REASON_RENDER_FAILED, "render_failed", "inconclusive_verifier"},
		{types.UsageChallengeInconclusiveReason_USAGE_CHALLENGE_INCONCLUSIVE_REASON_TRUNCATED_TOOL_ARGUMENT, "truncated_tool_argument", "inconclusive_record"},
		{types.UsageChallengeInconclusiveReason_USAGE_CHALLENGE_INCONCLUSIVE_REASON_ALLOWANCE_UNAVAILABLE, "allowance_unavailable", "inconclusive_verifier"},
	} {
		t.Run(testCase.label, func(t *testing.T) {
			lines := &logcapture.Recorder{}
			events := journal.New(journal.Settings{Lines: lines})
			t.Cleanup(func() { require.NoError(t, events.Close()) })
			telemetry := metrics.New()
			observer := usageChallengeObservations{recorder: metrics.NewUsageChallengeRecorder(telemetry), events: events}
			outcome := types.UsageChallengeOutcome_USAGE_CHALLENGE_OUTCOME_INCONCLUSIVE_VERIFIER
			if testCase.reason == types.UsageChallengeInconclusiveReason_USAGE_CHALLENGE_INCONCLUSIVE_REASON_TRUNCATED_TOOL_ARGUMENT {
				outcome = types.UsageChallengeOutcome_USAGE_CHALLENGE_OUTCOME_INCONCLUSIVE_RECORD
			}
			observer.report(user.UsageChallengeEvent{
				EscrowID: "8", Nonce: 2, DiffNonce: 5, Stage: user.UsageChallengeInconclusive,
				Reason:  types.UsageChallengeReason_USAGE_CHALLENGE_REASON_STREAM_UNBOUND,
				Outcome: outcome, VoteReason: testCase.reason,
			})
			events.Flush()

			entries := lines.All()
			require.Len(t, entries, 1)
			require.Equal(t, testCase.wantOutcome, logcapture.Field(entries[0], logkey.Outcome), "journal must name the signed outcome")
			require.Equal(t, testCase.label, logcapture.Field(entries[0], logkey.VoteReason), "journal must name the signed render reason")
			const expected = `
# HELP devshard_gateway_usage_challenge_poll_events_total Gateway usage challenge poll events by reason, stage, outcome and vote reason.
# TYPE devshard_gateway_usage_challenge_poll_events_total counter
devshard_gateway_usage_challenge_poll_events_total{outcome="OUTCOME",reason="stream_unbound",stage="inconclusive",vote_reason="REASON"} 1
`
			want := strings.NewReplacer("OUTCOME", testCase.wantOutcome, "REASON", testCase.label).Replace(expected)
			require.NoError(t, testutil.GatherAndCompare(telemetry.Registry(), strings.NewReader(want), "devshard_gateway_usage_challenge_poll_events_total"))
		})
	}
}

// Test flow:
//  1. Report refusals with and without a verifier.
//  2. Check that only the journal identifies the verifier.
func TestUsageChallengeRPCRefusalLogsVerifierWithoutMetricLabel(t *testing.T) {
	lines := &logcapture.Recorder{}
	events := journal.New(journal.Settings{Lines: lines})
	t.Cleanup(func() { require.NoError(t, events.Close()) })
	telemetry := metrics.New()
	observer := usageChallengeObservations{recorder: metrics.NewUsageChallengeRecorder(telemetry), events: events}
	refused := user.UsageChallengeEvent{
		EscrowID: "8", Nonce: 2, Reason: types.UsageChallengeReason_USAGE_CHALLENGE_REASON_STREAM_UNBOUND,
		Stage: user.UsageChallengeRefused, Detail: "rpc_unimplemented", Verifier: "gonka-verifier-address",
	}
	observer.report(refused)
	refused.Detail, refused.Verifier = "nonce_cap_reached", ""
	observer.report(refused)
	events.Flush()

	require.Equal(t, []logcapture.Entry{
		{Level: "info", Msg: "usage challenge poll", Fields: []any{"escrow", "8", "nonce", uint64(2), "reason", "stream_unbound", "action", "refused", "outcome", "rpc_unimplemented", "host", "gonka-verifier-address"}},
		{Level: "info", Msg: "usage challenge poll", Fields: []any{"escrow", "8", "nonce", uint64(2), "reason", "stream_unbound", "action", "refused", "outcome", "nonce_cap_reached"}},
	}, lines.All())
	const expected = `
# HELP devshard_gateway_usage_challenge_poll_events_total Gateway usage challenge poll events by reason, stage, outcome and vote reason.
# TYPE devshard_gateway_usage_challenge_poll_events_total counter
devshard_gateway_usage_challenge_poll_events_total{outcome="nonce_cap_reached",reason="stream_unbound",stage="refused",vote_reason=""} 1
devshard_gateway_usage_challenge_poll_events_total{outcome="rpc_unimplemented",reason="stream_unbound",stage="refused",vote_reason=""} 1
`
	require.NoError(t, testutil.GatherAndCompare(telemetry.Registry(), strings.NewReader(expected), "devshard_gateway_usage_challenge_poll_events_total"))
}

// Test flow:
//  1. Report a trigger with zero counts and one without evidence.
//  2. Verify that the journal includes both counts only for the observed stream.
func TestEmptyStreamEvidenceIsDistinctFromMissingEvidence(t *testing.T) {
	t.Parallel()
	lines := &logcapture.Recorder{}
	events := journal.New(journal.Settings{Lines: lines})
	observer := usageChallengeObservations{recorder: metrics.NewUsageChallengeRecorder(metrics.New()), events: events}
	trigger := user.UsageChallengeEvent{
		Reason: types.UsageChallengeReason_USAGE_CHALLENGE_REASON_EMPTY_STREAM,
		Stage:  user.UsageChallengeTriggered, HasEvidence: true,
	}
	observer.report(trigger)
	trigger.HasEvidence = false
	observer.report(trigger)
	require.NoError(t, events.Close())
	entries := lines.All()
	require.Len(t, entries, 2)
	require.Equal(t, append(entries[1].Fields, "output_tokens", uint64(0), "stream_hashes", 0), entries[0].Fields)
}

// Test flow:
//  1. Report two unrelated diagnostics and unknown protocol values.
//  2. Check that neither detail produces a new series and that unknown values stay distinct from absence.
func TestChallengeCountersBoundUnknownLabels(t *testing.T) {
	t.Parallel()
	const unknownValue = -1
	telemetry := metrics.New()
	events := journal.New(journal.Settings{Lines: &logcapture.Recorder{}})
	observer := usageChallengeObservations{recorder: metrics.NewUsageChallengeRecorder(telemetry), events: events}
	for _, diagnostic := range []user.UsageChallengeDetail{"first diagnostic", "second diagnostic"} {
		observer.report(user.UsageChallengeEvent{Stage: user.UsageChallengeSkipped, Reason: unknownValue, Detail: diagnostic})
		observer.report(user.UsageChallengeEvent{Stage: user.UsageChallengeRefused, Reason: unknownValue, Detail: diagnostic})
	}
	observer.report(user.UsageChallengeEvent{Stage: user.UsageChallengeAnswered, Outcome: unknownValue, VoteReason: unknownValue, Reason: unknownValue})
	require.NoError(t, events.Close())
	const expected = `
# HELP devshard_gateway_usage_challenge_openings_total Gateway usage challenge opening events by reason, stage and outcome.
# TYPE devshard_gateway_usage_challenge_openings_total counter
devshard_gateway_usage_challenge_openings_total{outcome="other",reason="unknown",stage="skipped"} 2
# HELP devshard_gateway_usage_challenge_poll_events_total Gateway usage challenge poll events by reason, stage, outcome and vote reason.
# TYPE devshard_gateway_usage_challenge_poll_events_total counter
devshard_gateway_usage_challenge_poll_events_total{outcome="other",reason="unknown",stage="refused",vote_reason=""} 2
devshard_gateway_usage_challenge_poll_events_total{outcome="unknown",reason="unknown",stage="answered",vote_reason="unknown"} 1
`
	require.NoError(t, testutil.GatherAndCompare(telemetry.Registry(), strings.NewReader(expected),
		"devshard_gateway_usage_challenge_openings_total", "devshard_gateway_usage_challenge_poll_events_total"))
}
