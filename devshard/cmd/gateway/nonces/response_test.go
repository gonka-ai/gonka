package nonces

import (
	"testing"
	"time"

	"devshard/cmd/gateway/accounting"
	"devshard/cmd/gateway/engine"
)

// Test flow:
//  1. Record a race whose winner streamed 100 tokens for 30 s after its send, whose loser finished 50 tokens at 45 s, and whose third attempt was truncated after streaming for 10 s.
//  2. Assert the folded records carry 75000 ms over the 2 finished attempts and their 150 tokens, and the truncated attempt is left out of all three.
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
			{Nonce: 1, SendTime: sent, LastChunk: sent.Add(30 * time.Second), UsageCompletionTokens: 100, Terminal: engine.TerminalWon},
			{Nonce: 2, SendTime: sent, LastChunk: sent.Add(45 * time.Second), UsageCompletionTokens: 50, Terminal: engine.TerminalLost},
			{Nonce: 3, SendTime: sent, LastChunk: sent.Add(10 * time.Second), UsageCompletionTokens: 20, Terminal: engine.TerminalStreamTruncated},
		},
	})

	var timing accounting.ResponseTiming
	for _, record := range ledger.service.Book.Query(accounting.QueryFilter{}) {
		timing.ResponseMillisecondsTotal += record.ResponseMillisecondsTotal
		timing.ResponseAttempts += record.ResponseAttempts
		timing.ResponseOutputTokens += record.ResponseOutputTokens
	}
	want := accounting.ResponseTiming{ResponseMillisecondsTotal: 75000, ResponseAttempts: 2, ResponseOutputTokens: 150}
	if timing != want {
		t.Fatalf("response = %+v, want %+v", timing, want)
	}
}
