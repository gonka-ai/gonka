package harness

import (
	"testing"

	"devshard/testenv/config"
)

func BootMockChainStack(t *testing.T, prefix string) (*Stack, *config.File, Endpoints) {
	t.Helper()
	stack := NewStack(t, prefix)
	WriteStackConfig(t, stack.WorkDir)
	stack.RunGencompose(t)
	cfg := stack.LoadConfig(t)
	stack.UpServices(t, false, "mock-chain")
	return stack, cfg, stack.MockChainEndpoints(t, cfg)
}
