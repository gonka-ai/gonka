package nonces

import (
	"testing"
	"time"

	"devshard/cmd/gateway/accounting"
	"devshard/cmd/gateway/engine"
)

// Test flow:
//  1. Record a race whose winner streamed 100 tokens for 30 s after its send, whose loser finished 50 tokens at 45 s with no first content, and whose third attempt was truncated after streaming for 10 s; the winner and the truncated attempt streamed content at 2 s.
//  2. Assert the folded records carry 75000 ms over the 2 finished attempts, their 150 tokens and 2000 ms to first content over 1 of them, and the truncated attempt is left out of all five.
func TestARaceReportsTheResponseOfEachAttemptThatFinished(t *testing.T) {
	t.Parallel()
	escrow := newLiveEscrow(t, 3)
	ledger := newOpenedLedger(t, escrow)
	sent := time.Unix(1, 0)

	ledger.RecordRace(engine.RaceOutcome{
		RequestID:   "request-1",
		EscrowID:    tokenEscrowID,
		Model:       "llama",
		WinnerNonce: 1,
		Succeeded:   true,
		Attempts: []engine.AttemptOutcome{
			{Nonce: 1, SendTime: sent, FirstContent: sent.Add(2 * time.Second), LastChunk: sent.Add(30 * time.Second), UsageCompletionTokens: 100, Terminal: engine.TerminalWon},
			{Nonce: 2, SendTime: sent, LastChunk: sent.Add(45 * time.Second), UsageCompletionTokens: 50, Terminal: engine.TerminalLost},
			{Nonce: 3, SendTime: sent, FirstContent: sent.Add(2 * time.Second), LastChunk: sent.Add(10 * time.Second), UsageCompletionTokens: 20, Terminal: engine.TerminalStreamTruncated},
		},
	})

	var timing accounting.ResponseTiming
	for _, record := range ledger.service.Book.Query(accounting.QueryFilter{}) {
		timing.ResponseMillisecondsTotal += record.ResponseMillisecondsTotal
		timing.ResponseAttempts += record.ResponseAttempts
		timing.ResponseOutputTokens += record.ResponseOutputTokens
		timing.ResponseFirstContentMillisecondsTotal += record.ResponseFirstContentMillisecondsTotal
		timing.ResponseFirstContentAttempts += record.ResponseFirstContentAttempts
	}
	want := accounting.ResponseTiming{ResponseMillisecondsTotal: 75000, ResponseAttempts: 2, ResponseOutputTokens: 150, ResponseFirstContentMillisecondsTotal: 2000, ResponseFirstContentAttempts: 1}
	if timing != want {
		t.Fatalf("response = %+v, want %+v", timing, want)
	}
}
