package env

import (
	"strings"
	"testing"

	"devshard/cmd/gateway/internal/logcapture"
)

// Test flow:
//  1. Log-capture `Load` with both removed per-10000-weight request variables set, then with only the first set, then with neither set and a token budget set.
//  2. Assert the first logs one warning for each variable naming its token replacements, the second logs exactly one, and the third logs none.
//  3. Assert `Load` returns no error in every case, so the warnings never block start-up.
func TestLoadWarnsOnceForEachRemovedWeightBudgetVariable(t *testing.T) {
	t.Setenv("GATEWAY_MAX_CONCURRENT_REQUESTS_PER_10000_WEIGHT", "8")
	t.Setenv("GATEWAY_POC_MAX_CONCURRENT_REQUESTS_PER_10000_WEIGHT", "16")
	logged := logcapture.Install(t)
	if _, err := Load(); err != nil {
		t.Fatalf("Load() = %v, want a removed variable never to block start-up", err)
	}
	warnings := logged.All()
	if len(warnings) != 2 || !strings.Contains(warnings[0].Msg, "GATEWAY_INPUT_TOKENS_PER_10000_WEIGHT and GATEWAY_OUTPUT_TOKENS_PER_10000_WEIGHT") || !strings.Contains(warnings[1].Msg, "GATEWAY_POC_INPUT_TOKENS_PER_10000_WEIGHT and GATEWAY_POC_OUTPUT_TOKENS_PER_10000_WEIGHT") {
		t.Fatalf("warnings = %+v, want one per variable, each naming its token replacements", warnings)
	}

	t.Setenv("GATEWAY_POC_MAX_CONCURRENT_REQUESTS_PER_10000_WEIGHT", "")
	logged = logcapture.Install(t)
	if _, err := Load(); err != nil {
		t.Fatalf("Load() = %v, want nil", err)
	}
	if warnings := logged.All(); len(warnings) != 1 || !strings.Contains(warnings[0].Msg, "GATEWAY_MAX_CONCURRENT_REQUESTS_PER_10000_WEIGHT") {
		t.Fatalf("warnings = %+v, want exactly the one for the variable that is set", warnings)
	}

	t.Setenv("GATEWAY_MAX_CONCURRENT_REQUESTS_PER_10000_WEIGHT", "")
	t.Setenv("GATEWAY_INPUT_TOKENS_PER_10000_WEIGHT", "500000")
	logged = logcapture.Install(t)
	if _, err := Load(); err != nil {
		t.Fatalf("Load() = %v, want nil", err)
	}
	if warnings := logged.All(); len(warnings) != 0 {
		t.Fatalf("warnings = %+v, want none while only token budgets are set", warnings)
	}
}
