package app

import (
	"strings"
	"testing"

	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/stretchr/testify/require"

	"devshard/cmd/gateway/internal/logcapture"
	"devshard/cmd/gateway/journal"
	"devshard/cmd/gateway/metrics"
	"devshard/types"
	"devshard/user"
)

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
	applied := user.UsageChallengeEvent{
		EscrowID: "13", Nonce: 8, Reason: types.UsageChallengeReason_USAGE_CHALLENGE_REASON_STREAM_UNBOUND,
		Stage: user.UsageChallengeApplied,
	}

	observer.report(trigger)
	observer.report(refused)
	observer.report(applied)
	events.Flush()

	require.Equal(t, []logcapture.Entry{
		{Level: "info", Msg: "usage challenge opening", Fields: []any{"escrow", "12", "nonce", uint64(7), "reason", "empty_stream", "action", "triggered"}},
		{Level: "info", Msg: "usage challenge opening", Fields: []any{"escrow", "12", "nonce", uint64(7), "reason", "empty_stream", "action", "skipped", "outcome", "hold_unavailable"}},
		{Level: "info", Msg: "usage challenge opening", Fields: []any{"escrow", "13", "nonce", uint64(8), "reason", "stream_unbound", "action", "applied"}},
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
	report := func(stage user.UsageChallengeStage, diffNonce uint64, outcome types.UsageChallengeOutcome, cause types.UsageChallengeInconclusiveReason, detail string) {
		event := base
		event.Stage, event.DiffNonce, event.Outcome, event.VoteReason, event.Detail = stage, diffNonce, outcome, cause, detail
		observer.report(event)
	}
	trigger := base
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
# HELP devshard_gateway_served_bindings_total Total served streams checked against the Finish their host signed, by verdict.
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
