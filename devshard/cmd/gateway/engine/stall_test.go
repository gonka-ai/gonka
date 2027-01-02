package engine

import (
	"context"
	"fmt"
	"testing"
	"testing/synctest"
	"time"

	"devshard/cmd/gateway/chain"
	"devshard/cmd/gateway/config"
	"devshard/cmd/gateway/filters"
	"devshard/cmd/gateway/limits"
	"devshard/cmd/gateway/perf"
)

const (
	stallThresholdUnderTest = 30 * time.Second
	stallRounds             = 5
	stallHealthyHosts       = 9
	stallFirstNonce         = 10
	stallFinishEvent        = `data: {"choices":[{"delta":{},"finish_reason":"stop"}]}` + "\n\n"
	stallUsageEvent         = `data: {"choices":[],"usage":{"prompt_tokens":10,"completion_tokens":40}}` + "\n\n"
	stallLogprobsEvent      = `data: {"choices":[{"delta":{"content":""},"logprobs":{"content":[{"token":"a","logprob":-0.1,"top_logprobs":[]}]}}]}` + "\n\n"
	stallDoneEvent          = "data: [DONE]\n\n"
)

type stallScenario struct {
	name       string
	cause      StallCause
	hangs      bool
	tools      bool
	slowClient time.Duration
	bypassOff  bool
	chargedAt  time.Duration
	play       func(sim *simulator, write func(string), pause func(time.Duration))
}

func burst(write func(string), tokens int) {
	for range tokens {
		write(contentEvent("x"))
	}
}

func stallScenarios() []stallScenario {
	pauseBetween := func(length time.Duration, filler string) func(*simulator, func(string), func(time.Duration)) {
		return func(_ *simulator, write func(string), pause func(time.Duration)) {
			burst(write, 20)
			for range 5 {
				pause(length / 5)
				if filler != "" {
					write(filler)
				}
			}
			burst(write, 20)
		}
	}
	trickle := func(every time.Duration, times int) func(*simulator, func(string), func(time.Duration)) {
		return func(_ *simulator, write func(string), pause func(time.Duration)) {
			for range times {
				burst(write, 1)
				pause(every)
			}
		}
	}
	return []stallScenario{
		{name: "pause 45s then resumes", cause: StallSilence, chargedAt: 30 * time.Second, play: pauseBetween(45*time.Second, "")},
		{name: "pause 45s hidden by empty chunks", cause: StallSilence, chargedAt: 30 * time.Second, play: pauseBetween(45*time.Second, roleEvent)},
		{name: "never resumes", cause: StallSilence, chargedAt: 30 * time.Second, hangs: true, play: func(_ *simulator, write func(string), pause func(time.Duration)) {
			burst(write, 20)
			pause(2 * time.Minute)
		}},
		{name: "one token every 25s", cause: StallRate, chargedAt: 100 * time.Second, play: trickle(25*time.Second, 12)},
		{name: "29s pauses six times", play: func(_ *simulator, write func(string), pause func(time.Duration)) {
			for range 6 {
				burst(write, 20)
				pause(29 * time.Second)
			}
		}},
		{name: "client holds a write 45s", slowClient: 45 * time.Second, play: func(_ *simulator, write func(string), pause func(time.Duration)) { burst(write, 20) }},
		{name: "45s across proof of compute generation", play: func(sim *simulator, write func(string), pause func(time.Duration)) {
			burst(write, 20)
			sim.snapshots.set(chain.PhaseSnapshot{RequestsBlocked: true, EpochPhase: chain.EpochPhasePoCGenerate})
			pause(45 * time.Second)
			burst(write, 20)
		}},
		{name: "logprob-only chunks for 45s", play: pauseBetween(45*time.Second, stallLogprobsEvent)},
		{name: "100s between finish reason and usage", play: func(_ *simulator, write func(string), pause func(time.Duration)) {
			burst(write, 20)
			write(stallFinishEvent)
			pause(100 * time.Second)
			write(stallUsageEvent)
		}},
		{name: "45s prefill after a role chunk", play: func(_ *simulator, write func(string), pause func(time.Duration)) {
			write(roleEvent)
			pause(45 * time.Second)
			burst(write, 20)
		}},
		{name: "steady twelve tokens a minute", play: trickle(5*time.Second, 36)},
		{name: "tool call held back with logprobs stripped", tools: true, cause: StallToolsWithoutLogprobs, play: pauseBetween(45*time.Second, roleEvent)},
		{name: "tool request with logprobs then silent 45s", tools: true, cause: StallSilence, chargedAt: 30 * time.Second, play: func(_ *simulator, write func(string), pause func(time.Duration)) {
			burst(write, 20)
			write(stallLogprobsEvent)
			pause(45 * time.Second)
			burst(write, 20)
		}},
		{name: "three logprob tokens a minute", cause: StallRate, chargedAt: 160 * time.Second, play: func(_ *simulator, write func(string), pause func(time.Duration)) {
			burst(write, 20)
			for range 12 {
				pause(20 * time.Second)
				write(stallLogprobsEvent)
			}
		}},
		{name: "one held back token a second for 160s", play: func(_ *simulator, write func(string), pause func(time.Duration)) {
			burst(write, 20)
			for range 160 {
				pause(time.Second)
				write(stallLogprobsEvent)
			}
			burst(write, 1)
		}},
		{name: "silence that began in proof of compute generation", play: func(sim *simulator, write func(string), pause func(time.Duration)) {
			sim.snapshots.set(chain.PhaseSnapshot{EpochPhase: chain.EpochPhasePoCGenerate})
			burst(write, 20)
			pause(25 * time.Second)
			sim.snapshots.set(chain.PhaseSnapshot{})
			pause(10 * time.Second)
			burst(write, 20)
		}},
	}
}

type slowClient struct {
	recordingSink
	calls int
	hold  time.Duration
}

func (c *slowClient) Write(chunk []byte) (int, error) {
	c.calls++
	if c.calls == 3 {
		time.Sleep(c.hold)
	}
	return c.recordingSink.Write(chunk)
}

type stallRun struct {
	causes   []StallCause
	charged  int
	failures int
	stalled  int
	ejected  bool

	chargedAfter []time.Duration
	unlaunched   int
}

func newStallSimulator(t *testing.T, hosts int, threshold time.Duration) *simulator {
	t.Helper()
	return newStallSimulatorInMode(t, hosts, threshold, config.PoCModeRelaxed)
}

func newStallSimulatorInMode(t *testing.T, hosts int, threshold time.Duration, pocMode string) *simulator {
	t.Helper()
	settings := config.Defaults()
	policy := EscalationPolicyFromConfig(settings.Engine)
	policy.MidAnswerStall = threshold
	sim := newSimulatorInPhase(t, policy, hosts, qwenModel, config.Modes{PoCMode: pocMode}, chain.PhaseSnapshot{})
	sim.engine.deps.Now = time.Now
	sim.engine.deps.Timer = newWallTimer
	sim.perf.health = perf.NewTracker(config.NewHolder(&settings), time.Now)
	return sim
}

func awaitDrainedRace(t *testing.T, sim *simulator) RaceOutcome {
	t.Helper()
	select {
	case outcome := <-sim.metrics.races:
		return outcome
	case <-time.After(time.Hour):
		t.Fatal("the drained race never reported an outcome")
		return RaceOutcome{}
	}
}

func failedSamples(sim *simulator) int {
	failed := 0
	for _, sample := range sim.perf.recorded() {
		if sample.ParticipantKey == "host-0" && !sample.Responsive && !sample.Charged {
			failed++
		}
	}
	return failed
}

func runStallScenario(t *testing.T, scenario stallScenario, threshold time.Duration) stallRun {
	t.Helper()
	pocMode := config.PoCModeRelaxed
	if scenario.bypassOff {
		pocMode = config.PoCModeOff
	}
	sim := newStallSimulatorInMode(t, 1, threshold, pocMode)
	run := stallRun{}
	for round := range stallRounds {
		for other := range stallHealthyHosts {
			sim.perf.health.RecordSample(perf.Sample{ParticipantKey: fmt.Sprintf("other-%d", other), Model: qwenModel, Responsive: true})
		}
		sim.snapshots.set(chain.PhaseSnapshot{})
		nonce := uint64(stallFirstNonce + round)
		before := failedSamples(sim)
		sim.host(nonce, 0, "host-0", &hostScript{receipt: true, confirmed: true, finished: !scenario.hangs, drive: func(ctx context.Context, write func(string)) error {
			started, seen := time.Now(), false
			observe := func() {
				synctest.Wait()
				run.ejected = run.ejected || sim.perf.health.Ejected("host-0", qwenModel)
				if !seen && failedSamples(sim) > before {
					seen = true
					run.chargedAfter = append(run.chargedAfter, time.Since(started))
				}
			}
			pause := func(length time.Duration) {
				observe()
				for range length / time.Second {
					time.Sleep(time.Second)
					observe()
				}
			}
			scenario.play(sim, write, pause)
			if scenario.hangs {
				<-ctx.Done()
				return ctx.Err()
			}
			write(stallDoneEvent)
			return nil
		}})
		request := sim.profile()
		request.HasTools = scenario.tools
		_, _ = sim.engine.Run(context.Background(), request, &slowClient{hold: scenario.slowClient})
		reported := sim.reported(t)
		<-sim.ledger.rows
		_ = sim.timeoutEvents()
		attempt := attemptFor(t, reported, nonce)
		run.causes = append(run.causes, attempt.Stall)
		if attempt.StallCharged {
			run.charged++
		}
		run.ejected = run.ejected || sim.perf.health.Ejected("host-0", qwenModel)
	}
	run.failures = failedSamples(sim)
	for _, sample := range sim.perf.recorded() {
		if sample.ParticipantKey == "host-0" && !sample.Responsive && sample.LaunchedAt.IsZero() {
			run.unlaunched++
		}
	}
	for _, move := range sim.windows.recorded() {
		if move.participant == "host-0" && move.verdict == limits.DecodeStalled {
			run.stalled++
		}
	}
	sim.engine.Stop()
	return run
}

// Test flow:
//  1. Play each mid-answer scenario five races in a row on one host of a fake-clock race, with the stall parameter at 30s and at 0.
//  2. Assert each race reports the scenario's stall cause.
//  3. Assert only a silence or rate cause under a set parameter is charged, while the answer is still running, and a stream that never finishes keeps the failed sample it always earned.
func TestAStalledAnswerIsChargedOncePerRaceAndOnlyWhenTheParameterIsSet(t *testing.T) {
	for _, threshold := range []time.Duration{stallThresholdUnderTest, 0} {
		for _, scenario := range stallScenarios() {
			t.Run(fmt.Sprintf("%s at %v", scenario.name, threshold), func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					run := runStallScenario(t, scenario, threshold)

					charges := 0
					if threshold > 0 && (scenario.cause == StallSilence || scenario.cause == StallRate) {
						charges = stallRounds
					}
					failures := charges
					if scenario.hangs {
						failures = stallRounds
					}
					for round, cause := range run.causes {
						if cause != scenario.cause {
							t.Errorf("race %d stall cause = %q, want %q", round, cause, scenario.cause)
						}
					}
					if run.charged != charges || run.failures != failures || run.stalled != charges {
						t.Errorf("charged/failed samples/stalled windows = %d/%d/%d, want %d/%d/%d", run.charged, run.failures, run.stalled, charges, failures, charges)
					}
					if threshold > 0 {
						for round, after := range run.chargedAfter {
							if after != scenario.chargedAt {
								t.Errorf("race %d charged after %v, want %v", round, after, scenario.chargedAt)
							}
						}
						if len(run.chargedAfter) != charges {
							t.Errorf("charged during %d races, want %d", len(run.chargedAfter), charges)
						}
					}
					if run.unlaunched != 0 {
						t.Errorf("failed samples without a launch time = %d", run.unlaunched)
					}
					if run.ejected != (failures > 0) {
						t.Errorf("ejected = %t, want %t", run.ejected, failures > 0)
					}
				})
			})
		}
	}
}

// Test flow:
//  1. Normalize a request that declares tools under a tool choice of "none", and requests without a tool list whose history calls a tool.
//  2. Stream an answer for each that goes silent behind empty deltas for 45s, under a 30s stall parameter.
//  3. Assert the stall is reported as tools without logprobs and the host is not charged.
func TestARequestWhoseToolCallAParserCanDropIsNotChargedForAStallWithoutLogprobs(t *testing.T) {
	const (
		emptyDeltaEvent = `data: {"choices":[{"index":0,"delta":{},"finish_reason":null}],"token_ids":[7]}` + "\n\n"
		question        = `{"role":"user","content":"hi"}`
		call            = `{"role":"assistant","content":null,"tool_calls":[{"id":"c1","type":"function","function":{"name":"f","arguments":"{}"}}]}`
		answer          = `{"role":"tool","tool_call_id":"c1","content":"ok"}`
	)
	for name, fields := range map[string]string{
		"tool choice none":                 `"messages":[` + question + `],"tools":[{"type":"function","function":{"name":"f","parameters":{"type":"object"}}}],"tool_choice":"none"`,
		"tool history without a tool list": `"messages":[` + question + `,` + call + `,` + answer + `]`,
		"unanswered call in the history":   `"messages":[` + question + `,` + call + `,` + question + `]`,
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				normalized, err := filters.NormalizeRequest([]byte(`{"model":"m",`+fields+`}`), filters.Options{})
				if err != nil {
					t.Fatal(err)
				}
				sim := newStallSimulator(t, 1, stallThresholdUnderTest)
				sim.host(stallFirstNonce, 0, "host-0", &hostScript{receipt: true, confirmed: true, finished: true, drive: func(_ context.Context, write func(string)) error {
					write(contentEvent("x"))
					for range 5 {
						time.Sleep(9 * time.Second)
						write(emptyDeltaEvent)
					}
					write(stallFinishEvent)
					write(stallDoneEvent)
					return nil
				}})
				request := sim.profile()
				request.HasTools = normalized.HasTools

				_, err = sim.engine.Run(context.Background(), request, &recordingSink{})
				reported := sim.reported(t)
				<-sim.ledger.rows
				_ = sim.timeoutEvents()
				sim.engine.Stop()

				if err != nil {
					t.Fatal(err)
				}
				attempt := attemptFor(t, reported, stallFirstNonce)
				if attempt.Stall != StallToolsWithoutLogprobs || attempt.StallCharged {
					t.Errorf("stall = %q charged %t, want %q uncharged", attempt.Stall, attempt.StallCharged, StallToolsWithoutLogprobs)
				}
				for _, move := range sim.windows.recorded() {
					if move.participant == "host-0" && move.verdict == limits.DecodeStalled {
						t.Error("the host's window was judged decode stalled")
					}
				}
				if failed := failedSamples(sim); failed != 0 {
					t.Errorf("failed perf samples = %d, want none", failed)
				}
			})
		})
	}
}

// Test flow:
//  1. With the proof of compute bypass off, go silent for 40s during generation: once from before the phase into it, once from inside the phase until after it.
//  2. Assert neither silence is reported or charged.
func TestASilenceFromProofOfComputeIsExcusedWithTheBypassOff(t *testing.T) {
	generating := chain.PhaseSnapshot{EpochPhase: chain.EpochPhasePoCGenerate, RequestsBlocked: true}
	for name, play := range map[string]func(sim *simulator, write func(string), pause func(time.Duration)){
		"the phase is still on when the silence is judged": func(sim *simulator, write func(string), pause func(time.Duration)) {
			burst(write, 1)
			sim.snapshots.set(generating)
			pause(40 * time.Second)
			sim.snapshots.set(chain.PhaseSnapshot{})
			burst(write, 1)
		},
		"the phase ended before the silence was judged": func(sim *simulator, write func(string), pause func(time.Duration)) {
			sim.snapshots.set(generating)
			burst(write, 1)
			pause(20 * time.Second)
			sim.snapshots.set(chain.PhaseSnapshot{})
			pause(20 * time.Second)
			burst(write, 1)
		},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				run := runStallScenario(t, stallScenario{bypassOff: true, play: play}, stallThresholdUnderTest)

				if run.charged != 0 || run.causes[0] != StallNone {
					t.Errorf("charged = %d, cause = %q, want nothing", run.charged, run.causes[0])
				}
			})
		})
	}
}

// Test flow:
//  1. Run a race whose host goes silent for 100s from inside proof of compute generation, under a 120s stall parameter.
//  2. Assert the slow token rate that pause causes is not charged.
func TestASlowRateFromAPauseThatBeganInProofOfComputeIsExcused(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		run := runStallScenario(t, stallScenario{play: func(sim *simulator, write func(string), pause func(time.Duration)) {
			sim.snapshots.set(chain.PhaseSnapshot{EpochPhase: chain.EpochPhasePoCGenerate})
			burst(write, 1)
			pause(100 * time.Second)
			sim.snapshots.set(chain.PhaseSnapshot{})
			burst(write, 1)
		}}, 120*time.Second)

		if run.charged != 0 || run.causes[0] != StallNone {
			t.Errorf("charged = %d, cause = %q, want nothing", run.charged, run.causes[0])
		}
	})
}

type holdingFlusher struct {
	recordingSink
	flushes int
}

func (f *holdingFlusher) Flush() {
	f.flushes++
	if f.flushes == 2 {
		time.Sleep(45 * time.Second)
	}
	f.recordingSink.Flush()
}

// Test flow:
//  1. Stream an answer to a client whose second flush blocks for 45s.
//  2. Assert the blocked flush is not counted as the host's silence.
func TestAClientFlushThatBlocksIsNotTheHostsSilence(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		policy := EscalationPolicyFromConfig(config.Defaults().Engine)
		policy.MidAnswerStall = stallThresholdUnderTest
		sim := newSimulator(t, policy, 1, qwenModel)
		sim.engine.deps.Now = time.Now
		sim.engine.deps.Timer = newWallTimer
		sim.host(stallFirstNonce, 0, "host-0", &hostScript{receipt: true, confirmed: true, finished: true, flush: true, chunks: []string{contentEvent("a"), contentEvent("b"), contentEvent("c"), stallFinishEvent, stallDoneEvent}})

		_, _ = sim.engine.Run(context.Background(), sim.profile(), &holdingFlusher{})
		reported := sim.reported(t)
		<-sim.ledger.rows
		sim.engine.Stop()

		if attempt := attemptFor(t, reported, stallFirstNonce); attempt.Stall != StallNone || attempt.LongestSilence >= stallThresholdUnderTest {
			t.Errorf("stall = %q after %v, want none", attempt.Stall, attempt.LongestSilence)
		}
	})
}

// Test flow:
//  1. Judge an answer that was silent for 40s, once with a clean end and once for each end that is not the host's fault.
//  2. Assert only the clean end is counted as a stall.
func TestAStallFoundAtTheEndIsExcusedWhenTheAnswerDidNotFailOnTheHost(t *testing.T) {
	start := time.Unix(1_000, 0)
	for name, outcome := range map[string]AttemptOutcome{
		"clean end":        {},
		"diverged state":   {StateDivergent: true},
		"local fault":      {LocalFault: true},
		"gateway pressure": {GatewayPressure: true},
	} {
		t.Run(name, func(t *testing.T) {
			coordinator := &raceCoordinator{deps: raceDeps{Snapshots: &stubSnapshots{}, Modes: config.Modes{PoCMode: config.PoCModeRelaxed}}}
			attempt := &liveAttempt{meter: progressMeter{generating: func() bool { return false }}, completed: start.Add(40 * time.Second)}
			attempt.meter.observe(start, streamStep{content: true, progress: true})

			coordinator.judgeFinishedStall(attempt, outcome, attempt.completed)

			if wantStalled := name == "clean end"; (attempt.stall == StallSilence) != wantStalled {
				t.Errorf("stall = %q, want one: %t", attempt.stall, wantStalled)
			}
		})
	}
}

// Test flow:
//  1. Take a charged attempt ending won, lost, stalled, at the hard timeout and truncated.
//  2. Assert the window hears nothing the live judgement already said, and keeps what another failure says.
//  3. Assert every sample of a charged attempt is marked charged.
func TestAChargedAttemptIsNotJudgedTwiceWhenItEnds(t *testing.T) {
	for _, testCase := range []struct {
		name     string
		terminal Terminal
		open     bool
		verdict  limits.Verdict
		moves    bool
	}{
		{name: "won", terminal: TerminalWon, verdict: limits.LateSuccess, moves: true},
		{name: "lost", terminal: TerminalLost, verdict: limits.LateSuccess, moves: true},
		{name: "won, nonce left open", terminal: TerminalWon, open: true, verdict: limits.ModelOutcome},
		{name: "lost, nonce left open", terminal: TerminalLost, open: true, verdict: limits.ModelOutcome},
		{name: "stalled", terminal: TerminalStalled, verdict: limits.ModelOutcome},
		{name: "hard timeout", terminal: TerminalHardTimeout, verdict: limits.ModelOutcome},
		{name: "truncated", terminal: TerminalStreamTruncated, verdict: limits.TransportFault, moves: true},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			attempt := cleanAttempt()
			attempt.Terminal, attempt.StallCharged, attempt.NonceFinished = testCase.terminal, true, !testCase.open
			outcome := race(attempt)

			verdict, moves := outcome.Verdict(attempt)
			if verdict != testCase.verdict || moves != testCase.moves {
				t.Errorf("Verdict = (%v, %t), want (%v, %t)", verdict, moves, testCase.verdict, testCase.moves)
			}
			if sample, exemption := outcome.Sample(attempt); exemption == SampleRecorded && !sample.Charged {
				t.Error("Charged = false, want a charged attempt's sample marked")
			}
		})
	}
}

// Test flow:
//  1. Disconnect the client after the first content, leave the host silent for 45s and let it finish.
//  2. Assert the host is charged once, at the threshold.
func TestAStallAfterTheClientLeftIsStillCharged(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		sim := newStallSimulator(t, 1, stallThresholdUnderTest)
		ctx, disconnect := context.WithCancel(context.Background())
		sim.host(stallFirstNonce, 0, "host-0", &hostScript{receipt: true, confirmed: true, finished: true, drive: func(_ context.Context, write func(string)) error {
			burst(write, 5)
			disconnect()
			time.Sleep(stallThresholdUnderTest + time.Second)
			synctest.Wait()
			if failed := failedSamples(sim); failed != 1 {
				t.Errorf("failed samples at 31s = %d, want 1", failed)
			}
			time.Sleep(14 * time.Second)
			burst(write, 5)
			write(stallDoneEvent)
			return nil
		}})

		_, _ = sim.engine.Run(ctx, sim.profile(), &recordingSink{})
		reported := awaitDrainedRace(t, sim)
		<-sim.ledger.rows
		sim.engine.Stop()

		if attempt := attemptFor(t, reported, stallFirstNonce); !attempt.StallCharged || failedSamples(sim) != 1 {
			t.Errorf("charged = %t with %d failed samples, want one charge", attempt.StallCharged, failedSamples(sim))
		}
	})
}

// Test flow:
//  1. Hedge a slow first host; the first host answers and wins, then the second sends content and goes silent for 45s.
//  2. Assert the losing host is charged once and the winner is not.
func TestAStalledLoserIsChargedOnce(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		sim := newStallSimulator(t, 2, stallThresholdUnderTest)
		sim.host(stallFirstNonce, 0, "host-0", &hostScript{receipt: true, confirmed: true, finished: true, drive: func(_ context.Context, write func(string)) error {
			time.Sleep(40 * time.Second)
			burst(write, 5)
			write(stallDoneEvent)
			return nil
		}})
		sim.host(stallFirstNonce+1, 1, "host-1", &hostScript{receipt: true, confirmed: true, finished: true, drive: func(_ context.Context, write func(string)) error {
			time.Sleep(60 * time.Second)
			burst(write, 5)
			time.Sleep(45 * time.Second)
			burst(write, 5)
			write(stallDoneEvent)
			return nil
		}})

		_, _ = sim.engine.Run(context.Background(), sim.profile(), &recordingSink{})
		reported := awaitDrainedRace(t, sim)
		<-sim.ledger.rows
		sim.engine.Stop()

		winner, loser := attemptFor(t, reported, stallFirstNonce), attemptFor(t, reported, stallFirstNonce+1)
		if winner.Stall != StallNone || loser.Stall != StallSilence || !loser.StallCharged {
			t.Errorf("stall causes winner/loser = %q/%q charged %t, want none and a charged silence", winner.Stall, loser.Stall, loser.StallCharged)
		}
		stalled := 0
		for _, move := range sim.windows.recorded() {
			if move.verdict == limits.DecodeStalled {
				stalled++
			}
		}
		if stalled != 1 {
			t.Errorf("stalled window moves = %d, want 1", stalled)
		}
	})
}

// Test flow:
//  1. Ask a meter for its next judgement before content, mid-stream, inside a write that was not progress, and after a crossed pause.
//  2. Assert the write never pushes the judgement past the silence already run, and a crossed pause is due at once.
func TestTheProgressMeterSaysWhenToJudge(t *testing.T) {
	start := time.Unix(1_000, 0)
	at := start.Add
	meter := &progressMeter{generating: func() bool { return false }}

	if due := meter.due(at(0), stallThresholdUnderTest); !due.IsZero() {
		t.Errorf("due before content = %v, want none", due)
	}
	meter.observe(at(0), streamStep{content: true, progress: true})
	if due := meter.due(at(0), stallThresholdUnderTest); !due.Equal(at(stallThresholdUnderTest)) {
		t.Errorf("due = %v, want the threshold after the token", due.Sub(start))
	}
	meter.enter(at(29 * time.Second))
	if due := meter.due(at(29*time.Second), stallThresholdUnderTest); !due.Equal(at(30 * time.Second)) {
		t.Errorf("due inside a write = %v, want 30s", due.Sub(start))
	}
	meter.leave(at(40 * time.Second))
	meter.observe(at(80*time.Second), streamStep{progress: true})
	if due := meter.due(at(80*time.Second), stallThresholdUnderTest); due.After(at(80 * time.Second)) {
		t.Errorf("due after a crossed pause = %v, want at once", due.Sub(start))
	}
}
