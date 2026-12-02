package main

import (
	"os"
	"testing"

	"github.com/stretchr/testify/require"

	"devshard/cmd/devshardd/session"
)

func TestValidateBinaryLogVersion(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name            string
		env             string
		link            string
		protocolVersion string
		want            string
		wantErr         bool
	}{
		{name: "standalone uses link stamp", env: "", link: "0.2.13-v2-r2", protocolVersion: "v2", want: "0.2.13-v2-r2"},
		{name: "versiond match", env: "0.2.13-v2-r2", link: "0.2.13-v2-r2", protocolVersion: "v2", want: "0.2.13-v2-r2"},
		{name: "legacy slot name", env: "v2", link: "dev-log", protocolVersion: "v2", want: "v2"},
		{name: "mismatch", env: "0.2.12-v2-r1", link: "0.2.13-v2-r2", protocolVersion: "v2", wantErr: true},
		{name: "env without link", env: "0.2.13-v2-r2", link: "", protocolVersion: "v2", wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := validateBinaryLogVersion(tt.env, tt.link, tt.protocolVersion)
			if tt.wantErr {
				if err == nil {
					t.Fatalf("expected error")
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if got != tt.want {
				t.Fatalf("got %q, want %q", got, tt.want)
			}
		})
	}
}

func TestEnvBoolOrUsesDevshardBooleanGrammar(t *testing.T) {
	const key = "TEST_DEVSHARD_BOOL"

	t.Setenv(key, "on")
	if !envBoolOr(key, false) {
		t.Fatal("on must enable the setting")
	}

	t.Setenv(key, "f")
	if envBoolOr(key, true) {
		t.Fatal("f must disable the setting")
	}

	t.Setenv(key, "")
	if !envBoolOr(key, true) {
		t.Fatal("empty value must preserve the caller fallback")
	}

	t.Setenv(key, "invalid")
	if !envBoolOr(key, true) {
		t.Fatal("invalid value must preserve the caller fallback")
	}
}

func TestLoadRuntimeConfig_VoteFalseOnFetchFailureDefaultAndOverride(t *testing.T) {
	tests := []struct {
		name  string
		env   string
		unset bool
		want  bool
	}{
		{name: "unset defaults on", want: true},
		{name: "false disables", env: "false", want: false},
		{name: "true enables", env: "true", want: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("DEVSHARD_BINARY_LOG_VERSION", "")
			t.Setenv("DEVSHARD_VALIDATION_RETRY_INTERVAL", "")
			t.Setenv("DEVSHARD_VALIDATION_LEASE_TTL", "")
			t.Setenv("DEVSHARD_SHUTDOWN_GRACE", "")
			t.Setenv("DEVSHARD_VALIDATION_VOTE_FALSE_ON_FETCH_FAILURE", tt.env)

			cfg, err := loadRuntimeConfig(nil, "v2", "dev-log")
			if err != nil {
				t.Fatalf("loadRuntimeConfig: %v", err)
			}
			if cfg.VoteFalseOnFetchFailure != tt.want {
				t.Fatalf("VoteFalseOnFetchFailure got %v, want %v", cfg.VoteFalseOnFetchFailure, tt.want)
			}
			if cfg.ValidationRetryInterval != session.DefaultValidationRetryInterval {
				t.Fatalf("ValidationRetryInterval got %s, want %s", cfg.ValidationRetryInterval, session.DefaultValidationRetryInterval)
			}
			if cfg.ValidationLeaseTTL != session.DefaultValidationLeaseTTL {
				t.Fatalf("ValidationLeaseTTL got %s, want %s", cfg.ValidationLeaseTTL, session.DefaultValidationLeaseTTL)
			}
		})
	}
}

func TestLoadRuntimeConfig_LogprobsOptimizationDefaultAndOverride(t *testing.T) {
	tests := []struct {
		name  string
		env   string
		unset bool
		want  bool
	}{
		{name: "unset defaults on", env: "", unset: true, want: true},
		{name: "true enables", env: "true", want: true},
		{name: "false disables", env: "false", want: false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("DEVSHARD_BINARY_LOG_VERSION", "")
			t.Setenv("DEVSHARD_VALIDATION_RETRY_INTERVAL", "")
			t.Setenv("DEVSHARD_VALIDATION_LEASE_TTL", "")
			t.Setenv("DEVSHARD_SHUTDOWN_GRACE", "")
			t.Setenv("DEVSHARD_LOGPROBS_OPTIMIZATION_ENABLED", tt.env)
			if tt.unset {
				require.NoError(t, os.Unsetenv("DEVSHARD_LOGPROBS_OPTIMIZATION_ENABLED"))
			}

			cfg, err := loadRuntimeConfig(nil, "v2", "dev-log")
			if err != nil {
				t.Fatalf("loadRuntimeConfig: %v", err)
			}
			if cfg.LogprobsOptimizationEnabled != tt.want {
				t.Fatalf("LogprobsOptimizationEnabled got %v, want %v", cfg.LogprobsOptimizationEnabled, tt.want)
			}
		})
	}
}

// Test flow:
//  1. Load the runtime config with DEVSHARD_PAYLOAD_ZSTD_ENABLED unset, then set to true and to false.
//  2. Assert unset writes zstd payload files and an explicit value wins.
func TestLoadRuntimeConfig_PayloadZstdDefaultAndOverride(t *testing.T) {
	tests := []struct {
		name  string
		env   string
		unset bool
		want  bool
	}{
		{name: "unset defaults on", unset: true, want: true},
		{name: "true enables", env: "true", want: true},
		{name: "false disables", env: "false", want: false},
	}

	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			t.Setenv("DEVSHARD_BINARY_LOG_VERSION", "")
			t.Setenv("DEVSHARD_VALIDATION_RETRY_INTERVAL", "")
			t.Setenv("DEVSHARD_VALIDATION_LEASE_TTL", "")
			t.Setenv("DEVSHARD_SHUTDOWN_GRACE", "")
			t.Setenv("DEVSHARD_PAYLOAD_ZSTD_ENABLED", testCase.env)
			if testCase.unset {
				require.NoError(t, os.Unsetenv("DEVSHARD_PAYLOAD_ZSTD_ENABLED"))
			}

			cfg, err := loadRuntimeConfig(nil, "v2", "dev-log")
			require.NoError(t, err)
			require.Equal(t, testCase.want, cfg.CompressPayloadFiles)
		})
	}
}

func TestLoadTapeSettings(t *testing.T) {
	for _, key := range []string{"DEVSHARD_TAPE_FLIP_RATES", "DEVSHARD_TAPE_END_GAP_LIMIT"} {
		t.Setenv(key, "")
	}
	settings, err := loadTapeSettings()
	if err != nil || settings != nil {
		t.Fatalf("nothing set: got %+v, %v", settings, err)
	}

	t.Setenv("DEVSHARD_TAPE_FLIP_RATES", "Qwen/Qwen3-8B=0.05, Qwen/Qwen3-4B-Thinking-2507=0.06")
	t.Setenv("DEVSHARD_TAPE_END_GAP_LIMIT", "12")
	settings, err = loadTapeSettings()
	if err != nil {
		t.Fatalf("loadTapeSettings: %v", err)
	}
	if settings.FlipRates["Qwen/Qwen3-8B"] != 0.05 || settings.FlipRates["Qwen/Qwen3-4B-Thinking-2507"] != 0.06 || settings.EndGapLimit != 12 {
		t.Fatalf("settings got %+v", settings)
	}

	for _, refused := range [][2]string{
		{"DEVSHARD_TAPE_FLIP_RATES", "Qwen/Qwen3-8B=5"},
		{"DEVSHARD_TAPE_FLIP_RATES", "Qwen/Qwen3-8B=NaN"},
		{"DEVSHARD_TAPE_FLIP_RATES", "Qwen/Qwen3-8B"},
		{"DEVSHARD_TAPE_END_GAP_LIMIT", "-1"},
		{"DEVSHARD_TAPE_END_GAP_LIMIT", "NaN"},
		{"DEVSHARD_TAPE_END_GAP_LIMIT", "Inf"},
	} {
		t.Run("refuses "+refused[0]+"="+refused[1], func(t *testing.T) {
			t.Setenv(refused[0], refused[1])
			if _, err := loadTapeSettings(); err == nil {
				t.Fatalf("%s=%q accepted", refused[0], refused[1])
			}
		})
	}
}

func TestLoadRuntimeConfig_TapeValidationMode(t *testing.T) {
	for _, tt := range []struct {
		env, want string
		wantErr   bool
	}{
		{env: "", want: "vote"},
		{env: "vote", want: "vote"},
		{env: "shadow", want: "shadow"},
		{env: "enforce", wantErr: true},
		{env: "off", want: "off"},
		{env: "on", wantErr: true},
	} {
		t.Run("mode "+tt.env, func(t *testing.T) {
			t.Setenv("DEVSHARD_BINARY_LOG_VERSION", "")
			t.Setenv("DEVSHARD_TAPE_VALIDATION", tt.env)
			cfg, err := loadRuntimeConfig(nil, "v2", "dev-log")
			if tt.wantErr {
				if err == nil {
					t.Fatalf("mode %q accepted", tt.env)
				}
				return
			}
			if err != nil {
				t.Fatalf("loadRuntimeConfig: %v", err)
			}
			if cfg.TapeValidation != tt.want {
				t.Fatalf("TapeValidation got %q, want %q", cfg.TapeValidation, tt.want)
			}
		})
	}
}
