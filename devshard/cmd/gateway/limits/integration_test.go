package limits

import (
	"context"
	"testing"
	"time"

	"devshard/cmd/gateway/chain"
	"devshard/cmd/gateway/config"
)

// Test flow:
//  1. Map `config.Defaults().Limits` through `GatewayConfigFromLimits`.
//  2. Assert MaxConcurrent, MaxInputTokens and AcquireWait each match the corresponding defaults field.
func TestGatewayConfigFromLimits_MapsFieldsFromDefaults(t *testing.T) {
	t.Parallel()
	limits := config.Defaults().Limits

	got := GatewayConfigFromLimits(limits)

	if got.MaxConcurrent != limits.Concurrency.MaxRequests {
		t.Errorf("MaxConcurrent = %d, want %d", got.MaxConcurrent, limits.Concurrency.MaxRequests)
	}
	if got.MaxInputTokens != limits.MaxInputTokensInFlight {
		t.Errorf("MaxInputTokens = %d, want %d", got.MaxInputTokens, limits.MaxInputTokensInFlight)
	}
	if want := time.Duration(limits.AdmissionQueueWaitMS) * time.Millisecond; got.AcquireWait != want {
		t.Errorf("AcquireWait = %v, want %v", got.AcquireWait, want)
	}
}

// Test flow:
//  1. Resolve a config whose network sets admission caps and wait, and a model that overrides its concurrency cap and wait.
//  2. Map it through `GatewayConfigFromConfig`.
//  3. Assert the network caps are the network values, the named model carries its own cap and wait, and every field it leaves alone is the network's.
func TestGatewayConfigFromConfig_MapsPerModelCaps(t *testing.T) {
	t.Parallel()
	maxConcurrent, queueWaitMS := int64(7), int64(1_500)
	configuration := config.Defaults()
	configuration.Limits.Concurrency.MaxRequests = 40
	configuration.Limits.MaxInputTokensInFlight = 9_000
	configuration.Limits.AdmissionQueueWaitMS = 20_000
	if err := configuration.ResolveModels(map[string]config.ModelSettings{
		"modelA": {MaxConcurrentRequests: &maxConcurrent, AdmissionQueueWaitMS: &queueWaitMS},
	}); err != nil {
		t.Fatalf("ResolveModels() = %v", err)
	}

	got := GatewayConfigFromConfig(&configuration)

	if got.MaxConcurrent != 40 || got.AcquireWait != 20*time.Second {
		t.Errorf("network caps = %d / %v, want 40 / 20s", got.MaxConcurrent, got.AcquireWait)
	}
	own := got.ByModel["modelA"]
	if own.MaxConcurrent != 7 || own.AcquireWait != 1_500*time.Millisecond {
		t.Errorf("ByModel[modelA] caps = %d / %v, want 7 / 1.5s", own.MaxConcurrent, own.AcquireWait)
	}
	if own.MaxInputTokens != 9_000 {
		t.Errorf("ByModel[modelA].MaxInputTokens = %d, want the network 9000", own.MaxInputTokens)
	}
	if _, named := got.ByModel["modelB"]; named {
		t.Error("ByModel names modelB, which carries no settings")
	}
}

// Test flow:
//  1. Map `config.Defaults().Limits` through `ParticipantConfigFromLimits`.
//  2. Assert the fallback context and output token counts match the model length and token cap defaults.
//  3. Assert the congestion factors, slack, failure threshold and breaker open durations all match the defaults.
func TestParticipantConfigFromLimits_MapsFieldsFromDefaults(t *testing.T) {
	t.Parallel()
	limits := config.Defaults().Limits

	got := ParticipantConfigFromLimits(limits)

	if got.Pricing.FallbackContextTokens != limits.FallbackMaxModelLen {
		t.Errorf("FallbackContextTokens = %d, want %d: prefill is counted in the tokens of the model's own context length",
			got.Pricing.FallbackContextTokens, limits.FallbackMaxModelLen)
	}
	if got.Pricing.FallbackOutputTokens != limits.MaxTokensCap {
		t.Errorf("FallbackOutputTokens = %d, want %d: decode is counted in the tokens of the model's own output cap",
			got.Pricing.FallbackOutputTokens, limits.MaxTokensCap)
	}
	wantFactors := CongestionFactors{
		Soft:   limits.Congestion.BetaSoft,
		Hard:   limits.Congestion.BetaHard,
		Severe: limits.Congestion.BetaSevere,
		Cross:  limits.Congestion.BetaCross,
	}
	if got.Factors != wantFactors {
		t.Errorf("Factors = %+v, want %+v", got.Factors, wantFactors)
	}
	if got.Slack != limits.Congestion.Slack {
		t.Errorf("Slack = %v, want %v", got.Slack, limits.Congestion.Slack)
	}
	if got.AfterFailures != limits.HostCutoff.AfterFailures {
		t.Errorf("AfterFailures = %d, want %d", got.AfterFailures, limits.HostCutoff.AfterFailures)
	}
	if got.BaseOpen != 5*time.Second {
		t.Errorf("BaseOpen = %v, want 5s (default BaseMS=5000)", got.BaseOpen)
	}
	if got.MaxOpen != 60*time.Second {
		t.Errorf("MaxOpen = %v, want 60s (default MaxMS=60000)", got.MaxOpen)
	}
}

// Test flow:
//  1. Configure a named model with its own context length and token cap.
//  2. Map the configuration through `ParticipantConfigFromConfig`.
//  3. Assert the model's own pricing carries its pinned context length and its own output cap as the fallback.
func TestParticipantConfigFromConfig_PricesEachModelFromItsOwnSettings(t *testing.T) {
	t.Parallel()
	namedContext, namedCap, namedDefault := int64(32_768), int64(1_024), int64(512)
	configuration := config.Defaults()
	if err := configuration.ResolveModels(map[string]config.ModelSettings{
		"model-a": {MaxModelLen: &namedContext, MaxTokensCap: &namedCap, DefaultMaxTokens: &namedDefault},
	}); err != nil {
		t.Fatalf("ResolveModels() = %v", err)
	}

	got := ParticipantConfigFromConfig(&configuration)

	own := got.ByModel["model-a"].Pricing
	if own.ContextTokensByModel["model-a"] != namedContext {
		t.Errorf("ByModel[model-a] context = %d, want %d: a model's own context length is what its prefill window counts in", own.ContextTokensByModel["model-a"], namedContext)
	}
	if own.FallbackOutputTokens != namedCap {
		t.Errorf("ByModel[model-a] output tokens = %d, want %d: a model's own output cap is what its decode window counts in", own.FallbackOutputTokens, namedCap)
	}
}

// Test flow:
//  1. Configure a named model whose default `max_tokens` of 8192 is above its own token cap of 1024, and a gateway-wide default of 2048 above a cap of 512.
//  2. Map the gateway-wide limits through `ParticipantConfigFromLimits` and the configuration through `ParticipantConfigFromConfig`.
//  3. Assert the output fallback is the default on both, the larger of the two, because a request naming no budget is reserved at the default and the cap does not clamp it.
func TestParticipantConfigPricesOutputAtTheDefaultWhenItIsAboveTheCap(t *testing.T) {
	t.Parallel()
	namedDefault, namedCap := int64(8_192), int64(1_024)
	configuration := config.Defaults()
	configuration.Limits.DefaultMaxTokens, configuration.Limits.MaxTokensCap = 2_048, 512
	if err := configuration.ResolveModels(map[string]config.ModelSettings{
		"model-a": {DefaultMaxTokens: &namedDefault, MaxTokensCap: &namedCap},
	}); err != nil {
		t.Fatalf("ResolveModels() = %v", err)
	}

	global := ParticipantConfigFromLimits(configuration.Limits).Pricing.FallbackOutputTokens
	own := ParticipantConfigFromConfig(&configuration).ByModel["model-a"].Pricing.FallbackOutputTokens

	if global != 2_048 || own != namedDefault {
		t.Fatalf("output fallback = (%d, %d), want (2048, %d): the default a request without max_tokens is reserved at", global, own, namedDefault)
	}
}

// Test flow:
//  1. Set `Perf.HostStalenessSeconds` to 90 on a default configuration.
//  2. Map it through `ParticipantConfigFromConfig`.
//  3. Assert IdleEviction equals the 90-second staleness window.
//  4. Assert the pricing windows still match the plain `ParticipantConfigFromLimits` mapping, unaffected by the eviction setting.
func TestParticipantConfigFromConfig_ForgetsIdlePairsOnThePerfStalenessWindow(t *testing.T) {
	t.Parallel()
	configuration := config.Defaults()
	configuration.Perf.HostStalenessSeconds = 90

	got := ParticipantConfigFromConfig(&configuration)

	if got.IdleEviction != 90*time.Second {
		t.Fatalf("IdleEviction = %v, want 90s from perf_host_staleness_seconds", got.IdleEviction)
	}
	if got.Pricing.FallbackContextTokens != ParticipantConfigFromLimits(configuration.Limits).Pricing.FallbackContextTokens {
		t.Fatal("ParticipantConfigFromConfig changed the windows it was only meant to add an eviction window to")
	}
}

// Test flow:
//  1. Build a `GatewayLimiter`, a `ParticipantLimiter` and a `Capacity`, all from the same default limits.
//  2. Update `Capacity` with current and full chain weights for "modelA" and assert its scale factor is 0.8.
//  3. Acquire and release one request on the gateway limiter under that scale factor.
//  4. Acquire on the participant limiter requests of a 32nd of the fallback context and output cap, up to the window of a host without weight, and assert every one is admitted.
//  5. Assert one more acquire beyond the window is refused.
func TestCapacityGatewayParticipantLimiterComposeEndToEnd(t *testing.T) {
	t.Parallel()
	const admitted = 32
	limits := config.Defaults().Limits
	gatewayLimiter := NewGatewayLimiter(GatewayConfigFromLimits(limits))
	participantLimiter := NewParticipantLimiter(ParticipantConfigFromLimits(limits), fixedNow(testEpoch))
	capacity := NewCapacity(nil)

	capacity.Update(chain.PhaseSnapshot{
		CurrentWeightsByModel: map[string]map[string]float64{
			"modelA": {"hostA": 60, "hostB": 20},
		},
		FullWeightsByModel: map[string]map[string]float64{
			"modelA": {"hostA": 80, "hostB": 20},
		},
	})

	scale := capacity.ModelWeights("modelA", false).ScaleFactor
	if scale != 0.8 {
		t.Fatalf("Capacity.ModelWeights(modelA).ScaleFactor = %v, want 0.8 (80 current / 100 full)", scale)
	}
	modelCapacity := ModelCapacity{ScaleFactor: scale}

	ctx := context.Background()
	if err := gatewayLimiter.AcquireForModel(ctx, "modelA", TokenCost{Input: 128}, 0, modelCapacity); err != nil {
		t.Fatalf("GatewayLimiter.AcquireForModel under cap = %v, want nil", err)
	}
	gatewayLimiter.ReleaseForModel("modelA", TokenCost{Input: 128})

	request := TokenCost{Input: limits.FallbackMaxModelLen / admitted, Output: limits.MaxTokensCap / admitted}
	for i := range admitted {
		if _, ok := participantLimiter.Acquire("hostA", "modelA", request); ok != AdmissionOpen {
			t.Fatalf("ParticipantLimiter.Acquire call %d = %s, want open (the initial window fits %d of them)", i+1, ok, admitted)
		}
	}
	if _, ok := participantLimiter.Acquire("hostA", "modelA", request); ok == AdmissionOpen {
		t.Fatal("ParticipantLimiter.Acquire beyond the initial window = true, want false (per-host window must gate the host)")
	}
}
