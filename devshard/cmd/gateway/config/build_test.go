package config

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"devshard/cmd/gateway/env"
)

func int64Pointer(value int64) *int64       { return &value }
func float64Pointer(value float64) *float64 { return &value }
func stringPointer(value string) *string    { return &value }
func boolPointer(value bool) *bool          { return &value }

// Test flow:
//  1. Build a config from environment values (port, capture sample rate, capture max bytes) and admin overrides (max tokens, enabled flag, output token budget) that mix env-only, override-only, and both-set fields.
//  2. Assert each built field takes the right source: an override beats the same env value, an env value beats an untouched default, and an override-only field takes the override.
func TestBuildAppliesPrecedenceDefaultsEnvOverrides(t *testing.T) {
	values := env.Values{
		Tunables:          env.Tunables{DefaultMaxTokens: int64Pointer(2000)},
		Port:              int64Pointer(9000),
		CaptureSampleRate: float64Pointer(0.1),
		CaptureMaxBytes:   int64Pointer(4096),
	}
	overrides := Overrides{
		Tunables: env.Tunables{DefaultMaxTokens: int64Pointer(1500), Enabled: boolPointer(false), OutputTokensPer10000Weight: float64Pointer(65_536)},
	}

	configuration, err := Build(values, overrides)
	if err != nil {
		t.Fatalf("Build(): %v", err)
	}
	if configuration.Server.Port != 9000 {
		t.Errorf("Server.Port = %d, want env value 9000", configuration.Server.Port)
	}
	if configuration.Limits.DefaultMaxTokens != 1500 {
		t.Errorf("Limits.DefaultMaxTokens = %d, want override value 1500", configuration.Limits.DefaultMaxTokens)
	}
	if configuration.Modes.Enabled {
		t.Error("Modes.Enabled = true, want override value false")
	}
	if configuration.Limits.MaxTokensCap != 4096 {
		t.Errorf("Limits.MaxTokensCap = %d, want untouched default 4096", configuration.Limits.MaxTokensCap)
	}
	if configuration.Limits.Concurrency.Budget.OutputTokensPer10000Weight != 65_536 {
		t.Errorf("Limits.Concurrency.Budget.OutputTokensPer10000Weight = %v, want override value 65536", configuration.Limits.Concurrency.Budget.OutputTokensPer10000Weight)
	}
	if configuration.Capture.SampleRate != 0.1 {
		t.Errorf("Capture.SampleRate = %v, want env value 0.1", configuration.Capture.SampleRate)
	}
	if configuration.Capture.MaxBytes != 4096 {
		t.Errorf("Capture.MaxBytes = %d, want env value 4096", configuration.Capture.MaxBytes)
	}
}

// Test flow:
//  1. Build a config from empty environment values.
//  2. Assert the host RPC-stats poll is on with 15s, 4s and 8 workers.
//  3. Build a config from environment values for all four knobs.
//  4. Assert each lands in `HostRPCStats`.
func TestBuildCarriesTheHostRPCStatsKnobs(t *testing.T) {
	configuration, err := Build(env.Values{}, Overrides{})
	if err != nil {
		t.Fatalf("Build(): %v", err)
	}
	if got := configuration.HostRPCStats; got != (HostRPCStats{Enabled: true, IntervalMS: 15_000, TimeoutMS: 4_000, Concurrency: 8}) {
		t.Errorf("HostRPCStats defaults = %+v", got)
	}

	configuration, err = Build(env.Values{
		HostRPCStatsEnabled:     boolPointer(false),
		HostRPCStatsIntervalMS:  int64Pointer(30_000),
		HostRPCStatsTimeoutMS:   int64Pointer(5_000),
		HostRPCStatsConcurrency: int64Pointer(2),
	}, Overrides{})
	if err != nil {
		t.Fatalf("Build(): %v", err)
	}
	if got := configuration.HostRPCStats; got != (HostRPCStats{Enabled: false, IntervalMS: 30_000, TimeoutMS: 5_000, Concurrency: 2}) {
		t.Errorf("HostRPCStats from env = %+v", got)
	}
}

// Test flow:
//  1. Build a config with `MaxQueuedRequestBytes` set to 6 GiB in the environment, then again with an override of 2 GiB on top.
//  2. Assert the environment value replaces the 4 GiB default and the override replaces the environment value.
func TestBuildTakesTheQueuedRequestBytesFromTheEnvironmentAndTheOverride(t *testing.T) {
	values := env.Values{Tunables: env.Tunables{MaxQueuedRequestBytes: int64Pointer(6 << 30)}}

	fromEnvironment, err := Build(values, Overrides{})
	if err != nil {
		t.Fatalf("Build(): %v", err)
	}
	if got := fromEnvironment.Limits.MaxQueuedRequestBytes; got != 6<<30 {
		t.Errorf("Limits.MaxQueuedRequestBytes = %d, want the environment value %d", got, int64(6<<30))
	}

	overridden, err := Build(values, Overrides{Tunables: env.Tunables{MaxQueuedRequestBytes: int64Pointer(2 << 30)}})
	if err != nil {
		t.Fatalf("Build(): %v", err)
	}
	if got := overridden.Limits.MaxQueuedRequestBytes; got != 2<<30 {
		t.Errorf("Limits.MaxQueuedRequestBytes = %d, want the override %d", got, int64(2<<30))
	}
}

// Test flow:
//  1. Build a config with two client keys passed as the active keys, then overwrite the caller's slice.
//  2. Assert the built server's API keys are the two keys as passed, so the snapshot does not alias the caller's slice.
//  3. Build a config with no keys and assert the server has none, with no error even though a model is `api_key`.
func TestBuildTakesTheActiveClientKeys(t *testing.T) {
	passed := []string{"first-client-key-0001", "second-client-key-002"}
	configuration, err := Build(env.Values{}, Overrides{}, passed...)
	if err != nil {
		t.Fatalf("Build(): %v", err)
	}
	passed[0] = "overwritten-by-the-caller"
	keys := configuration.Server.APIKeys
	if len(keys) != 2 || keys[0] != "first-client-key-0001" || keys[1] != "second-client-key-002" {
		t.Fatalf("Server.APIKeys = %v, want the two keys as passed", keys)
	}

	overrides := Overrides{Models: map[string]ModelSettings{"model-a": {Access: stringPointer(ModelAccessAPIKey)}}}
	keyless, err := Build(env.Values{}, overrides)
	if err != nil {
		t.Fatalf("Build() with an api_key model and no keys: %v, want nil so a gateway with no keys boots", err)
	}
	if len(keyless.Server.APIKeys) != 0 {
		t.Fatalf("Server.APIKeys = %v, want none", keyless.Server.APIKeys)
	}
}

// Test flow:
//  1. Build a config with `MaxTokensCap` set to 0 in the environment.
//  2. Assert `Build` returns an error naming `max_tokens_cap`.
func TestBuildRejectsInvalidMergedConfig(t *testing.T) {
	values := env.Values{Tunables: env.Tunables{MaxTokensCap: int64Pointer(0)}}
	_, err := Build(values, Overrides{})
	if err == nil || !strings.Contains(err.Error(), "max_tokens_cap") {
		t.Fatalf("Build() with an unset cap: want max_tokens_cap validation error, got %v", err)
	}
}

// Test flow:
//  1. Build a config from an override whose `models` map has one entry that pins max_model_len.
//  2. Mutate the source map's entry, the pinned value behind its pointer, and add a new model.
//  3. Assert the built config's per-model settings are unaffected by any of these, since `Build` copies what it resolves rather than aliasing it.
func TestBuildCopiesOverridesModels(t *testing.T) {
	pinned := int64(100)
	source := map[string]ModelSettings{"model-a": {MaxModelLen: &pinned}}

	configuration, err := Build(env.Values{}, Overrides{Models: source})
	if err != nil {
		t.Fatalf("Build(): %v", err)
	}

	pinned = 999
	source["model-a"] = ModelSettings{}
	source["model-b"] = ModelSettings{}

	if got := configuration.For("model-a").Limits.MaxModelLen; got == nil || *got != 100 {
		t.Fatalf("For(model-a).Limits.MaxModelLen = %v, want untouched 100 after mutating the source (it was aliased, not copied)", got)
	}
	if configuration.Offers("model-b") {
		t.Fatal("the built config gained a model added to the source map after Build: the map was aliased")
	}
}

// deployedEnvTemplates are the operator-facing deploy files Build must accept without failing.
var deployedEnvTemplates = []string{
	"../deploy/config.devshard-gateway.env.template",
}

// Test flow:
//  1. For each deployed env template file (`deployedEnvTemplates`), export every variable it sets the way a shell would, substituting placeholder secrets, then load and build a config from the real environment via `buildFromTemplate`.
//  2. Assert the gateway builds without error from every deployed env template file.
func TestBuildAcceptsTheShippedEnvTemplate(t *testing.T) {
	for _, path := range deployedEnvTemplates {
		t.Run(filepath.Base(filepath.Dir(path)), func(t *testing.T) {
			buildFromTemplate(t, path)
		})
	}
}

// templateSecrets substitutes the templates' placeholder keys so parsing them is not judged as a real secret.
var templateSecrets = map[string]string{
	"DEVSHARD_ADMIN_API_KEY": "sk-admin-template-placeholder",
	"DEVSHARD_API_KEYS":      "sk-template-placeholder",
}

func buildFromTemplate(t *testing.T, deployedEnvTemplate string) {
	t.Helper()
	template, err := os.ReadFile(deployedEnvTemplate)
	if err != nil {
		t.Fatalf("reading %s: %v", deployedEnvTemplate, err)
	}
	exported := 0
	for line := range strings.SplitSeq(string(template), "\n") {
		assignment, isExport := strings.CutPrefix(strings.TrimSpace(line), "export ")
		if !isExport {
			continue
		}
		name, value, hasValue := strings.Cut(assignment, "=")
		if !hasValue {
			t.Fatalf("malformed export line: %q", line)
		}
		exported++
		if placeholder, isSecret := templateSecrets[name]; isSecret {
			value = placeholder
		}
		t.Setenv(name, unquoteShellValue(value))
	}
	if exported == 0 {
		t.Fatalf("%s exports no variable, so this test asserts nothing", deployedEnvTemplate)
	}

	values, err := env.Load()
	if err != nil {
		t.Fatalf("env.Load() = %v, want nil", err)
	}
	if _, err := Build(values, Overrides{}); err != nil {
		t.Fatalf("Build() on %s = %v; the gateway refuses to boot on its own deploy file", deployedEnvTemplate, err)
	}
}

// Test flow:
//  1. Build a config with `ChainRPC` set to a custom CometBFT endpoint.
//  2. Assert the built chain config's RPC endpoint matches it, rather than the derived default.
func TestTheChainRPCFallbackIsConfigurable(t *testing.T) {
	configuration, err := Build(env.Values{ChainRPC: stringPointer("http://cometbft.internal:26657")}, Overrides{})
	if err != nil {
		t.Fatalf("Build: %v", err)
	}

	if configuration.Chain.RPCEndpoint != "http://cometbft.internal:26657" {
		t.Fatalf("Chain.RPCEndpoint = %q, want the configured endpoint", configuration.Chain.RPCEndpoint)
	}
}

// Test flow:
//  1. Table-driven: each case configures forced upstream streaming from nothing, from the environment, from a runtime override, or from a runtime override overriding an environment value.
//  2. For each case, build a config.
//  3. Assert the forced-streaming flag matches the case's expectation, proving the default-true flag can be turned off, and back on, without a redeploy.
func TestForcedStreamingIsOnByDefaultAndTurnedOffWithoutARedeploy(t *testing.T) {
	tests := []struct {
		name      string
		values    env.Values
		overrides Overrides
		want      bool
	}{
		{name: "nothing configured", want: true},
		{name: "turned off by env", values: env.Values{Tunables: env.Tunables{ForceUpstreamStreaming: boolPointer(false)}}, want: false},
		{name: "turned off at runtime", overrides: Overrides{Tunables: env.Tunables{ForceUpstreamStreaming: boolPointer(false)}}, want: false},
		{
			name:      "turned back on at runtime over an env that turned it off",
			values:    env.Values{Tunables: env.Tunables{ForceUpstreamStreaming: boolPointer(false)}},
			overrides: Overrides{Tunables: env.Tunables{ForceUpstreamStreaming: boolPointer(true)}},
			want:      true,
		},
	}
	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			configuration, err := Build(testCase.values, testCase.overrides)
			if err != nil {
				t.Fatalf("Build(): %v", err)
			}
			if got := configuration.Limits.ForceUpstreamStreaming; got != testCase.want {
				t.Errorf("force_upstream_streaming = %v, want %v", got, testCase.want)
			}
		})
	}
}

// Test flow:
//  1. Table-driven: each case configures the per-request burn cap from nothing, from the environment, from a runtime override, from a runtime override winning over the environment, or turned off entirely.
//  2. For each case, build a config.
//  3. Assert the scheduler's per-request burn cap matches the case's expectation.
func TestThePerRequestBurnCapIsReachableWithoutARedeploy(t *testing.T) {
	tests := []struct {
		name      string
		values    env.Values
		overrides Overrides
		want      int64
	}{
		{name: "nothing configured", want: Defaults().Scheduler.MaxBurnsPerRequest},
		{name: "set by env", values: env.Values{Tunables: env.Tunables{MaxBurnsPerRequest: int64Pointer(5)}}, want: 5},
		{name: "set at runtime", overrides: Overrides{Tunables: env.Tunables{MaxBurnsPerRequest: int64Pointer(5)}}, want: 5},
		{
			name:      "runtime wins over env",
			values:    env.Values{Tunables: env.Tunables{MaxBurnsPerRequest: int64Pointer(5)}},
			overrides: Overrides{Tunables: env.Tunables{MaxBurnsPerRequest: int64Pointer(12)}},
			want:      12,
		},
		{name: "turned off at runtime", overrides: Overrides{Tunables: env.Tunables{MaxBurnsPerRequest: int64Pointer(0)}}, want: 0},
	}
	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			configuration, err := Build(testCase.values, testCase.overrides)
			if err != nil {
				t.Fatalf("Build(): %v", err)
			}
			if got := configuration.Scheduler.MaxBurnsPerRequest; got != testCase.want {
				t.Errorf("max_burns_per_request = %d, want %d", got, testCase.want)
			}
		})
	}
}

// Test flow:
//  1. Table-driven: each case configures the per-request cap on started attempts from nothing, from the environment, from a runtime override, from a runtime override winning over the environment, or turned off entirely.
//  2. For each case, build a config.
//  3. Assert the engine's cap on started attempts matches the case's expectation.
func TestThePerRequestAttemptCapIsReachableWithoutARedeploy(t *testing.T) {
	tests := []struct {
		name      string
		values    env.Values
		overrides Overrides
		want      int64
	}{
		{name: "nothing configured", want: 3},
		{name: "set by env", values: env.Values{Tunables: env.Tunables{EngineMaxStartedAttemptsPerRequest: int64Pointer(5)}}, want: 5},
		{name: "set at runtime", overrides: Overrides{Tunables: env.Tunables{EngineMaxStartedAttemptsPerRequest: int64Pointer(5)}}, want: 5},
		{
			name:      "runtime wins over env",
			values:    env.Values{Tunables: env.Tunables{EngineMaxStartedAttemptsPerRequest: int64Pointer(5)}},
			overrides: Overrides{Tunables: env.Tunables{EngineMaxStartedAttemptsPerRequest: int64Pointer(12)}},
			want:      12,
		},
		{name: "turned off at runtime", overrides: Overrides{Tunables: env.Tunables{EngineMaxStartedAttemptsPerRequest: int64Pointer(0)}}, want: 0},
	}
	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			configuration, err := Build(testCase.values, testCase.overrides)
			if err != nil {
				t.Fatalf("Build(): %v", err)
			}
			if got := configuration.Engine.MaxStartedAttemptsPerRequest; got != testCase.want {
				t.Errorf("engine_max_started_attempts_per_request = %d, want %d", got, testCase.want)
			}
		})
	}
}

// Test flow:
//  1. Table-driven: each case configures the max-consecutive-burns run length from nothing, from the environment, from a runtime override, from a runtime override winning over the environment, or turned off entirely.
//  2. For each case, build a config.
//  3. Assert the scheduler's burn-run length matches the case's expectation.
func TestTheBurnRunIsReachableWithoutARedeploy(t *testing.T) {
	tests := []struct {
		name      string
		values    env.Values
		overrides Overrides
		want      int64
	}{
		{name: "nothing configured", want: 2},
		{name: "set by env", values: env.Values{Tunables: env.Tunables{MaxConsecutiveBurns: int64Pointer(3)}}, want: 3},
		{name: "set at runtime", overrides: Overrides{Tunables: env.Tunables{MaxConsecutiveBurns: int64Pointer(3)}}, want: 3},
		{
			name:      "runtime wins over env",
			values:    env.Values{Tunables: env.Tunables{MaxConsecutiveBurns: int64Pointer(3)}},
			overrides: Overrides{Tunables: env.Tunables{MaxConsecutiveBurns: int64Pointer(12)}},
			want:      12,
		},
		{name: "turned off at runtime", overrides: Overrides{Tunables: env.Tunables{MaxConsecutiveBurns: int64Pointer(0)}}, want: 0},
	}
	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			configuration, err := Build(testCase.values, testCase.overrides)
			if err != nil {
				t.Fatalf("Build(): %v", err)
			}
			if got := configuration.Scheduler.MaxConsecutiveBurns; got != testCase.want {
				t.Errorf("max_consecutive_burns = %d, want %d", got, testCase.want)
			}
		})
	}
}

// Test flow:
//  1. Table-driven: each case configures the failure-rate threshold and ejection-max-seconds from nothing, from the environment, from a runtime override, or from a runtime override winning over the environment.
//  2. For each case, build a config.
//  3. Assert the perf config's threshold and max-seconds match the case's expectation.
func TestEjectionThresholdsAreReachableWithoutARedeploy(t *testing.T) {
	tests := []struct {
		name          string
		values        env.Values
		overrides     Overrides
		wantRate      float64
		wantMaxSecond int64
	}{
		{name: "nothing configured", wantRate: 0.15, wantMaxSecond: 60},
		{
			name:          "set by env",
			values:        env.Values{Tunables: env.Tunables{PerfFailureRateThreshold: float64Pointer(0.5), PerfEjectionMaxSeconds: int64Pointer(180)}},
			wantRate:      0.5,
			wantMaxSecond: 180,
		},
		{
			name:          "set at runtime",
			overrides:     Overrides{Tunables: env.Tunables{PerfFailureRateThreshold: float64Pointer(0.5), PerfEjectionMaxSeconds: int64Pointer(180)}},
			wantRate:      0.5,
			wantMaxSecond: 180,
		},
		{
			name:          "runtime wins over env",
			values:        env.Values{Tunables: env.Tunables{PerfFailureRateThreshold: float64Pointer(0.5), PerfEjectionMaxSeconds: int64Pointer(180)}},
			overrides:     Overrides{Tunables: env.Tunables{PerfFailureRateThreshold: float64Pointer(0.7), PerfEjectionMaxSeconds: int64Pointer(300)}},
			wantRate:      0.7,
			wantMaxSecond: 300,
		},
	}
	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			configuration, err := Build(testCase.values, testCase.overrides)
			if err != nil {
				t.Fatalf("Build(): %v", err)
			}
			if got := configuration.Perf.FailureRateThreshold; got != testCase.wantRate {
				t.Errorf("perf_failure_rate_threshold = %v, want %v", got, testCase.wantRate)
			}
			if got := configuration.Perf.EjectionMaxSeconds; got != testCase.wantMaxSecond {
				t.Errorf("perf_ejection_max_seconds = %d, want %d", got, testCase.wantMaxSecond)
			}
		})
	}
}

func unquoteShellValue(value string) string {
	for _, quote := range []string{"'", `"`} {
		if len(value) >= 2 && strings.HasPrefix(value, quote) && strings.HasSuffix(value, quote) {
			return value[1 : len(value)-1]
		}
	}
	return value
}

// Test flow:
//  1. Table-driven: each case sets the plain per-weight token budget, the PoC one, both, or neither, for the input and the output side, as a deployed env file would.
//  2. Build a config from those values.
//  3. Assert each PoC budget follows its plain one when only a non-default plain one is set, as a derived default, and is otherwise its own value or default.
func TestThePoCBudgetFollowsThePlainOneWhenOnlyThePlainOneIsSet(t *testing.T) {
	defaults := Defaults().Limits.Concurrency
	testCases := []struct {
		name          string
		plainInput    *float64
		plainOutput   *float64
		pocInput      *float64
		pocOutput     *float64
		wantPoCInput  float64
		wantPoCOutput float64
	}{
		{name: "neither set keeps the defaults", wantPoCInput: defaults.PoCBudget.InputTokensPer10000Weight, wantPoCOutput: defaults.PoCBudget.OutputTokensPer10000Weight},
		{name: "a plain budget alone carries over to PoC", plainInput: float64Pointer(750_000), plainOutput: float64Pointer(98_304), wantPoCInput: 750_000, wantPoCOutput: 98_304},
		{name: "a plain budget at its default leaves the PoC default", plainInput: float64Pointer(defaults.Budget.InputTokensPer10000Weight), plainOutput: float64Pointer(defaults.Budget.OutputTokensPer10000Weight), wantPoCInput: defaults.PoCBudget.InputTokensPer10000Weight, wantPoCOutput: defaults.PoCBudget.OutputTokensPer10000Weight},
		{name: "an explicit PoC budget wins", plainInput: float64Pointer(750_000), plainOutput: float64Pointer(98_304), pocInput: float64Pointer(1_500_000), pocOutput: float64Pointer(196_608), wantPoCInput: 1_500_000, wantPoCOutput: 196_608},
		{name: "the two sides follow independently", plainOutput: float64Pointer(98_304), pocInput: float64Pointer(1_500_000), wantPoCInput: 1_500_000, wantPoCOutput: 98_304},
	}
	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			values := env.Values{Tunables: env.Tunables{
				InputTokensPer10000Weight:     testCase.plainInput,
				OutputTokensPer10000Weight:    testCase.plainOutput,
				PoCInputTokensPer10000Weight:  testCase.pocInput,
				PoCOutputTokensPer10000Weight: testCase.pocOutput,
			}}

			built, err := Build(values, Overrides{})

			if err != nil {
				t.Fatalf("Build() = %v", err)
			}
			if got := built.Limits.Concurrency.PoCBudget.InputTokensPer10000Weight; got != testCase.wantPoCInput {
				t.Fatalf("PoC input budget = %v, want %v", got, testCase.wantPoCInput)
			}
			if got := built.Limits.Concurrency.PoCBudget.OutputTokensPer10000Weight; got != testCase.wantPoCOutput {
				t.Fatalf("PoC output budget = %v, want %v", got, testCase.wantPoCOutput)
			}
		})
	}
}

// Test flow:
//  1. Build a config with no settlement knobs, then one where the environment turns both settlement toggles on, then one where overrides turn them back off.
//  2. Assert both default off, the environment turns each on, and the overrides win over the environment.
func TestBothSettlementTogglesFollowTheEnvironmentAndTheOverrides(t *testing.T) {
	configuration, err := Build(env.Values{}, Overrides{})
	if err != nil || configuration.Rotation.SettlementEnabled || configuration.Rotation.PreviousEpochSettlementEnabled {
		t.Fatalf("Build() rotation = %+v, %v, want both settlement toggles off", configuration.Rotation, err)
	}
	enabled, disabled := true, false
	values := env.Values{Tunables: env.Tunables{RotationSettlementEnabled: &enabled, RotationPreviousEpochSettlementEnabled: &enabled}}
	configuration, err = Build(values, Overrides{})
	if err != nil || !configuration.Rotation.SettlementEnabled || !configuration.Rotation.PreviousEpochSettlementEnabled {
		t.Fatalf("Build(environment on) rotation = %+v, %v, want both settlement toggles on", configuration.Rotation, err)
	}
	configuration, err = Build(values, Overrides{Tunables: env.Tunables{RotationSettlementEnabled: &disabled, RotationPreviousEpochSettlementEnabled: &disabled}})
	if err != nil || configuration.Rotation.SettlementEnabled || configuration.Rotation.PreviousEpochSettlementEnabled {
		t.Fatalf("Build(overrides off) rotation = %+v, %v, want the overrides to turn both off", configuration.Rotation, err)
	}
}

// Test flow:
//  1. Build a config with no overrides, then one with the settle margin overridden to 900, then ones with 0 and -1.
//  2. Assert the default is 600, the override sets 900, and 0 and -1 are refused as ErrInvalid.
func TestTheSettleMarginDefaultsTo600BlocksAndRefusesLessThanOne(t *testing.T) {
	configuration, err := Build(env.Values{}, Overrides{})
	if err != nil || configuration.Rotation.SettleMarginBlocks != 600 {
		t.Fatalf("Build() settle margin = %d, %v, want 600, nil", configuration.Rotation.SettleMarginBlocks, err)
	}
	wider := int64(900)
	configuration, err = Build(env.Values{}, Overrides{Tunables: env.Tunables{RotationSettleMarginBlocks: &wider}})
	if err != nil || configuration.Rotation.SettleMarginBlocks != 900 {
		t.Fatalf("Build(900) settle margin = %d, %v, want 900, nil", configuration.Rotation.SettleMarginBlocks, err)
	}
	for _, refused := range []int64{0, -1} {
		if _, err := Build(env.Values{}, Overrides{Tunables: env.Tunables{RotationSettleMarginBlocks: &refused}}); !errors.Is(err, ErrInvalid) {
			t.Fatalf("Build(%d) = %v, want ErrInvalid", refused, err)
		}
	}
}

// Test flow:
//  1. Build a config with the dispatch queue depth set in the environment, with no overrides.
//  2. Assert the built scheduler carries that depth.
func TestTheDispatchQueueDepthComesFromTheEnvironment(t *testing.T) {
	t.Parallel()
	built, err := Build(env.Values{DispatchQueueDepth: int64Pointer(4_096)}, Overrides{})
	if err != nil {
		t.Fatalf("Build: %v", err)
	}

	if built.Scheduler.DispatchQueueDepth != 4_096 {
		t.Fatalf("scheduler_dispatch_queue_depth = %d, want 4096 from the environment", built.Scheduler.DispatchQueueDepth)
	}
}

// Test flow:
//  1. Table-driven: each case sets peer load sharing from nothing, from the environment, from a runtime override, from an override over an environment value, and from no override over an environment value.
//  2. For each case, build a config.
//  3. Assert the switch is off by default, follows the environment, is beaten by the override either way, and falls back to the environment when the override is gone.
func TestPeerLoadSharingIsOffByDefaultAndFollowsTheOverrideThenTheEnvironment(t *testing.T) {
	tests := []struct {
		name      string
		values    env.Values
		overrides Overrides
		want      bool
	}{
		{name: "nothing configured", want: false},
		{name: "turned on by env", values: env.Values{Tunables: env.Tunables{PeerLoadSharingEnabled: boolPointer(true)}}, want: true},
		{name: "turned on at runtime", overrides: Overrides{Tunables: env.Tunables{PeerLoadSharingEnabled: boolPointer(true)}}, want: true},
		{
			name:      "turned off at runtime over an env that turned it on",
			values:    env.Values{Tunables: env.Tunables{PeerLoadSharingEnabled: boolPointer(true)}},
			overrides: Overrides{Tunables: env.Tunables{PeerLoadSharingEnabled: boolPointer(false)}},
			want:      false,
		},
		{
			name:      "override removed over an env that turned it on",
			values:    env.Values{Tunables: env.Tunables{PeerLoadSharingEnabled: boolPointer(true)}},
			overrides: Overrides{},
			want:      true,
		},
	}
	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			configuration, err := Build(testCase.values, testCase.overrides)
			if err != nil {
				t.Fatalf("Build(): %v", err)
			}
			if got := configuration.Peer.LoadSharingEnabled; got != testCase.want {
				t.Errorf("peer_load_sharing_enabled = %v, want %v", got, testCase.want)
			}
		})
	}
}

// Test flow:
//  1. Parse an admin settings document that sets `peer_load_sharing_enabled` to true.
//  2. Build a config from it over an empty environment, then parse a document without the key and build again.
//  3. Assert the key is accepted by the strict parser, turns the switch on, and its absence from the next document turns it off.
func TestPeerLoadSharingIsAnAdminSettingsKey(t *testing.T) {
	on, err := ParseOverrides([]byte(`{"peer_load_sharing_enabled":true}`))
	if err != nil {
		t.Fatalf("ParseOverrides(): %v, want the key accepted", err)
	}
	configuration, err := Build(env.Values{}, on)
	if err != nil {
		t.Fatalf("Build(): %v", err)
	}
	if !configuration.Peer.LoadSharingEnabled {
		t.Fatal("peer_load_sharing_enabled set through the admin settings did not switch the mode on")
	}

	cleared, err := ParseOverrides([]byte(`{}`))
	if err != nil {
		t.Fatalf("ParseOverrides(): %v", err)
	}
	configuration, err = Build(env.Values{}, cleared)
	if err != nil {
		t.Fatalf("Build(): %v", err)
	}
	if configuration.Peer.LoadSharingEnabled {
		t.Fatal("peer_load_sharing_enabled stayed on after the admin settings dropped the key")
	}
}
