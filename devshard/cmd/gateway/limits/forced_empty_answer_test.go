package limits

import (
	"testing"

	"devshard/cmd/gateway/config"
)

const (
	forcedEmptyHost           = "honest-host"
	forcedEmptyModel          = "model-a"
	forcedEmptyHostWeight     = 8_000
	forcedEmptyContextTokens  = 1_000
	forcedEmptyEarnedFloor    = 4
	forcedEmptyAnswers        = 2
	forcedEmptyInputPer10000  = 5_000
	forcedEmptyOutputPer10000 = 20_480
)

// Test flow:
//  1. Build a limiter whose input budget buys a host of weight 8000 exactly 4 requests on a 1000-token context, and read its fresh windows.
//  2. Hold two requests, post one Success to widen the input window by one request, release them, and assert the input window stands at 5 requests.
//  3. Post two EmptyAnswer results, the verdict an honest host still earns for a forced empty answer no second host in its race repeated.
//  4. Assert the input window fell to the earned 4 requests and no further, and the output window, which a weighted host starts at its floor, did not move.
//  5. Hold 4 requests of 1000 input tokens and assert the fifth is refused as window_full, the admission the scheduler burns as ghostWindowFull.
func TestTwoForcedEmptyAnswersCollapseAWeightedHostToItsEarnedWindow(t *testing.T) {
	settings := ParticipantConfigFromLimits(config.Defaults().Limits)
	settings.Pricing.InputTokensPer10000Weight = forcedEmptyInputPer10000
	settings.Pricing.OutputTokensPer10000Weight = forcedEmptyOutputPer10000
	limiter := newTestLimiter(settings, fixedNow(testEpoch))
	limiter.ObserveWeights(map[string]map[string]float64{forcedEmptyModel: {forcedEmptyHost: forcedEmptyHostWeight}}, PoCPhaseOff)
	limiter.ObserveModels(map[string]int64{forcedEmptyModel: forcedEmptyContextTokens})
	request := TokenCost{Input: forcedEmptyContextTokens, Output: 1}
	limiter.acquiredAndReleased(t, forcedEmptyHost, forcedEmptyModel)
	earnedInput, freshOutput := limiter.windowsOf(t, forcedEmptyHost, forcedEmptyModel)
	if earnedInput != forcedEmptyEarnedFloor*forcedEmptyContextTokens {
		t.Fatalf("fresh input window = %v, want the earned %d", earnedInput, forcedEmptyEarnedFloor*forcedEmptyContextTokens)
	}

	heldFirst, _ := limiter.Acquire(forcedEmptyHost, forcedEmptyModel, request)
	heldSecond, _ := limiter.Acquire(forcedEmptyHost, forcedEmptyModel, request)
	limiter.OnResult(Result{Participant: forcedEmptyHost, Model: forcedEmptyModel, Verdict: Success, Carried: request})
	heldFirst()
	heldSecond()
	if widened, _ := limiter.windowsOf(t, forcedEmptyHost, forcedEmptyModel); widened != earnedInput+forcedEmptyContextTokens {
		t.Fatalf("input window after a success on a half-full window = %v, want %v", widened, earnedInput+forcedEmptyContextTokens)
	}

	for range forcedEmptyAnswers {
		limiter.OnResult(Result{Participant: forcedEmptyHost, Model: forcedEmptyModel, Verdict: EmptyAnswer, Carried: request})
	}

	input, output := limiter.windowsOf(t, forcedEmptyHost, forcedEmptyModel)
	if input != earnedInput {
		t.Errorf("input window after two empty answers = %v, want the earned %v", input, earnedInput)
	}
	if output != freshOutput {
		t.Errorf("output window after two empty answers = %v, want it left at its floor %v", output, freshOutput)
	}
	for held := range forcedEmptyEarnedFloor {
		if _, admission := limiter.Acquire(forcedEmptyHost, forcedEmptyModel, request); admission != AdmissionOpen {
			t.Fatalf("collapsed window refused request %d with %q, want the earned floor still admitted", held+1, admission)
		}
	}
	if _, admission := limiter.Acquire(forcedEmptyHost, forcedEmptyModel, request); admission != AdmissionWindowFull {
		t.Fatalf("request past the earned floor admission = %q, want %q", admission, AdmissionWindowFull)
	}
}
