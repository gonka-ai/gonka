//go:build testenvci

package citest

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	cosrv "devshard/chainoracle/server"
	"devshard/gatewayprotocol/settlement"
	"devshard/heightsync"
	"devshard/observability"
	"devshard/signing"
	"devshard/state"
	"devshard/storage"
	"devshard/testenv/citest/harness"
	"devshard/testenv/config"
	"devshard/testenv/mockchain/adminface"
	"devshard/testenv/mockchain/ledgerface"
	"devshard/testenv/mockopenai"
	"devshard/transport"
	"devshard/transport/rpcpb/rpcpbconnect"
	"devshard/types"

	inferencetypes "github.com/productscience/inference/x/inference/types"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
)

const (
	usageTestProtocol      = "v7"
	usageTestBinary        = "0.2.18-v7-usage-citest"
	usageTestSamplingRate  = 1 // basis point; verify the target is unsampled below
	usageTestEscrow        = "1"
	usageTestForceEscrow   = "2"
	usageTestPollInterval  = 500 * time.Millisecond
	usageTestInvalidated   = "invalidated"
	usageTestSignatureSize = 65
)

type usageTestEnv struct {
	stack  *harness.Stack
	config *config.File
	eps    harness.Endpoints
	client *http.Client
	escrow string
}

// Test flow:
//  1. Dispute an empty billed stream and verify the refund alongside an honest control.
//  2. Force payment during an outstanding check on another escrow.
func TestUsageChallenge(t *testing.T) {
	harness.SkipUnlessEnv(t, "TESTENV_CITEST")
	require.True(t, harness.ProxyOverlayFromEnv(), "use make citest-usage-challenge")
	env := bootUsageTest(t)
	t.Run("refund and honest control", func(t *testing.T) { env.refundAndControl(t) })
	t.Run("hold and forced payment", func(t *testing.T) {
		env.escrow = usageTestForceEscrow
		env.forceWhileChecking(t)
	})
}

func (env usageTestEnv) refundAndControl(t *testing.T) {
	t.Helper()
	before := env.ledger(t)
	fee := harness.GetGatewayFeePerNonce(t, env.client, env.eps.GatewayHTTP, harness.TestenvAdminAPIKey, env.escrow)
	require.Positive(t, fee)
	admin := adminface.NewClient(env.eps.MockChainAdmin)
	for _, address := range env.slots() {
		require.NoError(t, admin.PatchPoCChallenge(t.Context(), adminface.PoCChallengeRequest{Target: address}))
	}
	conn := harness.DialMockChainGRPC(t, env.eps)
	poc, err := inferencetypes.NewQueryClient(conn).OpenPoCChallenges(t.Context(), &inferencetypes.QueryOpenPoCChallengesRequest{})
	require.NoError(t, err)
	var decided []string
	for _, entry := range poc.GetChallenges() {
		require.False(t, entry.GetGenerating())
		decided = append(decided, entry.GetChallenge().GetTarget())
	}
	require.ElementsMatch(t, env.slots(), decided, "the chain must return the test's decided PoC records")

	harness.Step(t, "send a billable stream with no output positions")
	enabled := true
	harness.PatchMockOpenAIFault(t, env.client, env.eps.MockOpenAIHTTP, mockopenai.FaultPatch{
		EmptyStream: &enabled, EmptyStreamUsage: &enabled,
	})
	t.Cleanup(func() { harness.ResetMockOpenAIFault(t, env.client, env.eps.MockOpenAIHTTP) })
	response := env.chat(t, "billable empty response")
	require.NotEqual(t, http.StatusOK, response.Status, "the empty response must not be served as a successful completion")

	// The phase observer polls twice before opening for zero output tokens. The assigned RPC and the first group round each have one verifier window.
	events := env.waitForBatch(t, before.LatestNonce+1)
	require.NotNil(t, events.finish, "no applied Finish for the disputed inference")
	require.Positive(t, events.finish.GetInputTokens())
	require.Zero(t, events.finish.GetOutputTokens())
	require.Equal(t, env.escrow, events.finish.GetEscrowId())
	require.Len(t, events.finish.GetProposerSig(), usageTestSignatureSize)
	require.Equal(t, types.UsageChallengeReason_USAGE_CHALLENGE_REASON_EMPTY_STREAM, events.open.GetReason())
	require.Less(t, events.finishAt, events.openAt, "Finish must have its own earlier applied diff")
	require.Less(t, events.openAt, events.assignedAt, "opening must precede the applied assigned reply")
	require.Less(t, events.assignedAt, events.batchAt, "assigned violation must precede the applied group batch")
	require.False(t, events.batch.GetClosedByMl())
	env.requireUnsampled(t, events.finish)
	env.requireViolation(t, events.finish, events.assigned)

	env.requireGroupViolation(t, events)
	host, _ := waitHostMetric(t, env.stack, env.config, 15*time.Second, "devshard_peer_rpc_requests_total",
		`endpoint="VerifyUsageChallenge"`, `result="ok"`)
	require.NotEmpty(t, host, "no real devshardd served VerifyUsageChallenge")

	nonce := strconv.FormatUint(events.finish.GetInferenceId(), 10)
	inferences := env.inferences(t)
	record := inferences[nonce]
	require.Equal(t, usageTestInvalidated, record.Status)
	require.True(t, record.UsageChallenged)
	require.Equal(t, types.UsageChallengeClosure_USAGE_CHALLENGE_CLOSURE_CPU, record.UsageClosure)
	require.Positive(t, record.ActualCost)
	require.Zero(t, record.VotesValid)
	require.Zero(t, record.VotesInvalid)
	after := env.ledger(t)
	slotKey := strconv.FormatUint(uint64(events.finish.GetExecutorSlot()), 10)
	require.Equal(t, before.HostStats[slotKey].Invalid+1, after.HostStats[slotKey].Invalid)
	require.Equal(t, before.HostStats[slotKey].Cost, after.HostStats[slotKey].Cost)
	require.Equal(t, before.Balance, after.Balance+fee*(after.LatestNonce-before.LatestNonce),
		"one refund must unwind the whole charge and leave only applied diff fees")

	harness.Step(t, "serve an honest control in the same escrow")
	harness.ResetMockOpenAIFault(t, env.client, env.eps.MockOpenAIHTTP)
	honest := env.chat(t, "complete response control")
	require.Equal(t, http.StatusOK, honest.Status, string(honest.Body))
	chunks, done := harness.ParseSSEDataChunks(honest.Body)
	require.True(t, done)
	harness.RequireMockOpenAIContent(t, harness.AssembleSSEContent(chunks))
	paid := env.waitForPaidControl(t, inferences)
	env.settle(t, paid, nonce)
}

func bootUsageTest(t *testing.T) usageTestEnv {
	t.Helper()
	return bootUsageTestWithOptions(t, usageTestSamplingRate, 2, nil)
}

func bootUsageTestWithOptions(t *testing.T, validationRate uint32, escrows int, configure func(*harness.Stack, *config.File)) usageTestEnv {
	t.Helper()
	return bootUsageTestProfile(t, validationRate, escrows, nil, configure)
}

func bootUsageTestProfile(t *testing.T, validationRate uint32, escrows int, seed, configure func(*harness.Stack, *config.File)) usageTestEnv {
	t.Helper()
	stack := harness.NewStack(t, "citest-usage-challenge-*")
	_, err := os.Stat(filepath.Join(stack.TestenvDir, "..", "..", "build", "devshardd"))
	require.NoError(t, err, "build the v7 child with make citest-usage-challenge")
	wallClock := false
	harness.WriteMultiConfig(t, stack.WorkDir, harness.MultiConfigOpts{
		Hosts: 4, EscrowSlots: 3, Escrows: escrows, EscrowAmount: 10_000_000,
		VersionName: usageTestProtocol, BinaryVersion: usageTestBinary,
		ValidationRate: validationRate, HeightsyncTimeoutClock: &wallClock,
		PostgresPerParticipant: true,
	})
	if seed != nil {
		cfg := stack.LoadConfig(t)
		seed(stack, cfg)
		require.NoError(t, cfg.Save(stack.ConfigPath))
	}
	stack.RunGencompose(t)
	cfg := stack.LoadConfig(t)
	require.Equal(t, usageTestProtocol, cfg.Versiond.VersionName)
	require.Equal(t, usageTestBinary, cfg.Versiond.BinaryVersion)
	require.True(t, cfg.Postgres.PerParticipant)
	require.Len(t, cfg.Escrows, escrows)
	for _, escrow := range cfg.Escrows {
		require.Equal(t, validationRate, escrow.ValidationRate)
	}
	require.Len(t, config.OnChainIdentityHosts(cfg), 3)
	// Without the sweep before Finalize, a forced settle cannot finish the group round itself.
	harness.PatchComposeServiceInsertEnv(t, stack.ComposePath, "gateway", "GATEWAY_MAX_TOKENS_CAP",
		`GATEWAY_TIMEOUT_SWEEP_BUDGET_PER_TICK: "0"`,
		`GATEWAY_WARM_NEW_ESCROWS: "false"`,
		`GATEWAY_ENGINE_MAX_ATTEMPTS_PER_REQUEST: "1"`,
		`GATEWAY_ENGINE_MAX_STARTED_ATTEMPTS_PER_REQUEST: "1"`,
	)
	if configure != nil {
		configure(stack, cfg)
	}
	// Docker would create the mounted directory as root.
	const archive = "usage-citest-devshardd.zip"
	hash := harness.WriteDevsharddZip(t, filepath.Join(stack.TestenvDir, "..", "..", "build", "devshardd"),
		filepath.Join(stack.WorkDir, "binaries", archive), usageTestBinary)
	stack.UpInfra(t, true)
	requireUsageEffectiveCompose(t, stack, cfg)

	client := harness.HTTPClient()
	dapi := stack.MockDAPIHTTP(t, cfg)
	versions := []cosrv.Version{{Name: usageTestProtocol, Binary: harness.VersiondBinaryURL(cfg.MockDapi.HTTPPort, archive), SHA256: hash}}
	harness.PatchTestenvVersions(t, client, dapi, versions)
	var catalog cosrv.VersionConfig
	require.NoError(t, harness.GetJSON(client, dapi+"/testenv/versions", &catalog))
	require.Equal(t, versions, catalog.Versions)
	harness.WaitRouterCatalogAdmitted(t, stack, 5*time.Minute)
	for _, h := range cfg.Hosts {
		binary, err := stack.ComposeExecOutput(h.ID, cfg.Versiond.OverridePath, "--print-binary-version")
		require.NoError(t, err)
		require.Equal(t, usageTestBinary, strings.TrimSpace(binary))
		protocol, err := stack.ComposeExecOutput(h.ID, cfg.Versiond.OverridePath, "--print-protocol-version")
		require.NoError(t, err)
		require.Equal(t, usageTestProtocol, strings.TrimSpace(protocol))
		require.True(t, harness.AssertEventually(t, 30*time.Second, usageTestPollInterval, func() bool {
			entries, err := harness.TryVersiondHealth(stack, h.ID)
			return err == nil && slices.ContainsFunc(entries, func(entry harness.VersiondHealthEntry) bool {
				return entry.Name == usageTestProtocol && entry.BinaryVersion == usageTestBinary
			})
		}), "%s did not advertise the active v7 child binary", h.ID)
	}
	stack.UpServices(t, true, "gateway")
	eps := stack.Endpoints(t, cfg)
	harness.WaitStackHealthy(t, stack, eps)
	harness.WaitGatewayChatReady(t, client, eps.GatewayHTTP, 3*time.Minute, stack)
	return usageTestEnv{stack: stack, config: cfg, eps: eps, client: client, escrow: usageTestEscrow}
}

func requireProxyIdleTimeout(t *testing.T, stack *harness.Stack, expected string) {
	t.Helper()
	value, err := stack.ComposeExecOutput(config.DefaultProxyService, "printenv", "PROXY_ROUTER_STREAM_IDLE_SECONDS")
	require.NoError(t, err)
	require.Equal(t, expected, strings.TrimSpace(value))
}

func requireUsageEffectiveCompose(t *testing.T, stack *harness.Stack, cfg *config.File) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "docker", "compose", "-f", stack.ComposePath,
		"-f", "docker-compose.proxy.yml", "config", "--format", "json")
	cmd.Dir = stack.WorkDir
	raw, err := cmd.Output()
	require.NoError(t, err, "resolve the v7 Compose profile")
	var compose struct {
		Services map[string]struct {
			Environment map[string]string `json:"environment"`
			Build       struct {
				Args map[string]string `json:"args"`
			} `json:"build"`
		} `json:"services"`
	}
	require.NoError(t, json.Unmarshal(raw, &compose))
	for _, h := range cfg.Hosts {
		host := compose.Services[h.ID].Environment
		require.Equal(t, usageTestProtocol, host["VERSIOND_FORCE"])
		require.Equal(t, config.PostgresServiceFor(cfg, h), host["PGHOST"])
		// versiond preserves the case of the version suffix when resolving overrides.
		require.Equal(t, cfg.Versiond.OverridePath, host["VERSIOND_OVERRIDE_"+usageTestProtocol])
	}
	require.Equal(t, usageTestProtocol, compose.Services["gateway"].Build.Args["DEVSHARD_VERSION"])
	require.Equal(t, "0", compose.Services["gateway"].Environment["GATEWAY_TIMEOUT_SWEEP_BUDGET_PER_TICK"])
	const usageIdleSeconds = "1200"
	require.Equal(t, usageIdleSeconds, compose.Services["proxy"].Environment["PROXY_ROUTER_STREAM_IDLE_SECONDS"])
	requireProxyIdleTimeout(t, stack, usageIdleSeconds)
}

func (e usageTestEnv) slots() []string { return e.config.Escrows[0].Slots }

func (e usageTestEnv) ledger(t *testing.T) harness.GatewayLedgerSnapshot {
	t.Helper()
	return harness.GetGatewayLedgerSnapshot(t, e.client, e.eps.GatewayHTTP, harness.TestenvAdminAPIKey, e.escrow)
}

func (e usageTestEnv) inferences(t *testing.T) map[string]harness.GatewayDebugInference {
	t.Helper()
	return harness.GetGatewayDebugInferences(t, e.client, e.eps.GatewayHTTP, harness.TestenvAdminAPIKey, e.escrow)
}

func (e usageTestEnv) chat(t *testing.T, prompt string) harness.GatewayChatHTTPResult {
	t.Helper()
	return harness.PostGatewayChatHTTP(t, harness.GatewayChatClient(), e.eps.GatewayHTTP+"/devshard/"+e.escrow, harness.TestenvAdminAPIKey,
		harness.ChatCompletionRequest{
			Model: config.PrimaryModelID(e.config), Stream: true, MaxTokens: 32,
			Messages: []harness.ChatMessage{{Role: "user", Content: prompt}},
		})
}

type usageTestDiff struct {
	Diff      transport.DiffJSON `json:"diff"`
	StateHash []byte             `json:"state_hash"`
}

func (e usageTestEnv) diffs(from, to uint64) ([]usageTestDiff, error) {
	var records []usageTestDiff
	url := fmt.Sprintf("%s/%s/sessions/%s/diffs?from=%d&to=%d",
		e.eps.RouterHTTP, usageTestProtocol, e.escrow, from, to)
	err := harness.GetJSON(e.client, url, &records)
	return records, err
}

type usageTestEvents struct {
	start      *types.MsgStartInference
	confirmed  *types.MsgConfirmStart
	finish     *types.MsgFinishInference
	open       *types.MsgUsageChallenge
	assigned   *types.UsageChallengeVote
	batch      *types.MsgUsageChallengeVotes
	validation *types.MsgValidation
	finishAt   uint64
	openAt     uint64
	assignedAt uint64
	batchAt    uint64
	validateAt uint64
	lastAt     uint64
}

func (e usageTestEnv) waitForBatch(t *testing.T, from uint64) usageTestEvents {
	t.Helper()
	return e.waitForUsageEvents(t, from, 2*heightsync.DefaultHeartbeatInterval+2*state.UsageChallengeWindow,
		"applied group batch", func(events usageTestEvents) bool { return events.batch != nil })
}

func (e usageTestEnv) waitForUsageEvents(t *testing.T, from uint64, wait time.Duration, want string, ready func(usageTestEvents) bool) usageTestEvents {
	t.Helper()
	var events usageTestEvents
	var lastRead error
	require.True(t, harness.AssertEventually(t, wait, usageTestPollInterval, func() bool {
		latest := e.ledger(t).LatestNonce
		if latest < from {
			return false
		}
		records, err := e.diffs(from, min(latest, from+storage.DiffPageMaxNonces-1))
		lastRead = err
		if err != nil {
			return false
		}
		for _, record := range records {
			diff, err := transport.DiffFromJSON(record.Diff)
			require.NoError(t, err)
			require.Len(t, record.StateHash, 32, "diff must be applied on the routed host")
			require.Len(t, diff.UserSig, usageTestSignatureSize)
			require.Equal(t, from, diff.Nonce, "read the applied sequence without gaps")
			require.Equal(t, diff.PostStateRoot, record.StateHash)
			payload, err := proto.Marshal(state.BuildDiffContent(e.escrow, diff.Nonce, diff.Txs, diff.PostStateRoot))
			require.NoError(t, err)
			addr, err := signing.NewSecp256k1Verifier().RecoverAddress(payload, diff.UserSig)
			require.NoError(t, err)
			require.Equal(t, e.config.User.Address, addr)
			events.lastAt = diff.Nonce
			from = diff.Nonce + 1
			for _, tx := range diff.Txs {
				if start := tx.GetStartInference(); start != nil {
					require.Equal(t, usageTestProtocol, start.GetProtocolVersion())
					events.start = start
				}
				if confirm := tx.GetConfirmStart(); confirm != nil && events.start != nil && confirm.GetInferenceId() == events.start.GetInferenceId() {
					events.confirmed = confirm
				}
				if finish := tx.GetFinishInference(); finish != nil {
					require.Zero(t, events.finishAt, "isolated empty request must have one applied Finish")
					events.finish, events.finishAt = finish, diff.Nonce
				}
				if events.finish == nil {
					continue
				}
				id := events.finish.GetInferenceId()
				if open := tx.GetUsageChallenge(); open != nil && open.GetInferenceId() == id {
					require.Zero(t, events.openAt, "one opening per inference")
					events.open, events.openAt = open, diff.Nonce
				}
				if reply := tx.GetUsageChallengeVote(); reply != nil && reply.GetInferenceId() == id {
					require.Zero(t, events.assignedAt, "one assigned violation before the group")
					events.assigned, events.assignedAt = reply.GetVote(), diff.Nonce
				}
				if batch := tx.GetUsageChallengeVotes(); batch != nil && batch.GetInferenceId() == id {
					require.Zero(t, events.batchAt, "one closing batch per inference")
					events.batch, events.batchAt = batch, diff.Nonce
				}
				if validation := tx.GetValidation(); validation != nil && validation.GetInferenceId() == id && events.validation == nil {
					events.validation, events.validateAt = validation, diff.Nonce
				}
			}
		}
		return ready(events)
	}), "CPU path did not reach %s (Finish=%d open=%d assigned=%d batch=%d; last diff read %v)",
		want, events.finishAt, events.openAt, events.assignedAt, events.batchAt, lastRead)
	return events
}

func (e usageTestEnv) requireUnsampled(t *testing.T, finish *types.MsgFinishInference) {
	t.Helper()
	executor := e.slots()[finish.GetExecutorSlot()]
	for _, h := range config.OnChainIdentityHosts(e.config) {
		if h.Address == executor {
			continue
		}
		signer, err := signing.SignerFromHex(h.PrivateKeyHex)
		require.NoError(t, err)
		seedSig, err := signer.Sign([]byte(e.escrow))
		require.NoError(t, err)
		seed, err := state.DeriveSeed(seedSig)
		require.NoError(t, err)
		require.False(t, state.ShouldValidate(seed, finish.GetInferenceId(), countUsageSlots(e.slots(), h.Address),
			countUsageSlots(e.slots(), executor), uint32(len(e.slots())), usageTestSamplingRate),
			"CPU control must not be sampled by ML on %s", h.ID)
	}
}

func (env usageTestEnv) requireGroupViolation(t *testing.T, events usageTestEvents) {
	t.Helper()
	threshold := types.ComputeVoteThreshold(len(env.slots()), env.config.Escrows[0].VoteThresholdFactor)
	var weight uint32
	seen := map[string]bool{}
	for _, vote := range events.batch.GetVotes() {
		address := env.requireViolation(t, events.finish, vote)
		require.False(t, seen[address], "group weight counts a participant only once")
		seen[address] = true
		weight += countUsageSlots(env.slots(), address)
	}
	require.Greater(t, weight, threshold)
}

func countUsageSlots(slots []string, address string) uint32 {
	var count uint32
	for _, slot := range slots {
		if slot == address {
			count++
		}
	}
	return count
}

func (e usageTestEnv) requireViolation(t *testing.T, finish *types.MsgFinishInference, vote *types.UsageChallengeVote) string {
	t.Helper()
	require.NotNil(t, vote)
	require.Equal(t, types.UsageChallengeOutcome_USAGE_CHALLENGE_OUTCOME_VIOLATION, vote.GetOutcome())
	require.Equal(t, types.UsageChallengeFault_USAGE_CHALLENGE_FAULT_EMPTY_STREAM, vote.GetFault())
	return e.requireUsageVoteSigner(t, finish, vote)
}

func (e usageTestEnv) requireUsageVoteSigner(t *testing.T, finish *types.MsgFinishInference, vote *types.UsageChallengeVote) string {
	t.Helper()
	require.Equal(t, types.UsageChallengeMethod_USAGE_CHALLENGE_METHOD_CPU, vote.GetMethod())
	require.Len(t, vote.GetSignature(), usageTestSignatureSize)
	require.Less(t, vote.GetVoterSlot(), uint32(len(e.slots())))
	signer := e.slots()[vote.GetVoterSlot()]
	require.NotEqual(t, e.slots()[finish.GetExecutorSlot()], signer)
	payload, err := types.CanonicalSignedBytes(&types.UsageChallengeVoteContent{
		EscrowId: e.escrow, InferenceId: finish.GetInferenceId(), VoterSlot: vote.GetVoterSlot(),
		Method: vote.GetMethod(), Outcome: vote.GetOutcome(), Fault: vote.GetFault(),
		Deviation: vote.GetDeviation(), Reason: vote.GetReason(), ResponseHash: finish.GetResponseHash(),
	})
	require.NoError(t, err)
	recovered, err := signing.NewSecp256k1Verifier().RecoverAddress(payload, vote.GetSignature())
	require.NoError(t, err)
	require.Equal(t, signer, recovered)
	return signer
}

func (e usageTestEnv) waitForPaidControl(t *testing.T, before map[string]harness.GatewayDebugInference) string {
	t.Helper()
	var id string
	require.True(t, harness.AssertEventually(t, 30*time.Second, usageTestPollInterval, func() bool {
		records := e.inferences(t)
		for nonce, record := range harness.NewGatewayInferences(before, records) {
			if record.Status == "finished" && record.ActualCost > 0 {
				id = nonce
				return true
			}
		}
		return false
	}), "honest response did not become a paid Finished inference")
	return id
}

func (e usageTestEnv) settle(t *testing.T, paid, invalidated string) {
	t.Helper()
	records := e.inferences(t)
	require.Equal(t, usageTestInvalidated, records[invalidated].Status)
	require.Equal(t, "finished", records[paid].Status)
	require.False(t, records[paid].UsageChallenged)
	require.Len(t, records, 2, "one finished and one invalidated inference")
	for _, record := range records {
		require.NotContains(t, []string{"pending", "started"}, record.Status)
	}
	expected := e.settleUsageNormally(t)
	e.requireSignedSettlement(t, expected, records[paid], 2, 1)
}

type usageSettlementExpectation struct {
	rows          []types.HostStats
	active        harness.GatewayLedgerSnapshot
	configuration types.SessionConfig
	deposit       uint64
}

type usageTestListing struct {
	Inferences []struct {
		Nonce  uint64                `json:"nonce"`
		Record types.InferenceRecord `json:"record"`
	} `json:"inferences"`
}

func (e usageTestEnv) usageRecords(t *testing.T) usageTestListing {
	t.Helper()
	var body usageTestListing
	url := harness.GatewayEscrowURL(e.eps.GatewayHTTP, e.escrow, "/v1/debug/inferences")
	require.NoError(t, harness.GetGatewayAdminJSON(e.client, url, &body))
	return body
}

func (e usageTestEnv) settlementExpectation(t *testing.T) usageSettlementExpectation {
	t.Helper()
	listing := e.usageRecords(t)
	id, err := strconv.ParseUint(e.escrow, 10, 64)
	require.NoError(t, err)
	index := slices.IndexFunc(e.config.Escrows, func(entry config.Escrow) bool { return entry.ID == id })
	require.GreaterOrEqual(t, index, 0)
	escrow := e.config.Escrows[index]
	configured := types.SessionConfigFromEscrow(len(escrow.Slots), types.EscrowSessionFields{
		TokenPrice: escrow.TokenPrice, CreateDevshardFee: escrow.CreateDevshardFee, FeePerNonce: escrow.FeePerNonce,
	})
	expected := usageSettlementExpectation{
		rows: make([]types.HostStats, len(escrow.Slots)), active: e.ledger(t), configuration: configured, deposit: escrow.Amount,
	}
	var charges, refunds uint64
	for _, entry := range listing.Inferences {
		record := entry.Record
		slot := entry.Nonce % uint64(len(escrow.Slots))
		require.EqualValues(t, slot, record.ExecutorSlot)
		row := &expected.rows[slot]
		row.Assigned++
		row.Finished++
		require.LessOrEqual(t, record.InputLength, escrow.Amount/configured.TokenPrice)
		require.LessOrEqual(t, record.MaxTokens, escrow.Amount/configured.TokenPrice-record.InputLength)
		reservation := record.InputLength + record.MaxTokens
		billed := min(record.InputTokens, reservation)
		billed += min(record.OutputTokens, reservation-billed)
		charge := billed * configured.TokenPrice
		require.Equal(t, charge, record.ActualCost)
		charges += charge
		if record.Status == types.StatusInvalidated {
			row.Invalid++
			refunds += charge
		} else {
			require.Equal(t, types.StatusFinished, record.Status)
			row.Cost += charge
		}
	}
	fees := configured.CreateDevshardFee + expected.active.LatestNonce*configured.FeePerNonce
	require.Equal(t, escrow.Amount+refunds, expected.active.Balance+charges+fees)
	return expected
}

func (e usageTestEnv) settleUsageNormally(t *testing.T) usageSettlementExpectation {
	t.Helper()
	expected := e.settlementExpectation(t)
	// The ordinary call can see the final CPU poll's hold on its way out.
	require.True(t, harness.AssertEventually(t, 30*time.Second, usageTestPollInterval, func() bool {
		status, body := e.requestSettlement(t, false)
		if status == http.StatusConflict {
			return false
		}
		require.Equal(t, http.StatusOK, status, body)
		return true
	}), "normal settlement stayed busy after the CPU batch applied")
	return expected
}

func (e usageTestEnv) requestSettlement(t *testing.T, force bool) (int, string) {
	t.Helper()
	url := e.eps.GatewayHTTP + "/v1/admin/devshards/" + e.escrow + "/settle"
	if force {
		url += "?force=true"
	}
	client := &http.Client{Timeout: 5 * time.Minute} // same bound as the admin settlement handler
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, url, nil)
	require.NoError(t, err)
	req.Header.Set("Authorization", "Bearer "+harness.TestenvAdminAPIKey)
	resp, err := client.Do(req)
	require.NoError(t, err)
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	return resp.StatusCode, string(body)
}

func (e usageTestEnv) requireSignedSettlement(t *testing.T, expected usageSettlementExpectation, paid harness.GatewayDebugInference, wantAssignments, wantInvalid uint64) *types.HostStats {
	t.Helper()
	var ledger struct {
		Txs []ledgerface.TxView `json:"txs"`
	}
	require.NoError(t, harness.GetJSON(e.client, e.eps.MockChainAdmin+"/testenv/txs?type=settle", &ledger))
	id, err := strconv.ParseUint(e.escrow, 10, 64)
	require.NoError(t, err)
	var settle *ledgerface.SettleTxView
	for _, entry := range ledger.Txs {
		if entry.Settle != nil && entry.Settle.EscrowID == id {
			require.Nil(t, settle, "one committed settlement for this escrow")
			settle = entry.Settle
		}
	}
	require.NotNil(t, settle)
	require.Equal(t, usageTestProtocol, settle.StateRootAndProtocolVersion)
	root, err := hex.DecodeString(settle.StateRoot)
	require.NoError(t, err)
	require.Len(t, root, 32)
	message, err := proto.Marshal(&types.StateSignatureContent{StateRoot: root, EscrowId: e.escrow, Nonce: settle.Nonce})
	require.NoError(t, err)

	recoveredSigners := map[uint32]bool{}
	for _, sig := range settle.Signatures {
		require.Less(t, sig.SlotID, uint32(len(e.slots())))
		raw, err := hex.DecodeString(sig.Signature)
		require.NoError(t, err)
		address, err := signing.NewSecp256k1Verifier().RecoverAddress(message, raw)
		require.NoError(t, err)
		require.Equal(t, e.slots()[sig.SlotID], address)
		recoveredSigners[sig.SlotID] = true
	}
	require.GreaterOrEqual(t, len(recoveredSigners), 2*len(e.slots())/3+1)
	var assignments, invalid uint64
	stats := make(map[uint32]*types.HostStats, len(settle.HostStats))
	for _, stat := range settle.HostStats {
		require.NotContains(t, stats, stat.SlotID)
		require.GreaterOrEqual(t, stat.Assigned, uint64(stat.Missed))
		require.LessOrEqual(t, uint64(stat.Finished), stat.Assigned-uint64(stat.Missed))
		assignments += stat.Assigned
		invalid += uint64(stat.Invalid)
		stats[stat.SlotID] = &types.HostStats{
			Assigned: stat.Assigned, Finished: stat.Finished, Validated: stat.Validated,
			Missed: stat.Missed, Invalid: stat.Invalid, Cost: stat.Cost,
			RequiredValidations: stat.RequiredValidations, CompletedValidations: stat.CompletedValidations,
		}
	}
	require.Len(t, stats, len(expected.rows))
	var payouts uint64
	for slot, row := range expected.rows {
		actual := stats[uint32(slot)]
		require.NotNil(t, actual, "missing settlement slot %d", slot)
		require.Equal(t, row.Assigned, actual.Assigned, "assignments for slot %d", slot)
		require.Equal(t, row.Finished, actual.Finished, "finishes for slot %d", slot)
		require.Equal(t, row.Invalid, actual.Invalid, "invalidations for slot %d", slot)
		require.Zero(t, actual.Missed, "unexpected miss for slot %d", slot)
		require.Equal(t, row.Cost, actual.Cost, "payout for slot %d", slot)
		payouts += row.Cost
	}
	finalizationNonces := uint64(len(expected.rows)) + 1
	require.GreaterOrEqual(t, settle.Nonce, expected.active.LatestNonce+finalizationNonces)
	activeNonces := settle.Nonce - finalizationNonces
	fees := expected.configuration.CreateDevshardFee + activeNonces*expected.configuration.FeePerNonce
	require.Equal(t, fees, settle.Fees)
	extraFees := (activeNonces - expected.active.LatestNonce) * expected.configuration.FeePerNonce
	require.GreaterOrEqual(t, expected.active.Balance, extraFees)
	remainder := expected.active.Balance - extraFees
	require.Equal(t, expected.deposit, payouts+fees+remainder)
	require.Equal(t, wantAssignments, assignments, "service diffs must not count as inference assignments")
	require.Equal(t, wantInvalid, invalid, "only a CPU verdict applied before the settlement invalidates")
	restHash, err := hex.DecodeString(settle.RestHash)
	require.NoError(t, err)
	computed, err := settlement.Root(state.SettlementPayload{
		Fees: settle.Fees, HostStats: stats, RestHash: restHash,
		StateRootAndProtocolVersion: settle.StateRootAndProtocolVersion,
	})
	require.NoError(t, err)
	require.Equal(t, root, computed, "the validated signatures must commit to these exact accounting rows")
	require.Contains(t, stats, paid.ExecutorSlot)
	require.Equal(t, paid.ActualCost, stats[paid.ExecutorSlot].Cost)
	harness.RequireEscrowSettledOnChain(t, e.eps, id)
	return stats[paid.ExecutorSlot]
}

func (e usageTestEnv) forceWhileChecking(t *testing.T) {
	t.Helper()
	// The existing testenv payload fault makes the CPU verifier wait through the production 30s rate-limit retry. Chat and diff application stay live.
	harness.PatchComposeEnvKey(t, e.stack.ComposePath, "DEVSHARD_TESTENV_PAYLOAD_HTTP_STATUS", `"429"`)
	var services []string
	for _, host := range e.config.Hosts {
		services = append(services, host.ID)
	}
	e.stack.RecreateServices(t, services...)
	harness.WaitRouterCatalogAdmitted(t, e.stack, 5*time.Minute)
	for _, service := range services {
		require.True(t, harness.AssertEventually(t, time.Minute, usageTestPollInterval, func() bool {
			return harness.TryVersiondReady(e.stack, service, usageTestProtocol) == nil
		}), "%s did not return after applying the testenv payload fixture", service)
	}
	before := e.ledger(t)
	enabled := true
	harness.PatchMockOpenAIFault(t, e.client, e.eps.MockOpenAIHTTP, mockopenai.FaultPatch{
		EmptyStream: &enabled, EmptyStreamUsage: &enabled,
	})
	t.Cleanup(func() { harness.ResetMockOpenAIFault(t, e.client, e.eps.MockOpenAIHTTP) })
	response := e.chat(t, "force while a usage check is running")
	require.NotEqual(t, http.StatusOK, response.Status)
	events := e.waitForUsageEvents(t, before.LatestNonce+1, 2*heightsync.DefaultHeartbeatInterval+state.UsageChallengeWindow,
		"an open usage dispute", func(events usageTestEvents) bool { return events.open != nil })
	require.Less(t, events.finishAt, events.openAt)
	require.Nil(t, events.batch, "hold must be tested before the final CPU answer")
	require.Equal(t, types.UsageChallengeReason_USAGE_CHALLENGE_REASON_EMPTY_STREAM, events.open.GetReason())
	require.Positive(t, events.finish.GetInputTokens())
	require.Zero(t, events.finish.GetOutputTokens())
	require.Len(t, events.finish.GetProposerSig(), usageTestSignatureSize)
	e.requireUnsampled(t, events.finish)
	nonce := strconv.FormatUint(events.finish.GetInferenceId(), 10)
	paid := e.inferences(t)[nonce]
	require.Equal(t, "finished", paid.Status)
	require.True(t, paid.UsageChallenged)
	require.Zero(t, paid.UsageClosure)
	require.Positive(t, paid.ActualCost)
	host, _ := waitHostMetric(t, e.stack, e.config, heightsync.DefaultHeartbeatInterval/2,
		"devshard_payload_request_total", `status="error"`, fmt.Sprintf(`reason=%q`, observability.ReasonPayloadRetrieveErr))
	require.NotEmpty(t, host, "the assigned CPU verifier never entered the payload fetch")

	expected := e.settlementExpectation(t)
	status, body := e.requestSettlement(t, false)
	require.Equal(t, http.StatusConflict, status, body)
	require.Contains(t, body, "busy")
	// Ending the poll can release the last hold on the withdrawn escrow. Its session then closes between two steps of the settle, and the call answers 409 or 502, or finds the escrow's database still being written; the next one reads a closed store.
	require.True(t, harness.AssertEventually(t, 30*time.Second, usageTestPollInterval, func() bool {
		status, body = e.requestSettlement(t, true)
		if strings.Contains(body, "is closing its session") || strings.Contains(body, "insufficient valid signatures") ||
			strings.Contains(body, "database is locked") {
			return false
		}
		require.Equal(t, http.StatusOK, status, body)
		return true
	}), "forced settlement never got past the closing session: %d %s", status, body)
	// The gateway drops a settled escrow, so the signed settlement is what shows the charge survived.
	e.requireSignedSettlement(t, expected, paid, 1, 0)
}

func (e usageTestEnv) removeUsageChild(t *testing.T, solo string) {
	t.Helper()
	require.NotContains(t, config.RouterPoolHostIDs(e.config), solo)
	// The other hosts keep their forced child. This one follows the catalog.
	harness.PatchComposeServiceEnv(t, e.stack.ComposePath, solo, "VERSIOND_FORCE", `""`)
	e.stack.RecreateServices(t, solo)
	running := func() (bool, error) {
		entries, err := harness.TryVersiondHealth(e.stack, solo)
		return harness.HasVersiondHealthEntry(entries, usageTestProtocol, "running", ""), err
	}
	// versiond answers 503 to everything until its first child has run.
	require.True(t, harness.AssertEventually(t, time.Minute, time.Second, func() bool {
		up, err := running()
		return err == nil && up
	}), "%s did not start the v7 child from the catalog", solo)
	harness.PatchTestenvVersions(t, e.client, e.eps.MockDapiHTTP, []cosrv.Version{{
		Name:   "v-pending",
		Binary: harness.VersiondBinaryURL(e.config.MockDapi.HTTPPort, "missing.zip"),
		SHA256: strings.Repeat("0", 64),
	}})

	url := "http://127.0.0.1:8080/" + usageTestProtocol + "/sessions/" + e.escrow +
		"/rpc" + rpcpbconnect.PeerAuthServiceAttachProcedure
	require.True(t, harness.AssertEventually(t, 2*time.Minute, time.Second, func() bool {
		if up, err := running(); err != nil || up {
			return false
		}
		out, err := e.stack.ComposeExecOutputTimeout(5*time.Second, solo, "wget", "-S", "-O", "-",
			"--header", "Content-Type: application/json", "--post-data", "{}", url)
		return err != nil && strings.Contains(out, "404 Not Found") &&
			!strings.Contains(strings.ToLower(out), "grpc-status:")
	}), "Attach did not fail at versiond for the missing v7 child on %s", solo)
}
