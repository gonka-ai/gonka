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
		w.finalize(at)
		w.evaluate(at)
		w.add(at, burst)
	}
}

// Test flow:
//  1. Close one minute with 9 content tokens, one with 10, one joined frame of 5 every 30 seconds, and one token every 20 seconds.
//  2. Assert 9 and the 20-second cadence are under the floor (sample), and 10 and the joined frames are not.
//  3. Assert the default inter-chunk stall stays 30 seconds.
//  4. Assert a partial minute is not a sample, a fast prefix does not carry a slow second minute, and a minute the client held is not a host minute.
func TestOutputTokenThroughputSlidingMinute(t *testing.T) {
	start := rateEpoch()

	nine := &outputWindow{}
	nine.feed(start, 6*time.Second, 9, 1)
	nine.finalize(start.Add(time.Minute))
	nine.evaluate(start.Add(time.Minute))
	if !nine.underFloor || nine.sample != 9 || nine.slow() {
		t.Fatalf("9 tokens: underFloor=%v sample=%d tripped=%v, want under-floor not yet tripped", nine.underFloor, nine.sample, nine.slow())
	}
	nine.evaluate(start.Add(time.Minute + outputUnderFloorGrace))
	if !nine.slow() {
		t.Fatal("9 tokens after 30s grace: want SlowOutput tripped")
	}

	ten := &outputWindow{}
	ten.feed(start, 6*time.Second, 10, 1)
	ten.finalize(start.Add(time.Minute))
	ten.evaluate(start.Add(time.Minute))
	if ten.underFloor || ten.slow() || ten.sample != 10 {
		t.Fatalf("10 tokens: underFloor=%v tripped=%v sample=%d, want clear", ten.underFloor, ten.slow(), ten.sample)
	}

	joined := &outputWindow{}
	joined.add(start, 5)
	joined.finalize(start)
	joined.evaluate(start)
	joined.add(start.Add(30*time.Second), 5)
	joined.finalize(start.Add(time.Minute))
	joined.evaluate(start.Add(time.Minute))
	if joined.underFloor || joined.slow() || joined.sample != 10 {
		t.Fatalf("joined frames: underFloor=%v tripped=%v sample=%d, want 10 a minute and clear", joined.underFloor, joined.slow(), joined.sample)
	}
	if got := config.Defaults().Engine.InterChunkStallMS; got != 30_000 {
		t.Fatalf("inter-chunk stall = %dms, want 30000", got)
	}

	slowCadence := &outputWindow{}
	slowCadence.feed(start, 20*time.Second, 3, 1)
	slowCadence.finalize(start.Add(time.Minute))
	slowCadence.evaluate(start.Add(time.Minute))
	if !slowCadence.underFloor || slowCadence.slow() {
		t.Fatalf("one token every 20s: underFloor=%v tripped=%v sample=%d, want under-floor not yet tripped", slowCadence.underFloor, slowCadence.slow(), slowCadence.sample)
	}

	partial := &outputWindow{}
	partial.feed(start, time.Second, 9, 1)
	partial.finalize(start.Add(30 * time.Second))
	partial.evaluate(start.Add(30 * time.Second))
	if partial.sampled {
		t.Fatal("the first partial minute was sampled")
	}

	carried := &outputWindow{}
	carried.feed(start, time.Second, 20, 1)
	carried.finalize(start.Add(time.Minute))
	carried.evaluate(start.Add(time.Minute))
	if carried.underFloor || carried.slow() {
		t.Fatal("the fast prefix was sampled as under-floor")
	}
	for _, at := range []time.Duration{70 * time.Second, 90 * time.Second, 110 * time.Second} {
		carried.add(start.Add(at), 1)
		carried.finalize(start.Add(at))
		carried.evaluate(start.Add(at))
	}
	carried.finalize(start.Add(2 * time.Minute))
	carried.evaluate(start.Add(2 * time.Minute))
	if !carried.underFloor || carried.sample != 3 {
		t.Fatalf("slow tail: underFloor=%v sample=%d, want under-floor sample 3", carried.underFloor, carried.sample)
	}
	carried.evaluate(start.Add(2*time.Minute + outputUnderFloorGrace))
	if !carried.slow() {
		t.Fatal("slow tail after grace: want tripped")
	}
}

// noteFlush is the arrival a 15s unfilled-Join flush would hand the window:
// close the prior minute, judge it, then count this burst.
func noteFlush(w *outputWindow, at time.Time, n int) {
	w.finalize(at)
	w.evaluate(at)
	w.add(at, n)
	w.evaluate(at)
}

// Test flow:
//  1. Stamp the arrival times a 15s flush produces. Do not sleep and do not start a sink.
//  2. Join=64 at 60 tokens a minute: one token at t=0, then 15 at 15s, 30s, 45s, and 60s. Assert SlowOutput stays false through the first minute.
//  3. One token every 15s for 90s. Assert SlowOutput becomes true.
//  4. Assert a client cancel in that window is TerminalStalled.
func TestAFifteenSecondFlushIsNotAStallUnlessUnderTheFloor(t *testing.T) {
	t.Parallel()
	const flush = 15 * time.Second
	start := rateEpoch()

	t.Run("sixty a minute stays clear", func(t *testing.T) {
		t.Parallel()
		w := &outputWindow{}
		noteFlush(w, start, 1)
		for _, at := range []time.Duration{flush, 2 * flush, 3 * flush, 4 * flush} {
			noteFlush(w, start.Add(at), 15)
			if w.slow() {
				t.Fatalf("SlowOutput tripped at %s", at)
			}
		}
		if w.slow() || w.underFloor || w.sample != 46 {
			t.Fatalf("SlowOutput=%v underFloor=%v sample=%d, want clear with 46 in the first minute", w.slow(), w.underFloor, w.sample)
		}
	})

	t.Run("four a minute trips and a cancel is stalled", func(t *testing.T) {
		t.Parallel()
		w := &outputWindow{}
		var last time.Time
		for i := range 7 {
			last = start.Add(time.Duration(i) * flush)
			noteFlush(w, last, 1)
		}
		if !w.slow() {
			t.Fatal("SlowOutput = false, want the 4-per-minute cadence tripped after grace")
		}
		coordinator := &raceCoordinator{deps: raceDeps{Policy: EscalationPolicy{InterChunkStall: time.Minute}}}
		attempt := &liveAttempt{lastContent: last, completed: last}
		cancelled := AttemptOutcome{Terminal: TerminalClientCancelled, ContentChunks: 7, SlowOutput: w.slow()}
		if got := coordinator.racedTerminal(attempt, cancelled); got != TerminalStalled {
			t.Fatalf("racedTerminal = %v, want stalled from SlowOutput", got)
		}
	})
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
	state.output.evaluate(state.hostClock(start.Add(time.Minute)))
	if state.output.sampled || state.output.underFloor || state.output.slow() {
		t.Fatalf("sampled=%v underFloor=%v tripped=%v, want the held minute left unsampled", state.output.sampled, state.output.underFloor, state.output.slow())
	}
}

// Test flow:
//  1. With empty-answer counting on, write one empty-delta stop that reports a completion token, at t=0.
//  2. Complete the attempt at the first quiet minute plus the 30s grace, as a client cancel, with no further tokens.
//  3. Assert SlowOutput is true and racedTerminal rewrites the cancel to stalled.
//  4. Repeat with empty-answer counting off and assert the same chunk neither crowns nor trips.
func TestEmptyStopWithTokensArmsTheOutputWindow(t *testing.T) {
	t.Parallel()
	chunk := []byte(`data: {"choices":[{"finish_reason":"stop","delta":{}}],"usage":{"completion_tokens":1}}` + "\n\n")
	start := testEpoch
	cancelled := start.Add(time.Minute + outputUnderFloorGrace)

	run := func(t *testing.T, emptyAnswerCountsTokens bool) *AttemptOutcome {
		t.Helper()
		classifier := newTestClassifier(emptyAnswerCountsTokens, nil)
		t.Cleanup(classifier.Release)
		now := start
		state := &attemptState{completed: cancelled}
		spec := AttemptSpec{
			Nonce:      fakePrepared{nonce: 1},
			Classifier: classifier,
			Sink:       &benchSink{},
			Events:     make(chan AttemptEvent, 8),
			Now: func() time.Time {
				return now
			},
		}
		writer := &attemptWriter{spec: spec, state: state, nonce: 1}
		if _, err := writer.Write(chunk); err != nil {
			t.Fatalf("Write: %v", err)
		}
		now = cancelled
		return state.outcome(spec)
	}

	crowned := run(t, true)
	if !crowned.SlowOutput {
		t.Fatal("SlowOutput = false, want the empty stop to start the window and the silent minute plus grace to trip")
	}
	coordinator := &raceCoordinator{deps: raceDeps{Policy: EscalationPolicy{InterChunkStall: 30 * time.Second}}}
	attempt := &liveAttempt{lastContent: start, completed: cancelled}
	crowned.Terminal = TerminalClientCancelled
	if got := coordinator.racedTerminal(attempt, *crowned); got != TerminalStalled {
		t.Fatalf("racedTerminal = %v, want stalled", got)
	}

	plain := run(t, false)
	if plain.SlowOutput || plain.ContentChunks != 0 {
		t.Fatalf("SlowOutput = %v chunks = %d, want no crown and no trip when the stop does not stand in for content", plain.SlowOutput, plain.ContentChunks)
	}
}

// Test flow:
//  1. Feed nine content tokens across a minute that starts at the first token.
//  2. Complete the attempt 30s after the under-floor minute boundary, through outcome().
//  3. Assert SlowOutput is true and racedTerminal rewrites the cancel to stalled.
func TestOutcome_FinalizesATrailingSilentMinuteAsSlowOutput(t *testing.T) {
	t.Parallel()
	start := testEpoch
	// Under-floor at t=60s; 30s grace → trip at t=90s.
	state := &attemptState{completed: start.Add(time.Minute + outputUnderFloorGrace)}
	for i := range 9 {
		state.noteOutputTokens(start.Add(time.Duration(i)*time.Second), 1)
	}
	outcome := state.outcome(AttemptSpec{
		Nonce: fakePrepared{nonce: 1},
		Now:   func() time.Time { return state.completed },
	})
	if !outcome.SlowOutput {
		t.Fatal("SlowOutput = false, want trip after under-floor + 30s grace")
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
//  1. Enter under-floor, recover within 30s, repeat twice more.
//  2. Assert trip on the 3rd under-floor episode.
//  3. Assert a single under-floor that recovers within grace does not trip.
func TestUnderFloorTripThirtySecondsOrThreeStrikes(t *testing.T) {
	t.Parallel()
	start := rateEpoch()

	t.Run("sustained_30s", func(t *testing.T) {
		w := &outputWindow{}
		w.add(start, 1)
		w.finalize(start.Add(time.Minute))
		w.evaluate(start.Add(time.Minute))
		if w.slow() || !w.underFloor || w.strikes != 1 {
			t.Fatalf("at detect: tripped=%v underFloor=%v strikes=%d", w.slow(), w.underFloor, w.strikes)
		}
		w.evaluate(start.Add(time.Minute + 29*time.Second))
		if w.slow() {
			t.Fatal("tripped before 30s grace")
		}
		w.evaluate(start.Add(time.Minute + outputUnderFloorGrace))
		if !w.slow() {
			t.Fatal("want trip at 30s sustained under-floor")
		}
	})

	t.Run("three_strikes", func(t *testing.T) {
		w := &outputWindow{}
		// Minute 1 under-floor (1 token), recover with a full clear minute, repeat.
		for strike := 1; strike <= 3; strike++ {
			base := start.Add(time.Duration(strike-1) * 2 * time.Minute)
			w.add(base, 1)
			w.finalize(base.Add(time.Minute))
			w.evaluate(base.Add(time.Minute))
			if strike < 3 {
				if w.slow() || w.strikes != strike {
					t.Fatalf("strike %d: tripped=%v strikes=%d", strike, w.slow(), w.strikes)
				}
				// Recover: 10 tokens in next minute.
				for i := range 10 {
					w.add(base.Add(time.Minute+time.Duration(i)*time.Second), 1)
				}
				w.finalize(base.Add(2 * time.Minute))
				w.evaluate(base.Add(2 * time.Minute))
				if w.underFloor || w.slow() {
					t.Fatalf("after recover strike %d: underFloor=%v tripped=%v", strike, w.underFloor, w.slow())
				}
			}
		}
		if !w.slow() || w.strikes != 3 {
			t.Fatalf("after 3rd hit: tripped=%v strikes=%d, want tripped with 3 strikes", w.slow(), w.strikes)
		}
	})

	t.Run("recover_once_no_trip", func(t *testing.T) {
		w := &outputWindow{}
		w.add(start, 1)
		w.finalize(start.Add(time.Minute))
		w.evaluate(start.Add(time.Minute))
		for i := range 10 {
			w.add(start.Add(time.Minute+time.Duration(i)*time.Second), 1)
		}
		w.finalize(start.Add(2 * time.Minute))
		w.evaluate(start.Add(2 * time.Minute))
		if w.slow() || w.underFloor || w.strikes != 1 {
			t.Fatalf("tripped=%v underFloor=%v strikes=%d, want clear after one recovered strike", w.slow(), w.underFloor, w.strikes)
		}
	})
}

// Test flow:
//  1. Rewrite a client cancel whose throughput has tripped.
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
		t.Fatalf("racedTerminal = %v, want stalled for a tripped under-floor", got)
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
//  2. Exercise a sub-second origin at.9s with tokens at +0s and +59.2s and assert no ring-slot collision before the 60s boundary.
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
		if !state.output.sampled || state.output.underFloor || state.output.sample != 10 {
			t.Fatalf("sampled=%v underFloor=%v sample=%d, want sampled=true underFloor=false sample=10",
				state.output.sampled, state.output.underFloor, state.output.sample)
		}
	})

	t.Run("boundary_offset_62s_does_not_overwrite_prior_minute", func(t *testing.T) {
		t.Parallel()
		t0 := rateEpoch()
		state := &attemptState{}
		state.noteOutputTokens(t0, 1)
		state.noteOutputTokens(t0.Add(2*time.Second), 9)
		state.noteOutputTokens(t0.Add(62*time.Second), 1)
		if !state.output.sampled || state.output.underFloor || state.output.sample != 10 {
			t.Fatalf("sampled=%v underFloor=%v sample=%d, want sampled=true underFloor=false sample=10",
				state.output.sampled, state.output.underFloor, state.output.sample)
		}
	})

	t.Run("subsecond_origin_does_not_collide_at_59_2s", func(t *testing.T) {
		t.Parallel()
		origin := time.Unix(1_700_000_000, 900_000_000)
		w := &outputWindow{}
		w.add(origin, 10)
		w.add(origin.Add(59_200*time.Millisecond), 1)
		w.finalize(origin.Add(time.Minute))
		w.evaluate(origin.Add(time.Minute))
		if !w.sampled || w.underFloor || w.sample != 11 {
			t.Fatalf("sampled=%v underFloor=%v sample=%d, want sampled=true underFloor=false sample=11",
				w.sampled, w.underFloor, w.sample)
		}
	})

	t.Run("no_double_count_at_minute_boundary", func(t *testing.T) {
		t.Parallel()
		t0 := rateEpoch()
		state := &attemptState{}
		state.noteOutputTokens(t0, 1)
		state.noteOutputTokens(t0.Add(time.Second), 1)
		state.noteOutputTokens(t0.Add(60*time.Second), 9)
		if !state.output.sampled || !state.output.underFloor || state.output.sample != 2 {
			t.Fatalf("minute 1: sampled=%v underFloor=%v sample=%d, want sampled=true underFloor=true sample=2",
				state.output.sampled, state.output.underFloor, state.output.sample)
		}
		// Recover inside the 30s grace with a clear trailing rate.
		for i := range 10 {
			state.noteOutputTokens(t0.Add(70*time.Second+time.Duration(i)*time.Second), 1)
		}
		if state.output.slow() || state.output.underFloor {
			t.Fatalf("after recover: tripped=%v underFloor=%v, want clear within grace", state.output.slow(), state.output.underFloor)
		}
		state.output.finalize(state.hostClock(t0.Add(120 * time.Second)))
		state.output.evaluate(state.hostClock(t0.Add(120 * time.Second)))
		if !state.output.sampled || state.output.underFloor || state.output.slow() || state.output.sample < outputTokensPerMinuteFloor {
			t.Fatalf("minute 2: sampled=%v underFloor=%v tripped=%v sample=%d, want clear at/above floor",
				state.output.sampled, state.output.underFloor, state.output.slow(), state.output.sample)
		}
	})

	t.Run("no_false_negative_after_silent_minute", func(t *testing.T) {
		t.Parallel()
		t0 := rateEpoch()
		state := &attemptState{}
		state.noteOutputTokens(t0, 1)
		state.noteOutputTokens(t0.Add(120*time.Second), 10)
		if !state.output.sampled || !state.output.underFloor || state.output.sample != 0 {
			t.Fatalf("sampled=%v underFloor=%v sample=%d, want sampled=true underFloor=true sample=0",
				state.output.sampled, state.output.underFloor, state.output.sample)
		}
	})

	t.Run("backward_clock_step_clamps_to_origin_without_dropping", func(t *testing.T) {
		t.Parallel()
		t0 := rateEpoch()
		w := &outputWindow{}
		w.add(t0, 5)
		w.add(t0.Add(-5*time.Second), 5)
		w.finalize(t0.Add(time.Minute))
		w.evaluate(t0.Add(time.Minute))
		if !w.sampled || w.underFloor || w.sample != 10 {
			t.Fatalf("sampled=%v underFloor=%v sample=%d, want sampled=true underFloor=false sample=10",
				w.sampled, w.underFloor, w.sample)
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
		w.evaluate(time.Unix(59, 0))
		if !w.sampled || !w.underFloor || w.sample != 3 {
			t.Fatalf("sampled=%v underFloor=%v sample=%d, want sampled=true underFloor=true sample=3",
				w.sampled, w.underFloor, w.sample)
		}
	})
}

// Test flow:
//  1. Feed 1 token at 0s, 10 at 30s, 5 at 90s, and 6 at 140s, so the closed minute [60, 120) is under the floor and the host is under-floor.
//  2. At 150s add 1 token. Assert the trailing minute [90, 150) still holds 11 tokens after that write, under-floor is clear, and SlowOutput has not tripped.
//  3. Finalize and evaluate again at 150s, as outcome does, and assert the same 11-token clear reading.
func TestARecoveredHostKeepsTheTrailingMinuteAfterTheWrite(t *testing.T) {
	t.Parallel()
	t0 := rateEpoch()
	state := &attemptState{}
	state.noteOutputTokens(t0, 1)
	state.noteOutputTokens(t0.Add(30*time.Second), 10)
	state.noteOutputTokens(t0.Add(90*time.Second), 5)
	state.noteOutputTokens(t0.Add(140*time.Second), 6)
	if !state.output.underFloor || state.output.slow() || state.output.sample != 5 {
		t.Fatalf("at 140s: underFloor=%v tripped=%v sample=%d, want under-floor not yet tripped with sample 5",
			state.output.underFloor, state.output.slow(), state.output.sample)
	}

	at := t0.Add(150 * time.Second)
	state.noteOutputTokens(at, 1)
	tokens, ok := state.output.rateAt(at)
	if !ok || tokens != 11 {
		t.Fatalf("trailing minute at 150s = %d ok=%v, want 11 tokens in [90, 150)", tokens, ok)
	}
	if state.output.underFloor || state.output.slow() {
		t.Fatalf("at 150s: underFloor=%v tripped=%v, want clear after the host recovered",
			state.output.underFloor, state.output.slow())
	}

	state.output.finalize(at)
	state.output.evaluate(at)
	tokens, ok = state.output.rateAt(at)
	if !ok || tokens != 11 || state.output.underFloor || state.output.slow() {
		t.Fatalf("same-second outcome reading: tokens=%d ok=%v underFloor=%v tripped=%v, want 11 and clear",
			tokens, ok, state.output.underFloor, state.output.slow())
	}
}
