package harness

import (
	"net/http"
	"testing"

	"devshard/testenv/config"
	"devshard/testenv/mockopenai"

	"github.com/stretchr/testify/require"
)

func MLNodeIDs(cfg *config.File) []string {
	if cfg == nil {
		return []string{config.MLNodeID(0)}
	}
	return cfg.MLNodeIDs()
}

func MockOpenAIHTTPForNode(t *testing.T, stack *Stack, cfg *config.File, nodeID string) string {
	t.Helper()
	require.NotNil(t, stack)
	require.NotNil(t, cfg)
	require.NotEmpty(t, nodeID)
	return "http://" + stack.composePublishedAddr(t, nodeID, cfg.MockOpenAI.HTTPPort)
}

func PatchMockOpenAIFaultForNode(t *testing.T, client *http.Client, stack *Stack, cfg *config.File, nodeID string, patch mockopenai.FaultPatch) {
	t.Helper()
	PatchMockOpenAIFault(t, client, MockOpenAIHTTPForNode(t, stack, cfg, nodeID), patch)
}

func ResetAllMockOpenAIFaults(t *testing.T, client *http.Client, stack *Stack, cfg *config.File) {
	t.Helper()
	for _, id := range MLNodeIDs(cfg) {
		ResetMockOpenAIFault(t, client, MockOpenAIHTTPForNode(t, stack, cfg, id))
	}
}

func StopMLNode(t *testing.T, stack *Stack, nodeID string) {
	t.Helper()
	stack.StopService(t, nodeID)
}

func StartMLNode(t *testing.T, stack *Stack, nodeID string) {
	t.Helper()
	stack.StartService(t, nodeID)
}
