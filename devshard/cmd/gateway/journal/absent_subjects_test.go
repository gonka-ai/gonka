package journal

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"devshard/cmd/gateway/engine"
	"devshard/cmd/gateway/filters"
	"devshard/cmd/gateway/internal/logcapture"
	"devshard/cmd/gateway/scheduler"
)

const (
	hostAlpha = "gonka1aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	hostBravo = "gonka1bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
)

// Test flow:
//  1. Build a journal with a `logcapture.Recorder`.
//  2. Finish a request whose race failed before any escrow was picked (`RaceErr` is `ErrAllAttemptsFailed`).
//  3. Flush the journal.
//  4. Assert the logged "request finished" line carries no escrow and no host field.
func TestARequestThatReachedNoEscrowNamesNoEscrowAndNoHost(t *testing.T) {
	lines := &logcapture.Recorder{}
	events := newJournal(t, Settings{Lines: lines})

	events.RequestFinished(RequestLine{
		APIKeyID:  "acf99d94",
		RequestID: "request-1", Model: "qwen", ClientStream: true,
		Outcome: engine.RaceOutcome{Model: "qwen"},
		Verdict: "failed_before_first_byte", Elapsed: time.Second, RaceErr: engine.ErrAllAttemptsFailed,
	})
	events.Flush()

	lines.RequireLine(t, logcapture.Entry{Level: "warn", Msg: "request finished", Fields: []any{
		"request", "request-1", "model", "qwen", "api_key_id", "acf99d94", "stream", true,
		"input_tokens", uint64(0), "input_tokens_source", string(filters.InputTokensBytesEstimate), "output_tokens", int64(0), "messages", 0, "nodes", 0, "max_members", 0, "tools", 0, "normalize_us", int64(0),
		"outcome", "failed_before_first_byte", "bytes", int64(0), "terminated", false, "duration_ms", int64(1000),
		"error", "every attempt failed",
	}})
	require.Len(t, lines.All(), 1)
}

// Test flow:
//  1. Build a journal with a `logcapture.Recorder`.
//  2. Finish a request whose outcome tried `hostAlpha` and `hostBravo` but crowned no winner.
//  3. Flush the journal.
//  4. Assert the logged "request finished" line names every host tried, keyed as "hosts".
func TestARequestNobodyWonNamesEveryHostItTried(t *testing.T) {
	lines := &logcapture.Recorder{}
	events := newJournal(t, Settings{Lines: lines})

	events.RequestFinished(RequestLine{
		APIKeyID:  "acf99d94",
		RequestID: "request-2", Model: "qwen", EscrowID: "escrow-1", ClientStream: true,
		Outcome: engine.RaceOutcome{Model: "qwen", InputTokens: 12, Attempts: []engine.AttemptOutcome{
			{Participant: hostAlpha, Nonce: 5},
			{Participant: hostBravo, Nonce: 6},
		}},
		Verdict: "failed_before_first_byte", Elapsed: 2 * time.Second, RaceErr: engine.ErrAllAttemptsFailed,
	})
	events.Flush()

	lines.RequireLine(t, logcapture.Entry{Level: "warn", Msg: "request finished", Fields: []any{
		"request", "request-2", "model", "qwen", "api_key_id", "acf99d94", "escrow", "escrow-1", "stream", true,
		"input_tokens", uint64(12), "input_tokens_source", string(filters.InputTokensBytesEstimate), "output_tokens", int64(0), "messages", 0, "nodes", 0, "max_members", 0, "tools", 0, "normalize_us", int64(0), "hosts", "aaaaaaaa,bbbbbbbb",
		"outcome", "failed_before_first_byte", "bytes", int64(0), "terminated", false, "duration_ms", int64(2000),
		"error", "every attempt failed",
	}})
}

// Test flow:
//  1. Build a journal with a `logcapture.Recorder`.
//  2. Finish a request whose outcome has one winning attempt (`WinnerNonce`, `Succeeded`) and one losing attempt.
//  3. Flush the journal.
//  4. Assert the logged "request finished" line names only the winning host, keyed as "host".
func TestARequestWithAWinnerNamesOnlyTheWinner(t *testing.T) {
	lines := &logcapture.Recorder{}
	events := newJournal(t, Settings{Lines: lines})

	events.RequestFinished(RequestLine{
		APIKeyID:  "acf99d94",
		RequestID: "request-3", Model: "qwen", EscrowID: "escrow-1", ClientStream: true,
		Outcome: engine.RaceOutcome{Model: "qwen", InputTokens: 12, WinnerNonce: 6, Succeeded: true, Attempts: []engine.AttemptOutcome{
			{Participant: hostAlpha, Nonce: 5},
			{Participant: hostBravo, Nonce: 6, NonceFinished: true, UsageCompletionTokens: 40},
		}},
		Verdict: "served", Bytes: 512, Terminated: true, Elapsed: 3 * time.Second,
	})
	events.Flush()

	lines.RequireLine(t, logcapture.Entry{Level: "info", Msg: "request finished", Fields: []any{
		"request", "request-3", "model", "qwen", "api_key_id", "acf99d94", "escrow", "escrow-1", "stream", true,
		"input_tokens", uint64(12), "input_tokens_source", string(filters.InputTokensBytesEstimate), "output_tokens", int64(40), "messages", 0, "nodes", 0, "max_members", 0, "tools", 0, "normalize_us", int64(0), "host", "bbbbbbbb",
		"outcome", "served", "bytes", int64(512), "terminated", true, "duration_ms", int64(3000),
		"nonce_finished", true,
	}})
}

// Test flow:
//  1. Build a journal with a `logcapture.Recorder`.
//  2. Record a `GhostBurned` event with no nonce set.
//  3. Flush the journal.
//  4. Assert the logged "nonce burned for nobody" line carries no "nonce" field.
func TestABurnWithoutANonceNamesNone(t *testing.T) {
	lines := &logcapture.Recorder{}
	events := newJournal(t, Settings{Lines: lines})

	events.GhostBurned("escrow-1", scheduler.Burn{Participant: hostAlpha, Reason: scheduler.GhostReasonWindowFull})
	events.Flush()

	lines.RequireLine(t, logcapture.Entry{Level: "warn", Msg: "nonce burned for nobody", Fields: []any{
		"escrow", "escrow-1", "host", "aaaaaaaa", "reason", scheduler.GhostReasonWindowFull,
	}})
}

// Test flow:
//  1. Build a journal with a `logcapture.Recorder`.
//  2. Record a `GhostBurned` event with a nonce set.
//  3. Flush the journal.
//  4. Assert the logged "nonce burned for nobody" line carries the "nonce" field.
func TestABurnWithANonceNamesIt(t *testing.T) {
	lines := &logcapture.Recorder{}
	events := newJournal(t, Settings{Lines: lines})

	events.GhostBurned("escrow-1", scheduler.Burn{Nonce: 42, Participant: hostAlpha, Reason: scheduler.GhostReasonWindowFull})
	events.Flush()

	lines.RequireLine(t, logcapture.Entry{Level: "warn", Msg: "nonce burned for nobody", Fields: []any{
		"escrow", "escrow-1", "nonce", uint64(42), "host", "aaaaaaaa", "reason", scheduler.GhostReasonWindowFull,
	}})
}

// Test flow:
//  1. Build a journal with a `logcapture.Recorder`.
//  2. Record a `GhostBurned` event whose reason is `affinity_skip`.
//  3. Flush the journal.
//  4. Assert the line is an info line naming the host and reason, and no warning was logged for a burn the gateway chose.
func TestABurnTakenToReachAHostIsInformationNotAWarning(t *testing.T) {
	lines := &logcapture.Recorder{}
	events := newJournal(t, Settings{Lines: lines})

	events.GhostBurned("escrow-1", scheduler.Burn{Nonce: 3, Participant: hostAlpha, Reason: scheduler.GhostReasonAffinitySkip})
	events.Flush()

	lines.RequireLine(t, logcapture.Entry{Level: "info", Msg: "nonce burned to reach a request's host", Fields: []any{
		"escrow", "escrow-1", "nonce", uint64(3), "host", "aaaaaaaa", "reason", scheduler.GhostReasonAffinitySkip,
	}})
	for _, entry := range lines.All() {
		if entry.Level == "warn" {
			t.Fatalf("a burn the gateway chose logged a warning: %+v", entry)
		}
	}
}
