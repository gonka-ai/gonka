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
	for i := range 9 {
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
//  1. Rewrite a client cancel whose finalized minute is under the floor.
//  2. Assert the terminal is stalled.
//  3. Rewrite a client cancel after a long gap with no throughput sample.
//  4. Assert the cancel is left alone: a gap between frames is not a stall.
//  5. Rewrite a clear sample and assert the cancel is left as a cancel.
func TestASlowMinuteRewritesACancelToStalledAndAGapDoesNot(t *testing.T) {
	t.Parallel()
	coordinator := &raceCoordinator{deps: raceDeps{Policy: EscalationPolicy{InterChunkStall: 30 * time.Second}}}

	slow := AttemptOutcome{Terminal: TerminalClientCancelled, ContentChunks: 4, SlowOutput: true}
	attempt := &liveAttempt{lastContent: testEpoch, completed: testEpoch}
	if got := coordinator.racedTerminal(attempt, slow); got != TerminalStalled {
		t.Fatalf("racedTerminal = %v, want stalled for a minute under 10 tokens", got)
	}

	gap := AttemptOutcome{Terminal: TerminalClientCancelled, ContentChunks: 1}
	silent := &liveAttempt{lastContent: testEpoch, completed: testEpoch.Add(30 * time.Second)}
	if got := coordinator.racedTerminal(silent, gap); got != TerminalClientCancelled {
		t.Fatalf("racedTerminal = %v, want the cancellation: a frame gap is not a stall", got)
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

// Test flow:
//  1. Exercise minute-boundary writes at +60s and +62s via noteOutputTokens and assert prior-minute counts are finalized before ring overwrite.
//  2. Exercise a sub-second origin at .9s with tokens at +0s and +59.2s and assert no ring-slot collision before the 60s boundary.
//  3. Exercise boundary double-counting and silent-minute false-negative scenarios across two minutes and assert strict half-open [start, end) accounting.
//  4. Exercise a backward clock step before origin and a negative Unix timestamp and assert clamping with no panic.
func TestOutputWindow_BoundaryNoOverwriteSubSecondMonotonicAndNoPanic(t *testing.T) {
	t.Parallel()

	t.Run("boundary_exact_60s_does_not_overwrite_prior_minute", func(t *testing.T) {
		t.Parallel()
		t0 := rateEpoch()
		state := &attemptState{}
		state.noteOutputTokens(t0, 10)
		state.noteOutputTokens(t0.Add(60*time.Second), 1)
		if !state.output.sampled || state.output.slow() || state.output.sample != 10 {
			t.Fatalf("sampled=%v slow=%v sample=%d, want sampled=true slow=false sample=10",
				state.output.sampled, state.output.slow(), state.output.sample)
		}
	})

	t.Run("boundary_offset_62s_does_not_overwrite_prior_minute", func(t *testing.T) {
		t.Parallel()
		t0 := rateEpoch()
		state := &attemptState{}
		state.noteOutputTokens(t0, 1)
		state.noteOutputTokens(t0.Add(2*time.Second), 9)
		state.noteOutputTokens(t0.Add(62*time.Second), 1)
		if !state.output.sampled || state.output.slow() || state.output.sample != 10 {
			t.Fatalf("sampled=%v slow=%v sample=%d, want sampled=true slow=false sample=10",
				state.output.sampled, state.output.slow(), state.output.sample)
		}
	})

	t.Run("subsecond_origin_does_not_collide_at_59_2s", func(t *testing.T) {
		t.Parallel()
		origin := time.Unix(1_700_000_000, 900_000_000)
		w := &outputWindow{}
		w.add(origin, 10)
		w.add(origin.Add(59_200*time.Millisecond), 1)
		w.finalize(origin.Add(time.Minute))
		if !w.sampled || w.slow() || w.sample != 11 {
			t.Fatalf("sampled=%v slow=%v sample=%d, want sampled=true slow=false sample=11",
				w.sampled, w.slow(), w.sample)
		}
	})

	t.Run("no_double_count_at_minute_boundary", func(t *testing.T) {
		t.Parallel()
		t0 := rateEpoch()
		state := &attemptState{}
		state.noteOutputTokens(t0, 1)
		state.noteOutputTokens(t0.Add(time.Second), 1)
		state.noteOutputTokens(t0.Add(60*time.Second), 9)
		if !state.output.sampled || !state.output.slow() || state.output.sample != 2 {
			t.Fatalf("minute 1: sampled=%v slow=%v sample=%d, want sampled=true slow=true sample=2",
				state.output.sampled, state.output.slow(), state.output.sample)
		}
		state.noteOutputTokens(t0.Add(119*time.Second), 1)
		state.output.finalize(state.hostClock(t0.Add(120 * time.Second)))
		if !state.output.sampled || state.output.slow() || state.output.sample != 10 {
			t.Fatalf("minute 2: sampled=%v slow=%v sample=%d, want sampled=true slow=false sample=10",
				state.output.sampled, state.output.slow(), state.output.sample)
		}
	})

	t.Run("no_false_negative_after_silent_minute", func(t *testing.T) {
		t.Parallel()
		t0 := rateEpoch()
		state := &attemptState{}
		state.noteOutputTokens(t0, 1)
		state.noteOutputTokens(t0.Add(120*time.Second), 10)
		if !state.output.sampled || !state.output.slow() || state.output.sample != 0 {
			t.Fatalf("sampled=%v slow=%v sample=%d, want sampled=true slow=true sample=0",
				state.output.sampled, state.output.slow(), state.output.sample)
		}
	})

	t.Run("backward_clock_step_clamps_to_origin_without_dropping", func(t *testing.T) {
		t.Parallel()
		t0 := rateEpoch()
		w := &outputWindow{}
		w.add(t0, 5)
		w.add(t0.Add(-5*time.Second), 5)
		w.finalize(t0.Add(time.Minute))
		if !w.sampled || w.slow() || w.sample != 10 {
			t.Fatalf("sampled=%v slow=%v sample=%d, want sampled=true slow=false sample=10",
				w.sampled, w.slow(), w.sample)
		}
	})

	t.Run("negative_unix_timestamp_does_not_panic", func(t *testing.T) {
		t.Parallel()
		defer func() {
			if r := recover(); r != nil {
				t.Fatalf("w.add on negative Unix timestamp panicked: %v", r)
			}
		}()
		w := &outputWindow{}
		w.add(time.Unix(-1, 0), 1)
		w.add(time.Unix(-10, 0), 2)
		w.finalize(time.Unix(59, 0))
		if !w.sampled || !w.slow() || w.sample != 3 {
			t.Fatalf("sampled=%v slow=%v sample=%d, want sampled=true slow=true sample=3",
				w.sampled, w.slow(), w.sample)
		}
	})
}
