//go:build testenvci

package citest

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	cosrv "devshard/chainoracle/server"
	"devshard/heightsync"
	"devshard/signing"
	"devshard/state"
	"devshard/storage"
	"devshard/testenv/citest/harness"
	"devshard/testenv/config"
	"devshard/transport"
	"devshard/transport/rpcpb/rpcpbconnect"
	"devshard/types"

	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
)

func configureUsageSoloProxy(t *testing.T, stack *harness.Stack, cfg *config.File, solos ...config.HostCfg) {
	t.Helper()
	stack.PrepareProxyOverlay(t)
	overlay := filepath.Join(stack.WorkDir, "docker-compose.proxy.yml")
	compose, err := os.ReadFile(overlay)
	require.NoError(t, err)
	require.Contains(t, string(compose), "ipv4_address: 172.30.0.70")
	require.NoError(t, os.WriteFile(overlay, []byte(strings.Replace(string(compose), "172.30.0.70", cfg.Network.BaseIP+".70", 1)), 0o644))

	proxy := filepath.Join(stack.WorkDir, "proxy", "haproxy-rpc.cfg")
	raw, err := os.ReadFile(proxy)
	require.NoError(t, err)
	proxyConfig := string(raw)
	for i, solo := range solos {
		require.NotContains(t, config.RouterPoolHostIDs(cfg), solo.ID)
		port := i + 8082
		origin := fmt.Sprintf("proxy:%d", port)
		found := false
		for j := range cfg.Participants {
			if cfg.Participants[j].Address == solo.Address {
				cfg.Participants[j].InferenceURL = "http://" + origin
				found = true
				break
			}
		}
		require.True(t, found, "no on-chain participant for %s", solo.ID)
		for _, edit := range [][2]string{
			{"    bind *:8080\n", fmt.Sprintf("    bind *:8080\n    bind *:%d\n", port)},
			{"    default_backend versiond_router_json\n", fmt.Sprintf("    use_backend usage_solo_%d_json if { dst_port %d }\n    default_backend versiond_router_json\n", i, port)},
			{"    default_backend versiond_router_h2\n", fmt.Sprintf("    use_backend usage_solo_%d_h2 if { req.hdr(host) -i %s }\n    default_backend versiond_router_h2\n", i, origin)},
		} {
			require.Contains(t, proxyConfig, edit[0])
			proxyConfig = strings.Replace(proxyConfig, edit[0], edit[1], 1)
		}
		proxyConfig += fmt.Sprintf(`
backend usage_solo_%d_json
    mode tcp
    server solo %s:8080 resolvers docker resolve-prefer ipv4 init-addr last,libc,none

backend usage_solo_%d_h2
    server solo %s:8080 proto h2 resolvers docker resolve-prefer ipv4 init-addr last,libc,none
`, i, solo.ID, i, solo.ID)
	}
	require.NoError(t, cfg.Save(stack.ConfigPath))
	require.NoError(t, os.WriteFile(proxy, []byte(proxyConfig), 0o644))
}

func TestUsageChallengeSilentVerifiers(t *testing.T) {
	harness.SkipUnlessEnv(t, "TESTENV_CITEST")
	require.True(t, harness.ProxyOverlayFromEnv(), "use make citest-usage-challenge")
	env := bootUsageTestWithOptions(t, usageTestSamplingRate, 1, func(stack *harness.Stack, cfg *config.File) {
		configureSilentUsageVerifiers(t, stack, cfg)
	})
	identities := config.OnChainIdentityHosts(env.config)
	origins := map[string]string{identities[0].Address: "proxy:8080", identities[1].Address: "proxy:8082", identities[2].Address: "proxy:8083"}
	var catalog cosrv.VersionConfig
	require.NoError(t, harness.GetJSON(env.client, env.eps.MockDapiHTTP+"/testenv/versions", &catalog))
	before := env.ledger(t)
	fee := harness.GetGatewayFeePerNonce(t, env.client, env.eps.GatewayHTTP, harness.TestenvAdminAPIKey, env.escrow)
	require.Positive(t, fee)

	missing := identities[2]
	var missingOrigin string
	// Make a verifier unavailable after the Start has picked its executor.
	// A routing filter before Start could consume an extra inference nonce.
	env.cutUsageStream(t, before.LatestNonce+1, func(nonce uint64) {
		if missing.Address == env.slots()[nonce%uint64(len(env.slots()))] {
			missing = identities[1]
		}
		missingOrigin = origins[missing.Address]
		failedAttachBefore := env.silentProxyCount(t, "silent_usage_attaches", missingOrigin, "gpc0")
		env.removeUsageChild(t, missing.ID)
		harness.WaitRouterCatalogAdmitted(t, env.stack, 2*heightsync.DefaultHeartbeatInterval)
		require.True(t, harness.AssertEventually(t, 2*heightsync.DefaultHeartbeatInterval, time.Second, func() bool {
			return env.silentProxyCount(t, "silent_usage_attaches", missingOrigin, "gpc0") > failedAttachBefore
		}), "the gateway did not receive Attach HTTP 404 from versiond")
	})
	events := env.waitForUsageEvents(t, before.LatestNonce+1, 2*heightsync.DefaultHeartbeatInterval+state.UsageChallengeWindow,
		"an open usage challenge", func(events usageTestEvents) bool { return events.open != nil })
	env.requireFullCutFinish(t, events)
	require.Nil(t, events.assigned)
	require.Nil(t, events.batch)
	env.requireUnsampled(t, events.finish)

	id := events.finish.GetInferenceId()
	record := env.silentUsageRecord(t, id)
	executor := env.slots()[events.finish.GetExecutorSlot()]
	require.NotEqual(t, missing.Address, executor)
	require.Len(t, record.UsageChallengeQueue, 2)
	require.Contains(t, record.UsageChallengeQueue, missing.Address)
	require.NotContains(t, record.UsageChallengeQueue, executor)
	require.Empty(t, record.UsageChallengeYields)
	require.Zero(t, record.UsageChallengeClosure)
	require.Positive(t, record.UsageChallengeOpenedAtMs)
	require.Equal(t, types.StatusFinished, record.Status)
	require.Positive(t, record.ActualCost)

	var verifierOrigin string
	windowMs := state.UsageChallengeWindow.Milliseconds()
	var assignedMark, missingMark int64
	for i, verifier := range record.UsageChallengeQueue {
		mark := record.UsageChallengeOpenedAtMs + int64(i)*windowMs
		if verifier == missing.Address {
			missingMark = mark
			continue
		}
		verifierOrigin, assignedMark = origins[verifier], mark
	}
	require.NotEmpty(t, verifierOrigin)
	groupMark := record.UsageChallengeOpenedAtMs + int64(len(record.UsageChallengeQueue))*windowMs

	from := uint64(1)
	appliedFloor := heightsync.NewFloorIndex()
	var floor int64
	metricsURL := harness.GatewayMetricsURL(env.eps)
	var calls int
	var assignedSeen, failedAttachSeen bool
	failedAttachAtOpening := env.silentProxyCount(t, "silent_usage_attaches", missingOrigin, "gpc0")
	// Two assigned windows, then three counted group rounds with 15s and 30s retry
	// marks. Each round can consume a full RPC window if a verifier is unreachable.
	budget := time.Duration(len(record.UsageChallengeQueue)+3)*state.UsageChallengeWindow + 45*time.Second + 2*heightsync.DefaultHeartbeatInterval
	require.True(t, harness.AssertEventually(t, budget, 2*usageTestPollInterval, func() bool {
		calls = env.silentProxyCount(t, "silent_usage_checks", verifierOrigin, "http_req_cnt")
		failedAttaches := env.silentProxyCount(t, "silent_usage_attaches", missingOrigin, "gpc0")
		if !env.readSilentUsageFloor(t, id, events.openAt, &from, appliedFloor) {
			return false
		}
		opening, known := appliedFloor.PointAsOf(events.openAt)
		require.True(t, known)
		require.Equal(t, record.UsageChallengeOpenedAtMs, opening.TimeMs)
		tip, known := appliedFloor.PointAsOf(from)
		require.True(t, known)
		floor = tip.TimeMs
		switch {
		case floor < assignedMark:
			require.Zero(t, calls, "the second verifier cannot use the first verifier's window")
		case floor < groupMark:
			require.LessOrEqual(t, calls, 3, "the group cannot run before both individual windows expire")
		}
		if floor >= assignedMark && floor < assignedMark+windowMs && calls > 0 {
			assignedSeen = true
		}
		if floor < missingMark {
			failedAttachAtOpening = failedAttaches
		}
		if floor >= missingMark && floor < missingMark+windowMs && failedAttaches > failedAttachAtOpening {
			failedAttachSeen = true
		}
		metrics := harness.ParseMetricsText(harness.FetchMetricsText(t, env.client, metricsURL))
		finished, ok := harness.FindMetric(metrics, "devshard_gateway_usage_challenge_poll_events_total",
			map[string]string{"reason": "stream_unbound", "stage": "finished", "outcome": "no_signed_votes"})
		return ok && finished.Value > 0 && floor >= groupMark
	}), "silent poll did not end after its group rounds (floor=%d, group mark=%d, RPCs=%d)", floor, groupMark, calls)
	require.True(t, assignedSeen, "the real verifier RPC must arrive during its individual floor window")
	require.True(t, failedAttachSeen, "the missing version must still fail Attach during its individual floor window")
	require.Equal(t, 6, calls, "three assigned VerifyUsageChallenge and three group VerifyUsageChallenge RPCs must reach the proxy")

	recordAfter := env.silentUsageRecord(t, id)
	require.Equal(t, record, recordAfter, "silence leaves the applied Finished record and its charge intact")
	after := env.ledger(t)
	slotKey := strconv.FormatUint(uint64(record.ExecutorSlot), 10)
	require.Equal(t, before.HostStats[slotKey].Invalid, after.HostStats[slotKey].Invalid)
	require.Equal(t, before.HostStats[slotKey].Finished+1, after.HostStats[slotKey].Finished)
	require.Equal(t, before.HostStats[slotKey].Cost+record.ActualCost, after.HostStats[slotKey].Cost)
	require.Equal(t, before.Balance, after.Balance+record.ActualCost+fee*(after.LatestNonce-before.LatestNonce))

	// Restore the third signer after the terminal group result. Finalize
	// requires all three signatures and the configured sweep cannot rerun the poll.
	harness.PatchTestenvVersions(t, env.client, env.eps.MockDapiHTTP, catalog.Versions)
	require.True(t, harness.AssertEventually(t, 2*heightsync.DefaultHeartbeatInterval, time.Second, func() bool {
		return harness.TryVersiondReady(env.stack, missing.ID, usageTestProtocol) == nil
	}), "%s did not restore its v7 child for settlement", missing.ID)
	env.settleUsageNormally(t)
	settled := env.requireSignedSettlement(t, harness.GatewayDebugInference{
		ExecutorSlot: record.ExecutorSlot, ActualCost: record.ActualCost,
	}, 1, 0)
	require.EqualValues(t, 1, settled.Finished)
}

func configureSilentUsageVerifiers(t *testing.T, stack *harness.Stack, cfg *config.File) {
	t.Helper()
	identities := config.OnChainIdentityHosts(cfg)
	require.Len(t, identities, 3)
	configureUsageSoloProxy(t, stack, cfg, identities[1:]...)
	// A child removed from the catalog keeps its open Watch until the drain
	// timeout. The gateway attaches again only after that stream ends.
	for _, solo := range identities[1:] {
		harness.PatchComposeServiceInsertEnv(t, stack.ComposePath, solo.ID, "VERSIOND_HOST_SHUTDOWN_BUDGET",
			`VERSIOND_DRAIN_TIMEOUT: "2s"`, `VERSIOND_DRAIN_KILL_GRACE: "2s"`, `DEVSHARD_SHUTDOWN_GRACE: "2s"`)
	}
	// The catalog change removes the missing solo's child; the static router
	// backend keeps serving the pooled participant while that happens.
	harness.PatchComposeServiceEnv(t, stack.ComposePath, "versiond-router", "VERSIOND_VERSIONS", usageTestProtocol)

	proxy := filepath.Join(stack.WorkDir, "proxy", "haproxy-rpc.cfg")
	raw, err := os.ReadFile(proxy)
	require.NoError(t, err)
	proxyConfig := string(raw)
	for _, edit := range [][2]string{
		{"global\n", "global\n    stats socket ipv4@127.0.0.1:9997 level operator\n"},
		{"    use_backend usage_solo_0_h2", fmt.Sprintf(`    acl usage_gateway src %s
    acl silent_usage_check path_end /sessions/%s/rpc%s
    acl usage_attach path_end /sessions/%s/rpc%s
    http-request track-sc2 req.hdr(host) table silent_usage_attaches if usage_gateway usage_attach
    http-request track-sc2 req.hdr(host) table silent_usage_checks if usage_gateway silent_usage_check
    http-request return status 503 if usage_gateway silent_usage_check
    http-response sc-inc-gpc0(2) if { status 404 }
    use_backend usage_solo_0_h2`, cfg.Gateway.IP, usageTestEscrow, rpcpbconnect.SessionServiceVerifyUsageChallengeProcedure,
			usageTestEscrow, rpcpbconnect.PeerAuthServiceAttachProcedure)},
	} {
		require.Contains(t, proxyConfig, edit[0])
		proxyConfig = strings.Replace(proxyConfig, edit[0], edit[1], 1)
	}
	proxyConfig += `
backend silent_usage_checks
    stick-table type string len 32 size 4 expire 30m store http_req_cnt

backend silent_usage_attaches
    stick-table type string len 32 size 4 expire 30m store gpc0
`
	require.NoError(t, os.WriteFile(proxy, []byte(proxyConfig), 0o644))
}

func (e usageTestEnv) silentUsageRecord(t *testing.T, inference uint64) types.InferenceRecord {
	t.Helper()
	var body struct {
		Inferences []struct {
			Nonce  uint64                `json:"nonce"`
			Record types.InferenceRecord `json:"record"`
		} `json:"inferences"`
	}
	url := harness.GatewayEscrowURL(e.eps.GatewayHTTP, e.escrow, "/v1/debug/inferences")
	require.NoError(t, harness.GetGatewayAdminJSON(e.client, url, &body))
	for _, entry := range body.Inferences {
		if entry.Nonce == inference {
			return entry.Record
		}
	}
	t.Fatalf("no inference %d in escrow %s", inference, e.escrow)
	return types.InferenceRecord{}
}

func (e usageTestEnv) silentProxyCount(t *testing.T, table, origin, counter string) int {
	t.Helper()
	output, err := e.stack.ComposeExecOutputTimeout(5*time.Second, "proxy", "sh", "-c",
		fmt.Sprintf("printf 'show table %s\\n' | nc -w 2 127.0.0.1 9997", table))
	require.NoError(t, err)
	require.Contains(t, output, "# table: "+table)
	for _, row := range strings.Split(output, "\n") {
		if !strings.Contains(row, "key="+origin+" ") {
			continue
		}
		for _, field := range strings.Fields(row) {
			if raw, ok := strings.CutPrefix(field, counter+"="); ok {
				count, err := strconv.Atoi(raw)
				require.NoError(t, err)
				return count
			}
		}
		t.Fatalf("proxy table entry has no request count: %s", row)
	}
	return 0
}

func (e usageTestEnv) readSilentUsageFloor(t *testing.T, inference, openedAt uint64, from *uint64, floor *heightsync.FloorIndex) bool {
	t.Helper()
	latest := e.ledger(t).LatestNonce
	if latest < *from {
		return true
	}
	rows, err := e.diffs(*from, min(latest, *from+storage.DiffPageMaxNonces-1))
	require.NoError(t, err)
	verifier := signing.NewSecp256k1Verifier()
	slots := e.slots()
	for _, row := range rows {
		diff, err := transport.DiffFromJSON(row.Diff)
		require.NoError(t, err)
		require.Equal(t, *from, diff.Nonce)
		require.Len(t, row.StateHash, 32)
		require.Equal(t, row.StateHash, diff.PostStateRoot)
		payload, err := proto.Marshal(state.BuildDiffContent(e.escrow, diff.Nonce, diff.Txs, diff.PostStateRoot))
		require.NoError(t, err)
		address, err := verifier.RecoverAddress(payload, diff.UserSig)
		require.NoError(t, err)
		require.Equal(t, e.config.User.Address, address)
		var claims []heightsync.FloorClaim
		for _, tx := range diff.Txs {
			if diff.Nonce > openedAt {
				require.Nil(t, tx.GetStartInference(), "the floor must advance without client traffic")
				require.NotEqual(t, inference, tx.GetUsageChallengeVote().GetInferenceId(), "an assigned verifier signed a vote")
				require.NotEqual(t, inference, tx.GetUsageChallengeVotes().GetInferenceId(), "a silent group produced a signed batch")
			}
			height, hash, stamped := heightsync.RefStamp(tx)
			if !stamped {
				continue
			}
			claim := heightsync.FloorClaim{Height: height, Hash: hash}
			switch {
			case tx.GetHeightAck() != nil:
				ack := tx.GetHeightAck()
				address, err := heightsync.RecoverAckSigner(verifier, ack)
				require.NoError(t, err)
				require.Equal(t, slots[ack.GetSlotId()], address)
				claim.Signer, claim.TimeMs = ack.GetSlotId(), ack.GetObservedTimeMs()
			case tx.GetConfirmStart() != nil:
				confirm := tx.GetConfirmStart()
				claim.Signer = uint32(confirm.GetInferenceId() % uint64(len(slots)))
				claim.TimeMs = confirm.GetObservedTimeMs()
			case tx.GetFinishInference() != nil:
				finish := tx.GetFinishInference()
				claim.Signer, claim.TimeMs = finish.GetExecutorSlot(), finish.GetObservedTimeMs()
			default:
				continue
			}
			claims = append(claims, claim)
		}
		floor.Observe(diff.Nonce, claims)
		*from = diff.Nonce + 1
	}
	return *from > latest
}
