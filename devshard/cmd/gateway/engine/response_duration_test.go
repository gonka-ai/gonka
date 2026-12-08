package engine

import (
	"testing"
	"time"
)

// Test flow:
//  1. Build attempts that won or lost having sent and streamed 20 s after their send, and attempts of every other kind of end that streamed as long.
//  2. Assert a winner and a loser report the time from their send to their last chunk.
//  3. Assert an attempt that was truncated, cancelled, stalled or timed out reports NoResponseDuration.
func TestOnlyAnAttemptThatWonOrLostReportsAResponseDuration(t *testing.T) {
	t.Parallel()
	sent := time.Unix(1786114580, 0)
	for terminal, want := range map[Terminal]time.Duration{
		TerminalWon:             20 * time.Second,
		TerminalLost:            20 * time.Second,
		TerminalStreamTruncated: NoResponseDuration,
		TerminalClientCancelled: NoResponseDuration,
		TerminalStalled:         NoResponseDuration,
		TerminalHardTimeout:     NoResponseDuration,
		TerminalErrorStream:     NoResponseDuration,
	} {
		attempt := AttemptOutcome{Terminal: terminal, SendTime: sent, LastChunk: sent.Add(20 * time.Second)}

		if got := attempt.ResponseDuration(); got != want {
			t.Errorf("ResponseDuration() of %v = %s, want %s", terminal, got, want)
		}
	}
}

// Test flow:
//  1. Build winners with no send stamp, with no last chunk, and with a last chunk that is not after the send.
//  2. Assert each reports NoResponseDuration rather than a negative or a zero-based span.
func TestAnAttemptWithoutASendOrALaterLastChunkReportsNoResponseDuration(t *testing.T) {
	t.Parallel()
	sent := time.Unix(1786114580, 0)
	for name, attempt := range map[string]AttemptOutcome{
		"no send":       {Terminal: TerminalWon, LastChunk: sent},
		"no last chunk": {Terminal: TerminalWon, SendTime: sent},
		"chunk at send": {Terminal: TerminalWon, SendTime: sent, LastChunk: sent},
		"chunk before":  {Terminal: TerminalWon, SendTime: sent, LastChunk: sent.Add(-time.Second)},
	} {
		if got := attempt.ResponseDuration(); got != NoResponseDuration {
			t.Errorf("%s: ResponseDuration() = %s, want NoResponseDuration", name, got)
		}
	}
}
