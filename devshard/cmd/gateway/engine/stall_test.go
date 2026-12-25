package engine

import (
	"context"
	"fmt"
	"testing"
	"testing/synctest"
	"time"

	"devshard/cmd/gateway/chain"
	"devshard/cmd/gateway/config"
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
	play       func(sim *simulator, write func(string))
}

func burst(write func(string), tokens int) {
	for range tokens {
		write(contentEvent("x"))
	}
}

func stallScenarios() []stallScenario {
	pauseBetween := func(pause time.Duration, filler string) func(*simulator, func(string)) {
		return func(_ *simulator, write func(string)) {
			burst(write, 20)
			for range 5 {
				time.Sleep(pause / 5)
				if filler != "" {
					write(filler)
				}
			}
			burst(write, 20)
		}
	}
	trickle := func(every time.Duration, times int) func(*simulator, func(string)) {
		return func(_ *simulator, write func(string)) {
			for range times {
				burst(write, 1)
				time.Sleep(every)
			}
		}
	}
	return []stallScenario{
		{name: "pause 45s then resumes", cause: StallSilence, play: pauseBetween(45*time.Second, "")},
		{name: "pause 45s hidden by empty chunks", cause: StallSilence, play: pauseBetween(45*time.Second, roleEvent)},
		{name: "never resumes", cause: StallSilence, hangs: true, play: func(_ *simulator, write func(string)) { burst(write, 20) }},
		{name: "one token every 25s", cause: StallRate, play: trickle(25*time.Second, 12)},
		{name: "29s pauses six times", play: func(_ *simulator, write func(string)) {
			for range 6 {
				burst(write, 20)
				time.Sleep(29 * time.Second)
			}
		}},
		{name: "client holds a write 45s", slowClient: 45 * time.Second, play: func(_ *simulator, write func(string)) { burst(write, 20) }},
		{name: "45s across proof of compute generation", play: func(sim *simulator, write func(string)) {
			burst(write, 20)
			sim.snapshots.set(chain.PhaseSnapshot{RequestsBlocked: true, EpochPhase: chain.EpochPhasePoCGenerate})
			time.Sleep(45 * time.Second)
			burst(write, 20)
		}},
		{name: "logprob-only chunks for 45s", play: pauseBetween(45*time.Second, stallLogprobsEvent)},
		{name: "100s between finish reason and usage", play: func(_ *simulator, write func(string)) {
			burst(write, 20)
			write(stallFinishEvent)
			time.Sleep(100 * time.Second)
			write(stallUsageEvent)
		}},
		{name: "45s prefill after a role chunk", play: func(_ *simulator, write func(string)) {
			write(roleEvent)
			time.Sleep(45 * time.Second)
			burst(write, 20)
		}},
		{name: "steady twelve tokens a minute", play: trickle(5*time.Second, 36)},
		{name: "tool call held back with logprobs stripped", tools: true, cause: StallToolsWithoutLogprobs, play: pauseBetween(45*time.Second, roleEvent)},
		{name: "tool request with logprobs then silent 45s", tools: true, cause: StallSilence, play: func(_ *simulator, write func(string)) {
			burst(write, 20)
			write(stallLogprobsEvent)
			time.Sleep(45 * time.Second)
			burst(write, 20)
		}},
		{name: "three logprob tokens a minute", cause: StallRate, play: func(_ *simulator, write func(string)) {
			burst(write, 20)
			for range 12 {
				time.Sleep(20 * time.Second)
				write(stallLogprobsEvent)
			}
		}},
		{name: "one held back token a second for 160s", play: func(_ *simulator, write func(string)) {
			burst(write, 20)
			for range 160 {
				time.Sleep(time.Second)
				write(stallLogprobsEvent)
			}
			burst(write, 1)
		}},
		{name: "silence that began in proof of compute generation", play: func(sim *simulator, write func(string)) {
			sim.snapshots.set(chain.PhaseSnapshot{EpochPhase: chain.EpochPhasePoCGenerate})
			burst(write, 20)
			time.Sleep(25 * time.Second)
			sim.snapshots.set(chain.PhaseSnapshot{})
			time.Sleep(10 * time.Second)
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
}

func runStallScenario(t *testing.T, scenario stallScenario, threshold time.Duration) stallRun {
	t.Helper()
	settings := config.Defaults()
	policy := EscalationPolicyFromConfig(settings.Engine)
	policy.MidAnswerStall = threshold
	sim := newSimulatorInPhase(t, policy, 1, qwenModel, config.Modes{PoCMode: config.PoCModeRelaxed}, chain.PhaseSnapshot{})
	sim.engine.deps.Now = time.Now
	sim.engine.deps.Timer = newWallTimer
	sim.perf.health = perf.NewTracker(config.NewHolder(&settings), time.Now)
	run := stallRun{}
	for round := range stallRounds {
		for other := range stallHealthyHosts {
			sim.perf.health.RecordSample(perf.Sample{ParticipantKey: fmt.Sprintf("other-%d", other), Model: qwenModel, Responsive: true})
		}
		sim.snapshots.set(chain.PhaseSnapshot{})
		nonce := uint64(stallFirstNonce + round)
		sim.host(nonce, 0, "host-0", &hostScript{receipt: true, confirmed: true, finished: !scenario.hangs, drive: func(ctx context.Context, write func(string)) error {
			scenario.play(sim, write)
			if scenario.hangs {
				<-ctx.Done()
				return ctx.Err()
			}
			write(stallDoneEvent)
			return nil
		}})
		request := sim.profile()
		request.ToolsCallable = scenario.tools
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
	for _, sample := range sim.perf.recorded() {
		if sample.ParticipantKey == "host-0" && !sample.Responsive {
			run.failures++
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
//  3. Assert only a silence or rate cause under a set parameter is charged, and a stream that never finishes keeps the failed sample it always earned.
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
					if run.ejected != (failures > 0) {
						t.Errorf("ejected = %t, want %t", run.ejected, failures > 0)
					}
				})
			})
		}
	}
}

// Test flow:
//  1. Run a race whose host goes silent for 100s from inside proof of compute generation, under a 120s stall parameter.
//  2. Assert the slow token rate that pause causes is not charged.
func TestASlowRateFromAPauseThatBeganInProofOfComputeIsExcused(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		run := runStallScenario(t, stallScenario{play: func(sim *simulator, write func(string)) {
			sim.snapshots.set(chain.PhaseSnapshot{EpochPhase: chain.EpochPhasePoCGenerate})
			burst(write, 1)
			time.Sleep(100 * time.Second)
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
//  2. Assert only the clean end is charged.
func TestAStallFoundAtTheEndIsExcusedWhenTheAnswerDidNotFailOnTheHost(t *testing.T) {
	start := time.Unix(1_000, 0)
	for name, outcome := range map[string]AttemptOutcome{
		"clean end":        {},
		"diverged state":   {StateDivergent: true},
		"local fault":      {LocalFault: true},
		"gateway pressure": {GatewayPressure: true},
	} {
		t.Run(name, func(t *testing.T) {
			coordinator := &raceCoordinator{deps: raceDeps{Policy: EscalationPolicy{MidAnswerStall: stallThresholdUnderTest}, Snapshots: &stubSnapshots{}, Modes: config.Modes{PoCMode: config.PoCModeRelaxed}}}
			attempt := &liveAttempt{meter: progressMeter{generating: func() bool { return false }}, completed: start.Add(40 * time.Second)}
			attempt.meter.observe(start, streamStep{content: true, progress: true})

			coordinator.judgeStall(attempt, outcome)

			if wantCharged := name == "clean end"; attempt.stallCharged != wantCharged {
				t.Errorf("charged = %t, want %t", attempt.stallCharged, wantCharged)
			}
		})
	}
}
