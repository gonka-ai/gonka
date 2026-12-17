//go:build testenvci

package citest

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"common/completionapi"
	"devshard/heightsync"
	"devshard/signing"
	"devshard/state"
	"devshard/testenv/citest/harness"
	"devshard/testenv/config"
	"devshard/testenv/mockopenai"
	"devshard/types"

	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
)

const usageCutMaxTokens = 32

// Test flow:
//  1. Interrupt the stream after the receipt and retain the executor's complete payload.
//  2. Verify the signed CPU answer and the payment at settlement.
func TestUsageChallengeCutStream(t *testing.T) {
	harness.SkipUnlessEnv(t, "TESTENV_CITEST")
	require.True(t, harness.ProxyOverlayFromEnv(), "use make citest-usage-challenge")
	env := bootUsageTestWithOptions(t, usageTestSamplingRate, 1, func(stack *harness.Stack, cfg *config.File) {
		configureUsageStreamProxy(t, stack, cfg)
	})
	env.cutStreamAndPay(t)
}

func configureUsageStreamProxy(t *testing.T, stack *harness.Stack, cfg *config.File) {
	t.Helper()
	var solos []config.HostCfg
	for _, h := range config.OnChainIdentityHosts(cfg) {
		if !config.IsRouterPooledHost(cfg, h) {
			solos = append(solos, h)
		}
	}
	require.Len(t, solos, 2)
	configureUsageSoloProxy(t, stack, cfg, solos...)
}

func (e usageTestEnv) cutStreamAndPay(t *testing.T) {
	t.Helper()
	before := e.ledger(t)
	e.cutUsageStream(t, before.LatestNonce+1, nil)
	events := e.waitForUsageEvents(t, before.LatestNonce+1, 2*heightsync.DefaultHeartbeatInterval+state.UsageChallengeWindow,
		"applied valid CPU answer", func(events usageTestEvents) bool { return events.assigned != nil })
	e.requireFullCutFinish(t, events)
	e.requireUnsampled(t, events.finish)
	require.Less(t, events.openAt, events.assignedAt)
	require.Equal(t, types.UsageChallengeOutcome_USAGE_CHALLENGE_OUTCOME_VALID, events.assigned.GetOutcome())
	require.Zero(t, events.assigned.GetFault())
	require.Zero(t, events.assigned.GetReason())
	require.Zero(t, events.assigned.GetDeviation())
	verifier := e.requireUsageVoteSigner(t, events.finish, events.assigned)
	require.Nil(t, events.batch)
	require.Nil(t, events.validation)

	paid := e.requirePaidUsageClosure(t, before, events.finish, types.UsageChallengeClosure_USAGE_CHALLENGE_CLOSURE_CPU)
	require.Len(t, paid.UsageQueue, 2)
	require.Equal(t, paid.UsageQueue[0], verifier)
	expected := e.settleUsageNormally(t)
	require.EqualValues(t, 1, e.requireSignedSettlement(t, expected, paid, 1, 0).Finished)
}

func (e usageTestEnv) cutUsageStream(t *testing.T, from uint64, beforeRelease func(nonce uint64)) {
	t.Helper()
	paused := true
	harness.PatchMockOpenAIFault(t, e.client, e.eps.MockOpenAIHTTP, mockopenai.FaultPatch{PauseStream: &paused})
	t.Cleanup(func() { harness.ResetMockOpenAIFault(t, e.client, e.eps.MockOpenAIHTTP) })
	accepted, result := harness.StartGatewayChatCompletionStream(
		harness.GatewayChatClient(), e.eps.GatewayHTTP+"/devshard/"+e.escrow, harness.TestenvAdminAPIKey,
		harness.ChatCompletionRequest{
			Model: config.PrimaryModelID(e.config), MaxTokens: usageCutMaxTokens,
			Messages: []harness.ChatMessage{{Role: "user", Content: "complete response behind a cut stream"}},
		})
	// The receipt goes out before the host starts forwarding model output.
	firstChunk, cancelFirstChunk := context.WithTimeout(t.Context(), 2*heightsync.DefaultHeartbeatInterval)
	defer cancelFirstChunk()
	select {
	case <-accepted:
	case <-firstChunk.Done():
		t.Fatal("no first chunk after the receipt")
	}
	confirmed := e.waitForUsageEvents(t, from, 2*heightsync.DefaultHeartbeatInterval,
		"applied receipt while the model stream is paused", func(events usageTestEvents) bool { return events.confirmed != nil })
	require.Equal(t, confirmed.start.GetInferenceId(), confirmed.confirmed.GetInferenceId())
	require.Len(t, confirmed.confirmed.GetExecutorSig(), usageTestSignatureSize)
	require.Nil(t, confirmed.finish, "the mock must hold the stream before Finish")
	select {
	case early := <-result:
		t.Fatalf("stream ended before the proxy was stopped: %+v", early)
	default:
	}

	e.stack.StopService(t, "proxy")
	// Leave the mock paused until the gateway has observed the broken transfer.
	broken, cancelBroken := context.WithTimeout(t.Context(), heightsync.DefaultHeartbeatInterval)
	defer cancelBroken()
	select {
	case cut := <-result:
		require.Equal(t, http.StatusOK, cut.Status, cut.Body)
		// The mock pauses after two tokens. The host sends the first when the second
		// arrives and the second when its unfilled chunk is flushed after 15 seconds.
		require.Contains(t, []int{1, 2}, utf8.RuneCountInString(cut.Content),
			"the gateway must see only the tokens sent before the pause")
	case <-broken.Done():
		t.Fatal("gateway did not observe the severed proxy connection")
	}
	e.stack.StartService(t, "proxy")
	require.True(t, harness.AssertEventually(t, heightsync.DefaultHeartbeatInterval, usageTestPollInterval, func() bool {
		_, err := e.stack.ComposeExecOutputTimeout(5*time.Second, "proxy", "wget", "-qO-",
			"http://127.0.0.1:8080/"+usageTestProtocol+"/healthz")
		return err == nil
	}), "proxy did not restore the v7 route")
	if beforeRelease != nil {
		beforeRelease(confirmed.start.GetInferenceId())
	}
	harness.ReleaseMockOpenAIStreams(t, e.client, e.eps.MockOpenAIHTTP)
}

func (e usageTestEnv) requireFullCutFinish(t *testing.T, events usageTestEvents) {
	t.Helper()
	require.NotNil(t, events.finish)
	require.NotNil(t, events.open)
	require.Equal(t, events.start.GetInferenceId(), events.finish.GetInferenceId())
	require.Equal(t, e.escrow, events.finish.GetEscrowId())
	require.Positive(t, events.finish.GetInputTokens())
	// The mock emits this usage only after writing all MaxTokens positions.
	require.Equal(t, uint64(usageCutMaxTokens/4), events.finish.GetOutputTokens())
	require.Len(t, events.finish.GetResponseHash(), 32)
	require.Len(t, events.finish.GetServedHash(), 32)
	require.Less(t, events.finishAt, events.openAt)
	require.Equal(t, types.UsageChallengeReason_USAGE_CHALLENGE_REASON_STREAM_UNBOUND, events.open.GetReason())
	finish := proto.CloneOf(events.finish)
	sig := finish.ProposerSig
	finish.ProposerSig = nil
	require.Len(t, sig, usageTestSignatureSize)
	e.requireUsageProposer(t, finish.GetExecutorSlot(), finish, sig)
	stored := e.requireStoredUsageResponse(t, events.finish)
	content, err := stored.GetEnforcedStr()
	require.NoError(t, err)
	harness.RequireMockOpenAIContent(t, content)
	require.Equal(t, usageCutMaxTokens, utf8.RuneCountInString(content))
	require.Len(t, stored.ExtractLogits(), usageCutMaxTokens)
}

func (e usageTestEnv) requireStoredUsageResponse(t *testing.T, finish *types.MsgFinishInference) *completionapi.StreamedCompletionResponse {
	t.Helper()
	require.Less(t, finish.GetExecutorSlot(), uint32(len(e.slots())))
	escrowID, err := strconv.ParseUint(e.escrow, 10, 64)
	require.NoError(t, err)
	query := fmt.Sprintf("SELECT encode(response_payload, 'hex') FROM payload_storage WHERE epoch_id = %d AND escrow_id = '%d' AND inference_id = %d",
		e.config.Escrows[0].EpochIndex, escrowID, finish.GetInferenceId())
	body := e.readUsagePostgresHex(t, e.slots()[finish.GetExecutorSlot()], query)
	hash := sha256.Sum256(body)
	require.Equal(t, finish.GetResponseHash(), hash[:], "stored payload must match the signed Finish")
	response, err := completionapi.NewCompletionResponseFromLinesFromResponsePayload(body)
	require.NoError(t, err)
	stream, ok := response.(*completionapi.StreamedCompletionResponse)
	require.True(t, ok)
	require.NotEmpty(t, stream.Lines)
	require.Equal(t, "data: [DONE]", stream.Lines[len(stream.Lines)-1])
	return stream
}

func (e usageTestEnv) readUsagePostgresHex(t *testing.T, address, query string) []byte {
	t.Helper()
	hosts := usageIdentityServices(e.config, address)
	require.NotEmpty(t, hosts)
	pg := e.config.Postgres
	result, err := e.stack.ComposeExecOutputTimeout(5*time.Second, config.PostgresServiceFor(e.config, hosts[0]),
		"env", "PGPASSWORD="+pg.Password, "psql", "-U", pg.User, "-d", pg.Database, "-At", "-c", query)
	require.NoError(t, err)
	data, err := hex.DecodeString(strings.TrimSpace(result))
	require.NoError(t, err)
	return data
}

func (e usageTestEnv) requireUsageProposer(t *testing.T, slot uint32, tx proto.Message, sig []byte) {
	t.Helper()
	require.Less(t, slot, uint32(len(e.slots())))
	payload, err := types.CanonicalSignedBytes(tx)
	require.NoError(t, err)
	address, err := signing.NewSecp256k1Verifier().RecoverAddress(payload, sig)
	require.NoError(t, err)
	require.Equal(t, e.slots()[slot], address)
}

func (e usageTestEnv) requirePaidUsageClosure(t *testing.T, before harness.GatewayLedgerSnapshot, finish *types.MsgFinishInference, closure types.UsageChallengeClosure) harness.GatewayDebugInference {
	t.Helper()
	nonce := strconv.FormatUint(finish.GetInferenceId(), 10)
	paid := e.inferences(t)[nonce]
	require.Equal(t, "finished", paid.Status)
	require.True(t, paid.UsageChallenged)
	require.Equal(t, closure, paid.UsageClosure)
	require.Positive(t, paid.ActualCost)
	require.Equal(t, finish.GetExecutorSlot(), paid.ExecutorSlot)
	after := e.ledger(t)
	slot := strconv.FormatUint(uint64(paid.ExecutorSlot), 10)
	require.Equal(t, before.HostStats[slot].Invalid, after.HostStats[slot].Invalid)
	require.Equal(t, before.HostStats[slot].Cost+paid.ActualCost, after.HostStats[slot].Cost)
	fee := harness.GetGatewayFeePerNonce(t, e.client, e.eps.GatewayHTTP, harness.TestenvAdminAPIKey, e.escrow)
	require.Positive(t, fee)
	require.Equal(t, before.Balance, after.Balance+paid.ActualCost+fee*(after.LatestNonce-before.LatestNonce))
	return paid
}
