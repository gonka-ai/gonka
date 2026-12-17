package main

import (
	"os"
	"testing"

	"github.com/stretchr/testify/require"
)

// Test flow:
// 1. Exercise the client-error environment setting when unset, false and true.
// 2. Require the mock configuration to enable tagged client refusals only for true.
func TestClientErrorsEnvironmentSettingDefaultsOff(t *testing.T) {
	const setting = "DEVSHARD_MOCK_OPENAI_CLIENT_ERRORS_ENABLED"
	for _, test := range []struct {
		name, value string
		enabled     bool
	}{
		{"unset", "", false},
		{"disabled", "false", false},
		{"enabled", "true", true},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Setenv(setting, test.value)
			if test.name == "unset" {
				require.NoError(t, os.Unsetenv(setting))
			}
			require.Equal(t, test.enabled, faultsFromEnv().ClientErrors)
		})
	}
}
