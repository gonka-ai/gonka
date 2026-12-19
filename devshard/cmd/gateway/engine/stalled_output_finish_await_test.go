package engine

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"devshard/cmd/gateway/filters"
	"devshard/cmd/gateway/limits"
	"devshard/cmd/gateway/perf"
)

// Test flow:
//  1. Script a one-host race that crowns on the first content token then waits (client still connected).
//  2. Cancel the client so the attempt drains in the background.
//  3. Advance the virtual clock through firstContent+1m+30s (silent departed under-floor trip).
//  4. Assert TerminalStalled + SlowOutput + DecodeStalled, slot freed promptly (≪ HardTimeout).
func TestDepartedCrownedWinnerStallCancelsDrainWithDecodeStalled(t *testing.T) {
	t.Parallel()
	policy := settledPolicy()
	sim := newSimulator(t, policy, 1, qwenModel)
	streaming := make(chan uint64, 1)
	resume := make(chan struct{})
	sim.host(10, 0, "host-0", &hostScript{
		receipt:   true,
		chunks:    []string{contentEvent("hi")},
		streaming: streaming,
		resume:    resume,
		confirmed: true,
	})

	clientCtx, disconnect := context.WithCancel(context.Background())
	outcomes := make(chan error, 1)
	go func() {
		_, err := sim.run(clientCtx)
		outcomes <- err
	}()
	waitForValue(t, streaming, "the crowned content token")
	disconnect()
	if err := waitForValue(t, outcomes, "client-facing Run return"); !errors.Is(err, context.Canceled) {
		t.Fatalf("Run() error = %v, want context.Canceled", err)
	}

	tripAfter := outputRateWindow + outputUnderFloorGrace
	sim.clock.fireNear(t, tripAfter, "silent departed under-floor trip")

	reported := sim.reported(t)
	attempt := attemptFor(t, reported, 10)
	if attempt.Terminal != TerminalStalled || !attempt.SlowOutput {
		t.Fatalf("terminal = %v SlowOutput = %v, want TerminalStalled from throughput (not HardTimeout)", attempt.Terminal, attempt.SlowOutput)
	}
	if attempt.Terminal == TerminalHardTimeout {
		t.Fatal("HardTimeout shadowed the stall")
	}
	if drain := attempt.Completed.Sub(attempt.FirstContent); drain > 2*time.Minute {
		t.Fatalf("drain lasted %v after first content, want cancel near under-floor trip (≪ %v HardTimeout)", drain, streamingHardTimeout)
	}
	if verdict, moves := reported.Verdict(attempt); !moves || verdict != limits.DecodeStalled {
		t.Fatalf("Verdict = (%v, %v), want DecodeStalled", verdict, moves)
	}
	if moves := sim.windows.recorded(); !slices.Contains(moves, windowMove{participant: "host-0", verdict: limits.DecodeStalled}) {
		t.Fatalf("window moves = %+v, want DecodeStalled for host-0", moves)
	}
	sim.assertNoSlotLeaked(t, 1)
	sim.assertOneOutcome(t)
	close(resume)
}

// Test flow:
//  1. A crowned winner's first content was two minutes ago and its last content was one second ago.
//  2. The client leaves.
//  3. The stall deadline is the last content plus one minute and the 30s grace, not the moment of departure.
//  4. A winner already under the floor keeps that grace, and a later chunk does not slide it.
func TestDepartedSilenceFollowsTheLastContent(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	attempt := &liveAttempt{
		firstContent: now.Add(-2 * time.Minute),
		lastContent:  now.Add(-time.Second),
	}
	coordinator := &raceCoordinator{winner: attempt, clientGoneAt: now}
	coordinator.armSilentDepartedWinner(attempt)
	want := attempt.lastContent.Add(outputRateWindow + outputUnderFloorGrace)
	if !attempt.slowOutputDue.Equal(want) {
		t.Fatalf("slowOutputDue = %v, want %v", attempt.slowOutputDue, want)
	}

	under := &liveAttempt{
		firstContent:    now.Add(-2 * time.Minute),
		lastContent:     now,
		underFloorSince: now.Add(-20 * time.Second),
	}
	held := &raceCoordinator{winner: under, clientGoneAt: now}
	held.armDepartedSlowOutput(under)
	kept := under.slowOutputDue
	under.touchContent(now)
	held.slideDepartedSilence(under)
	if !under.slowOutputDue.Equal(kept) {
		t.Fatalf("under-floor deadline moved from %v to %v", kept, under.slowOutputDue)
	}
}

// Test flow:
//  1. Run a two-host race: winner finishes its nonce; loser streams [DONE] with the nonce still open.
//  2. Park timeout votes; assert FinishAwaited holds the loser — no sample and no finish-landed journal yet.
//  3. Mark the loser's nonce finished and call OnFinishApplied (Engine record path).
//  4. Assert one responsive sample, suppressed_loser success labels, and journal RaceStepFinishLanded.
func TestLostAttemptSampleIsDecidedWhenItsFinishApplies(t *testing.T) {
	t.Parallel()
	policy := settledPolicy()
	policy.ReceiptTimeout = time.Second
	policy.MaxAttemptsPerRequest = 2
	sseDone := string(filters.SSEDoneEvent)

	sim := newSimulator(t, policy, 2, qwenModel)
	journal := &recordingJournal{}
	sim.engine.deps.Journal = journal
	releaseVotes := sim.parkVotes(t)
	arrive, streaming := make(chan uint64, 1), make(chan uint64, 1)
	winnerRelease, loserResume := make(chan struct{}), make(chan struct{})
	sim.host(10, 0, "winner-host", &hostScript{
		arrive: arrive, release: winnerRelease,
		receipt: true, chunks: []string{roleEvent, contentEvent("whole"), sseDone},
		confirmed: true, finished: true,
	})
	sim.host(11, 1, "loser-host", &hostScript{
		streaming: streaming, resume: loserResume,
		receipt: true, chunks: []string{roleEvent, contentEvent("also whole"), sseDone},
		confirmed: true, finished: false,
	})

	outcomes := runInBackground(t, sim)
	waitForValue(t, arrive, "the winner's dispatch")
	sim.clock.waitArmed(t, policy.ReceiptTimeout)
	sim.clock.advance(policy.ReceiptTimeout)
	waitForValue(t, streaming, "the loser's first chunk")
	close(winnerRelease)
	if served := waitForValue(t, outcomes, "the race's answer"); served.WinnerNonce != 10 {
		t.Fatalf("served winner = %d, want 10", served.WinnerNonce)
	}
	close(loserResume)
	reported := sim.reported(t)

	loser := attemptFor(t, reported, 11)
	if loser.Terminal != TerminalLost || loser.NonceFinished || !loser.Confirmed {
		t.Fatalf("loser = terminal %v finished %v confirmed %v, want Lost/open/confirmed", loser.Terminal, loser.NonceFinished, loser.Confirmed)
	}
	if !reported.FinishAwaited(loser) {
		t.Fatal("FinishAwaited(loser) = false, want hold until Finish")
	}
	for _, sample := range sim.perf.recorded() {
		if sample.ParticipantKey == "loser-host" {
			t.Fatalf("loser sample recorded early: %+v", sample)
		}
	}
	if landed := finishLandedSteps(journal); len(landed) != 0 {
		t.Fatalf("finish landed steps = %+v, want none while the loser's nonce is open", landed)
	}

	sim.target.finish(11)
	sim.engine.OnFinishApplied("escrow-1", 11)

	var loserSamples []perf.Sample
	for _, sample := range sim.perf.recorded() {
		if sample.ParticipantKey == "loser-host" {
			loserSamples = append(loserSamples, sample)
		}
	}
	if len(loserSamples) != 1 || !loserSamples[0].Responsive {
		t.Fatalf("loser samples = %+v, want one responsive sample after Finish (record path)", loserSamples)
	}
	finished := loser
	finished.NonceFinished = true
	labels := reported.Labels(finished)
	if labels.Outcome != AttemptResultSuccess || labels.Visibility != VisibilitySuppressedLoser {
		t.Fatalf("Labels after Finish = %+v, want success/suppressed_loser", labels)
	}
	landed := finishLandedSteps(journal)
	if len(landed) != 1 || landed[0].Nonce != 11 || landed[0].Participant != "loser-host" {
		t.Fatalf("finish landed = %+v, want one RaceStepFinishLanded for loser-host nonce 11", landed)
	}

	releaseVotes()
	sim.settleAll()
	sim.assertOneOutcome(t)
}

// Test flow:
//  1. Build a truncated attempt with content, confirmed start, open nonce, and elapsed ≥ former 280s barrier.
//  2. Assert Verdict is TransportFault, sample is recorded unresponsive, and ExemptLongResponse is unused.
func TestLongTruncatedStreamIsTransportFaultWithoutLongResponseExempt(t *testing.T) {
	t.Parallel()
	truncated := failedAttempt(TerminalStreamTruncated)
	truncated.ContentChunks = 40
	truncated.ContentSource = "delta.content"
	truncated.Confirmed = true
	truncated.NonceFinished = false
	truncated.SendTime = testEpoch
	truncated.Completed = testEpoch.Add(280 * time.Second)

	outcome := race(truncated)
	if exemption := outcome.sampleExemption(truncated); exemption == ExemptLongResponse {
		t.Fatal("sampleExemption = ExemptLongResponse, want barrier gone for long truncates")
	}
	verdict, moves := outcome.Verdict(truncated)
	if !moves || verdict != limits.TransportFault {
		t.Fatalf("Verdict = (%v, %v), want (TransportFault, true)", verdict, moves)
	}
	sample, exemption := outcome.Sample(truncated)
	if exemption != SampleRecorded {
		t.Fatalf("sampleExemption = %v, want SampleRecorded (no 280s barrier)", exemption)
	}
	if sample.Responsive {
		t.Fatal("Responsive = true, want unresponsive for an unfinished truncated stream")
	}
}

// Test flow:
//  1. Run a two-host race: primary held before receipt so the secondary starts; secondary waits on a role chunk.
//  2. Release the primary so it crowns and finishes; then feed the loser one content token and hold.
//  3. Fire LoserGrace at firstContent+1m+30s so outcome() trips SlowOutput (not HardTimeout).
//  4. Assert the loser is TerminalStalled with DecodeStalled on the race report and limiter.
func TestLoserGraceCutStalledLoserIsDecodeStalled(t *testing.T) {
	policy := settledPolicy()
	policy.ReceiptTimeout = time.Second
	// 2m detect boundary + 30s grace (same shape as TestOutcome_FinalizesATrailingSilentMinuteAsSlowOutput).
	policy.LoserGrace = 2*outputRateWindow + outputUnderFloorGrace
	policy.MaxAttemptsPerRequest = 2
	sseDone := string(filters.SSEDoneEvent)

	sim := newSimulator(t, policy, 2, qwenModel)
	arrive, streaming := make(chan uint64, 1), make(chan uint64, 1)
	winnerRelease, loserResume := make(chan struct{}), make(chan struct{})
	feed := make(chan string)
	sim.host(10, 0, "winner-host", &hostScript{
		arrive: arrive, release: winnerRelease,
		receipt: true, chunks: []string{roleEvent, contentEvent("whole"), sseDone},
		confirmed: true, finished: true,
	})
	sim.host(11, 1, "loser-host", &hostScript{
		streaming: streaming, resume: loserResume,
		receipt: true, chunks: []string{roleEvent},
		feed: feed, hold: true, confirmed: true,
	})

	outcomes := runInBackground(t, sim)
	waitForValue(t, arrive, "the winner's dispatch")
	sim.clock.waitArmed(t, policy.ReceiptTimeout)
	sim.clock.advance(policy.ReceiptTimeout)
	waitForValue(t, streaming, "the loser's role chunk")
	close(winnerRelease)
	if served := waitForValue(t, outcomes, "the race's answer"); served.WinnerNonce != 10 {
		t.Fatalf("served winner = %d, want 10", served.WinnerNonce)
	}
	close(loserResume)
	// Nine under-floor tokens in the first minute — matches the proven unit-test shape.
	for range 9 {
		feedOrFail(t, feed, contentEvent("x"))
	}
	close(feed)

	// Crown-claim wait must not be charged as clientHold (subtracted from the stall clock).
	// Advance the armed grace in one step from the post-content instant.
	sim.clock.advance(policy.LoserGrace)
	reported := sim.reported(t)
	sim.settleAll()

	loser := attemptFor(t, reported, 11)
	if loser.Terminal != TerminalStalled || !loser.SlowOutput {
		t.Fatalf("loser = terminal %v SlowOutput %v chunks %d source %q first %v completed %v elapsed %v, want TerminalStalled+SlowOutput",
			loser.Terminal, loser.SlowOutput, loser.ContentChunks, loser.ContentSource, loser.FirstContent, loser.Completed, loser.Completed.Sub(loser.FirstContent))
	}
	if verdict, moves := reported.Verdict(loser); !moves || verdict != limits.DecodeStalled {
		t.Fatalf("Verdict = (%v, %v), want DecodeStalled", verdict, moves)
	}
	if moves := sim.windows.recorded(); !slices.Contains(moves, windowMove{participant: "loser-host", verdict: limits.DecodeStalled}) {
		t.Fatalf("window moves = %+v, want DecodeStalled for loser-host", moves)
	}
	sim.assertOneOutcome(t)
}
