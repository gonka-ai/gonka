//go:build testenvci

package citest

import (
	"strconv"
	"testing"
	"time"

	"devshard/testenv/citest/harness"
	"devshard/testenv/config"

	"github.com/stretchr/testify/require"
)

func TestEscrowLongPollWarmWithoutInferenceNode(t *testing.T) {
	harness.SkipUnlessEnv(t, "TESTENV_CITEST")
	harness.RequireDocker(t)

	stack, cfg, eps := harness.BootStack(t, "citest-escrow-longpoll-*")
	client := harness.GatewayChatClient()
	t.Cleanup(func() {
		if t.Failed() {
			harness.DumpComposeLogs(t, stack, "gateway", "versiond-0", "versiond-1", "mock-dapi", "mock-chain")
		}
	})
	harness.WaitStackHealthy(t, stack, eps)
	harness.WaitGatewayChatReady(t, client, eps.GatewayHTTP, 3*time.Minute, stack)
	harness.WaitGETOK(t, client, eps.RouterHTTP+"/"+cfg.Versiond.VersionName+"/healthz", 5*time.Minute, "devshardd health via router", stack)

	mockDapi := harness.MockDAPIFromEndpoints(eps)
	escrowID := harness.GetGatewayEscrowID(t, client, eps.GatewayHTTP)
	escrowNum, err := strconv.ParseUint(escrowID, 10, 64)
	require.NoError(t, err)

	harness.Step(t, "baseline: devshard_escrow_cache has no row for escrow %s", escrowID)
	baseCount, err := stack.PostgresEscrowCacheCount(cfg, escrowID)
	require.NoError(t, err)
	require.Zero(t, baseCount, "escrow_cache should be empty before host-event warm (no chat yet)")

	harness.Step(t, "emit escrow-created host event for escrow %s", escrowID)
	harness.TriggerEscrowCreatedHostEvent(t, client, mockDapi.HTTP, harness.EscrowCreatedHostEvent{
		EscrowID: escrowNum,
	})

	harness.Step(t, "poll devshard_escrow_cache until the warm row appears (before chat)")
	warmed := harness.AssertEventually(t, 60*time.Second, 2*time.Second, func() bool {
		n, qerr := stack.PostgresEscrowCacheCount(cfg, escrowID)
		return qerr == nil && n >= 1
	})
	require.True(t, warmed, "escrow long-poll did not populate escrow_cache for escrow %s", escrowID)

	harness.Step(t, "fault mock-chain DevshardEscrow query (request-time escrow fetch down)")
	harness.SetEscrowQueryFault(t, client, mockDapi.HTTP, true)
	t.Cleanup(func() { harness.SetEscrowQueryFault(t, client, mockDapi.HTTP, false) })

	model := config.PrimaryModelID(cfg)
	adminKey := harness.TestenvAdminAPIKey
	harness.Step(t, "gateway chat for escrow %s with escrow query faulted (must bind from warm cache)", escrowID)
	resp := harness.PostGatewayChatCompletion(t, client, eps.GatewayHTTP, adminKey, harness.ChatCompletionRequest{
		Model:     model,
		Messages:  []harness.ChatMessage{{Role: "user", Content: "longpoll-warm without live escrow fetch"}},
		MaxTokens: 32,
	})
	harness.RequireMockOpenAIContent(t, resp.Choices[0].Message.Content)
	require.Equal(t, "assistant", resp.Choices[0].Message.Role)
}
