//go:build testenvci

package citest

import (
	"context"
	"encoding/json"
	"net/http"
	"strconv"
	"testing"
	"time"

	"common/nodemanager/gen"
	runtimeconfig "common/runtimeconfig/client"
	"devshard/heightsync"
	"devshard/state"
	"devshard/testenv/citest/harness"
	"devshard/testenv/config"
	"devshard/testenv/mockchain/adminface"
	"devshard/testenv/mockopenai"
	"devshard/types"

	"github.com/stretchr/testify/require"
)

const usageEpochPayloadStatus = "DEVSHARD_TESTENV_PAYLOAD_HTTP_STATUS"

func TestUsageChallengeEpochBodyRetained(t *testing.T) {
	env := bootUsageEpochTest(t)
	before, opening, executor := env.openUsageChallengeBeforeEpoch(t, true)
	releaseAfter, charge := env.advanceUsageEpochAndReleasePayload(t, before, opening, executor, 1, `""`)

	events := env.waitForBatch(t, before.LatestNonce+1)
	require.Equal(t, opening.openAt, events.openAt)
	require.Less(t, releaseAfter, events.assignedAt, "the assigned vote must follow the epoch change")
	require.Less(t, events.assignedAt, events.batchAt)
	require.False(t, events.batch.GetClosedByMl())
	env.requireViolation(t, events.finish, events.assigned)
	var weight uint32
	seen := make(map[string]bool)
	for _, vote := range events.batch.GetVotes() {
		address := env.requireViolation(t, events.finish, vote)
		require.False(t, seen[address])
		seen[address] = true
		weight += countUsageSlots(env.slots(), address)
	}
	threshold := types.ComputeVoteThreshold(len(env.slots()), env.config.Escrows[0].VoteThresholdFactor)
	require.Greater(t, weight, threshold)
	env.requireUsageEpochPayloadResult(t, executor, `status="ok"`, `reason="ok"`)
	// The wide usage event is valid to the executor's uint64 parser. A
	// gateway without loose event decoding cannot measure this bound stream.
	stored := env.requireStoredUsageResponse(t, events.finish)
	require.NotEmpty(t, stored.Resp.Data)
	require.Equal(t, mockopenai.WideEmptyPromptTokens, stored.Resp.Data[len(stored.Resp.Data)-1].Usage.PromptTokens)
	require.Empty(t, stored.ExtractLogits())
	require.Less(t, events.finish.GetInputTokens(), mockopenai.WideEmptyPromptTokens)
	harness.WaitMetricGauge(t, env.client, harness.GatewayMetricsURL(env.eps), "devshard_gateway_served_bindings_total",
		map[string]string{"model": config.PrimaryModelID(env.config), "verdict": "bound"},
		func(value float64) bool { return value == 1 }, heightsync.DefaultHeartbeatInterval)

	// An invalidated record retains the original charge for audit; the refund
	// is visible in the escrow balance and the signed settlement cost.
	record := env.requireUsageEpochClosure(t, events.finish, usageTestInvalidated)
	require.Equal(t, charge, record.ActualCost)
	after := env.ledger(t)
	slot := strconv.FormatUint(uint64(record.ExecutorSlot), 10)
	require.Equal(t, before.HostStats[slot].Invalid+1, after.HostStats[slot].Invalid)
	require.Equal(t, before.HostStats[slot].Cost, after.HostStats[slot].Cost)
	env.requireUsageEpochBalance(t, before, after, 0)
	env.settleUsageNormally(t)
	record.ActualCost = 0
	require.EqualValues(t, 1, env.requireSignedSettlement(t, record, 1, 1).Finished)
}

func TestUsageChallengeEpochPayloadNotFound(t *testing.T) {
	env := bootUsageEpochTest(t)
	before, opening, executor := env.openUsageChallengeBeforeEpoch(t, false)
	// At E+2 the executor still retains the session and the payload. Force
	// its payload endpoint to return a real NotFound while Attach still works.
	releaseAfter, charge := env.advanceUsageEpochAndReleasePayload(t, before, opening, executor, 2, `"404"`)

	events := env.waitForUsageEvents(t, before.LatestNonce+1, 2*heightsync.DefaultHeartbeatInterval+state.UsageChallengeWindow,
		"applied record-expired answer", func(events usageTestEvents) bool {
			return events.assigned != nil || events.batch != nil
		})
	require.Equal(t, opening.openAt, events.openAt)
	require.Less(t, releaseAfter, events.assignedAt, "the expiration verdict must follow the epoch change")
	require.Nil(t, events.batch)
	vote := events.assigned
	require.NotNil(t, vote)
	require.Equal(t, types.UsageChallengeMethod_USAGE_CHALLENGE_METHOD_CPU, vote.GetMethod())
	require.Equal(t, types.UsageChallengeOutcome_USAGE_CHALLENGE_OUTCOME_INCONCLUSIVE_RECORD, vote.GetOutcome())
	require.Equal(t, types.UsageChallengeInconclusiveReason_USAGE_CHALLENGE_INCONCLUSIVE_REASON_PAYLOAD_EXPIRED, vote.GetReason())
	require.Zero(t, vote.GetFault())
	env.requireUsageVoteSigner(t, events.finish, vote)
	// PAYLOAD_EXPIRED is only signed after GetPayload returns NotFound. A
	// failed Attach cannot produce this signed verdict.
	env.requireUsageEpochPayloadResult(t, executor, `status="error"`, `reason="payload_retrieve_err"`)

	record := env.requireUsageEpochClosure(t, events.finish, "finished")
	require.Equal(t, charge, record.ActualCost)
	after := env.ledger(t)
	slot := strconv.FormatUint(uint64(record.ExecutorSlot), 10)
	require.Equal(t, before.HostStats[slot].Invalid, after.HostStats[slot].Invalid)
	require.Equal(t, before.HostStats[slot].Finished+1, after.HostStats[slot].Finished)
	require.Equal(t, before.HostStats[slot].Cost+record.ActualCost, after.HostStats[slot].Cost)
	env.requireUsageEpochBalance(t, before, after, record.ActualCost)
	env.settleUsageNormally(t)
	require.EqualValues(t, 1, env.requireSignedSettlement(t, record, 1, 0).Finished)
}

func bootUsageEpochTest(t *testing.T) usageTestEnv {
	t.Helper()
	harness.SkipUnlessEnv(t, "TESTENV_CITEST")
	require.True(t, harness.ProxyOverlayFromEnv(), "use make citest-usage-challenge")
	return bootUsageTestWithOptions(t, usageTestSamplingRate, 1, func(stack *harness.Stack, cfg *config.File) {
		harness.PatchComposeEnvKey(t, stack.ComposePath, usageEpochPayloadStatus, `"429"`)
		// Recreate the executor within the verifier's 30-second retry gap.
		// Keep the default five-second announcement to the load balancer.
		harness.PatchComposeEnvKey(t, stack.ComposePath, "VERSIOND_HOST_SHUTDOWN_BUDGET", `"8s"`)
		for _, host := range cfg.Hosts {
			harness.PatchComposeServiceInsertEnv(t, stack.ComposePath, host.ID, "VERSIOND_HOST_SHUTDOWN_BUDGET",
				`VERSIOND_DRAIN_KILL_GRACE: "2s"`, `DEVSHARD_SHUTDOWN_GRACE: "2s"`)
		}
		harness.PatchComposeServiceInsertEnv(t, stack.ComposePath, "gateway", "GATEWAY_MAX_TOKENS_CAP",
			`DEVSHARD_ESCROW_ROTATION_SETTLEMENT_ENABLED: "false"`,
			`DEVSHARD_ESCROW_ROTATION_PREVIOUS_EPOCH_SETTLEMENT_ENABLED: "false"`,
		)
	})
}

func (e usageTestEnv) openUsageChallengeBeforeEpoch(t *testing.T, wideUsage bool) (harness.GatewayLedgerSnapshot, usageTestEvents, []string) {
	t.Helper()
	admin := adminface.NewClient(e.eps.MockChainAdmin)
	for _, address := range e.slots() {
		require.NoError(t, admin.PatchPoCChallenge(t.Context(), adminface.PoCChallengeRequest{Target: address}))
	}
	enabled := true
	harness.PatchMockOpenAIFault(t, e.client, e.eps.MockOpenAIHTTP, mockopenai.FaultPatch{
		EmptyStream: &enabled, EmptyStreamUsage: &enabled, WideEmptyUsage: &wideUsage,
	})
	before := e.ledger(t)
	response := e.chat(t, "billable empty response before epoch change")
	require.NotEqual(t, http.StatusOK, response.Status)
	opening := e.waitForUsageEvents(t, before.LatestNonce+1, 2*heightsync.DefaultHeartbeatInterval+state.UsageChallengeWindow,
		"applied opening before epoch change", func(events usageTestEvents) bool { return events.open != nil })
	require.NotNil(t, opening.finish)
	require.Len(t, opening.finish.GetProposerSig(), usageTestSignatureSize)
	require.Equal(t, e.escrow, opening.finish.GetEscrowId())
	require.Positive(t, opening.finish.GetInputTokens())
	require.Zero(t, opening.finish.GetOutputTokens())
	require.Equal(t, types.UsageChallengeReason_USAGE_CHALLENGE_REASON_EMPTY_STREAM, opening.open.GetReason())
	require.Less(t, opening.finishAt, opening.openAt)
	e.requireUnsampled(t, opening.finish)

	executorAddress := e.slots()[opening.finish.GetExecutorSlot()]
	var executorKey string
	for _, host := range config.OnChainIdentityHosts(e.config) {
		if host.Address == executorAddress {
			executorKey = config.VersiondKeyName(e.config, host)
			break
		}
	}
	require.NotEmpty(t, executorKey)
	var executor []string
	for _, host := range e.config.Hosts {
		if config.VersiondKeyName(e.config, host) == executorKey {
			executor = append(executor, host.ID)
		}
	}
	e.requireUsageEpochPayloadResult(t, executor, `status="error"`, `reason="payload_retrieve_err"`)
	return before, opening, executor
}

func (e usageTestEnv) advanceUsageEpochAndReleasePayload(t *testing.T, before harness.GatewayLedgerSnapshot, opening usageTestEvents, executor []string, epochs uint64, status string) (uint64, uint64) {
	t.Helper()
	initial := harness.GetMockChainSnapshot(t, e.config, e.eps, e.client)
	require.Equal(t, e.config.Escrows[0].EpochIndex, initial.EpochIndex)
	for range epochs {
		harness.PatchTestenvEpochAdvance(t, e.client, e.eps.MockDapiHTTP)
	}
	target := initial.EpochIndex + epochs
	// Wait for the config that will seed the replacement child. An immediate
	// long-poll wake can reflect a block from the catch-up before the epoch.
	nm := gen.NewNodeManagerClient(harness.DialMockDAPI(t, e.eps.MockDapiGRPC))
	minHeight := initial.NextPocStart + int64(epochs-1)*e.config.Epoch.EpochLength
	require.True(t, harness.AssertEventually(t, state.UsageChallengeWindow, usageTestPollInterval, func() bool {
		ctx, cancel := context.WithTimeout(t.Context(), runtimeconfig.DefaultAdaptiveProbeTimeout())
		defer cancel()
		response, err := harness.GetRuntimeConfigOnce(ctx, nm, 0)
		return err == nil && response.GetConfig().GetCurrentEpochId() == target &&
			response.GetConfig().GetParamsBlockHeight() >= minHeight
	}), "runtime config never reached epoch %d at height %d", target, minHeight)
	beforeRelease := e.ledger(t)
	record := e.inferences(t)[strconv.FormatUint(opening.finish.GetInferenceId(), 10)]
	require.Equal(t, "finished", record.Status)
	require.True(t, record.UsageChallenged)
	require.Zero(t, record.UsageClosure, "the dispute must still be open in the new epoch")
	require.Positive(t, record.ActualCost)
	e.requireUsageEpochBalance(t, before, beforeRelease, record.ActualCost)
	for _, service := range executor {
		harness.PatchComposeServiceEnv(t, e.stack.ComposePath, service, usageEpochPayloadStatus, status)
	}
	e.stack.RecreateServices(t, executor...)
	e.requireUsageEpochOnHosts(t, executor, target)
	return beforeRelease.LatestNonce, record.ActualCost
}

func (e usageTestEnv) requireUsageEpochOnHosts(t *testing.T, services []string, epoch uint64) {
	t.Helper()
	for _, service := range services {
		// versiond's default initial child readiness window is one minute.
		require.True(t, harness.AssertEventually(t, time.Minute, usageTestPollInterval, func() bool {
			var stats struct {
				Epoch uint64 `json:"current_epoch_id"`
			}
			url := "http://127.0.0.1:8080/" + usageTestProtocol + "/stats/shards"
			out, err := e.stack.ComposeExecOutputTimeout(3*time.Second, service, "wget", "-qO-", url)
			return err == nil && json.Unmarshal([]byte(out), &stats) == nil && stats.Epoch == epoch
		}), "%s never reached epoch %d", service, epoch)
	}
}

func (e usageTestEnv) requireUsageEpochPayloadResult(t *testing.T, services []string, labels ...string) {
	t.Helper()
	require.NotEmpty(t, services)
	require.True(t, harness.AssertEventually(t, state.UsageChallengeWindow, usageTestPollInterval, func() bool {
		for _, service := range services {
			url := "http://127.0.0.1:8080/" + usageTestProtocol + "/metrics"
			body, err := e.stack.ComposeExecOutputTimeout(3*time.Second, service, "wget", "-qO-", url)
			if err == nil && metricLine(body, "devshard_payload_request_total", labels...) {
				return true
			}
		}
		return false
	}), "no executor payload request with %v on %v", labels, services)
}

func (e usageTestEnv) requireUsageEpochClosure(t *testing.T, finish *types.MsgFinishInference, status string) harness.GatewayDebugInference {
	t.Helper()
	record := e.inferences(t)[strconv.FormatUint(finish.GetInferenceId(), 10)]
	require.Equal(t, status, record.Status)
	require.Equal(t, finish.GetExecutorSlot(), record.ExecutorSlot)
	require.True(t, record.UsageChallenged)
	require.Equal(t, types.UsageChallengeClosure_USAGE_CHALLENGE_CLOSURE_CPU, record.UsageClosure)
	require.Positive(t, record.ActualCost)
	require.Zero(t, record.VotesValid)
	require.Zero(t, record.VotesInvalid)
	return record
}

func (e usageTestEnv) requireUsageEpochBalance(t *testing.T, before, after harness.GatewayLedgerSnapshot, paid uint64) {
	t.Helper()
	fee := harness.GetGatewayFeePerNonce(t, e.client, e.eps.GatewayHTTP, harness.TestenvAdminAPIKey, e.escrow)
	require.Positive(t, fee)
	require.Greater(t, after.LatestNonce, before.LatestNonce)
	require.Equal(t, before.Balance, after.Balance+fee*(after.LatestNonce-before.LatestNonce)+paid)
}
