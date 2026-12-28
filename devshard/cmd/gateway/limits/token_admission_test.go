package limits

import (
	"context"
	"errors"
	"testing"
	"time"
)

const (
	tokenAdmissionModel = "model-a"
	otherAdmissionModel = "model-b"
	tokenAdmissionWait  = 10 * time.Second

	promotedDisconnectRounds = 50
)

func tokenWeightedCapacity() ModelCapacity {
	return ModelCapacity{CurrentWeight: 10_000, BaselineWeight: 10_000, InputTokensPer10000Weight: 1_000, OutputTokensPer10000Weight: 500}
}

// Test flow:
//  1. Create a limiter and a capacity whose weight buys 1000 input and 500 output tokens.
//  2. Acquire a request of 5000 input and 4000 output tokens while the model is idle; assert it is admitted although it exceeds both bounds.
//  3. Acquire a second request of 1 and 1 token; assert it is refused, since the model is no longer idle and the first request has used the bounds up.
//  4. Release the first request and acquire the large one again; assert it is admitted once more.
func TestAnIdleModelAdmitsOneRequestLargerThanItsWeightDerivedBounds(t *testing.T) {
	limiter := NewGatewayLimiter(GatewayConfig{MaxConcurrent: 1000})
	capacity := tokenWeightedCapacity()
	large := TokenCost{Input: 5_000, Output: 4_000}

	if err := limiter.AcquireForModel(context.Background(), tokenAdmissionModel, large, 0, capacity); err != nil {
		t.Fatalf("AcquireForModel(large) on an idle model = %v, want admitted", err)
	}
	var refused *RateLimitError
	if err := limiter.AcquireForModel(context.Background(), tokenAdmissionModel, TokenCost{Input: 1, Output: 1}, 0, capacity); !errors.As(err, &refused) {
		t.Fatalf("AcquireForModel(small) beside the large request = %v, want a *RateLimitError", err)
	}
	limiter.ReleaseForModel(tokenAdmissionModel, large)
	if err := limiter.AcquireForModel(context.Background(), tokenAdmissionModel, large, 0, capacity); err != nil {
		t.Fatalf("AcquireForModel(large) after the release = %v, want admitted", err)
	}
}

// Test flow:
//  1. Create a limiter with a configured input ceiling of 1000 tokens and a capacity that buys far more.
//  2. Acquire a request of 5000 input tokens on the idle model.
//  3. Assert it is refused as an input-token rate limit: the configured ceiling, unlike a weight-derived bound, never yields to a lone request.
func TestTheConfiguredInputCeilingRefusesALoneRequestAboveIt(t *testing.T) {
	limiter := NewGatewayLimiter(GatewayConfig{MaxInputTokens: 1_000})
	capacity := ModelCapacity{ScaleFactor: 1, CurrentWeight: 10_000, BaselineWeight: 10_000, InputTokensPer10000Weight: 1_000_000}

	err := limiter.AcquireForModel(context.Background(), tokenAdmissionModel, TokenCost{Input: 5_000}, 0, capacity)

	var refused *RateLimitError
	if !errors.As(err, &refused) || refused.Label() != RejectionInputTokens {
		t.Fatalf("AcquireForModel = %v, want an %s *RateLimitError", err, RejectionInputTokens)
	}
}

// Test flow:
//  1. Create a limiter and a capacity whose weight buys 1000 input and 500 output tokens.
//  2. Acquire a request of 600 input and 300 output tokens, then one of 300 and 300.
//  3. Assert the second is refused as an output-token rate limit although its input fits.
//  4. Acquire one of 300 input and 200 output tokens; assert it is admitted because both bounds fit.
func TestInputAndOutputTokensAreBoundedApart(t *testing.T) {
	limiter := NewGatewayLimiter(GatewayConfig{MaxConcurrent: 1000})
	capacity := tokenWeightedCapacity()

	if err := limiter.AcquireForModel(context.Background(), tokenAdmissionModel, TokenCost{Input: 600, Output: 300}, 0, capacity); err != nil {
		t.Fatalf("first AcquireForModel = %v, want admitted", err)
	}
	err := limiter.AcquireForModel(context.Background(), tokenAdmissionModel, TokenCost{Input: 300, Output: 300}, 0, capacity)
	var refused *RateLimitError
	if !errors.As(err, &refused) || refused.Label() != RejectionOutputTokens {
		t.Fatalf("second AcquireForModel = %v, want an %s *RateLimitError", err, RejectionOutputTokens)
	}
	if err := limiter.AcquireForModel(context.Background(), tokenAdmissionModel, TokenCost{Input: 300, Output: 200}, 0, capacity); err != nil {
		t.Fatalf("third AcquireForModel = %v, want admitted: both bounds fit", err)
	}
}

// Test flow:
//  1. Create a limiter and acquire two requests of 100 input and 200 output tokens.
//  2. Assert the snapshot holds 200 input and 400 output tokens in flight for the model and in total.
//  3. Release both and assert the snapshot reads zero on both sides.
func TestTheSnapshotCountsReservedOutputTokensAndGivesThemBack(t *testing.T) {
	limiter := NewGatewayLimiter(GatewayConfig{})
	cost := TokenCost{Input: 100, Output: 200}
	for range 2 {
		if err := limiter.AcquireForModel(context.Background(), tokenAdmissionModel, cost, 0, fullScale()); err != nil {
			t.Fatalf("AcquireForModel = %v, want admitted", err)
		}
	}

	held := limiter.Snapshot()
	if held.Total.InputTokens != 200 || held.Total.OutputTokens != 400 || held.ByModel[tokenAdmissionModel].OutputTokens != 400 {
		t.Fatalf("snapshot = %+v, want 200 input and 400 output tokens in flight", held.Total)
	}
	limiter.ReleaseForModel(tokenAdmissionModel, cost)
	limiter.ReleaseForModel(tokenAdmissionModel, cost)

	if idle := limiter.Snapshot(); idle.Total.InputTokens != 0 || idle.Total.OutputTokens != 0 {
		t.Fatalf("snapshot after the releases = %+v, want zero tokens in flight", idle.Total)
	}
}

// Test flow:
//  1. Table-driven: an output row and an input row, each with a capacity buying 500 tokens on that side only and a request costing 500 tokens on it.
//  2. Create a limiter with a queue of 1 request per 500 tokens of the bound and a long wait; fill the bound with one request, and queue one more.
//  3. Acquire a third request; assert it is refused at once as a queue-depth rate limit, because the queued tokens already reach the bound times the queue's allowance.
//  4. Release the first request and assert the queued one is admitted within a fixed wait.
func TestTheQueueIsBoundedByQueuedTokens(t *testing.T) {
	testCases := []struct {
		name     string
		capacity ModelCapacity
		cost     TokenCost
	}{
		{name: "output tokens", capacity: ModelCapacity{CurrentWeight: 10_000, BaselineWeight: 10_000, OutputTokensPer10000Weight: 500}, cost: TokenCost{Input: 1, Output: 500}},
		{name: "input tokens", capacity: ModelCapacity{CurrentWeight: 10_000, BaselineWeight: 10_000, InputTokensPer10000Weight: 500}, cost: TokenCost{Input: 500, Output: 1}},
	}
	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			limiter := NewGatewayLimiter(GatewayConfig{MaxConcurrent: 1000, AcquireWait: tokenAdmissionWait, AdmissionQueuePerSlot: 1})
			if err := limiter.AcquireForModel(context.Background(), tokenAdmissionModel, testCase.cost, 0, testCase.capacity); err != nil {
				t.Fatalf("first AcquireForModel = %v, want admitted", err)
			}
			queued := make(chan error, 1)
			go func() {
				queued <- limiter.AcquireForModel(context.Background(), tokenAdmissionModel, testCase.cost, 0, testCase.capacity)
			}()
			waitForQueueLen(t, limiter, 1)

			err := limiter.AcquireForModel(context.Background(), tokenAdmissionModel, testCase.cost, 0, testCase.capacity)

			var refused *RateLimitError
			if !errors.As(err, &refused) || refused.Label() != RejectionQueueDepth {
				t.Fatalf("third AcquireForModel = %v, want a %s *RateLimitError", err, RejectionQueueDepth)
			}
			limiter.ReleaseForModel(tokenAdmissionModel, testCase.cost)
			select {
			case err := <-queued:
				if err != nil {
					t.Fatalf("queued AcquireForModel = %v, want admitted after the release", err)
				}
			case <-time.After(tokenAdmissionWait):
				t.Fatalf("the queued AcquireForModel was not admitted within %v of the release", tokenAdmissionWait)
			}
		})
	}
}

// Test flow:
//  1. Create a limiter with a configured request maximum of 100.
//  2. Acquire one request on a capacity with a baseline weight and a scale factor of 0.1 but no token budgets, as an operator who switched both budgets off would run it.
//  3. Assert the snapshot's enforced request cap for that model is the full 100: once a baseline weight is known the maximum is a ceiling and availability does not shrink it.
//  4. Acquire one request for a second model whose capacity has the same scale factor and no baseline weight, and assert its enforced request cap is the scaled 10.
func TestTheRequestCeilingIsScaledOnlyWhileNoBaselineWeightIsKnown(t *testing.T) {
	limiter := NewGatewayLimiter(GatewayConfig{MaxConcurrent: 100})
	known := ModelCapacity{ScaleFactor: 0.1, CurrentWeight: 1_000, BaselineWeight: 10_000}
	unknown := ModelCapacity{ScaleFactor: 0.1}
	if err := limiter.AcquireForModel(context.Background(), tokenAdmissionModel, TokenCost{Input: 1}, 0, known); err != nil {
		t.Fatalf("AcquireForModel with a known baseline = %v, want admitted", err)
	}
	if err := limiter.AcquireForModel(context.Background(), otherAdmissionModel, TokenCost{Input: 1}, 0, unknown); err != nil {
		t.Fatalf("AcquireForModel with no baseline = %v, want admitted", err)
	}

	enforced := limiter.Snapshot().EnforcedByModel

	if got := enforced[tokenAdmissionModel].MaxConcurrentRequests; got != 100 {
		t.Fatalf("request cap with a known baseline = %d, want the configured 100", got)
	}
	if got := enforced[otherAdmissionModel].MaxConcurrentRequests; got != 10 {
		t.Fatalf("request cap with no baseline = %d, want the scaled 10", got)
	}
}

// Test flow:
//  1. Fifty times over, create a limiter with one request slot and take it.
//  2. Queue a second request on a cancellable context and wait for the queue to hold it.
//  3. Cancel the context and release the first request, so the slot is handed to a caller that is leaving.
//  4. When the queued call reports admitted, release it as its caller would.
//  5. Assert the snapshot holds no request and no input or output tokens: a slot promoted to a departed caller is given back.
func TestASlotPromotedToACallerThatLeftIsGivenBack(t *testing.T) {
	cost := TokenCost{Input: 7, Output: 11}
	for round := range promotedDisconnectRounds {
		limiter := NewGatewayLimiter(GatewayConfig{MaxConcurrent: 1, AcquireWait: tokenAdmissionWait})
		if err := limiter.AcquireForModel(context.Background(), tokenAdmissionModel, cost, 0, fullScale()); err != nil {
			t.Fatalf("round %d: first AcquireForModel = %v, want admitted", round, err)
		}
		ctx, cancel := context.WithCancel(context.Background())
		queued := make(chan error, 1)
		go func() { queued <- limiter.AcquireForModel(ctx, tokenAdmissionModel, cost, 0, fullScale()) }()
		waitForQueueLen(t, limiter, 1)

		cancel()
		limiter.ReleaseForModel(tokenAdmissionModel, cost)

		select {
		case err := <-queued:
			if err == nil {
				limiter.ReleaseForModel(tokenAdmissionModel, cost)
			}
		case <-time.After(tokenAdmissionWait):
			t.Fatalf("round %d: the queued AcquireForModel did not return after its context was cancelled", round)
		}
		if held := limiter.Snapshot().Total; held.Requests != 0 || held.InputTokens != 0 || held.OutputTokens != 0 {
			t.Fatalf("round %d: snapshot = %+v, want nothing held once the departed caller's slot is given back", round, held)
		}
	}
}
