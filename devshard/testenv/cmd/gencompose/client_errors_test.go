package main

import (
	"testing"

	"devshard/testenv/mockopenai"

	"github.com/stretchr/testify/require"
)

// Test flow:
// 1. Generate Compose from the default disabled mock client-error setting.
// 2. Enable the fleet setting and render again with three configured ML nodes.
// 3. Require every ML service to receive the exact boolean env variable only in the enabled version.
func TestComposeClientErrorsOptInReachesEveryMLNode(t *testing.T) {
	cfg := perHostEnvConfig(t)
	disabled := renderServices(t, cfg)
	for _, node := range cfg.MockOpenAI.Nodes {
		require.NotContains(t, disabled[node.Name], mockopenai.ClientErrorsEnabledEnv)
	}
	cfg.MockOpenAI.ClientErrors = true
	enabled := renderServices(t, cfg)
	for _, node := range cfg.MockOpenAI.Nodes {
		require.Equal(t, "true", enabled[node.Name][mockopenai.ClientErrorsEnabledEnv])
	}
	require.NotContains(t, enabled["gateway"], mockopenai.ClientErrorsEnabledEnv)
}
