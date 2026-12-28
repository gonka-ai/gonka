package limits

import (
	"context"
	"errors"
	"testing"

	"devshard/cmd/gateway/config"
)

const earnedModel = "model-a"

var earnedEpoch = testEpoch

// weightedConfig returns a ParticipantConfig with pricing constants pinned independently of the defaults.
func weightedConfig() ParticipantConfig {
	settings := ParticipantConfigFromLimits(config.Defaults().Limits)
	settings.Pricing.InputTokensPer10000Weight = 8 * 40_000
	settings.Pricing.OutputTokensPer10000Weight = 8 * 4_096
	settings.Pricing.ContextTokensByModel = map[string]int64{earnedModel: 40_000}
	settings.Pricing.OutputTokensByModel = map[string]int64{earnedModel: 4_096}
	return settings
}

func shortContextConfig() ParticipantConfig {
	configured := config.Defaults().Limits
	configured.FallbackMaxModelLen = 100_000
	return ParticipantConfigFromLimits(configured)
}

func concurrentRequests(t *testing.T, limiter *ParticipantLimiter, participant string) int {
	t.Helper()
	cost := TokenCost{Input: 40_000, Output: 4_096}
	admitted := 0
	for range 256 {
		if _, admission := limiter.Acquire(participant, earnedModel, cost); admission != AdmissionOpen {
			break
		}
		admitted++
	}
	return admitted
}

// Test flow:
//  1. Build a limiter from `weightedConfig` and observe weights of 40000 for "strong" and 10000 for "weak".
//  2. Drive concurrent requests for both hosts via `concurrentRequests`.
//  3. Assert "weak" admits 8 requests and "strong" admits 32, matching what each weight buys.
func TestAHostsWindowIsSizedByTheWeightItEarned(t *testing.T) {
	t.Parallel()
	limiter := newTestLimiter(weightedConfig(), fixedNow(earnedEpoch))
	limiter.ObserveWeights(map[string]map[string]float64{earnedModel: {
		"strong": 40_000,
		"weak":   10_000,
	}}, PoCPhaseOff)

	strong, weak := concurrentRequests(t, limiter, "strong"), concurrentRequests(t, limiter, "weak")

	if weak != 8 {
		t.Fatalf("the 10000-weight host took %d requests, want the 8 its weight buys", weak)
	}
	if strong != 32 {
		t.Fatalf("the 40000-weight host took %d requests, want the 32 its weight buys", strong)
	}
}

// Test flow:
//  1. Build a limiter from `weightedConfig` without observing any weights.
//  2. Drive concurrent requests for an "unweighed" host via `concurrentRequests`.
//  3. Assert it admits exactly 1 request: its window holds one full request and no more.
func TestAHostWithNoWeightTakesOneRequestAtATime(t *testing.T) {
	t.Parallel()
	limiter := newTestLimiter(weightedConfig(), fixedNow(earnedEpoch))

	if admitted := concurrentRequests(t, limiter, "unweighed"); admitted != 1 {
		t.Fatalf("an unweighed host took %d requests, want exactly 1", admitted)
	}
}

// Test flow:
//  1. Build a limiter from `weightedConfig` and observe weights of 0, 1000 and 40000 for "zero", "small" and "large".
//  2. Read each host's windows.
//  3. Assert "zero" and "small" hold one full request, the context length 40000 and output cap 4096, since the tokens their weight buys are fewer.
//  4. Assert "large" holds the 1280000 and 131072 its weight buys, more than one full request.
//  5. Narrow "zero" with `Overload` verdicts and assert its window never goes below one full request.
func TestAHostHoldsTheMoreOfItsWeightAndOneFullRequest(t *testing.T) {
	t.Parallel()
	limiter := newTestLimiter(weightedConfig(), fixedNow(earnedEpoch))
	limiter.ObserveWeights(map[string]map[string]float64{earnedModel: {"zero": 0, "small": 1_000, "large": 40_000}}, PoCPhaseOff)
	for _, host := range []string{"zero", "small", "large"} {
		limiter.admitOne(host, earnedModel)
	}

	for host, want := range map[string][2]float64{"zero": {40_000, 4_096}, "small": {40_000, 4_096}, "large": {1_280_000, 131_072}} {
		window, _ := limiter.WindowFor(host, earnedModel)
		if window.InputWindowTokens != want[0] || window.OutputWindowTokens != want[1] {
			t.Errorf("windows of %q = (%v, %v), want (%v, %v)", host, window.InputWindowTokens, window.OutputWindowTokens, want[0], want[1])
		}
	}
	for range 20 {
		limiter.OnResult(Result{Participant: "zero", Model: earnedModel, Verdict: Overload, Carried: TokenCost{Input: 1, Output: 1}})
	}
	if window, _ := limiter.WindowFor("zero", earnedModel); window.InputWindowTokens != 40_000 || window.OutputWindowTokens != 4_096 {
		t.Fatalf("windows of \"zero\" after narrowing = (%v, %v), want the one full request (40000, 4096) floor", window.InputWindowTokens, window.OutputWindowTokens)
	}
}

// Test flow:
//  1. Build a limiter from `weightedConfig` and observe a weight of 10000 for "weighted" and none for "unweighed".
//  2. Admit one request for each and read both hosts' bounds from the limiter's internal state.
//  3. Assert the two input steps are equal, and so are the two output steps.
func TestAHostWithNoWeightGrowsByTheSameStepAsAWeightedOne(t *testing.T) {
	t.Parallel()
	limiter := newTestLimiter(weightedConfig(), fixedNow(earnedEpoch))
	limiter.ObserveWeights(map[string]map[string]float64{earnedModel: {"weighted": 10_000}}, PoCPhaseOff)
	limiter.admitOne("weighted", earnedModel)
	limiter.admitOne("unweighed", earnedModel)

	weighted := limiter.states[key{participant: "weighted", model: earnedModel}].bounds
	unweighed := limiter.states[key{participant: "unweighed", model: earnedModel}].bounds

	if weighted.Input.Step != unweighed.Input.Step || weighted.Output.Step != unweighed.Output.Step {
		t.Fatalf("steps = %+v for a host without weight, want the %+v of a weighted host", unweighed, weighted)
	}
}

// Test flow:
//  1. Build a limiter from `weightedConfig` with no weights observed and acquire a request of half a full request for "unweighed", enough to earn growth.
//  2. Post a Success verdict that carried those tokens.
//  3. Assert both windows grew from one full request by one step: a host that has earned nothing grows by answering.
func TestAHostWithNoWeightGrowsByAnswering(t *testing.T) {
	t.Parallel()
	limiter := newTestLimiter(weightedConfig(), fixedNow(earnedEpoch))
	half := TokenCost{Input: 20_000, Output: 2_048}
	limiter.Acquire("unweighed", earnedModel, half)

	limiter.OnResult(Result{Participant: "unweighed", Model: earnedModel, Verdict: Success, Carried: half})

	window, _ := limiter.WindowFor("unweighed", earnedModel)
	bounds := limiter.states[key{participant: "unweighed", model: earnedModel}].bounds
	if window.InputWindowTokens != float64(bounds.Input.Min+bounds.Input.Step) || window.OutputWindowTokens != float64(bounds.Output.Min+bounds.Output.Step) {
		t.Fatalf("windows = (%v, %v) after one answer, want one step past the floor (%d, %d)", window.InputWindowTokens, window.OutputWindowTokens, bounds.Input.Min+bounds.Input.Step, bounds.Output.Min+bounds.Output.Step)
	}
}

// Test flow:
//  1. Build a limiter from `shortContextConfig` and observe a weight of 10000 for "weighted" and none for "unweighed".
//  2. Admit one request for each on a model whose context is a fallback of 100000 tokens, below the 500000 that weight buys.
//  3. Assert the window of the host without weight is narrower than the weighted host's on both sides.
func TestAHostWithNoWeightGetsANarrowerWindowThanAWeightedOne(t *testing.T) {
	t.Parallel()
	limiter := newTestLimiter(shortContextConfig(), fixedNow(earnedEpoch))
	limiter.ObserveWeights(map[string]map[string]float64{earnedModel: {"weighted": 10_000}}, PoCPhaseOff)
	limiter.admitOne("weighted", earnedModel)
	limiter.admitOne("unweighed", earnedModel)

	weighted, _ := limiter.WindowFor("weighted", earnedModel)
	unweighed, _ := limiter.WindowFor("unweighed", earnedModel)

	if unweighed.InputWindowTokens >= weighted.InputWindowTokens || unweighed.OutputWindowTokens >= weighted.OutputWindowTokens {
		t.Fatalf("a host without weight has windows (%v, %v), not narrower than the (%v, %v) of a 10000-weight host",
			unweighed.InputWindowTokens, unweighed.OutputWindowTokens, weighted.InputWindowTokens, weighted.OutputWindowTokens)
	}
}

// Test flow:
//  1. Build a limiter from `shortContextConfig`, observe a weight of 10000 for "host" and admit one request for it.
//  2. Read its window, then observe a weight of 0 for it.
//  3. Assert both windows are narrower after the weight dropped, to the one full request of the model.
func TestAWindowIsNarrowerAfterTheWeightDropsToZero(t *testing.T) {
	t.Parallel()
	limiter := newTestLimiter(shortContextConfig(), fixedNow(earnedEpoch))
	limiter.ObserveWeights(map[string]map[string]float64{earnedModel: {"host": 10_000}}, PoCPhaseOff)
	limiter.admitOne("host", earnedModel)
	before, _ := limiter.WindowFor("host", earnedModel)

	limiter.ObserveWeights(map[string]map[string]float64{earnedModel: {"host": 0}}, PoCPhaseOff)

	after, _ := limiter.WindowFor("host", earnedModel)
	if after.InputWindowTokens >= before.InputWindowTokens || after.OutputWindowTokens >= before.OutputWindowTokens {
		t.Fatalf("windows = (%v, %v) after the weight dropped to 0, not narrower than the (%v, %v) it had",
			after.InputWindowTokens, after.OutputWindowTokens, before.InputWindowTokens, before.OutputWindowTokens)
	}
}

// Test flow:
//  1. Build a limiter from `shortContextConfig`, observe a weight of 10000 for hosts "a" and "b" and admit one request for each.
//  2. Read the model's room, then observe a weight of 0 for "b".
//  3. Assert the room is smaller on both sides after "b" lost its weight.
func TestTheModelRoomShrinksWhenAHostLosesItsWeight(t *testing.T) {
	t.Parallel()
	limiter := newTestLimiter(shortContextConfig(), fixedNow(earnedEpoch))
	limiter.ObserveWeights(map[string]map[string]float64{earnedModel: {"a": 10_000, "b": 10_000}}, PoCPhaseOff)
	limiter.admitOne("a", earnedModel)
	limiter.admitOne("b", earnedModel)
	before := limiter.ModelRoom(earnedModel)

	limiter.ObserveWeights(map[string]map[string]float64{earnedModel: {"a": 10_000, "b": 0}}, PoCPhaseOff)

	after := limiter.ModelRoom(earnedModel)
	if after.Input >= before.Input || after.Output >= before.Output {
		t.Fatalf("room = %+v after a host lost its weight, not smaller than the %+v it had", after, before)
	}
}

// Test flow:
//  1. Build a limiter and observe a weight of 40000 for "host", then confirm `concurrentRequests` admits 32.
//  2. Observe the weight drop to 10000 for the same host.
//  3. Assert `WindowFor` still tracks the host and its output window shrank to the 8 requests the new weight buys.
func TestAWindowFollowsTheWeightDown(t *testing.T) {
	t.Parallel()
	limiter := newTestLimiter(weightedConfig(), fixedNow(earnedEpoch))
	limiter.ObserveWeights(map[string]map[string]float64{earnedModel: {"host": 40_000}}, PoCPhaseOff)
	if admitted := concurrentRequests(t, limiter, "host"); admitted != 32 {
		t.Fatalf("the host took %d requests at full weight, want 32", admitted)
	}

	limiter.ObserveWeights(map[string]map[string]float64{earnedModel: {"host": 10_000}}, PoCPhaseOff)

	window, tracked := limiter.WindowFor("host", earnedModel)
	if !tracked {
		t.Fatal("the host stopped being tracked when its weight moved")
	}
	if window.OutputWindowTokens != 8*4_096 {
		t.Fatalf("output window = %v tokens, want the 8 requests the smaller weight buys", window.OutputWindowTokens)
	}
}

// Test flow:
//  1. Build a limiter and observe a weight of 10000 for "host".
//  2. Admit one request for the host and read its `bounds` from the limiter's internal state.
//  3. Assert the output window's floor and start both equal the 32768 output tokens the weight buys.
//  4. Assert the input window's floor and start both equal the 320000 input tokens it buys, and each window's step is one request's cost.
func TestTheTwoWindowsArePricedOnWhatARequestCosts(t *testing.T) {
	t.Parallel()
	limiter := newTestLimiter(weightedConfig(), fixedNow(earnedEpoch))
	limiter.ObserveWeights(map[string]map[string]float64{earnedModel: {"host": 10_000}}, PoCPhaseOff)

	limiter.admitOne("host", earnedModel)
	bounds := limiter.states[key{participant: "host", model: earnedModel}].bounds

	const outputTokens, inputTokens = 8 * 4_096, 8 * 40_000
	if bounds.Output.Min != outputTokens || bounds.Output.Initial != outputTokens {
		t.Fatalf("output window = %+v, want floor and start both at the %d tokens 10000 weight buys",
			bounds.Output, outputTokens)
	}
	if bounds.Input.Min != inputTokens || bounds.Input.Initial != inputTokens {
		t.Fatalf("input window = %+v, want floor and start both at the %d tokens 10000 weight buys",
			bounds.Input, inputTokens)
	}
	if bounds.Input.Step != 40_000 || bounds.Output.Step != 4_096 {
		t.Fatalf("steps = (%d, %d), want one context and one output budget: an answer buys a whole request",
			bounds.Input.Step, bounds.Output.Step)
	}
}

// Test flow:
//  1. Build a limiter and observe a weight of 100 for "tiny", whose windows are one full request of 40000 input and 4096 output tokens.
//  2. Acquire a request of 80000 input tokens, larger than the whole window, and assert it is admitted: an idle host takes one request however large.
//  3. Assert a second request of the same size is refused with `AdmissionWindowFull`.
func TestAHostWhoseWindowIsSmallerThanARequestStillTakesOneAtATime(t *testing.T) {
	t.Parallel()
	limiter := newTestLimiter(weightedConfig(), fixedNow(earnedEpoch))
	limiter.ObserveWeights(map[string]map[string]float64{earnedModel: {"tiny": 100}}, PoCPhaseOff)
	oversized := TokenCost{Input: 80_000, Output: 4_096}

	if _, admission := limiter.Acquire("tiny", earnedModel, oversized); admission != AdmissionOpen {
		t.Fatalf("an idle 100-weight host refused an oversized request with %v, want it admitted", admission)
	}
	if _, admission := limiter.Acquire("tiny", earnedModel, oversized); admission != AdmissionWindowFull {
		t.Fatalf("a second oversized request was admitted as %v, want the window to hold the line", admission)
	}
}

// Test flow:
//  1. Build a limiter and call `WindowFor` for a host it has never admitted.
//  2. Assert the pair is not tracked.
//  3. Admit one request for "host" and call `WindowFor` again.
//  4. Assert the pair is now tracked.
func TestWindowForAnswersOnlyForATrackedPair(t *testing.T) {
	t.Parallel()
	limiter := newTestLimiter(weightedConfig(), fixedNow(earnedEpoch))

	if _, tracked := limiter.WindowFor("never-seen", earnedModel); tracked {
		t.Fatal("WindowFor invented a window for a host the limiter has never admitted")
	}
	limiter.admitOne("host", earnedModel)
	if _, tracked := limiter.WindowFor("host", earnedModel); !tracked {
		t.Fatal("WindowFor lost a host the limiter is tracking")
	}
}

// Test flow:
//  1. Build a `ModelCapacity` whose weight buys 32768 output and 320000 input tokens and call `newAdmission`.
//  2. Assert the weight-derived output and input bounds are exactly those figures.
//  3. Grow the same capacity's host windows to 163840 output and 1600000 input tokens and call `newAdmission` again.
//  4. Assert both bounds follow the grown windows: the door must not shut out what the hosts earned.
func TestTheFrontDoorFollowsWhatTheHostsEarned(t *testing.T) {
	t.Parallel()
	weightDerived := ModelCapacity{CurrentWeight: 10_000, BaselineWeight: 10_000, InputTokensPer10000Weight: 320_000, OutputTokensPer10000Weight: 32_768}

	cold := newAdmission(2048, 0, TokenCost{}, weightDerived)
	if cold.weightedOutput != (bound{limit: 32_768, isLimited: true, source: CapWeight}) || cold.weightedInput != (bound{limit: 320_000, isLimited: true, source: CapWeight}) {
		t.Fatalf("cold fleet bounds = %+v input, %+v output, want the tokens its weight buys", cold.weightedInput, cold.weightedOutput)
	}

	grown := weightDerived
	grown.HostRoom = TokenCost{Input: 1_600_000, Output: 163_840}
	lifted := newAdmission(2048, 0, TokenCost{}, grown)
	if lifted.weightedOutput.limit != 163_840 || lifted.weightedInput.limit != 1_600_000 {
		t.Fatalf("fleet bounds = %+v input, %+v output once the hosts grew, want the hosts' windows", lifted.weightedInput, lifted.weightedOutput)
	}
}

// Test flow:
//  1. Call `newAdmission` with a `ModelCapacity` that has host windows but no weight data.
//  2. Assert the output and input bounds equal the host windows, 98304 and 400000 tokens.
func TestTheFrontDoorTakesTheHostWindowsWithoutAWeight(t *testing.T) {
	t.Parallel()

	admitted := newAdmission(2048, 0, TokenCost{}, ModelCapacity{HostRoom: TokenCost{Input: 400_000, Output: 98_304}})

	if admitted.weightedOutput != (bound{limit: 98_304, isLimited: true, source: CapHostWindows}) || admitted.weightedInput != (bound{limit: 400_000, isLimited: true, source: CapHostWindows}) {
		t.Fatalf("bounds = %+v input, %+v output, want the tokens the hosts can take", admitted.weightedInput, admitted.weightedOutput)
	}
}

// Test flow:
//  1. Build a limiter, observe weights for hosts "a" and "b", and admit one request each on `earnedModel`, plus one for host "c" on a different model.
//  2. Assert `ModelRoom` for `earnedModel` equals the sum of what "a" and "b" earned on both sides, excluding "c".
//  3. Assert `ModelRoom` for a model no host serves is zero.
func TestTheFleetsRoomIsTheSumOfItsHostsWindows(t *testing.T) {
	t.Parallel()
	limiter := newTestLimiter(weightedConfig(), fixedNow(earnedEpoch))
	limiter.ObserveWeights(map[string]map[string]float64{earnedModel: {"a": 10_000, "b": 20_000}}, PoCPhaseOff)
	limiter.admitOne("a", earnedModel)
	limiter.admitOne("b", earnedModel)
	limiter.admitOne("c", "other-model")

	want := TokenCost{Input: (8 + 16) * 40_000, Output: (8 + 16) * 4_096}
	if room := limiter.ModelRoom(earnedModel); room != want {
		t.Fatalf("room for %s = %+v, want %+v, what its two hosts buy and nothing from another model", earnedModel, room, want)
	}
	if room := limiter.ModelRoom("never-served"); room != (TokenCost{}) {
		t.Fatalf("room for a model no host serves = %+v, want zero", room)
	}
}

// Test flow:
//  1. Build a limiter from `weightedConfig`, track hosts "a" and "b" for `earnedModel` without any weight and track host "c" and cut it off.
//  2. Build a `ModelCapacity` with a baseline weight, no live weight and the limiter's `ModelRoom` as the host room.
//  3. Admit requests of one full request through a `GatewayLimiter` and assert two are admitted, one per live host, and the third is refused as over the input tokens.
//  4. Build the same capacity with no host room and assert the request is refused with `ErrNoLiveWeight`.
func TestAModelWhoseOnlyLiveHostsHaveNoWeightAdmitsOneFullRequestPerHost(t *testing.T) {
	t.Parallel()
	limiter := newTestLimiter(weightedConfig(), fixedNow(earnedEpoch))
	limiter.admitOne("a", earnedModel)
	limiter.admitOne("b", earnedModel)
	limiter.admitOne("c", earnedModel)
	for range int(limiter.cfg.AfterFailures) {
		limiter.answered("c", earnedModel, TransportFault)
	}

	capacity := ModelCapacity{BaselineWeight: 10_000, InputTokensPer10000Weight: 500_000, OutputTokensPer10000Weight: 131_072, HostRoom: limiter.ModelRoom(earnedModel)}
	cost := TokenCost{Input: 40_000, Output: 4_096}
	gateway := NewGatewayLimiter(GatewayConfig{MaxConcurrent: 2048})
	for range 2 {
		if err := gateway.AcquireForModel(context.Background(), earnedModel, cost, 0, capacity); err != nil {
			t.Fatalf("AcquireForModel = %v, want admitted: each of the two live hosts holds one full request", err)
		}
	}
	var refused *RateLimitError
	if err := gateway.AcquireForModel(context.Background(), earnedModel, cost, 0, capacity); !errors.As(err, &refused) || refused.Label() != RejectionInputTokens {
		t.Fatalf("third AcquireForModel = %v, want a %s *RateLimitError: only two hosts are live", err, RejectionInputTokens)
	}
	capacity.HostRoom = TokenCost{}
	if err := NewGatewayLimiter(GatewayConfig{MaxConcurrent: 2048}).AcquireForModel(context.Background(), earnedModel, cost, 0, capacity); !errors.Is(err, ErrNoLiveWeight) {
		t.Fatalf("AcquireForModel without a live host = %v, want ErrNoLiveWeight", err)
	}
}

// Test flow:
//  1. Build a `ModelCapacity` whose host windows grew far past what the weight buys.
//  2. Call `newAdmission` with a configured request maximum of 2048 and assert the request bound stays at 2048 while the token bounds follow the hosts.
//  3. Call it again with no configured maximum and assert the request bound is off.
func TestTheConfiguredRequestMaximumStaysACeilingOverATokenDoorTheHostsLifted(t *testing.T) {
	t.Parallel()
	grown := ModelCapacity{CurrentWeight: 10_000, BaselineWeight: 10_000, OutputTokensPer10000Weight: 32_768, HostRoom: TokenCost{Output: 50_000_000}}

	if capped := newAdmission(2048, 0, TokenCost{}, grown); capped.concurrency != (bound{limit: 2048, isLimited: true, source: CapConfigured}) || capped.weightedOutput.limit != 50_000_000 {
		t.Fatalf("bounds = %+v requests, %+v output, want the configured 2048 requests over the 50000000 tokens the hosts hold", capped.concurrency, capped.weightedOutput)
	}
	if uncapped := newAdmission(0, 0, TokenCost{}, grown); uncapped.concurrency.isLimited {
		t.Fatalf("request bound = %+v with no configured maximum, want it off", uncapped.concurrency)
	}
}

// Test flow:
//  1. Build a limiter, observe a weight of 100 for "host", and acquire one request.
//  2. Release it and report a successful result, growing the output window from the one full request of 4096 the floor holds, above the 328 tokens the weight buys, by one request's 4096.
//  3. Observe the same weight snapshot again, unchanged.
//  4. Assert the output window still reflects what the host earned, not reverted by the snapshot.
func TestAGrownWindowSurvivesAWeightSnapshotThatChangedNothing(t *testing.T) {
	t.Parallel()
	limiter := newTestLimiter(weightedConfig(), fixedNow(earnedEpoch))
	limiter.ObserveWeights(map[string]map[string]float64{earnedModel: {"host": 100}}, PoCPhaseOff)

	cost := TokenCost{Input: 40_000, Output: 4_096}
	release, admission := limiter.Acquire("host", earnedModel, cost)
	if admission != AdmissionOpen {
		t.Fatalf("the host refused its first request with %v", admission)
	}
	release()
	limiter.OnResult(Result{Participant: "host", Model: earnedModel, Verdict: Success, Carried: cost})

	_, grown := limiter.windowsOf(t, "host", earnedModel)
	if grown != 4_096+4_096 {
		t.Fatalf("output window = %v after one answer, want %v: a success buys a whole request", grown, 4_096+4_096)
	}

	limiter.ObserveWeights(map[string]map[string]float64{earnedModel: {"host": 100}}, PoCPhaseOff)

	if _, after := limiter.windowsOf(t, "host", earnedModel); after != grown {
		t.Fatalf("output window = %v after a snapshot that moved no weight, want the %v it earned", after, grown)
	}
}

// Test flow:
//  1. Build a limiter and observe a weight of 2100 for "host", which buys 1.68 requests' worth of tokens.
//  2. Admit one request for "host" and read its windows via `windowsOf`.
//  3. Assert the input window is exactly 67200 tokens and the output window the 6881 tokens that 6881.28 rounds to, not a whole number of requests.
func TestAWeightIsPricedInExactTokensNotWholeRequests(t *testing.T) {
	t.Parallel()
	limiter := newTestLimiter(weightedConfig(), fixedNow(earnedEpoch))
	limiter.ObserveWeights(map[string]map[string]float64{earnedModel: {"host": 2_100}}, PoCPhaseOff)
	limiter.admitOne("host", earnedModel)

	input, output := limiter.windowsOf(t, "host", earnedModel)

	if input != 67_200 || output != 6_881 {
		t.Fatalf("windows = (%v, %v) tokens, want (67200, 6881): the weight's exact tokens", input, output)
	}
}

// Test flow:
//  1. Build a limiter, observe a weight of 10000 for "host", and acquire 8 requests, filling the window.
//  2. Report 2 successful results, then release all 8 held requests.
//  3. Assert the output window grew to 10 requests after the two successes.
//  4. Observe the host earning more weight (11000) and assert the grown window is unchanged.
func TestEarningMoreWeightDoesNotTakeBackAGrownWindow(t *testing.T) {
	t.Parallel()
	limiter := newTestLimiter(weightedConfig(), fixedNow(earnedEpoch))
	limiter.ObserveWeights(map[string]map[string]float64{earnedModel: {"host": 10_000}}, PoCPhaseOff)

	cost := TokenCost{Input: 40_000, Output: 4_096}
	held := make([]func(), 0, 8)
	for range 8 {
		release, admission := limiter.Acquire("host", earnedModel, cost)
		if admission != AdmissionOpen {
			t.Fatalf("the host refused a request inside the 8 its weight buys: %v", admission)
		}
		held = append(held, release)
	}
	for range 2 {
		limiter.OnResult(Result{Participant: "host", Model: earnedModel, Verdict: Success, Carried: cost})
	}
	for _, release := range held {
		release()
	}

	_, grown := limiter.windowsOf(t, "host", earnedModel)
	if grown != 10*4_096 {
		t.Fatalf("output window = %v after two answers on a full window, want %v", grown, 10*4_096)
	}

	limiter.ObserveWeights(map[string]map[string]float64{earnedModel: {"host": 11_000}}, PoCPhaseOff)

	if _, after := limiter.windowsOf(t, "host", earnedModel); after != grown {
		t.Fatalf("output window = %v after the host earned more weight, want the %v it had", after, grown)
	}
}

// Test flow:
//  1. Build a limiter pricing 500000 input and 131072 output tokens per 10000 weight, with a 1000000-token context and a 16384-token output cap, and observe a weight of 13016 for "host".
//  2. Admit one request of 600000 input tokens, enough to earn growth past half of the 1000000-token floor, and read the input window.
//  3. Report one success carrying that request and read the input window again.
//  4. Assert the window grew by exactly 62500 tokens, the context scaled by input rate over output rate, and by far less than a doubling.
func TestOneSuccessGrowsTheInputWindowByTheStepThatKeepsItsRatioToTheBudget(t *testing.T) {
	t.Parallel()
	settings := weightedConfig()
	settings.Pricing.InputTokensPer10000Weight = 500_000
	settings.Pricing.OutputTokensPer10000Weight = 131_072
	settings.Pricing.ContextTokensByModel = map[string]int64{earnedModel: 1_000_000}
	settings.Pricing.OutputTokensByModel = map[string]int64{earnedModel: 16_384}
	limiter := newTestLimiter(settings, fixedNow(earnedEpoch))
	limiter.ObserveWeights(map[string]map[string]float64{earnedModel: {"host": 13_016}}, PoCPhaseOff)
	cost := TokenCost{Input: 600_000, Output: 16_384}
	release, admission := limiter.Acquire("host", earnedModel, cost)
	if admission != AdmissionOpen {
		t.Fatalf("the host refused its first request with %v", admission)
	}
	before, _ := limiter.windowsOf(t, "host", earnedModel)

	limiter.OnResult(Result{Participant: "host", Model: earnedModel, Verdict: Success, Carried: cost})
	release()

	after, _ := limiter.windowsOf(t, "host", earnedModel)
	if after-before != 62_500 {
		t.Fatalf("input window grew from %v to %v on one success, want a step of 62500 tokens", before, after)
	}
	if after > 2*before {
		t.Fatalf("input window grew from %v to %v on one success, more than double the budget its weight buys", before, after)
	}
}

// Test flow:
//  1. Build `ParticipantConfigFromLimits` from limits whose input budget is 320000 and output budget 32768 tokens per 10000 weight, with a context of 100000 below both, and observe a weight of 10000 for "host".
//  2. Admit one request for "host" and read its windows via `windowsOf`.
//  3. Assert the input window is 320000 tokens and the output window 32768: each side takes its own budget.
func TestEachHostWindowIsSizedFromItsOwnConfiguredBudget(t *testing.T) {
	t.Parallel()
	configured := config.Defaults().Limits
	configured.Concurrency.Budget = config.TokenBudget{InputTokensPer10000Weight: 320_000, OutputTokensPer10000Weight: 32_768}
	configured.FallbackMaxModelLen = 100_000
	limiter := newTestLimiter(ParticipantConfigFromLimits(configured), fixedNow(earnedEpoch))
	limiter.ObserveWeights(map[string]map[string]float64{earnedModel: {"host": 10_000}}, PoCPhaseOff)
	limiter.admitOne("host", earnedModel)

	input, output := limiter.windowsOf(t, "host", earnedModel)

	if input != 320_000 || output != 32_768 {
		t.Fatalf("windows = (%v, %v) tokens, want (320000, 32768): each side's own budget", input, output)
	}
}

// Test flow:
//  1. Build a limiter from the default limits, observe a weight of 10000 for "host" and admit one request for it before any context length is known, so it sits at the 1000000-token fallback.
//  2. Observe a context length of 131072 for the model.
//  3. Assert the input window is the 500000 tokens its weight buys, not the fallback it was opened at, and the output window is unchanged.
func TestAHostOpenedOnTheFallbackContextIsNarrowedWhenTheContextIsKnown(t *testing.T) {
	t.Parallel()
	limiter := newTestLimiter(ParticipantConfigFromLimits(config.Defaults().Limits), fixedNow(earnedEpoch))
	limiter.ObserveWeights(map[string]map[string]float64{earnedModel: {"host": 10_000}}, PoCPhaseOff)
	limiter.admitOne("host", earnedModel)
	_, outputBefore := limiter.windowsOf(t, "host", earnedModel)

	limiter.ObserveModels(map[string]int64{earnedModel: 131_072})

	input, output := limiter.windowsOf(t, "host", earnedModel)
	if input != 500_000 || output != outputBefore {
		t.Fatalf("windows = (%v, %v) once the context is known, want (500000, %v): the input window follows the context down", input, output, outputBefore)
	}
}

// Test flow:
//  1. Table-driven: each case prices a 40000-token context and a 4096-token output cap at a pair of input and output rates per 10000 weight, with either rate zero in some.
//  2. Compute the input window's step with `inputStep`.
//  3. Assert a zero rate on either side gives the whole context, a ratio too small to reach one token gives 1, a ratio past the context gives the context, and any other ratio gives the output cap scaled by input rate over output rate, rounded.
func TestTheInputStepIsTheOutputCapScaledByTheBudgetRatioAndHeldWithinOneContext(t *testing.T) {
	t.Parallel()
	const contextTokens, outputTokens = 40_000, 4_096
	testCases := []struct {
		name       string
		inputRate  float64
		outputRate float64
		want       int64
	}{
		{name: "a zero output rate falls back to the whole context", inputRate: 320_000, outputRate: 0, want: contextTokens},
		{name: "a zero input rate falls back to the whole context", inputRate: 0, outputRate: 32_768, want: contextTokens},
		{name: "both rates zero fall back to the whole context", want: contextTokens},
		{name: "a ratio too small to reach one token keeps a step of one", inputRate: 1, outputRate: 1_000_000, want: 1},
		{name: "a ratio past the context is held at the context", inputRate: 1_000_000, outputRate: 1, want: contextTokens},
		{name: "the output cap is scaled by the ratio", inputRate: 160_000, outputRate: 32_768, want: 20_000},
		{name: "a fraction of a token rounds to the nearest", inputRate: 5, outputRate: 2 * outputTokens, want: 3},
	}
	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()
			pricing := WindowPricing{InputTokensPer10000Weight: testCase.inputRate, OutputTokensPer10000Weight: testCase.outputRate}

			got := inputStep(pricing, contextTokens, outputTokens)

			if got != testCase.want {
				t.Fatalf("inputStep(input rate %v, output rate %v) = %d, want %d", testCase.inputRate, testCase.outputRate, got, testCase.want)
			}
		})
	}
}

// Test flow:
//  1. Build a limiter from `weightedConfig`, observe a weight of 10000 for "host" and take two leases of 100 input and 10 output tokens each.
//  2. Release one lease, post a Success verdict that restarts the growth peak, and read `WindowFor`.
//  3. Assert the floors are the 320000 input and 32768 output tokens the weight buys, and the peaks stay at the 200 and 20 tokens held at once.
//  4. Call `ResetAll` and assert the peaks fall to the 100 and 10 tokens still in flight while the floors stay.
func TestAHostReportsItsFloorsAndTheMostItHeldSinceTheEpochBegan(t *testing.T) {
	t.Parallel()
	limiter := newTestLimiter(weightedConfig(), fixedNow(earnedEpoch))
	limiter.ObserveWeights(map[string]map[string]float64{earnedModel: {"host": 10_000}}, PoCPhaseOff)
	held := TokenCost{Input: 100, Output: 10}
	releaseFirst, _ := limiter.Acquire("host", earnedModel, held)
	_, _ = limiter.Acquire("host", earnedModel, held)
	releaseFirst()
	limiter.OnResult(Result{Participant: "host", Model: earnedModel, Verdict: Success, Carried: held})

	window, _ := limiter.WindowFor("host", earnedModel)

	if window.InputFloorTokens != 8*40_000 || window.OutputFloorTokens != 8*4_096 {
		t.Fatalf("floors = (%d, %d), want the (%d, %d) 10000 weight buys", window.InputFloorTokens, window.OutputFloorTokens, 8*40_000, 8*4_096)
	}
	if window.PeakInputTokens != 200 || window.PeakOutputTokens != 20 {
		t.Fatalf("peaks = (%d, %d), want the (200, 20) tokens held at once, whatever a window adjustment restarted", window.PeakInputTokens, window.PeakOutputTokens)
	}

	limiter.ResetAll()

	window, _ = limiter.WindowFor("host", earnedModel)
	if window.PeakInputTokens != 100 || window.PeakOutputTokens != 10 {
		t.Fatalf("peaks after the epoch boundary = (%d, %d), want the (100, 10) tokens still in flight", window.PeakInputTokens, window.PeakOutputTokens)
	}
	if window.InputFloorTokens != 8*40_000 {
		t.Fatalf("input floor after the epoch boundary = %d, want it kept at %d", window.InputFloorTokens, 8*40_000)
	}
}
