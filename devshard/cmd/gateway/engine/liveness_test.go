package engine

import (
	"context"
	"strconv"
	"testing"
	"time"

	"devshard/cmd/gateway/chain"
	"devshard/cmd/gateway/config"
	"devshard/cmd/gateway/limits"
)

const (
	livenessReceipt      = 5 * time.Second
	livenessFirstContent = 6 * time.Second
	livenessSilence      = 10 * time.Second
	livenessGrace        = 10 * time.Minute

	livenessNonceA = 10
	livenessNonceB = 11
	livenessNonceC = 12
)

// livenessPolicy is Budget 2 and Limit 3 over three hosts, with no hedge, so the ladder's first rung is the receipt or first-content deadline.
func livenessPolicy() EscalationPolicy {
	policy := settledPolicy()
	policy.ReceiptTimeout = livenessReceipt
	policy.FirstTokenFloor = livenessFirstContent
	policy.InterChunkStall = livenessSilence
	policy.LoserGrace = livenessGrace
	policy.MaxAttemptsPerRequest = 2
	policy.MaxStartedAttempts = 3
	return policy
}

// elapsed is how far the virtual clock has moved from the epoch.
func (v *virtualTime) elapsed() time.Duration {
	v.mu.Lock()
	defer v.mu.Unlock()
	return v.now.Sub(testEpoch)
}

// fireAt waits until the coordinator has armed its timer for exactly the offset from the epoch, then moves the virtual clock there.
func (v *virtualTime) fireAt(t *testing.T, offset time.Duration, what string) {
	t.Helper()
	target := testEpoch.Add(offset)
	giveUp := time.Now().Add(10 * time.Second)
	for {
		v.mu.Lock()
		armed := v.armed && v.deadline.Equal(target)
		if armed {
			v.now = target
			v.ring()
			v.mu.Unlock()
			return
		}
		v.mu.Unlock()
		if time.Now().After(giveUp) {
			t.Fatalf("no deadline was armed for %v after the start, the instant of %s", offset, what)
		}
		time.Sleep(time.Millisecond)
	}
}

// drainArms drops the arms queued before the state a test is about to wait on.
func (v *virtualTime) drainArms() {
	for {
		select {
		case <-v.arms:
		default:
			return
		}
	}
}

// assertNoWakeupWithin fails on an arm no further out than limit: the coordinator woke for something other than the backstop.
func (v *virtualTime) assertNoWakeupWithin(t *testing.T, limit time.Duration) {
	t.Helper()
	for {
		select {
		case armed := <-v.arms:
			if armed <= limit {
				t.Fatalf("the coordinator armed a wake-up %v out, want none within %v", armed, limit)
			}
		default:
			return
		}
	}
}

func healthyScript(arrive chan<- uint64) *hostScript {
	return &hostScript{arrive: arrive, receipt: true, chunks: []string{contentEvent("hi")}, confirmed: true, finished: true}
}

func roleOnlyHost() *hostScript {
	return &hostScript{receipt: true, chunks: []string{roleEvent}, hold: true}
}

type raceResult struct {
	outcome RaceOutcome
	err     error
}

// livenessRace is a race over hosts the test scripted, nonce 10 onward in dispatch order.
type livenessRace struct {
	sim      *simulator
	arrivals map[uint64]chan uint64
	results  <-chan raceResult
	servedAt time.Duration
	result   *raceResult
}

func startRaceOver(t *testing.T, sim *simulator, scripts ...*hostScript) *livenessRace {
	t.Helper()
	race := &livenessRace{sim: sim, arrivals: map[uint64]chan uint64{}}
	for index, script := range scripts {
		nonce := uint64(livenessNonceA + index)
		arrive := make(chan uint64, 1)
		race.arrivals[nonce] = arrive
		script.arrive = arrive
		sim.host(nonce, index, "host-"+string(rune('a'+index)), script)
	}
	results := make(chan raceResult, 1)
	go func() {
		outcome, err := sim.run(context.Background())
		results <- raceResult{outcome: outcome, err: err}
	}()
	race.results = results
	// A failing test leaves silent hosts running: the backstop ends them so the engine's Stop can return.
	t.Cleanup(func() { sim.clock.advance(streamingHardTimeout + time.Hour) })
	return race
}

// startLivenessRace is hosts A and B scripted by the test and a healthy host C, Budget 2 and Limit 3.
func startLivenessRace(t *testing.T, a, b *hostScript) *livenessRace {
	t.Helper()
	return startRaceOver(t, newSimulator(t, livenessPolicy(), 3, qwenModel), a, b, healthyScript(nil))
}

func (r *livenessRace) awaitDispatch(t *testing.T, nonce uint64) {
	t.Helper()
	waitForValue(t, r.arrivals[nonce], "a dispatch to the host of nonce "+strconv.FormatUint(nonce, 10))
}

func (r *livenessRace) assertUndispatched(t *testing.T, nonce uint64) {
	t.Helper()
	if len(r.arrivals[nonce]) != 0 {
		t.Fatalf("the race dispatched to nonce %d", nonce)
	}
}

func (r *livenessRace) assertPicks(t *testing.T, want int) {
	t.Helper()
	r.sim.picker.mu.Lock()
	picks := len(r.sim.picker.profiles)
	r.sim.picker.mu.Unlock()
	if picks != want {
		t.Fatalf("picks = %d, want %d", picks, want)
	}
}

// finished is the race's one result, taken once and remembered with the virtual time it arrived at.
func (r *livenessRace) finished(t *testing.T, what string) raceResult {
	t.Helper()
	if r.result == nil {
		result := waitForValue(t, r.results, what)
		r.result, r.servedAt = &result, r.sim.clock.elapsed()
	}
	return *r.result
}

// served is the race's answer to the client; it fails when the race ended in an error.
func (r *livenessRace) served(t *testing.T) RaceOutcome {
	t.Helper()
	result := r.finished(t, "the race's answer")
	if result.err != nil {
		t.Fatalf("the race failed: %v", result.err)
	}
	return result.outcome
}

func (r *livenessRace) failed(t *testing.T) {
	t.Helper()
	if result := r.finished(t, "the race's failure"); result.err == nil {
		t.Fatal("the race served an answer, want every attempt failed")
	}
}

// assertStillRunning fails if the race ended or reported before the moment the test is waiting for.
func (r *livenessRace) assertStillRunning(t *testing.T, until string) {
	t.Helper()
	select {
	case <-r.results:
		t.Fatalf("the race ended before %s", until)
	case <-time.After(200 * time.Millisecond):
	}
	if len(r.sim.metrics.races) != 0 {
		t.Fatalf("the race reported before %s: an attempt was cancelled", until)
	}
}

// feedOrFail hands a chunk to a host script and fails, instead of hanging, if the host no longer reads it.
func feedOrFail(t *testing.T, feed chan<- string, chunk string) {
	t.Helper()
	select {
	case feed <- chunk:
	case <-time.After(5 * time.Second):
		t.Fatal("the host script never read the chunk it was fed")
	}
}

// finishLosers moves the clock to the loser grace once the winner has been served, and returns the reported race.
func (r *livenessRace) finishLosers(t *testing.T) RaceOutcome {
	t.Helper()
	r.served(t)
	if extra := len(r.sim.metrics.races); extra != 0 {
		t.Fatal("the race reported before the loser grace: an attempt was cancelled")
	}
	r.sim.clock.fireAt(t, r.servedAt+livenessGrace, "the loser grace")
	reported := r.sim.reported(t)
	r.sim.settleAll()
	return reported
}

// awaitForwarded waits until the client has been sent bytes, which is after the crown.
func awaitForwarded(t *testing.T, sim *simulator) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for len(sim.client.forwarded()) == 0 {
		if time.Now().After(deadline) {
			t.Fatal("the client was never sent the winner's bytes")
		}
		time.Sleep(time.Millisecond)
	}
}

func missedVerdicts(sim *simulator, verdict limits.Verdict) map[string]int {
	missed := map[string]int{}
	for _, move := range sim.windows.recorded() {
		if move.verdict == verdict {
			missed[move.participant]++
		}
	}
	return missed
}

// awaitMissedVerdict waits for the coordinator to narrow the participant for the verdict, which it does on its own goroutine.
func awaitMissedVerdict(t *testing.T, sim *simulator, verdict limits.Verdict, participant string) {
	t.Helper()
	giveUp := time.Now().Add(10 * time.Second)
	for missedVerdicts(sim, verdict)[participant] == 0 {
		if time.Now().After(giveUp) {
			t.Fatalf("%s was never narrowed for %v", participant, verdict)
		}
		time.Sleep(time.Millisecond)
	}
}

func crownedSteps(sim *simulator) int {
	crowned := 0
	for _, step := range sim.journal.recorded() {
		if step.Kind == RaceStepAttemptCrowned {
			crowned++
		}
	}
	return crowned
}

// assertRescuedByThird checks the shared outcome of rows 1 to 3: the healthy third host is dispatched at the silent host's write-off, wins, and nothing was cancelled.
func assertRescuedByThird(t *testing.T, reported RaceOutcome, verdict limits.Verdict, wantDispatch time.Duration) {
	t.Helper()
	if reported.WinnerNonce != livenessNonceC {
		t.Fatalf("winner = %d, want the healthy host %d", reported.WinnerNonce, livenessNonceC)
	}
	if len(reported.Attempts) != 3 {
		t.Fatalf("attempts started = %d, want 3", len(reported.Attempts))
	}
	first, third := attemptFor(t, reported, livenessNonceA), attemptFor(t, reported, livenessNonceC)
	if got := third.SendTime.Sub(first.SendTime); got != wantDispatch {
		t.Fatalf("healthy host dispatched %v after the first, want %v", got, wantDispatch)
	}
	for _, nonce := range []uint64{livenessNonceA, livenessNonceB} {
		attempt := attemptFor(t, reported, nonce)
		missed := attempt.FirstTokenDeadlineMissed
		if verdict == limits.MissedReceiptDeadline {
			missed = attempt.ReceiptDeadlineMissed
		}
		if !missed {
			t.Fatalf("nonce %d was not judged for its missed deadline: %+v", nonce, attempt)
		}
		if attempt.WrittenOffAt.IsZero() {
			t.Fatalf("nonce %d carries no write-off although it was silent to the end", nonce)
		}
	}
}

// Test flow:
//  1. Start a three-host race, Budget 2 and Limit 3, whose first two hosts send a role chunk and then nothing and whose third answers at once.
//  2. Move the clock to the first-content deadline: the second host is dispatched. Move it to the second host's deadline, then to the first host's write-off at deadline plus the silence window.
//  3. Assert the healthy host is dispatched at that write-off, wins, three attempts started, no attempt cancelled before the winner was served, and both silent hosts are narrowed for the missed first-content deadline.
func TestTwoRoleOnlyHostsDoNotHoldTheHealthyThirdHostage(t *testing.T) {
	race := startLivenessRace(t, roleOnlyHost(), roleOnlyHost())

	race.sim.clock.fireAt(t, livenessFirstContent, "the first host's first-content deadline")
	race.awaitDispatch(t, livenessNonceB)
	race.sim.clock.fireAt(t, 2*livenessFirstContent, "the second host's first-content deadline")
	race.sim.clock.fireAt(t, livenessFirstContent+livenessSilence, "the first host's write-off")
	race.awaitDispatch(t, livenessNonceC)

	reported := race.finishLosers(t)
	assertRescuedByThird(t, reported, limits.MissedFirstTokenDeadline, livenessFirstContent+livenessSilence)
	if missed := missedVerdicts(race.sim, limits.MissedFirstTokenDeadline); missed["host-a"] != 1 || missed["host-b"] != 1 {
		t.Fatalf("first-content verdicts = %v, want one for each silent host", missed)
	}
}

// Test flow:
//  1. Start the same three-host race, but the first two hosts sign a receipt and then send nothing at all.
//  2. Move the clock through the same deadlines.
//  3. Assert the same outcome: the healthy host is dispatched at the first host's write-off and wins, three attempts started, none cancelled before the winner was served.
func TestTwoReceiptOnlyHostsDoNotHoldTheHealthyThirdHostage(t *testing.T) {
	receiptOnly := func() *hostScript { return &hostScript{receipt: true, hold: true} }
	race := startLivenessRace(t, receiptOnly(), receiptOnly())

	race.sim.clock.fireAt(t, livenessFirstContent, "the first host's first-content deadline")
	race.awaitDispatch(t, livenessNonceB)
	race.sim.clock.fireAt(t, 2*livenessFirstContent, "the second host's first-content deadline")
	race.sim.clock.fireAt(t, livenessFirstContent+livenessSilence, "the first host's write-off")
	race.awaitDispatch(t, livenessNonceC)

	reported := race.finishLosers(t)
	assertRescuedByThird(t, reported, limits.MissedFirstTokenDeadline, livenessFirstContent+livenessSilence)
}

// Test flow:
//  1. Start the same three-host race, but the first two hosts never sign a receipt.
//  2. Move the clock to the first host's receipt deadline, to the second host's, and to the first host's write-off at its receipt deadline plus the silence window.
//  3. Assert the healthy host is dispatched at that write-off and wins, three attempts started, none cancelled before the winner was served, and both silent hosts are narrowed for the missed receipt deadline.
func TestTwoHostsWithoutAReceiptDoNotHoldTheHealthyThirdHostage(t *testing.T) {
	noReceipt := func() *hostScript { return &hostScript{hold: true} }
	race := startLivenessRace(t, noReceipt(), noReceipt())

	race.sim.clock.fireAt(t, livenessReceipt, "the first host's receipt deadline")
	race.awaitDispatch(t, livenessNonceB)
	race.sim.clock.fireAt(t, 2*livenessReceipt, "the second host's receipt deadline")
	race.sim.clock.fireAt(t, livenessReceipt+livenessSilence, "the first host's write-off")
	race.awaitDispatch(t, livenessNonceC)

	reported := race.finishLosers(t)
	assertRescuedByThird(t, reported, limits.MissedReceiptDeadline, livenessReceipt+livenessSilence)
	if missed := missedVerdicts(race.sim, limits.MissedReceiptDeadline); missed["host-a"] != 1 || missed["host-b"] != 1 {
		t.Fatalf("receipt verdicts = %v, want one for each silent host", missed)
	}
}

// assertServedAlone checks a race the first host answered by itself: nothing else was dispatched, picked, or woken for.
func assertServedAlone(t *testing.T, race *livenessRace) RaceOutcome {
	t.Helper()
	race.served(t)
	reported := race.sim.reported(t)
	if reported.WinnerNonce != livenessNonceA || len(reported.Attempts) != 1 {
		t.Fatalf("winner = %d across %d attempts, want the first host alone", reported.WinnerNonce, len(reported.Attempts))
	}
	if terminal := attemptFor(t, reported, livenessNonceA).Terminal; terminal != TerminalWon {
		t.Fatalf("terminal = %v, want won", terminal)
	}
	race.assertUndispatched(t, livenessNonceB)
	race.assertUndispatched(t, livenessNonceC)
	race.assertPicks(t, 1)
	race.sim.clock.assertNoWakeupWithin(t, livenessSilence)
	race.sim.settleAll()
	return reported
}

// Test flow:
//  1. Start a race whose first host sends content, which crowns it, and then pauses for a minute of virtual time before it finishes.
//  2. Move the clock through the pause and let the host finish.
//  3. Assert the host won alone: no second host was dispatched or picked, and the coordinator armed no wake-up inside the silence window.
func TestACrownedWinnerThatPausesForAMinuteIsNeitherRescuedNorWrittenOff(t *testing.T) {
	streaming, resume := make(chan uint64, 1), make(chan struct{})
	race := startLivenessRace(t, &hostScript{
		receipt: true, chunks: []string{contentEvent("hi")}, streaming: streaming, resume: resume, confirmed: true, finished: true,
	}, healthyScript(nil))

	waitForValue(t, streaming, "the winner's pause")
	race.sim.clock.drainArms()
	race.sim.clock.advance(time.Minute)
	close(resume)

	assertServedAlone(t, race)
}

// Test flow:
//  1. Start a race whose first host sends content, then `[DONE]`, and then holds the stream open for five minutes of virtual time, as it does while it posts its metadata tail.
//  2. Move the clock through the five minutes and close the stream.
//  3. Assert the host won alone with no second host dispatched or picked and no wake-up inside the silence window.
func TestAMetadataTailHeldAfterDoneIsNeitherRescuedNorWrittenOff(t *testing.T) {
	feed := make(chan string)
	race := startLivenessRace(t, &hostScript{
		receipt: true, chunks: []string{contentEvent("hi"), "data: [DONE]\n\n"}, feed: feed, confirmed: true, finished: true,
	}, healthyScript(nil))

	awaitForwarded(t, race.sim)
	race.sim.clock.drainArms()
	race.sim.clock.advance(5 * time.Minute)
	close(feed)

	assertServedAlone(t, race)
}

// Test flow:
//  1. Start a race whose first host sends content and then one more content chunk every 20 seconds of virtual time for five minutes, twice the silence window apart.
//  2. Close the stream after the last chunk.
//  3. Assert the host won alone: an attempt that keeps producing content is answering, so no second host was dispatched or picked.
func TestASlowButAliveHostSendingContentEveryTwentySecondsIsNotRescued(t *testing.T) {
	feed := make(chan string)
	race := startLivenessRace(t, &hostScript{
		receipt: true, chunks: []string{contentEvent("hi")}, feed: feed, confirmed: true, finished: true,
	}, healthyScript(nil))

	awaitForwarded(t, race.sim)
	race.sim.clock.drainArms()
	for range 15 {
		feedOrFail(t, feed, contentEvent("more"))
		race.sim.clock.advance(20 * time.Second)
	}
	close(feed)

	assertServedAlone(t, race)
}

// Test flow:
//  1. Start a three-host race, Budget 2 and Limit 3, whose first host sends a role chunk and then waits to be fed, whose second sends a role chunk and then nothing, and whose third waits at its receipt.
//  2. Move the clock to the first host's write-off: the third host is dispatched but has sent nothing.
//  3. Feed the first host a content chunk, let the third host answer afterwards, and move the clock to the loser grace.
//  4. Assert the first host won, was crowned exactly once, and three attempts were reported and picked.
func TestAWrittenOffHostThatSendsContentBeforeTheReplacementIsCrowned(t *testing.T) {
	feed, releaseThird := make(chan string), make(chan struct{})
	third := healthyScript(nil)
	third.release = releaseThird
	sim := newSimulator(t, livenessPolicy(), 3, qwenModel)
	race := startRaceOver(t, sim,
		&hostScript{receipt: true, chunks: []string{roleEvent}, feed: feed, confirmed: true, finished: true},
		roleOnlyHost(), third)

	sim.clock.fireAt(t, livenessFirstContent, "the first host's first-content deadline")
	race.awaitDispatch(t, livenessNonceB)
	sim.clock.fireAt(t, 2*livenessFirstContent, "the second host's first-content deadline")
	sim.clock.fireAt(t, livenessFirstContent+livenessSilence, "the first host's write-off")
	race.awaitDispatch(t, livenessNonceC)

	feedOrFail(t, feed, contentEvent("late"))
	close(feed)
	race.served(t)
	close(releaseThird)
	race.assertPicks(t, 3)
	sim.clock.fireAt(t, race.servedAt+livenessGrace, "the loser grace")
	reported := sim.reported(t)

	if reported.WinnerNonce != livenessNonceA || len(reported.Attempts) != 3 {
		t.Fatalf("winner = %d across %d attempts, want the written-off first host across 3", reported.WinnerNonce, len(reported.Attempts))
	}
	if crowned := crownedSteps(sim); crowned != 1 {
		t.Fatalf("crown steps = %d, want exactly one", crowned)
	}
	sim.settleAll()
}

// Test flow:
//  1. Start a three-host race whose first host sends a role chunk and then waits to be fed, and whose second host sends a role chunk and then nothing.
//  2. Move the clock to the second host's first-content deadline, short of the first host's write-off, and feed the first host a content chunk.
//  3. Assert the first host was crowned and won, only the first two hosts were dispatched, and the first host carries no write-off.
func TestAHostThatSendsContentBeforeItsWriteOffIsNeverWrittenOff(t *testing.T) {
	feed := make(chan string)
	race := startLivenessRace(t,
		&hostScript{receipt: true, chunks: []string{roleEvent}, feed: feed, confirmed: true, finished: true},
		roleOnlyHost())

	race.sim.clock.fireAt(t, livenessFirstContent, "the first host's first-content deadline")
	race.awaitDispatch(t, livenessNonceB)
	race.sim.clock.fireAt(t, 2*livenessFirstContent, "the second host's first-content deadline")
	feedOrFail(t, feed, contentEvent("in time"))
	close(feed)

	reported := race.finishLosers(t)
	if reported.WinnerNonce != livenessNonceA || len(reported.Attempts) != 2 {
		t.Fatalf("winner = %d across %d attempts, want the first host across 2", reported.WinnerNonce, len(reported.Attempts))
	}
	if writtenOff := attemptFor(t, reported, livenessNonceA).WrittenOffAt; !writtenOff.IsZero() {
		t.Fatalf("first host written off at %v although it sent content", writtenOff)
	}
	race.assertUndispatched(t, livenessNonceC)
	race.assertPicks(t, 2)
}

// Test flow:
//  1. Start a three-host race whose every host sends a role chunk and then nothing.
//  2. Move the clock to the first host's write-off, which dispatches the third host at the started-attempt cap, and then well past every other write-off.
//  3. Assert three attempts were picked and none ended: no fourth pick, no cancellation, and the race still running.
//  4. Move the clock to the backstop and assert the race failed with all three attempts reported and no winner.
func TestAllSilentHostsAtTheLimitWaitForTheBackstop(t *testing.T) {
	sim := newSimulator(t, livenessPolicy(), 3, qwenModel)
	race := startRaceOver(t, sim, roleOnlyHost(), roleOnlyHost(), roleOnlyHost())

	sim.clock.fireAt(t, livenessFirstContent, "the first host's first-content deadline")
	race.awaitDispatch(t, livenessNonceB)
	sim.clock.fireAt(t, 2*livenessFirstContent, "the second host's first-content deadline")
	sim.clock.fireAt(t, livenessFirstContent+livenessSilence, "the first host's write-off")
	race.awaitDispatch(t, livenessNonceC)
	sim.clock.advance(time.Minute)

	race.assertPicks(t, 3)
	race.assertStillRunning(t, "the backstop")
	sim.clock.advance(streamingHardTimeout)
	race.failed(t)
	reported := sim.reported(t)
	if reported.WinnerNonce != 0 || len(reported.Attempts) != 3 {
		t.Fatalf("winner = %d across %d attempts, want none across 3", reported.WinnerNonce, len(reported.Attempts))
	}
}

// Test flow:
//  1. Start the same race of three role-only hosts, but let the first host wait to be fed after its role chunk.
//  2. Move the clock to the third host's dispatch and then a further 84 seconds, past every write-off, and feed the first host a content chunk.
//  3. Assert the first host, long written off, is crowned and wins, with three attempts picked.
func TestAWrittenOffHostAtTheLimitIsStillCrownedOnLateContent(t *testing.T) {
	feed := make(chan string)
	sim := newSimulator(t, livenessPolicy(), 3, qwenModel)
	race := startRaceOver(t, sim,
		&hostScript{receipt: true, chunks: []string{roleEvent}, feed: feed, confirmed: true, finished: true},
		roleOnlyHost(), roleOnlyHost())

	sim.clock.fireAt(t, livenessFirstContent, "the first host's first-content deadline")
	race.awaitDispatch(t, livenessNonceB)
	sim.clock.fireAt(t, 2*livenessFirstContent, "the second host's first-content deadline")
	sim.clock.fireAt(t, livenessFirstContent+livenessSilence, "the first host's write-off")
	race.awaitDispatch(t, livenessNonceC)
	sim.clock.advance(84 * time.Second)
	feedOrFail(t, feed, contentEvent("late"))
	close(feed)

	reported := race.finishLosers(t)
	if reported.WinnerNonce != livenessNonceA || len(reported.Attempts) != 3 {
		t.Fatalf("winner = %d across %d attempts, want the written-off first host across 3", reported.WinnerNonce, len(reported.Attempts))
	}
	race.assertPicks(t, 3)
}

// Test flow:
//  1. Start a three-host race with a 30 second first-content floor and a 2 second hedge floor, whose first host signs a receipt and waits to be fed and whose second host signs a receipt and sends nothing.
//  2. Move the clock to the hedge, which dispatches the second host, then to 25 seconds, inside the first host's deadline, and feed the first host a content chunk.
//  3. Assert the first host won with two attempts, the third host was never dispatched, and the first host neither missed its deadline nor was written off.
func TestASlowStartInsideItsDeadlineIsHedgedButNotWrittenOff(t *testing.T) {
	policy := livenessPolicy()
	policy.FirstTokenFloor = 30 * time.Second
	policy.HedgeFirstTokenFloor = 2 * time.Second
	feed := make(chan string)
	sim := newSimulator(t, policy, 3, qwenModel)
	race := startRaceOver(t, sim,
		&hostScript{receipt: true, feed: feed, confirmed: true, finished: true},
		&hostScript{receipt: true, hold: true}, healthyScript(nil))

	sim.clock.fireAt(t, 2*time.Second, "the slow-start hedge")
	race.awaitDispatch(t, livenessNonceB)
	sim.clock.advance(23 * time.Second)
	feed <- contentEvent("slow but in time")
	close(feed)
	race.served(t)
	sim.clock.fireAt(t, 32*time.Second, "the hedge's first-content deadline")

	reported := race.finishLosers(t)
	first := attemptFor(t, reported, livenessNonceA)
	if reported.WinnerNonce != livenessNonceA || len(reported.Attempts) != 2 {
		t.Fatalf("winner = %d across %d attempts, want the first host across 2", reported.WinnerNonce, len(reported.Attempts))
	}
	if first.FirstTokenDeadlineMissed || !first.WrittenOffAt.IsZero() {
		t.Fatalf("first host missed = %v, written off at %v, want neither", first.FirstTokenDeadlineMissed, first.WrittenOffAt)
	}
	race.assertUndispatched(t, livenessNonceC)
}

// Test flow:
//  1. Start a race while the chain blocks new requests, so the budget and the limit are both 1, whose only started host sends a role chunk and then nothing.
//  2. Move the clock to the host's first-content deadline, then a minute further.
//  3. Assert the host was judged for the missed deadline, no second host was picked or dispatched, and the race still waits.
//  4. Move the clock to the backstop and assert the race failed.
func TestAScarceRaceNeitherEscalatesNorWritesOffItsOnlyAttempt(t *testing.T) {
	sim := newSimulatorInPhase(t, livenessPolicy(), 3, qwenModel, config.Modes{}, chain.PhaseSnapshot{RequestsBlocked: true})
	race := startRaceOver(t, sim, roleOnlyHost(), healthyScript(nil))

	sim.clock.fireAt(t, livenessFirstContent, "the host's first-content deadline")
	awaitMissedVerdict(t, sim, limits.MissedFirstTokenDeadline, "host-a")
	sim.clock.advance(time.Minute)

	if missed := missedVerdicts(sim, limits.MissedFirstTokenDeadline); missed["host-a"] != 1 {
		t.Fatalf("first-content verdicts = %v, want the silent host narrowed once", missed)
	}
	race.assertPicks(t, 1)
	race.assertUndispatched(t, livenessNonceB)
	race.assertStillRunning(t, "the backstop")
	sim.clock.advance(streamingHardTimeout)
	race.failed(t)
}

// Test flow:
//  1. Build a policy with a 5 second receipt timeout, a 6 second first-content floor and a 10 second silence window, and one attempt per row of the model: done, with content, not yet sent, before and at the write-off with no receipt, before and at the write-off with a receipt and no content, and one whose receipt arrived after the receipt deadline but before its write-off.
//  2. Ask `Phase` for each at its instant.
//  3. Assert the phases come out as ended, answering, awaiting twice, written off, awaiting, written off and awaiting in that order, and that only awaiting and answering contend.
func TestPhaseIsDerivedFromTheFactsOfEachAttempt(t *testing.T) {
	policy := EscalationPolicy{ReceiptTimeout: livenessReceipt, FirstTokenFloor: livenessFirstContent, InterChunkStall: livenessSilence}
	request := EscalationRequest{InputTokens: 1_000}
	sent := EscalationAttempt{ClockStart: raceStart}
	receipted := EscalationAttempt{ClockStart: raceStart, ReceiptTime: raceStart.Add(time.Second)}
	lateReceipt := EscalationAttempt{ClockStart: raceStart, ReceiptTime: raceStart.Add(14 * time.Second)}
	withContent := EscalationAttempt{ClockStart: raceStart, ReceiptTime: raceStart, FirstContent: raceStart.Add(time.Second)}
	done := withContent
	done.Done = true

	for _, testCase := range []struct {
		name    string
		attempt EscalationAttempt
		at      time.Duration
		want    AttemptPhase
		contend bool
	}{
		{"a done attempt has ended", done, 0, PhaseEnded, false},
		{"an attempt with content answers however long ago", withContent, time.Hour, PhaseAnswering, true},
		{"an attempt that was never sent is awaiting", EscalationAttempt{}, time.Hour, PhaseAwaiting, true},
		{"no receipt one tick before the receipt deadline plus the window", sent, 15*time.Second - 1, PhaseAwaiting, true},
		{"no receipt at the receipt deadline plus the window", sent, 15 * time.Second, PhaseWrittenOff, false},
		{"a receipt and no content one tick before the first-content deadline plus the window", receipted, 17*time.Second - 1, PhaseAwaiting, true},
		{"a receipt and no content at the first-content deadline plus the window", receipted, 17 * time.Second, PhaseWrittenOff, false},
		{"a receipt that arrives after the receipt deadline restarts the first-content window from the receipt", lateReceipt, 15 * time.Second, PhaseAwaiting, true},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			got := policy.Phase(&testCase.attempt, request, raceStart.Add(testCase.at))
			if got != testCase.want {
				t.Fatalf("Phase = %v, want %v", got, testCase.want)
			}
			if got.Contends() != testCase.contend {
				t.Fatalf("Contends = %v, want %v", got.Contends(), testCase.contend)
			}
		})
	}
}
