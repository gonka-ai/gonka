package limits

import (
	"context"
	"testing"
)

const capsModel = "model-a"

func weightedCapsCapacity(hostRoom TokenCost) ModelCapacity {
	return ModelCapacity{
		ScaleFactor: 1, CurrentWeight: 10_000, BaselineWeight: 10_000,
		InputTokensPer10000Weight: 1_000, OutputTokensPer10000Weight: 500, HostRoom: hostRoom,
	}
}

// Test flow:
//  1. Ask a limiter for the caps of six capacities that differ in configured caps, weight earned, host room and scale factor.
//  2. Assert each side names the term that sets it: the configured cap, the scaled cap, the weight, the host windows or nothing.
func TestCapsNameTheTermThatSetsEachLimit(t *testing.T) {
	t.Parallel()
	scaled := weightedCapsCapacity(TokenCost{Input: 400})
	scaled.BaselineWeight, scaled.ScaleFactor = 0, 0.5
	cases := []struct {
		name     string
		cfg      GatewayConfig
		capacity ModelCapacity
		want     Caps
	}{
		{
			name:     "a configured input cap below what the weight earns",
			cfg:      GatewayConfig{MaxConcurrent: 8, MaxInputTokens: 100},
			capacity: weightedCapsCapacity(TokenCost{Input: 400, Output: 200}),
			want: Caps{
				Concurrency:  Cap{Limit: 8, BoundBy: CapConfigured},
				InputTokens:  Cap{Limit: 100, BoundBy: CapConfigured},
				OutputTokens: Cap{Limit: 500, BoundBy: CapWeight},
			},
		},
		{
			name:     "a configured input cap equal to what the weight earns",
			cfg:      GatewayConfig{MaxInputTokens: 1_000},
			capacity: weightedCapsCapacity(TokenCost{Input: 400, Output: 200}),
			want: Caps{
				Concurrency:  Cap{BoundBy: CapUnlimited},
				InputTokens:  Cap{Limit: 1_000, BoundBy: CapConfigured},
				OutputTokens: Cap{Limit: 500, BoundBy: CapWeight},
			},
		},
		{
			name:     "a weight that earns more than the host windows hold",
			capacity: weightedCapsCapacity(TokenCost{Input: 400, Output: 200}),
			want: Caps{
				Concurrency:  Cap{BoundBy: CapUnlimited},
				InputTokens:  Cap{Limit: 1_000, BoundBy: CapWeight},
				OutputTokens: Cap{Limit: 500, BoundBy: CapWeight},
			},
		},
		{
			name:     "host windows that hold more than the weight earns",
			capacity: weightedCapsCapacity(TokenCost{Input: 2_000, Output: 900}),
			want: Caps{
				Concurrency:  Cap{BoundBy: CapUnlimited},
				InputTokens:  Cap{Limit: 2_000, BoundBy: CapHostWindows},
				OutputTokens: Cap{Limit: 900, BoundBy: CapHostWindows},
			},
		},
		{
			name:     "a model scaled to half with no weight baseline",
			cfg:      GatewayConfig{MaxConcurrent: 8, MaxInputTokens: 100},
			capacity: scaled,
			want: Caps{
				Concurrency:  Cap{Limit: 4, BoundBy: CapScaled},
				InputTokens:  Cap{Limit: 50, BoundBy: CapScaled},
				OutputTokens: Cap{BoundBy: CapUnlimited},
			},
		},
		{
			name: "nothing configured and no host room",
			want: Caps{
				Concurrency:  Cap{BoundBy: CapUnlimited},
				InputTokens:  Cap{BoundBy: CapUnlimited},
				OutputTokens: Cap{BoundBy: CapUnlimited},
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := NewGatewayLimiter(tc.cfg).Caps(capsModel, tc.capacity); got != tc.want {
				t.Fatalf("Caps() = %+v, want %+v", got, tc.want)
			}
		})
	}
}

// Test flow:
//  1. Ask a limiter for the caps of a model whose weight is all gone.
//  2. Assert the answer says no live weight, the state in which Acquire refuses every request.
func TestCapsReportAModelWithNoLiveWeight(t *testing.T) {
	t.Parallel()
	capacity := weightedCapsCapacity(TokenCost{})
	capacity.CurrentWeight = 0

	caps := NewGatewayLimiter(GatewayConfig{}).Caps(capsModel, capacity)

	if !caps.NoLiveWeight {
		t.Fatalf("Caps().NoLiveWeight = false, want true for a model whose current weight is zero")
	}
}

// Test flow:
//  1. Ask a fresh limiter for the caps of a model it has never held a request for; assert its snapshot still lists no model.
//  2. Acquire one request, then ask for the caps of a much smaller capacity.
//  3. Assert the snapshot's enforced caps are still those the Acquire judged against.
func TestCapsRecordNothingInTheLimiter(t *testing.T) {
	t.Parallel()
	limiter := NewGatewayLimiter(GatewayConfig{MaxConcurrent: 8})
	limiter.Caps(capsModel, weightedCapsCapacity(TokenCost{Input: 400, Output: 200}))
	if held := limiter.Snapshot(); len(held.ByModel) != 0 || len(held.EnforcedByModel) != 0 {
		t.Fatalf("Snapshot() after Caps = %+v, want no model: a read must not create a counter", held)
	}

	if err := limiter.AcquireForModel(context.Background(), capsModel, TokenCost{Input: 10, Output: 10}, 0, weightedCapsCapacity(TokenCost{Input: 400, Output: 200})); err != nil {
		t.Fatalf("AcquireForModel() = %v, want admitted", err)
	}
	before := limiter.Snapshot().EnforcedByModel[capsModel]
	limiter.Caps(capsModel, weightedCapsCapacity(TokenCost{}))

	if after := limiter.Snapshot().EnforcedByModel[capsModel]; after != before {
		t.Fatalf("enforced caps = %+v after Caps, want the %+v the Acquire stored", after, before)
	}
}

// Test flow:
//  1. Build each of the three bounds from a capacity that picks each source in turn.
//  2. Assert the bound names the term that set its limit, so a builder that labels the wrong term fails here.
func TestBoundBuildersNameTheirSource(t *testing.T) {
	t.Parallel()
	weighted := weightedCapsCapacity(TokenCost{Input: 400})
	unweighted := ModelCapacity{ScaleFactor: 1}
	halved := ModelCapacity{ScaleFactor: 0.5}
	cases := []struct {
		name  string
		got   bound
		limit int64
		want  CapSource
	}{
		{"concurrency under a baseline weight", concurrencyBound(8, weighted), 8, CapConfigured},
		{"concurrency at scale 1 without a baseline", concurrencyBound(8, unweighted), 8, CapConfigured},
		{"concurrency scaled to half", concurrencyBound(8, halved), 4, CapScaled},
		{"input ceiling at scale 1", ceilingBound(100, unweighted), 100, CapConfigured},
		{"input ceiling scaled to half", ceilingBound(100, halved), 50, CapScaled},
		{"weight earning more than the host room", weightedBound(1_000, weighted, 400), 1_000, CapWeight},
		{"weight earning less than the host room", weightedBound(1_000, weighted, 2_000), 2_000, CapHostWindows},
		{"host room without a weight", weightedBound(0, unweighted, 300), 300, CapHostWindows},
	}
	for _, tc := range cases {
		if !tc.got.isLimited || tc.got.limit != tc.limit || tc.got.source != tc.want {
			t.Errorf("%s = {limit %d, limited %t, source %q}, want {limit %d, source %q}", tc.name, tc.got.limit, tc.got.isLimited, tc.got.source, tc.limit, tc.want)
		}
	}
}
