package journal

import (
	"cmp"
	"strings"
	"unicode/utf8"

	"devshard/cmd/gateway/engine"
	"devshard/cmd/gateway/filters"
	"devshard/cmd/gateway/internal/logkey"
)

// See ../docs/observability.md, "The request record". MaxLoggedErrorBytes bounds host-controlled text in a log line: a message-less HostApplicationError renders its whole payload. NoTraceID is the RequestLine.TraceID of a request that ran with tracing off, NoModel the RequestLine.Model of one refused before its body named a model.
const (
	loggedFieldSlots    = 50
	refusedFieldSlots   = 24
	MaxLoggedErrorBytes = 256
	NoTraceID           = ""
	NoModel             = ""

	cacheHitOutcome = "cache_hit"
)

// renderRequestFinished writes both shapes: the short one of a cache hit, and the record of a raced request.
func renderRequestFinished(lines logSink, line *RequestLine) {
	if line.CacheHit {
		lines.Info("request finished", withTrace([]any{logkey.Request, line.RequestID, logkey.Model, line.Model, logkey.APIKeyID, line.APIKeyID,
			logkey.Escrow, line.EscrowID, logkey.Stream, line.ClientStream, logkey.InputTokens, line.Outcome.InputTokens,
			logkey.InputTokensSource, string(cmp.Or(line.Outcome.InputTokensSource, filters.InputTokensBytesEstimate)), logkey.Outcome, cacheHitOutcome, logkey.Bytes, line.Bytes,
			logkey.Messages, line.Shape.Messages, logkey.Nodes, line.Shape.Nodes, logkey.MaxMembers, line.Shape.MaxMembers, logkey.Tools, line.Shape.Tools,
			logkey.NormalizeUS, line.NormalizeTime.Microseconds()}, line)...)
		return
	}
	fields := requestFinishedFields(line)
	if line.RaceErr != nil || line.DeliverErr != nil {
		lines.Warn("request finished", fields...)
		return
	}
	lines.Info("request finished", fields...)
}

func renderRequestThrottled(lines logSink, line *RequestLine) {
	lines.Warn("gateway limiter turned a request away", withTrace([]any{logkey.Request, line.RequestID,
		logkey.Model, line.Model, logkey.APIKeyID, line.APIKeyID, logkey.Status, line.Status, logkey.Reason, line.LimiterReason,
		logkey.InputTokens, line.InputTokens, logkey.OutputTokens, line.OutputTokens,
		logkey.Messages, line.Shape.Messages, logkey.Nodes, line.Shape.Nodes, logkey.MaxMembers, line.Shape.MaxMembers, logkey.Tools, line.Shape.Tools,
		logkey.NormalizeUS, line.NormalizeTime.Microseconds()}, line)...)
}

func renderRequestRefused(lines logSink, line *RequestLine) {
	fields := make([]any, 0, refusedFieldSlots)
	fields = append(fields, logkey.Request, line.RequestID)
	if line.Model != NoModel {
		fields = append(fields, logkey.Model, line.Model)
	}
	fields = append(fields, logkey.APIKeyID, line.APIKeyID, logkey.Status, line.Status, logkey.Reason, line.RefusalReason)
	fields = appendShape(fields, line.Shape)
	fields = append(fields, logkey.NormalizeUS, line.NormalizeTime.Microseconds())
	lines.Warn("request refused", withTrace(fields, line)...)
}

func renderRequestBodyUnread(lines logSink, line *RequestLine) {
	lines.Warn("request body not received: connection closed", withTrace([]any{logkey.Request, line.RequestID, logkey.APIKeyID, line.APIKeyID,
		logkey.Status, line.Status, logkey.Error, loggedError(line.BodyErr)}, line)...)
}

// renderReplyNotCached names a truncated answer, which nothing else does. See docs/observability.md, "Lines that mean something happened".
func renderReplyNotCached(lines logSink, line *RequestLine) {
	lines.Warn("a host stopped mid-answer: reply served, not cached", withTrace([]any{logkey.Request, line.RequestID,
		logkey.Model, line.Model, logkey.Escrow, line.EscrowID}, line)...)
}

// requestFinishedFields builds the line in a slice reserved for the widest one a finished request can carry.
func requestFinishedFields(line *RequestLine) []any {
	fields := make([]any, 0, loggedFieldSlots)
	fields = append(fields, logkey.Request, line.RequestID, logkey.Model, line.Model, logkey.APIKeyID, line.APIKeyID)
	if line.EscrowID != "" {
		fields = append(fields, logkey.Escrow, line.EscrowID)
	}
	fields = append(fields,
		logkey.Stream, line.ClientStream,
		logkey.InputTokens, line.Outcome.InputTokens,
		logkey.InputTokensSource, string(cmp.Or(line.Outcome.InputTokensSource, filters.InputTokensBytesEstimate)),
		logkey.OutputTokens, winnerOutputTokens(line.Outcome),
	)
	fields = appendShape(fields, line.Shape)
	fields = append(fields, logkey.NormalizeUS, line.NormalizeTime.Microseconds())
	fields = appendHosts(fields, line.Outcome)
	fields = append(fields,
		logkey.Outcome, line.Verdict,
		logkey.Bytes, line.Bytes,
		logkey.Terminated, line.Terminated,
		logkey.DurationMS, line.Elapsed.Milliseconds(),
	)
	if nonceFinished, crowned := line.Outcome.WinnerNonceFinished(); crowned {
		fields = append(fields, logkey.NonceFinished, nonceFinished)
	}
	if offsetMS, roundTripMS, stamped := hostClockOffset(line.Outcome); stamped {
		fields = append(fields, logkey.HostClockOffsetMS, offsetMS, logkey.HostReceiptMS, roundTripMS)
	}
	if line.RaceErr != nil {
		fields = append(fields, logkey.Error, loggedError(line.RaceErr))
	}
	if line.DeliverErr != nil {
		fields = append(fields, logkey.DeliverError, loggedError(line.DeliverErr))
	}
	return withTrace(fields, line)
}

func appendShape(fields []any, shape filters.Shape) []any {
	return append(fields, logkey.Messages, shape.Messages, logkey.Nodes, shape.Nodes, logkey.MaxMembers, shape.MaxMembers, logkey.Tools, shape.Tools)
}

func withTrace(fields []any, line *RequestLine) []any {
	if line.TraceID == NoTraceID {
		return fields
	}
	return append(fields, logkey.RequestID, line.RequestID, logkey.TraceID, line.TraceID)
}

func hostClockOffset(outcome engine.RaceOutcome) (offsetMS, roundTripMS int64, stamped bool) {
	winner := outcome.Winner()
	if winner == nil {
		return 0, 0, false
	}
	offset, measured := engine.ClockOffset(*winner)
	if !measured {
		return 0, 0, false
	}
	return offset.Milliseconds(), winner.ReceiptTime.Sub(winner.SendTime).Milliseconds(), true
}

// appendHosts names the crowned host, every host tried when nobody was crowned, and neither when no attempt ran. See README.md, "Absent subjects are omitted".
func appendHosts(fields []any, outcome engine.RaceOutcome) []any {
	if winner := outcome.Winner(); winner != nil {
		return append(fields, logkey.Host, logkey.ShortHost(winner.Participant))
	}
	tried := make([]string, 0, len(outcome.Attempts))
	for _, attempt := range outcome.Attempts {
		if short := logkey.ShortHost(attempt.Participant); short != "" {
			tried = append(tried, short)
		}
	}
	if len(tried) == 0 {
		return fields
	}
	return append(fields, logkey.Hosts, strings.Join(tried, ","))
}

// winnerOutputTokens is what the client actually received, which a measured output rate is computed from.
func winnerOutputTokens(outcome engine.RaceOutcome) int64 {
	if winner := outcome.Winner(); winner != nil {
		return winner.UsageCompletionTokens
	}
	return 0
}

// loggedError cuts host-controlled text on a rune boundary. See docs/observability.md, "The request record".
func loggedError(err error) string {
	text := err.Error()
	if len(text) <= MaxLoggedErrorBytes {
		return text
	}
	cut := MaxLoggedErrorBytes
	for cut > 0 && !utf8.RuneStart(text[cut]) {
		cut--
	}
	return text[:cut] + "…(truncated)"
}
