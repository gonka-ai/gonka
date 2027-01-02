package limits

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

const (
	ceilingHost         = "host"
	plainRequests       = 8
	ceilingInputTokens  = 40_000
	ceilingOutputTokens = 4_096
)

var ceilingRequest = TokenCost{Input: ceilingInputTokens, Output: ceilingOutputTokens}

var (
	preservedPhase = PoCPhase{Source: PoCCeilingPreserved}
	floorOnlyPhase = PoCPhase{Source: PoCCeilingFloorOnly}
)

func pocCeilingConfig(pocRequestsPer10000Weight float64) ParticipantConfig {
	settings := weightedConfig()
	settings.Pricing.PoCInputTokensPer10000Weight = pocRequestsPer10000Weight * ceilingInputTokens
	settings.Pricing.PoCOutputTokensPer10000Weight = pocRequestsPer10000Weight * ceilingOutputTokens
	return settings
}

func trackedCeilingLimiter(pocRequestsPer10000Weight float64) *ParticipantLimiter {
	limiter := newTestLimiter(pocCeilingConfig(pocRequestsPer10000Weight), fixedNow(earnedEpoch))
	release, _ := limiter.Acquire(ceilingHost, earnedModel, oneToken)
	release()
	return limiter
}

func observeHost(limiter *ParticipantLimiter, weight float64, phase PoCPhase) {
	limiter.ObserveWeights(map[string]map[string]float64{earnedModel: {ceilingHost: weight}}, phase)
}

func requests(count int) (input, output float64) {
	return float64(count * ceilingInputTokens), float64(count * ceilingOutputTokens)
}

func busyCycle(t *testing.T, limiter *ParticipantLimiter) {
	t.Helper()
	var releases []func()
	for {
		release, admission := limiter.Acquire(ceilingHost, earnedModel, ceilingRequest)
		if admission != AdmissionOpen {
			break
		}
		releases = append(releases, release)
	}
	limiter.OnResult(Result{Participant: ceilingHost, Model: earnedModel, Verdict: Success, Carried: ceilingRequest})
	for _, release := range releases {
		release()
	}
}

func wantWindowRequests(t *testing.T, limiter *ParticipantLimiter, wantRequests int, context string) {
	t.Helper()
	wantInput, wantOutput := requests(wantRequests)
	gotInput, gotOutput := limiter.windowsOf(t, ceilingHost, earnedModel)
	if gotInput != wantInput || gotOutput != wantOutput {
		t.Fatalf("%s: windows = (%v, %v) tokens, want %d requests (%v, %v)", context, gotInput, gotOutput, wantRequests, wantInput, wantOutput)
	}
}

func wantCeilingRequests(t *testing.T, limiter *ParticipantLimiter, wantRequests int, wantSource PoCCeilingSource) {
	t.Helper()
	window, tracked := limiter.WindowFor(ceilingHost, earnedModel)
	if !tracked {
		t.Fatal("the host is not tracked")
	}
	wantInput, wantOutput := requests(wantRequests)
	if float64(window.PoCCeilingInputTokens) != wantInput || float64(window.PoCCeilingOutputTokens) != wantOutput || window.PoCCeilingSource != wantSource {
		t.Fatalf("ceiling = (%d, %d) %q, want %d requests (%v, %v) %q", window.PoCCeilingInputTokens, window.PoCCeilingOutputTokens, window.PoCCeilingSource, wantRequests, wantInput, wantOutput, wantSource)
	}
}

// Test flow:
//  1. Build a limiter whose PoC rate buys 16 requests per 10000 weight against 8 at the plain rate, observe a weight of 10000 outside a PoC phase, and run 10 busy cycles that grow the windows to 18 requests.
//  2. Observe the same weight under a preserved PoC phase.
//  3. Assert both windows drop at once to the 16 requests the PoC rate buys and the host reports that ceiling.
func TestTheCeilingLowersAGrownWindowWhenThePhaseArms(t *testing.T) {
	t.Parallel()
	limiter := trackedCeilingLimiter(16)
	observeHost(limiter, 10_000, PoCPhaseOff)
	for range 10 {
		busyCycle(t, limiter)
	}
	wantWindowRequests(t, limiter, 18, "before the phase")

	observeHost(limiter, 10_000, preservedPhase)

	wantWindowRequests(t, limiter, 16, "after the phase armed")
	wantCeilingRequests(t, limiter, 16, PoCCeilingPreserved)
}

// Test flow:
//  1. Build a limiter whose PoC rate buys 16 requests per 10000 weight and observe a weight of 10000 under a preserved PoC phase, so the windows start at the plain 8 requests.
//  2. Run 12 busy cycles, each of which would grow the windows by one request, and after each one assert the windows stay within 16 requests.
//  3. Assert the windows end exactly at the 16 requests, the ceiling.
func TestGrowthStopsAtThePoCCeiling(t *testing.T) {
	t.Parallel()
	limiter := trackedCeilingLimiter(16)
	observeHost(limiter, 10_000, preservedPhase)
	wantWindowRequests(t, limiter, plainRequests, "at the start of the phase")
	ceilingInput, ceilingOutput := requests(16)

	for cycle := range 12 {
		busyCycle(t, limiter)
		input, output := limiter.windowsOf(t, ceilingHost, earnedModel)
		if input > ceilingInput || output > ceilingOutput {
			t.Fatalf("cycle %d: windows = (%v, %v), past the ceiling (%v, %v)", cycle, input, output, ceilingInput, ceilingOutput)
		}
	}

	wantWindowRequests(t, limiter, 16, "after the busy cycles")
}

// Test flow:
//  1. Build a limiter whose PoC rate buys 6 requests per 10000 weight against 8 at the plain rate and observe a weight of 10000 under a preserved PoC phase.
//  2. Assert the ceiling and both windows are the 6 requests the PoC rate buys.
//  3. Observe a weight of 5000 and assert the ceiling and both windows follow it down to 3 requests.
//  4. Observe a weight of 20000 and assert the ceiling and both windows rise to 12 requests.
func TestTheCeilingFollowsPreservedWeightOnEveryPoll(t *testing.T) {
	t.Parallel()
	limiter := trackedCeilingLimiter(6)
	observeHost(limiter, 10_000, preservedPhase)
	wantCeilingRequests(t, limiter, 6, PoCCeilingPreserved)
	wantWindowRequests(t, limiter, 6, "at the first weight")

	observeHost(limiter, 5_000, preservedPhase)

	wantCeilingRequests(t, limiter, 3, PoCCeilingPreserved)
	wantWindowRequests(t, limiter, 3, "after the weight halved")

	observeHost(limiter, 20_000, preservedPhase)

	wantCeilingRequests(t, limiter, 12, PoCCeilingPreserved)
	wantWindowRequests(t, limiter, 12, "after the weight quadrupled")
}

// Test flow:
//  1. Build a limiter whose PoC rate buys 2 requests per 10000 weight against 8 at the plain rate and observe a weight of 10000 under a preserved PoC phase.
//  2. Assert the windows start at the 2-request ceiling, not the plain 8.
//  3. Observe the same weight with the phase over.
//  4. Assert the ceiling is gone and the windows are back at the plain 8-request start, with the source off.
func TestTheCeilingLiftsAtPhaseEndToThePlainStart(t *testing.T) {
	t.Parallel()
	limiter := trackedCeilingLimiter(2)
	observeHost(limiter, 10_000, preservedPhase)
	wantWindowRequests(t, limiter, 2, "during the phase")

	observeHost(limiter, 10_000, PoCPhaseOff)

	wantWindowRequests(t, limiter, plainRequests, "after the phase ended")
	wantCeilingRequests(t, limiter, 0, PoCCeilingOff)
}

// Test flow:
//  1. Build a limiter whose PoC rate buys 2 requests per 10000 weight, observe a weight of 10000 under a preserved PoC phase and take two requests, one over the other's tokens.
//  2. Assert a third plain acquire is refused as a full window and an overdraft is refused as the PoC ceiling.
//  3. Assert the refusals are counted per model and path, one acquire and one overdraft.
//  4. Release everything and assert an idle host still admits one request three times the ceiling's size, and then refuses a further overdraft.
func TestOverdraftIsRefusedAtTheCeilingButAnIdleHostStillAdmits(t *testing.T) {
	t.Parallel()
	limiter := trackedCeilingLimiter(2)
	observeHost(limiter, 10_000, preservedPhase)
	releases := make([]func(), 0, 2)
	for range 2 {
		release, admission := limiter.Acquire(ceilingHost, earnedModel, ceilingRequest)
		if admission != AdmissionOpen {
			t.Fatalf("a request inside the ceiling was refused with %q", admission)
		}
		releases = append(releases, release)
	}

	if _, admission := limiter.Acquire(ceilingHost, earnedModel, ceilingRequest); admission != AdmissionWindowFull {
		t.Fatalf("the third acquire = %q, want the full window", admission)
	}
	if _, admission := limiter.Overdraft(ceilingHost, earnedModel, ceilingRequest); admission != AdmissionPoCCeiling {
		t.Fatalf("the forced send = %q, want the PoC ceiling", admission)
	}

	refusals := limiter.PoCRefusals()
	if len(refusals) != 2 || refusals[0] != (PoCRefusal{Model: earnedModel, Path: PoCPathAcquire, Count: 1}) || refusals[1] != (PoCRefusal{Model: earnedModel, Path: PoCPathOverdraft, Count: 1}) {
		t.Fatalf("refusals = %+v, want one acquire and one overdraft for %q", refusals, earnedModel)
	}
	for _, release := range releases {
		release()
	}
	oversized := TokenCost{Input: 3 * 2 * ceilingInputTokens, Output: 3 * 2 * ceilingOutputTokens}
	release, admission := limiter.Overdraft(ceilingHost, earnedModel, oversized)
	if admission != AdmissionOpen {
		t.Fatalf("an idle host refused one oversized request with %q", admission)
	}
	defer release()
	if _, admission := limiter.Overdraft(ceilingHost, earnedModel, ceilingRequest); admission != AdmissionPoCCeiling {
		t.Fatalf("the forced send on top of the oversized request = %q, want the PoC ceiling", admission)
	}
}

// Test flow:
//  1. Build a limiter whose PoC rate buys 16 requests per 10000 weight against 8 at the plain rate and observe a weight of 10000 under a preserved PoC phase.
//  2. Take the 8 requests the window holds, then assert a plain acquire is refused as a full window.
//  3. Force 8 more requests with `Overdraft`, which cross the window and stay inside the 16-request ceiling, and assert all are admitted.
//  4. Assert the next forced send is refused as the PoC ceiling.
func TestOverdraftCrossesTheWindowButNotTheCeiling(t *testing.T) {
	t.Parallel()
	limiter := trackedCeilingLimiter(16)
	observeHost(limiter, 10_000, preservedPhase)
	for range plainRequests {
		if _, admission := limiter.Acquire(ceilingHost, earnedModel, ceilingRequest); admission != AdmissionOpen {
			t.Fatalf("a request inside the window was refused with %q", admission)
		}
	}
	if _, admission := limiter.Acquire(ceilingHost, earnedModel, ceilingRequest); admission != AdmissionWindowFull {
		t.Fatalf("the ninth acquire = %q, want the full window", admission)
	}

	for forced := range plainRequests {
		if _, admission := limiter.Overdraft(ceilingHost, earnedModel, ceilingRequest); admission != AdmissionOpen {
			t.Fatalf("forced send %d = %q, want it admitted inside the ceiling", forced, admission)
		}
	}

	if _, admission := limiter.Overdraft(ceilingHost, earnedModel, ceilingRequest); admission != AdmissionPoCCeiling {
		t.Fatalf("the forced send past the ceiling = %q, want the PoC ceiling", admission)
	}
}

// Test flow:
//  1. Build a limiter that prices at the plain 8 requests per 10000 weight, observe a weight of 40000 under a floor-only phase, which is 32 requests at the plain rate.
//  2. Assert the ceiling is one full request, source floor-only, and the windows are one request.
//  3. Take one request, then assert a second acquire is refused as a full window and an overdraft as the PoC ceiling.
func TestFloorOnlyHoldsOneFullRequest(t *testing.T) {
	t.Parallel()
	limiter := trackedCeilingLimiter(16)
	observeHost(limiter, 40_000, floorOnlyPhase)
	wantCeilingRequests(t, limiter, 1, PoCCeilingFloorOnly)
	wantWindowRequests(t, limiter, 1, "under the floor-only phase")

	if _, admission := limiter.Acquire(ceilingHost, earnedModel, ceilingRequest); admission != AdmissionOpen {
		t.Fatalf("the first request = %q, want it admitted", admission)
	}

	if _, admission := limiter.Acquire(ceilingHost, earnedModel, ceilingRequest); admission != AdmissionWindowFull {
		t.Fatalf("the second acquire = %q, want the full window", admission)
	}
	if _, admission := limiter.Overdraft(ceilingHost, earnedModel, ceilingRequest); admission != AdmissionPoCCeiling {
		t.Fatalf("the forced send = %q, want the PoC ceiling", admission)
	}
}

// Test flow:
//  1. Build a limiter with a PoC rate of 0 and observe a weight of 10000 under a preserved PoC phase.
//  2. Assert no ceiling is reported, the source is off and the windows are the plain 8 requests.
//  3. Run 10 busy cycles and assert the windows grow to 18 requests, unbounded.
//  4. Take the windows full and assert a forced send is still admitted over them.
func TestAZeroPoCRateLeavesWindowsAsBefore(t *testing.T) {
	t.Parallel()
	limiter := trackedCeilingLimiter(0)
	observeHost(limiter, 10_000, preservedPhase)
	wantCeilingRequests(t, limiter, 0, PoCCeilingOff)
	wantWindowRequests(t, limiter, plainRequests, "with the PoC rate at 0")

	for range 10 {
		busyCycle(t, limiter)
	}

	wantWindowRequests(t, limiter, 18, "after the busy cycles")
	for range 18 {
		limiter.Acquire(ceilingHost, earnedModel, ceilingRequest)
	}
	if _, admission := limiter.Overdraft(ceilingHost, earnedModel, ceilingRequest); admission != AdmissionOpen {
		t.Fatalf("the forced send = %q, want it admitted with no ceiling armed", admission)
	}
}

// Test flow:
//  1. Build a limiter whose PoC rate buys 16 requests per 10000 weight and observe a weight of 1 and then 0 under a preserved PoC phase.
//  2. Assert each time the ceiling is one full request, not the handful of tokens the weight buys.
func TestTheCeilingNeverFallsBelowOneFullRequest(t *testing.T) {
	t.Parallel()
	limiter := trackedCeilingLimiter(16)

	for _, weight := range []float64{1, 0} {
		observeHost(limiter, weight, preservedPhase)

		wantCeilingRequests(t, limiter, 1, PoCCeilingPreserved)
	}
}

// Test flow:
//  1. Build a limiter whose PoC rate buys 16 requests per 10000 weight, observe a weight of 10000 under a preserved PoC phase and grow the windows to the 16-request ceiling.
//  2. Reconfigure with a PoC rate of 8 requests and assert the ceiling and both windows drop to 8 requests.
//  3. Reconfigure with a PoC rate of 0 and assert the ceiling is gone.
func TestReconfigureKeepsTheCeiling(t *testing.T) {
	t.Parallel()
	limiter := trackedCeilingLimiter(16)
	observeHost(limiter, 10_000, preservedPhase)
	for range 10 {
		busyCycle(t, limiter)
	}
	wantWindowRequests(t, limiter, 16, "at the ceiling")

	limiter.Reconfigure(pocCeilingConfig(8))

	wantCeilingRequests(t, limiter, 8, PoCCeilingPreserved)
	wantWindowRequests(t, limiter, 8, "after the rate halved")

	limiter.Reconfigure(pocCeilingConfig(0))

	wantCeilingRequests(t, limiter, 0, PoCCeilingOff)
}

// Test flow:
//  1. Build a limiter whose PoC rate buys 2 requests per 10000 weight and observe a weight of 10000 under a preserved PoC phase.
//  2. Reset every window.
//  3. Assert the windows reopen at the 2-request ceiling, not the plain 8-request start.
func TestResetAllReopensUnderTheCeiling(t *testing.T) {
	t.Parallel()
	limiter := trackedCeilingLimiter(2)
	observeHost(limiter, 10_000, preservedPhase)
	limiter.Acquire(ceilingHost, earnedModel, ceilingRequest)

	limiter.ResetAll()

	wantWindowRequests(t, limiter, 2, "after the reset")
}

// Test flow:
//  1. Build a limiter, report a context of 80000 tokens and observe a weight of 100, whose PoC share is far below one request, under a preserved PoC phase.
//  2. Assert the input ceiling and window are the 80000-token request.
//  3. Report a context of 40000 tokens.
//  4. Assert the ceiling and the input window follow it down to 40000.
func TestObserveModelsKeepsTheCeiling(t *testing.T) {
	t.Parallel()
	limiter := trackedCeilingLimiter(16)
	limiter.ObserveModels(map[string]int64{earnedModel: 2 * ceilingInputTokens})
	observeHost(limiter, 100, preservedPhase)
	window, _ := limiter.WindowFor(ceilingHost, earnedModel)
	if window.PoCCeilingInputTokens != 2*ceilingInputTokens || window.InputWindowTokens != 2*ceilingInputTokens {
		t.Fatalf("input ceiling = %d and window = %v, want both at the 80000-token request", window.PoCCeilingInputTokens, window.InputWindowTokens)
	}

	limiter.ObserveModels(map[string]int64{earnedModel: ceilingInputTokens})

	window, _ = limiter.WindowFor(ceilingHost, earnedModel)
	if window.PoCCeilingInputTokens != ceilingInputTokens || window.InputWindowTokens != ceilingInputTokens {
		t.Fatalf("input ceiling = %d and window = %v after the context shrank, want both at %d", window.PoCCeilingInputTokens, window.InputWindowTokens, ceilingInputTokens)
	}
}

// Test flow:
//  1. Build a limiter whose PoC rate buys 2 requests per 10000 weight, observe a weight of 10000 under a preserved PoC phase and take both requests the ceiling allows.
//  2. Trip the host's cut-off with a transport fault, let it lapse to half-open and offer a probe a further request wide.
//  3. Assert the probe is refused as the PoC ceiling while the two requests are still in flight.
//  4. Release them and assert the idle host takes the probe.
func TestAHalfOpenProbeIsHeldAtTheCeilingOnABusyHost(t *testing.T) {
	t.Parallel()
	settings := pocCeilingConfig(2)
	settings.AfterFailures, settings.BaseOpen, settings.MaxOpen = 1, time.Minute, time.Minute
	clock := newMovingClock(testEpoch)
	limiter := newTestLimiter(settings, clock.now)
	observeHost(limiter, 10_000, preservedPhase)
	releases := make([]func(), 0, 2)
	for range 2 {
		release, admission := limiter.Acquire(ceilingHost, earnedModel, ceilingRequest)
		if admission != AdmissionOpen {
			t.Fatalf("a request inside the ceiling was refused with %q", admission)
		}
		releases = append(releases, release)
	}
	limiter.answered(ceilingHost, earnedModel, TransportFault)
	clock.advance(2 * time.Minute)

	if _, admission := limiter.Acquire(ceilingHost, earnedModel, ceilingRequest); admission != AdmissionPoCCeiling {
		t.Fatalf("the probe on a busy host = %q, want the PoC ceiling", admission)
	}

	for _, release := range releases {
		release()
	}
	if _, admission := limiter.Acquire(ceilingHost, earnedModel, ceilingRequest); admission != AdmissionOpen {
		t.Fatalf("the probe on an idle host = %q, want it admitted", admission)
	}
}

// Test flow:
//  1. Build a limiter with a PoC rate of 0 and observe a weight of 40000 under a floor-only phase.
//  2. Assert no ceiling is reported and the windows are the plain 32 requests.
func TestAZeroPoCRateTurnsTheFloorOnlyCeilingOffToo(t *testing.T) {
	t.Parallel()
	limiter := trackedCeilingLimiter(0)

	observeHost(limiter, 40_000, floorOnlyPhase)

	wantCeilingRequests(t, limiter, 0, PoCCeilingOff)
	wantWindowRequests(t, limiter, 4*plainRequests, "under the floor-only phase with the rate at 0")
}

// Test flow:
//  1. Build a limiter whose PoC rate buys 2 requests per 10000 weight, observe a weight of 10000 under a preserved PoC phase and take a request.
//  2. Clear the host's quarantine.
//  3. Assert both windows reopen at the 2-request ceiling, not the plain 8-request start.
func TestClearingAQuarantineReopensUnderTheCeiling(t *testing.T) {
	t.Parallel()
	limiter := trackedCeilingLimiter(2)
	observeHost(limiter, 10_000, preservedPhase)
	limiter.Acquire(ceilingHost, earnedModel, ceilingRequest)

	limiter.ClearQuarantine(ceilingHost)

	wantWindowRequests(t, limiter, 2, "after the quarantine cleared")
}

// Test flow:
//  1. Build a limiter whose PoC rate buys 2 requests of input but one request of output per 10000 weight, observe a weight of 10000 under a preserved PoC phase and take one request.
//  2. Force a second request, whose input fits the 2-request input ceiling and whose output goes past the 1-request output ceiling.
//  3. Assert the forced send is refused as the PoC ceiling.
func TestOverdraftIsRefusedWhenOnlyTheOutputIsPastTheCeiling(t *testing.T) {
	t.Parallel()
	settings := pocCeilingConfig(2)
	settings.Pricing.PoCOutputTokensPer10000Weight = ceilingOutputTokens
	limiter := newTestLimiter(settings, fixedNow(earnedEpoch))
	release, _ := limiter.Acquire(ceilingHost, earnedModel, oneToken)
	release()
	observeHost(limiter, 10_000, preservedPhase)
	if _, admission := limiter.Acquire(ceilingHost, earnedModel, ceilingRequest); admission != AdmissionOpen {
		t.Fatalf("the first request = %q, want it admitted", admission)
	}

	if _, admission := limiter.Overdraft(ceilingHost, earnedModel, ceilingRequest); admission != AdmissionPoCCeiling {
		t.Fatalf("the forced send past the output ceiling = %q, want the PoC ceiling", admission)
	}
}

// Test flow:
//  1. Build a limiter whose PoC rate buys 2 requests per 10000 weight against 8 at the plain rate and observe a weight of 10000 under a preserved PoC phase, so the windows start at the 2-request ceiling.
//  2. Report an overload, which narrows both windows.
//  3. Assert the windows stay at the 2 requests of the ceiling rather than floor at the plain 8.
func TestNarrowingFloorsAtTheCeilingWhenThePoCRateIsBelowThePlainRate(t *testing.T) {
	t.Parallel()
	limiter := trackedCeilingLimiter(2)
	observeHost(limiter, 10_000, preservedPhase)

	limiter.OnResult(Result{Participant: ceilingHost, Model: earnedModel, Verdict: Overload, Carried: ceilingRequest})

	wantWindowRequests(t, limiter, 2, "after the overload")
}

// Test flow:
//  1. Build a limiter under a preserved phase with a one-failure cut-off and fill the host's window: once up to a ceiling of 2 requests, once below a ceiling of 16.
//  2. For the half-open case, open the cut-off with a transport fault and let its open period pass.
//  3. Assert the peek names the PoC ceiling on a host held there, and a full window on a host below it.
//  4. Assert the host view answers by the same rule and calls none of them available.
func TestAdmitsNamesThePoCCeilingOnAHostHeldThere(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name     string
		rate     float64
		requests int
		halfOpen bool
		want     Admission
	}{
		{name: "full window at the ceiling", rate: 2, requests: 2, want: AdmissionPoCCeiling},
		{name: "half-open at the ceiling", rate: 2, requests: 2, halfOpen: true, want: AdmissionPoCCeiling},
		{name: "full window below the ceiling", rate: 16, requests: plainRequests, want: AdmissionWindowFull},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()
			settings := pocCeilingConfig(testCase.rate)
			settings.AfterFailures, settings.BaseOpen, settings.MaxOpen = 1, time.Minute, time.Minute
			clock := newMovingClock(testEpoch)
			limiter := newTestLimiter(settings, clock.now)
			observeHost(limiter, 10_000, preservedPhase)
			for range testCase.requests {
				_, admission := limiter.Acquire(ceilingHost, earnedModel, ceilingRequest)
				require.Equal(t, AdmissionOpen, admission)
			}
			if testCase.halfOpen {
				limiter.answered(ceilingHost, earnedModel, TransportFault)
				clock.advance(2 * time.Minute)
			}

			require.Equal(t, testCase.want, limiter.Admits(ceilingHost, earnedModel))
			window, tracked := limiter.WindowFor(ceilingHost, earnedModel)
			require.True(t, tracked)
			require.False(t, window.Available)
		})
	}
}
