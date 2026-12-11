package engine

import (
	"testing"
	"time"

	"devshard/cmd/gateway/config"
)

func rateEpoch() time.Time { return time.Unix(1_700_000_000, 0) }

func (w *outputWindow) feed(start time.Time, every time.Duration, n int, burst int) {
	for i := range n {
		at := start.Add(time.Duration(i) * every)
		w.add(at, burst)
		w.finalize(at)
	}
}

// Test flow:
//  1. Close one minute with 9 content tokens, one with 10, one joined frame of 5 every 30 seconds, and one token every 20 seconds.
//  2. Assert 9 and the 20-second cadence are under the floor, and 10 and the joined frames are not.
//  3. Assert the default inter-chunk stall stays 30 seconds.
//  4. Assert a partial minute is not a sample, a fast prefix does not carry a slow second minute, and a minute the client held is not a host minute.
func TestOutputTokenThroughputSlidingMinute(t *testing.T) {
	start := rateEpoch()

	nine := &outputWindow{}
	nine.feed(start, 6*time.Second, 9, 1)
	nine.finalize(start.Add(time.Minute))
	if !nine.slow() || nine.sample != 9 {
		t.Fatalf("9 tokens: slow=%v sample=%d, want a stall at 9", nine.slow(), nine.sample)
	}

	ten := &outputWindow{}
	ten.feed(start, 6*time.Second, 10, 1)
	ten.finalize(start.Add(time.Minute))
	if ten.slow() || ten.sample != 10 {
		t.Fatalf("10 tokens: slow=%v sample=%d, want the signal clear", ten.slow(), ten.sample)
	}

	joined := &outputWindow{}
	joined.add(start, 5)
	joined.finalize(start)
	joined.add(start.Add(30*time.Second), 5)
	joined.finalize(start.Add(time.Minute))
	if joined.slow() || joined.sample != 10 {
		t.Fatalf("joined frames: slow=%v sample=%d, want 10 a minute and clear", joined.slow(), joined.sample)
	}
	if got := config.Defaults().Engine.InterChunkStallMS; got != 30_000 {
		t.Fatalf("inter-chunk stall = %dms, want 30000", got)
	}

	slowCadence := &outputWindow{}
	slowCadence.feed(start, 20*time.Second, 3, 1)
	slowCadence.finalize(start.Add(time.Minute))
	if !slowCadence.slow() {
		t.Fatalf("one token every 20s: sample=%d, want a stall with no 30s gap", slowCadence.sample)
	}

	partial := &outputWindow{}
	partial.feed(start, time.Second, 9, 1)
	partial.finalize(start.Add(30 * time.Second))
	if partial.sampled {
		t.Fatal("the first partial minute was sampled")
	}

	carried := &outputWindow{}
	carried.feed(start, time.Second, 20, 1)
	carried.finalize(start.Add(time.Minute))
	if carried.slow() {
		t.Fatal("the fast prefix was sampled as slow")
	}
	for _, at := range []time.Duration{70 * time.Second, 90 * time.Second, 110 * time.Second} {
		carried.add(start.Add(at), 1)
		carried.finalize(start.Add(at))
	}
	carried.finalize(start.Add(2 * time.Minute))
	if !carried.slow() || carried.sample != 3 {
		t.Fatalf("slow tail: slow=%v sample=%d, want 3", carried.slow(), carried.sample)
	}
}

// Test flow:
//  1. Note one content token, charge a minute of client hold, then note the next token at that later wall time.
//  2. Assert the host clock did not close a minute, so the hold is not the host's rate.
func TestAClientHoldDoesNotCountAsTheHostsOutputRate(t *testing.T) {
	start := rateEpoch()
	state := &attemptState{}
	state.noteOutputTokens(start, 1)
	state.clientHold += time.Minute
	state.noteOutputTokens(start.Add(time.Minute), 1)
	state.output.finalize(state.hostClock(start.Add(time.Minute)))
	if state.output.sampled || state.output.slow() {
		t.Fatalf("sampled=%v slow=%v, want the held minute left unsampled", state.output.sampled, state.output.slow())
	}
}

// Test flow:
//  1. Feed nine content tokens across a minute that starts at the first token.
//  2. Complete the attempt a minute later with no further tokens, through outcome().
//  3. Assert SlowOutput is true and racedTerminal rewrites the cancel to stalled.
func TestOutcome_FinalizesATrailingSilentMinuteAsSlowOutput(t *testing.T) {
	t.Parallel()
	start := testEpoch
	state := &attemptState{completed: start.Add(time.Minute)}
	for i := 0; i < 9; i++ {
		state.noteOutputTokens(start.Add(time.Duration(i)*time.Second), 1)
	}
	outcome := state.outcome(AttemptSpec{
		Nonce: fakePrepared{nonce: 1},
		Now:   func() time.Time { return state.completed },
	})
	if !outcome.SlowOutput {
		t.Fatal("SlowOutput = false, want the trailing silent minute under the floor")
	}
	coordinator := &raceCoordinator{deps: raceDeps{Policy: EscalationPolicy{InterChunkStall: 30 * time.Second}}}
	attempt := &liveAttempt{lastContent: start.Add(8 * time.Second), completed: state.completed}
	outcome.Terminal = TerminalClientCancelled
	outcome.ContentChunks = 1
	if got := coordinator.racedTerminal(attempt, *outcome); got != TerminalStalled {
		t.Fatalf("racedTerminal = %v, want stalled from SlowOutput after outcome()", got)
	}
}

// Test flow:
//  1. Rewrite a client cancel whose finalized minute is under the floor, with the last content at the end so there is no 30-second gap.
//  2. Assert the terminal is stalled.
//  3. Rewrite a client cancel that sent content and then went silent for 30 seconds, with no throughput sample.
//  4. Assert that stall is named at the gap.
//  5. Rewrite a clear sample and assert the cancel is left as a cancel.
func TestASlowMinuteUsesTheSameStallRewriteAsAThirtySecondGap(t *testing.T) {
	t.Parallel()
	coordinator := &raceCoordinator{deps: raceDeps{Policy: EscalationPolicy{InterChunkStall: 30 * time.Second}}}

	slow := AttemptOutcome{Terminal: TerminalClientCancelled, ContentChunks: 4, SlowOutput: true}
	attempt := &liveAttempt{lastContent: testEpoch, completed: testEpoch}
	if got := coordinator.racedTerminal(attempt, slow); got != TerminalStalled {
		t.Fatalf("racedTerminal = %v, want stalled for a minute under 10 tokens", got)
	}

	gap := AttemptOutcome{Terminal: TerminalClientCancelled, ContentChunks: 1}
	silent := &liveAttempt{lastContent: testEpoch, completed: testEpoch.Add(30 * time.Second)}
	if got := coordinator.racedTerminal(silent, gap); got != TerminalStalled {
		t.Fatalf("racedTerminal = %v, want stalled at the 30s gap", got)
	}

	clear := AttemptOutcome{Terminal: TerminalClientCancelled, ContentChunks: 10}
	if got := coordinator.racedTerminal(attempt, clear); got != TerminalClientCancelled {
		t.Fatalf("racedTerminal = %v, want the cancellation left alone", got)
	}
}

// Test flow:
//  1. Classify one chunk that carries two content events and one stop-only event.
//  2. Assert the two content events count as two tokens and the stop does not.
func TestAForwardedChunkCountsEachContentEvent(t *testing.T) {
	chunk := []byte("data: {\"choices\":[{\"delta\":{\"content\":\"a\"}}]}\n\n" +
		"data: {\"choices\":[{\"delta\":{\"content\":\"b\"}}]}\n\n" +
		"data: {\"choices\":[{\"finish_reason\":\"stop\"}],\"usage\":{\"completion_tokens\":2}}\n\n")
	signal := classifyChunk(chunk, true)
	if signal.ContentEvents != 2 {
		t.Fatalf("content events = %d, want 2", signal.ContentEvents)
	}
}
