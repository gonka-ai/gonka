//go:build testenvci

package citest

import (
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"devshard/heightsync"
	"devshard/observability"
	"devshard/signing"
	"devshard/state"
	"devshard/testenv/citest/harness"
	"devshard/testenv/config"
	"devshard/testenv/mockopenai"
	"devshard/transport/rpcpb/rpcpbconnect"
	"devshard/types"

	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
)

const (
	usageMLRate        = 10_000
	usageMLSlots       = 3
	usageMLStartLimit  = 18
	usageMLOpenBudget  = 2*heightsync.DefaultHeartbeatInterval + state.UsageChallengeWindow
	usageMLCheckBudget = 2*state.UsageChallengeWindow + 2*heightsync.DefaultHeartbeatInterval
)

func TestUsageChallengeMLCloses(t *testing.T) {
	harness.SkipUnlessEnv(t, "TESTENV_CITEST")
	require.True(t, harness.ProxyOverlayFromEnv(), "use make citest-usage-challenge")
	env := bootUsageTestProfile(t, usageMLRate, 2, func(_ *harness.Stack, cfg *config.File) {
		seedUsageMLVerifiers(t, cfg)
	}, func(stack *harness.Stack, cfg *config.File) {
		configureUsageStreamProxy(t, stack, cfg)
		configureHeldUsageVerifier(t, stack, cfg)
		cfg.Escrows[1].ValidationRate = usageTestSamplingRate
		require.NoError(t, cfg.Save(stack.ConfigPath))
		for i, executor := range cfg.Escrows[0].Slots {
			verifier := cfg.Escrows[0].Slots[(i+1)%usageMLSlots]
			for _, host := range usageIdentityServices(cfg, executor) {
				harness.PatchComposeServiceEnv(t, stack.ComposePath, host.ID, "DEVSHARD_TESTENV_PAYLOAD_HTTP_STATUS", `"429"`)
				harness.PatchComposeServiceEnv(t, stack.ComposePath, host.ID, "DEVSHARD_TESTENV_PAYLOAD_FAULT_VALIDATOR", strconv.Quote(verifier))
			}
		}
	})
	require.EqualValues(t, usageMLRate, env.config.Escrows[0].ValidationRate)
	before := env.ledger(t)
	statsURL := env.eps.MockOpenAIHTTP + "/testenv/stats"
	var beforeML, afterML mockopenai.Stats
	require.NoError(t, harness.GetJSON(env.client, statsURL, &beforeML))
	var id uint64
	var cpuSlot, mlSlot int
	env.cutUsageStream(t, before.LatestNonce+1, func(nonce uint64) {
		id = nonce
		require.LessOrEqual(t, id, uint64(usageMLStartLimit), "the Start must land in the seeded sampling range")
		executorSlot := int(id % usageMLSlots)
		cpuSlot = (executorSlot + 1) % usageMLSlots
		mlSlot = (executorSlot + 2) % usageMLSlots
		env.requireUsageMLSelection(t, id, cpuSlot, false)
		env.requireUsageMLSelection(t, id, mlSlot, true)
		// The sampled host has no validation credit yet, so its ML vote waits.
		// Keep it silent on CPU as well, in case its turn comes first.
		env.holdUsageVerifier(t, env.slots()[mlSlot])
	})
	nonce := strconv.FormatUint(id, 10)
	var open harness.GatewayDebugInference
	require.True(t, harness.AssertEventually(t, usageMLOpenBudget, usageTestPollInterval, func() bool {
		open = env.inferences(t)[nonce]
		return open.UsageChallenged
	}), "no usage dispute opened before the sampled host could validate")
	require.Equal(t, "finished", open.Status)
	require.Zero(t, open.UsageClosure)
	require.Positive(t, open.ActualCost)
	require.ElementsMatch(t, []string{env.slots()[cpuSlot], env.slots()[mlSlot]}, open.UsageQueue)

	// This escrow has just one inference, and the fault matches only the
	// unsampled verifier. A fault at the executor therefore proves a CPU fetch.
	require.True(t, harness.AssertEventually(t, usageMLCheckBudget, usageTestPollInterval, func() bool {
		for _, executor := range usageIdentityServices(env.config, env.slots()[open.ExecutorSlot]) {
			metrics, err := env.stack.ComposeExecOutputTimeout(5*time.Second, executor.ID,
				"wget", "-qO-", "http://127.0.0.1:8080/"+usageTestProtocol+"/metrics")
			if err == nil && metricLine(metrics, "devshard_payload_request_total", `status="error"`,
				fmt.Sprintf(`reason=%q`, observability.ReasonPayloadRetrieveErr)) {
				return true
			}
		}
		return false
	}), "the assigned CPU verifier never reached the executor's targeted payload fault")
	// The 429 starts the production 30s retry delay. During that delay give the
	// other host its credit, then freeze the verifier until the ML vote applies.
	creditChats := env.earnUsageMLCredit(t, env.slots()[mlSlot])
	resumeCPU := env.pauseUsageIdentity(t, env.slots()[cpuSlot])
	require.Nil(t, env.storedUsageVote(t, id, env.slots()[cpuSlot]), "CPU signed before ML was released")
	// One quiet heartbeat starts the validation, the next ones collect and apply
	// the vote. The CPU turn bounds the whole wait.
	require.True(t, harness.AssertEventually(t, state.UsageChallengeWindow, usageTestPollInterval, func() bool {
		return env.inferences(t)[nonce].UsageClosure != 0
	}), "no applied ML vote closed the open dispute")
	require.Equal(t, types.UsageChallengeClosure_USAGE_CHALLENGE_CLOSURE_ML, env.inferences(t)[nonce].UsageClosure)
	harness.WaitMetricGauge(t, env.client, harness.GatewayMetricsURL(env.eps), "devshard_gateway_usage_challenge_poll_events_total",
		map[string]string{"reason": "stream_unbound", "stage": "finished", "outcome": "ml_closed"},
		func(value float64) bool { return value == 1 }, heightsync.DefaultHeartbeatInterval)
	require.Nil(t, env.storedUsageVote(t, id, env.slots()[cpuSlot]), "CPU signed before ML closure")
	resumeCPU()

	var late *types.UsageChallengeVote
	require.True(t, harness.AssertEventually(t, state.UsageChallengeWindow, usageTestPollInterval, func() bool {
		late = env.storedUsageVote(t, id, env.slots()[cpuSlot])
		return late != nil
	}), "the detached CPU check did not produce its late signed reply")
	afterLate := env.ledger(t).LatestNonce
	events := env.waitForUsageEvents(t, before.LatestNonce+1, 2*heightsync.DefaultHeartbeatInterval,
		"applied ML validation and the signed prefix after the late CPU answer", func(events usageTestEvents) bool {
			return events.validation != nil && events.lastAt >= afterLate
		})
	env.requireFullCutFinish(t, events)
	require.Equal(t, id, events.finish.GetInferenceId())
	require.Less(t, events.openAt, events.validateAt)
	require.True(t, events.validation.GetValid())
	require.EqualValues(t, mlSlot, events.validation.GetValidatorSlot())
	require.Equal(t, env.escrow, events.validation.GetEscrowId())
	validation := proto.CloneOf(events.validation)
	sig := validation.ProposerSig
	validation.ProposerSig = nil
	env.requireUsageProposer(t, validation.GetValidatorSlot(), validation, sig)
	require.NoError(t, harness.GetJSON(env.client, statsURL, &afterML))
	require.Equal(t, beforeML.SuccessfulResponses+creditChats+2, afterML.SuccessfulResponses, "one full execution and one ML replay must complete")
	require.Equal(t, types.UsageChallengeOutcome_USAGE_CHALLENGE_OUTCOME_VIOLATION, late.GetOutcome())
	require.Equal(t, types.UsageChallengeFault_USAGE_CHALLENGE_FAULT_PAYLOAD_UNAVAILABLE, late.GetFault())
	require.Equal(t, env.slots()[cpuSlot], env.requireUsageVoteSigner(t, events.finish, late))
	require.Nil(t, events.assigned)
	require.Nil(t, events.batch)

	paid := env.requirePaidUsageClosure(t, before, events.finish, types.UsageChallengeClosure_USAGE_CHALLENGE_CLOSURE_ML)
	require.Equal(t, open.ActualCost, paid.ActualCost)
	require.EqualValues(t, 1, paid.VotesValid)
	require.Zero(t, paid.VotesInvalid)
	env.settleUsageNormally(t)
	require.EqualValues(t, 1, env.requireSignedSettlement(t, paid, 1, 0).Finished)
}

// Even at 100%, sampling is split by eligible slot weight. These test keys
// supply one sampled and one unsampled peer throughout the startup prefix.
func seedUsageMLVerifiers(t *testing.T, cfg *config.File) {
	t.Helper()
	hosts := config.OnChainIdentityHosts(cfg)
	require.Len(t, hosts, usageMLSlots)
	keys := [usageMLSlots]int{4572, 104167, 210521}
	for i := range cfg.Hosts {
		for slot, host := range hosts {
			if cfg.Hosts[i].ID == host.ID {
				cfg.Hosts[i].PrivateKeyHex = fmt.Sprintf("%064x", keys[slot])
				break
			}
		}
	}
}

// earnUsageMLCredit has one participant serve a request and returns how many
// requests that took. A host spends a credit on each ML validation and has none
// before it serves. The second escrow is practically unsampled, so the credit
// is left for the target.
func (e usageTestEnv) earnUsageMLCredit(t *testing.T, address string) uint64 {
	t.Helper()
	escrow := e.config.Escrows[1]
	e.escrow = fmt.Sprint(escrow.ID)
	for i := range uint64(usageMLStartLimit) {
		// The gateway answers a repeated prompt from its cache.
		response := e.chat(t, fmt.Sprintf("earn a validation credit %d", i))
		require.Equal(t, http.StatusOK, response.Status, string(response.Body))
		for _, record := range e.inferences(t) {
			if escrow.Slots[record.ExecutorSlot] == address {
				return i + 1
			}
		}
	}
	t.Fatalf("%s served none of %d requests", address, usageMLStartLimit)
	return 0
}

const heldUsageVerifierACL = 7001

// configureHeldUsageVerifier lets the test refuse CPU checks of one participant
// while its other traffic, including heartbeats, keeps flowing.
func configureHeldUsageVerifier(t *testing.T, stack *harness.Stack, cfg *config.File) {
	t.Helper()
	proxy := filepath.Join(stack.WorkDir, "proxy", "haproxy-rpc.cfg")
	raw, err := os.ReadFile(proxy)
	require.NoError(t, err)
	proxyConfig := string(raw)
	for _, edit := range [][2]string{
		{"global\n", "global\n    stats socket ipv4@127.0.0.1:9997 level admin\n"},
		{"    use_backend usage_solo_0_h2", fmt.Sprintf(`    acl usage_gateway src %s
    acl usage_check path_end /sessions/%s/rpc%s
    acl held_usage_verifier req.hdr(host) -i -u %d none
    http-request return status 503 if usage_gateway usage_check held_usage_verifier
    use_backend usage_solo_0_h2`, cfg.Gateway.IP, usageTestEscrow, rpcpbconnect.SessionServiceVerifyUsageChallengeProcedure, heldUsageVerifierACL)},
	} {
		require.Contains(t, proxyConfig, edit[0])
		proxyConfig = strings.Replace(proxyConfig, edit[0], edit[1], 1)
	}
	require.NoError(t, os.WriteFile(proxy, []byte(proxyConfig), 0o644))
}

func (e usageTestEnv) holdUsageVerifier(t *testing.T, address string) {
	t.Helper()
	var origin string
	for _, participant := range e.config.Participants {
		if participant.Address == address {
			origin = strings.TrimPrefix(participant.InferenceURL, "http://")
		}
	}
	require.True(t, strings.HasPrefix(origin, "proxy:"), "%s is not served through the proxy: %q", address, origin)
	output, err := e.stack.ComposeExecOutputTimeout(5*time.Second, "proxy", "sh", "-c",
		fmt.Sprintf("printf 'add acl #%d %s; show acl #%d\\n' | nc -w 2 127.0.0.1 9997", heldUsageVerifierACL, origin, heldUsageVerifierACL))
	require.NoError(t, err)
	require.Contains(t, output, " "+origin)
}

func usageMLSeed(t *testing.T, key string) int64 {
	t.Helper()
	signer, err := signing.SignerFromHex(key)
	require.NoError(t, err)
	sig, err := signer.Sign([]byte(usageTestEscrow))
	require.NoError(t, err)
	seed, err := state.DeriveSeed(sig)
	require.NoError(t, err)
	return seed
}

func (e usageTestEnv) requireUsageMLSelection(t *testing.T, id uint64, slot int, sampled bool) {
	t.Helper()
	hosts := usageIdentityServices(e.config, e.slots()[slot])
	require.NotEmpty(t, hosts)
	seed := usageMLSeed(t, hosts[0].PrivateKeyHex)
	require.Equal(t, sampled, state.ShouldValidate(seed, id, 1, 1, usageMLSlots, usageMLRate))
}

func usageIdentityServices(cfg *config.File, address string) []config.HostCfg {
	var services []config.HostCfg
	for _, identity := range config.OnChainIdentityHosts(cfg) {
		if identity.Address != address {
			continue
		}
		name := config.VersiondKeyName(cfg, identity)
		for _, host := range cfg.Hosts {
			if config.VersiondKeyName(cfg, host) == name {
				services = append(services, host)
			}
		}
		break
	}
	return services
}

func (e usageTestEnv) pauseUsageIdentity(t *testing.T, address string) func() {
	t.Helper()
	hosts := usageIdentityServices(e.config, address)
	require.NotEmpty(t, hosts)
	var resumes []func()
	for _, host := range hosts {
		e.stack.PauseService(t, host.ID)
		resume := sync.OnceFunc(func() { e.stack.UnpauseService(t, host.ID) })
		t.Cleanup(resume)
		resumes = append(resumes, resume)
	}
	return func() {
		for _, resume := range resumes {
			resume()
		}
	}
}

func (e usageTestEnv) storedUsageVote(t *testing.T, id uint64, address string) *types.UsageChallengeVote {
	t.Helper()
	query := fmt.Sprintf("SELECT encode(data, 'hex') FROM devshard_usage_challenge_votes WHERE epoch_id = %d AND escrow_id = '%s' AND inference_id = %d",
		e.config.Escrows[0].EpochIndex, usageTestEscrow, id)
	data := e.readUsagePostgresHex(t, address, query)
	if len(data) == 0 {
		return nil
	}
	var vote types.UsageChallengeVote
	require.NoError(t, proto.Unmarshal(data, &vote))
	return &vote
}
