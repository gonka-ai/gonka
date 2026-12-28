package limits

import (
	"testing"

	"devshard/cmd/gateway/config"
)

// Test flow:
//  1. Build a limiter from `config.Defaults()` and price a request at the fallback context length and token cap.
//  2. Acquire requests in a loop until one is refused.
//  3. Assert a cold host with no weight admits exactly 1 request, the one its floor of one full request holds.
//  4. Assert the next request is refused with `AdmissionWindowFull`.
func TestTheDefaultWindowsAdmitOneRequestToAHostWithoutWeight(t *testing.T) {
	t.Parallel()
	settings := config.Defaults()
	limiter := newTestLimiter(ParticipantConfigFromLimits(settings.Limits), fixedNow(testEpoch))
	cost := TokenCost{
		Input:  settings.Limits.FallbackMaxModelLen,
		Output: settings.Limits.MaxTokensCap,
	}

	admitted := 0
	for range 32 {
		if _, admission := limiter.Acquire("participant-1", "model-a", cost); admission != AdmissionOpen {
			break
		}
		admitted++
	}

	if admitted != 1 {
		t.Fatalf("a cold host without weight admitted %d requests at full price, want 1", admitted)
	}
	if _, admission := limiter.Acquire("participant-1", "model-a", cost); admission != AdmissionWindowFull {
		t.Fatalf("the 2nd request was admitted as %q, want the window to hold the line", admission)
	}
}

// Test flow:
//  1. Build a limiter from `config.Defaults()` with a fallback context of 100000 tokens, observe a weight of 10000 for the host and beat its window down with 40 rounds of `MissedFirstTokenDeadline` and `DecodeStalled` results.
//  2. Acquire requests of 50000 input and the default output cap in a loop until one is refused.
//  3. Assert the host still admits the requests its weight buys, even after being beaten as hard as possible.
func TestTheWindowFloorKeepsAHostOffASingleRequest(t *testing.T) {
	t.Parallel()
	settings := config.Defaults()
	settings.Limits.FallbackMaxModelLen = 100_000
	limiter := newTestLimiter(ParticipantConfigFromLimits(settings.Limits), fixedNow(testEpoch))
	limiter.ObserveWeights(map[string]map[string]float64{"model-a": {"participant-1": 10_000}}, PoCPhaseOff)
	cost := TokenCost{Input: 50_000, Output: settings.Limits.MaxTokensCap}

	for range 40 {
		limiter.OnResult(Result{
			Participant: "participant-1", Model: "model-a",
			Verdict: MissedFirstTokenDeadline, Carried: cost,
		})
		limiter.OnResult(Result{
			Participant: "participant-1", Model: "model-a",
			Verdict: DecodeStalled, Carried: cost,
		})
	}

	admitted := 0
	for range 32 {
		if _, admission := limiter.Acquire("participant-1", "model-a", cost); admission != AdmissionOpen {
			break
		}
		admitted++
	}

	if admitted != 10 {
		t.Fatalf("a host beaten to the floor admitted %d requests, want the 10 its weight buys", admitted)
	}
}
