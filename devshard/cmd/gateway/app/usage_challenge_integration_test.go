package app

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"common/completionapi"
	promtest "github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/stretchr/testify/require"

	"devshard/bridge"
	"devshard/chainoracle/blocks/headertime"
	"devshard/cmd/gateway/api"
	"devshard/cmd/gateway/chain"
	"devshard/cmd/gateway/config"
	"devshard/cmd/gateway/engine"
	"devshard/cmd/gateway/filters"
	"devshard/cmd/gateway/internal/logcapture"
	"devshard/cmd/gateway/journal"
	"devshard/cmd/gateway/limits"
	"devshard/cmd/gateway/metrics"
	"devshard/cmd/gateway/perf"
	"devshard/cmd/gateway/registry"
	"devshard/cmd/gateway/scheduler"
	"devshard/cmd/gateway/shadow"
	"devshard/cmd/gateway/timeouts"
	"devshard/cmd/gateway/warmup"
	"devshard/host"
	"devshard/internal/statetest"
	"devshard/internal/testutil"
	"devshard/signing"
	"devshard/state"
	"devshard/storage"
	"devshard/stub"
	"devshard/types"
	"devshard/user"
)

type usageChallengeSnapshots struct{}

func (usageChallengeSnapshots) Snapshot() chain.PhaseSnapshot {
	return chain.PhaseSnapshot{EpochPhase: chain.EpochPhaseInference, MaxNonce: 10_000}
}

type hashingInProcessClient struct {
	user.InProcessClient
	servedPayload chan<- host.InferencePayload
	events        string
	emptyStream   *atomic.Bool
}

type usageEventWriter struct {
	io.Writer
	events string
}

func (w usageEventWriter) Write(p []byte) (int, error) {
	if w.events != "" {
		if !bytes.HasPrefix(p, []byte("data: [DONE]")) {
			return len(p), nil
		}
		if _, err := io.WriteString(w.Writer, w.events); err != nil {
			return 0, err
		}
	}
	return w.Writer.Write(p)
}

func (c hashingInProcessClient) Send(ctx context.Context, req host.HostRequest, stream io.Writer, receipt func(*host.HostResponse)) (*host.HostResponse, error) {
	if stream == nil || c.emptyStream.Load() {
		return c.InProcessClient.Send(ctx, req, nil, receipt)
	}
	var received bytes.Buffer
	reply, err := c.InProcessClient.Send(ctx, req, usageEventWriter{io.MultiWriter(stream, &received), c.events}, receipt)
	if reply != nil && received.Len() != 0 {
		if req.Payload != nil {
			select {
			case c.servedPayload <- *req.Payload:
			default:
			}
		}
		hasher := completionapi.NewReceivedResponseHasher()
		for line := range strings.SplitSeq(received.String(), "\n") {
			hasher.Add(line)
		}
		reply.ReceivedResponseHashes = hasher.Sums()
	}
	return reply, err
}

const (
	inProcessUsageChallengeEvents = "data: {\"choices\":[{\"delta\":{\"role\":\"assistant\"}}]}\n\n" +
		"data: {\"choices\":[{\"delta\":{\"content\":\"stub\"}}]}\n\n"
	inProcessUsageChallengeDone = "data: [DONE]\n\n"
)

// Test flow:
//  1. Compare bound, unbound and warmup replies on a live session.
//  2. Check which openings reach the host and verify payment for unbound and empty shadow probes.
func TestGatewayAttemptOpensUsageChallengeOnHost(t *testing.T) {
	t.Run("unbound stream opens dispute", func(t *testing.T) {
		checkUsageChallengeShadowAttempts(t, "")
	})
	t.Run("bound stream keeps serving normally", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) { runUsageChallengeAttempt(t, true, "", false, false) })
	})
	t.Run("warmup probe keeps its signed Finish payment", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) { runUsageChallengeAttempt(t, false, "", true, false) })
	})
}

// Test flow:
//  1. Recover a session and submit challenge evidence.
//  2. Check handling against the recovered version.
func TestGatewayUsageChallengeUsesRecoveredSessionVersion(t *testing.T) {
	for _, version := range []string{"v6", "v6.1", "v7"} {
		t.Run(version, func(t *testing.T) {
			if version == "v7" {
				checkUsageChallengeShadowAttempts(t, version)
				return
			}
			synctest.Test(t, func(t *testing.T) { runUsageChallengeAttempt(t, false, version, false, false) })
		})
	}
}

func checkUsageChallengeShadowAttempts(t *testing.T, recoverVersion string) {
	t.Helper()
	for _, testCase := range []struct {
		name  string
		empty bool
	}{
		{name: "unbound shadow stream keeps its signed Finish payment"},
		{name: "empty shadow stream keeps its signed Finish payment", empty: true},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				runUsageChallengeAttempt(t, false, recoverVersion, false, testCase.empty)
			})
		})
	}
}

func runUsageChallengeAttempt(t *testing.T, bound bool, recoverVersion string, warmupOnly, hasEmptyShadow bool) {
	t.Helper()
	var reason types.UsageChallengeReason
	if !bound {
		reason = types.UsageChallengeReason_USAGE_CHALLENGE_REASON_STREAM_UNBOUND
	}
	runUsageChallengeAttemptWithClaim(t, bound, 80, 40, "", reason, recoverVersion, warmupOnly, hasEmptyShadow)
}

// Test flow:
//  1. Bind a stream containing a tool call with an unreadable name to its signed Finish.
//  2. Check that the host receives the measurement loss challenge.
func TestGatewayOpensAChallengeWhenItCannotMeasureABoundStream(t *testing.T) {
	const lostToolField = `data: {"choices":[{"index":0,"delta":{"tool_calls":[{"function":{"name":7}}]}}],"usage":false}` + "\n\n"
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		runUsageChallengeAttemptWithClaim(t, true, 80, 40, lostToolField, types.UsageChallengeReason_USAGE_CHALLENGE_REASON_UNMEASURED, "", false, false)
	})
}

// Test flow:
//  1. Submit a non-streaming request with a six-byte stop and an eight-token service allowance.
//  2. Check equality and excess for four content bytes, the request cap and the forwarded prompt.
//  3. Compare the signed claim and bound in the trigger with the expected values.
//  4. Compare a delivered delta and restated arguments with the same attempt after a failed HTTP write.
func TestGatewayChecksTheByteBoundOfThePreparedRequest(t *testing.T) {
	const competingEvents = `data: {"choices":[{"index":0,"message":{"content":"not delivered"},"delta":{"content":"stub","reasoning":"é"}},{"index":1,"delta":{"content":"ignore"}}]}` + "\n\n" +
		`data: {"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"type":"function","id":"query","function":{"name":"find","arguments":"{\"a\":1}"}}]}}]}` + "\n\n" +
		`data: {"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":"{\"a\":1}"}}]},"finish_reason":"tool_calls"}]}` + "\n\n"
	for _, testCase := range []struct {
		name             string
		maxTokens, claim uint64
		inputAboveBytes  bool
		events           string
		failWrite        bool
		want             types.UsageChallengeReason
		bound            uint64
	}{
		{name: "at the stop adjusted bound", maxTokens: 64, claim: 36},
		{name: "above the stop adjusted bound", maxTokens: 64, claim: 37, want: types.UsageChallengeReason_USAGE_CHALLENGE_REASON_OUTPUT_ABOVE_BYTES, bound: 36},
		{name: "above the request cap", maxTokens: 30, claim: 31, want: types.UsageChallengeReason_USAGE_CHALLENGE_REASON_OUTPUT_ABOVE_BYTES, bound: 30},
		{name: "above the input bound", maxTokens: 64, claim: 36, inputAboveBytes: true, want: types.UsageChallengeReason_USAGE_CHALLENGE_REASON_INPUT_ABOVE_BYTES},
		{name: "delivered fold replaces the message and repeated arguments", events: competingEvents, maxTokens: 256, claim: 131, want: types.UsageChallengeReason_USAGE_CHALLENGE_REASON_OUTPUT_ABOVE_BYTES, bound: 96},
		{name: "failed write keeps the stream measurement", events: competingEvents, failWrite: true, maxTokens: 256, claim: 131, want: types.UsageChallengeReason_USAGE_CHALLENGE_REASON_OUTPUT_ABOVE_BYTES, bound: 130},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				body := fmt.Appendf(nil, `{"model":"deepseek-ai/DeepSeek-V4-Flash-0731","messages":[{"role":"user","content":"hello"}],"stream":false,"stop":[".","停止"],"max_tokens":%d}`, testCase.maxTokens)
				normalized, err := filters.NormalizeRequest(body, filters.Options{})
				require.NoError(t, err)
				require.False(t, normalized.ClientStream)
				require.Equal(t, testCase.maxTokens, normalized.MaxTokens)
				inputClaim := uint64(80)
				if testCase.inputAboveBytes {
					inputClaim = 2*(uint64(len(normalized.Body))+128) + 1
				}
				allowance, known := types.UsageAllowanceFor(normalized.Model)
				require.True(t, known)
				event := runUsageChallengeHTTP(t, &usageClientRequest{body, normalized, allowance, testCase.failWrite}, inputClaim, testCase.claim, testCase.events, testCase.want)
				require.Equal(t, testCase.want, event.Reason)
				var claim, bound uint64
				switch testCase.want {
				case types.UsageChallengeReason_USAGE_CHALLENGE_REASON_OUTPUT_ABOVE_BYTES:
					claim, bound = testCase.claim, testCase.bound
				case types.UsageChallengeReason_USAGE_CHALLENGE_REASON_INPUT_ABOVE_BYTES:
					claim, bound = inputClaim, inputClaim-1
				}
				require.Equal(t, claim, event.ClaimedTokens, "signed token claim in the opening event")
				require.Equal(t, bound, event.TokenBound, "compared token bound in the opening event")
			})
		})
	}
}

// Test flow:
//  1. Send one forty-byte completion and the terminator through the streaming HTTP writer.
//  2. Check the delivered delta and the signed claims at and above the bound including eight service tokens.
func TestGatewayBoundsAWholeReplyOnAStreamingRequest(t *testing.T) {
	const wholeReply = `data: {"choices":[{"index":0,"message":{"role":"assistant","content":"forty bytes of text in one whole message"},"finish_reason":"stop"}]}` + "\n\n"
	const bound = 96
	for _, testCase := range []struct {
		name  string
		claim uint64
		want  types.UsageChallengeReason
	}{
		{name: "at the bound", claim: bound},
		{name: "above the bound", claim: bound + 1, want: types.UsageChallengeReason_USAGE_CHALLENGE_REASON_OUTPUT_ABOVE_BYTES},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				body := []byte(`{"model":"deepseek-ai/DeepSeek-V4-Flash-0731","messages":[{"role":"user","content":"hello"}],"stream":true,"max_tokens":512}`)
				normalized, err := filters.NormalizeRequest(body, filters.Options{})
				require.NoError(t, err)
				allowance, known := types.UsageAllowanceFor(normalized.Model)
				require.True(t, known)
				event := runUsageChallengeHTTP(t, &usageClientRequest{body, normalized, allowance, false}, 80, testCase.claim, wholeReply, testCase.want)
				require.Equal(t, testCase.want, event.Reason)
				if testCase.want != types.UsageChallengeReason_USAGE_CHALLENGE_REASON_UNSPECIFIED {
					require.Equal(t, uint64(bound), event.TokenBound, "compared token bound in the opening event")
				}
			})
		})
	}
}

// Test flow:
//  1. Publish a serving session with a chain allowance or an unavailable allowance.
//  2. Send a chat request through the HTTP handler and compare the trigger with the signed opening.
//  3. Check that an unavailable allowance disables byte checks but keeps the request cap.
func TestGatewayAttemptUsesTheEscrowUsageAllowance(t *testing.T) {
	const outputAboveBytes = types.UsageChallengeReason_USAGE_CHALLENGE_REASON_OUTPUT_ABOVE_BYTES
	for _, testCase := range []struct {
		name             string
		model            string
		maxTokens, claim uint64
		allowance        types.UsageAllowance
		want             types.UsageChallengeReason
	}{
		{
			name: "registered model outside the built-in table", model: "registered-model",
			maxTokens: 64, claim: 37, want: outputAboveBytes,
			allowance: types.UsageAllowance{ServiceTokens: 8},
		},
		{name: "allowance unavailable ignores byte limits", model: "deepseek-ai/DeepSeek-V4-Flash-0731", maxTokens: 64, claim: 37},
		{name: "allowance unavailable keeps max_tokens", model: "deepseek-ai/DeepSeek-V4-Flash-0731", maxTokens: 30, claim: 31, want: outputAboveBytes},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				body := fmt.Appendf(nil, `{"model":%q,"messages":[{"role":"user","content":"hello"}],"stream":true,"stop":[".","停止"],"max_tokens":%d}`, testCase.model, testCase.maxTokens)
				normalized, err := filters.NormalizeRequest(body, filters.Options{})
				require.NoError(t, err)
				require.Equal(t, testCase.model, normalized.Model)
				inputClaim := 2*(uint64(len(normalized.Body))+128) + 1
				event := runUsageChallengeHTTP(t, &usageClientRequest{body, normalized, testCase.allowance, false}, inputClaim, testCase.claim, "", testCase.want)
				require.Equal(t, testCase.want, event.Reason)
			})
		})
	}
}

type usageClientRequest struct {
	body      []byte
	expected  filters.Result
	allowance types.UsageAllowance
	failWrite bool
}

type failedUsageReply struct{ *httptest.ResponseRecorder }

func (failedUsageReply) Write([]byte) (int, error) { return 0, io.ErrClosedPipe }

func runUsageChallengeAttemptWithClaim(t *testing.T, bound bool, inputClaim, outputClaim uint64, lastEvent string, wantReason types.UsageChallengeReason, recoverVersion string, warmupOnly, hasEmptyShadow bool) (trigger user.UsageChallengeEvent) {
	t.Helper()
	servedStream := inProcessUsageChallengeEvents + lastEvent + inProcessUsageChallengeDone
	const (
		escrowID = "usage-challenge"
		balance  = 1 << 30
		height   = 100
	)
	params := journalTestParams()
	model := params.Model
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	creator := testutil.MustGenerateKey(t)
	signers := []*signing.Secp256k1Signer{testutil.MustGenerateKey(t), testutil.MustGenerateKey(t), testutil.MustGenerateKey(t)}
	group := testutil.MakeGroup(signers)
	sessionConfig := testutil.DefaultConfig(len(group))
	verifier := signing.NewSecp256k1Verifier()
	oracle := host.StaticTipOracle(height)
	header, err := oracle.Latest(ctx)
	require.NoError(t, err)
	headerTimes := headertime.New()
	headerTimes.Observe(header, headertime.OriginChain, true)
	version := types.NormalizeVersion(recoverVersion)
	newMachine := func() *state.StateMachine {
		return statetest.MustStateMachine(t, escrowID, sessionConfig, group, balance, creator.Address(), verifier,
			state.WithVersion(version), state.WithHeaderTimes(headerTimes))
	}
	clients := make([]user.HostClient, len(group))
	hostMachines := make([]*state.StateMachine, len(group))
	servedPayload := make(chan host.InferencePayload, 1)
	answer := stub.NewInferenceEngine()
	answer.InputTokens = inputClaim
	answer.OutputTokens = outputClaim
	var emptyStream atomic.Bool
	if bound {
		lines := strings.Split(strings.TrimSpace(servedStream), "\n\n")
		answer.ResponseBody, err = json.Marshal(completionapi.SerializedStreamedResponse{Events: lines})
		require.NoError(t, err)
		sum := sha256.Sum256(answer.ResponseBody)
		answer.ResponseHash = sum[:]
		answer.ServedHash, err = stub.HashServedView(answer.ResponseBody)
		require.NoError(t, err)
	}
	var eventsOverride string
	if lastEvent != "" {
		eventsOverride = inProcessUsageChallengeEvents + lastEvent
	}
	for i, signer := range signers {
		hostMachine := newMachine()
		hostNode, err := host.NewHost(hostMachine, signer, answer, escrowID, group, nil,
			host.WithGrace(100), host.WithChainOracle(oracle))
		require.NoError(t, err)
		t.Cleanup(hostNode.Close)
		hostMachines[i] = hostMachine
		clients[i] = hashingInProcessClient{InProcessClient: user.InProcessClient{Host: hostNode}, servedPayload: servedPayload, events: eventsOverride, emptyStream: &emptyStream}
	}
	var machine *state.StateMachine
	var store *storage.SQLite
	var storeDir string
	var closeSessionOrStore func() error
	t.Cleanup(func() {
		if closeSessionOrStore != nil {
			require.NoError(t, closeSessionOrStore())
		}
	})
	sessionOpts := []user.SessionOption{user.WithDisableHeightSyncHeartbeat(true)}
	if recoverVersion == "" {
		machine = newMachine()
	} else {
		storeDir = t.TempDir()
		store, err = storage.NewSQLite(storeDir)
		require.NoError(t, err)
		closeSessionOrStore = store.Close
		require.NoError(t, store.CreateSession(storage.CreateSessionParams{
			EscrowID: escrowID, Version: version, CreatorAddr: creator.Address(), Config: sessionConfig, Group: group, InitialBalance: balance,
		}))
		machine, err = state.NewStateMachine(escrowID, sessionConfig, group, balance, creator.Address(), verifier,
			store, state.WithVersion(version), state.WithHeaderTimes(headerTimes))
		require.NoError(t, err)
		sessionOpts = append(sessionOpts, user.WithStorage(store))
	}
	session, err := user.NewSession(machine, creator, escrowID, group, clients, verifier, sessionOpts...)
	require.NoError(t, err)
	closeSessionOrStore = session.Close
	require.NoError(t, session.DriveTimeoutFloor(ctx))
	if recoverVersion != "" {
		before := machine.ExportState()
		require.Positive(t, before.LatestNonce)
		closeSessionOrStore = nil
		require.NoError(t, session.Close())
		store, err = storage.NewSQLite(storeDir)
		require.NoError(t, err)
		closeSessionOrStore = store.Close
		session, machine, err = user.RecoverSession(store, creator, verifier, escrowID, version, group, clients,
			state.WithHeaderTimes(headerTimes))
		require.NoError(t, err)
		closeSessionOrStore = session.Close
		require.Equal(t, version, machine.ProtocolVersion())
		require.Equal(t, before, machine.ExportState())
		session.SetDisableHeightSyncHeartbeat(true)
		session.SetQuietSettleDelay(time.Hour)
	}
	floor, err := machine.TimeoutFloorMs()
	require.NoError(t, err)
	require.Equal(t, header.Time.UnixMilli(), floor)
	wantNonce := session.Nonce() + 1

	configuration := config.Defaults()
	configuration.Engine.MaxAttemptsPerRequest = 1
	configuration.Scheduler.WarmNewEscrows = warmupOnly
	settings := config.NewHolder(&configuration)
	participants := limits.NewParticipantLimiter(limits.ParticipantConfigFromConfig(&configuration), time.Now)
	capacity := limits.NewCapacity(func(string, string) bool { return true })
	hosts := perf.NewTracker(settings, time.Now)
	snapshots := usageChallengeSnapshots{}
	finishes := &finishNotice{}
	var bindings []user.ServedBinding
	schedule := timeouts.New(timeouts.Config{})
	var reportUsageChallenge func(user.UsageChallengeEvent)
	var telemetry *metrics.Metrics
	var logs *logcapture.Recorder
	var events *journal.Journal
	if version == "v6" || version == "v6.1" {
		telemetry, logs = metrics.New(), &logcapture.Recorder{}
		events = journal.New(journal.Settings{Lines: logs})
		t.Cleanup(func() { require.NoError(t, events.Close()) })
		observer := usageChallengeObservations{
			recorder: metrics.NewUsageChallengeRecorder(telemetry),
			bindings: metrics.NewServedBindingRecorder(telemetry),
			events:   events,
		}
		reportUsageChallenge = observer.report
	}
	triggers := make(chan user.UsageChallengeEvent, 1)
	defer func() {
		select {
		case trigger = <-triggers:
		default:
		}
	}()
	escrows := registry.New(registry.Deps{
		ServingSessions: opening(registry.NewSessionHandle(session, machine)),
		Membership:      capacity,
		Timeouts:        schedule,
		UsageChallenges: func(event user.UsageChallengeEvent) {
			if event.Stage == user.UsageChallengeTriggered && event.Nonce == wantNonce {
				select {
				case triggers <- event:
				default:
				}
			}
			if reportUsageChallenge != nil {
				reportUsageChallenge(event)
			}
		},
		ServedBindings: func(id, _, _ string, nonce uint64, verdict user.ServedBinding) {
			finishes.OnFinishApplied(id, nonce)
			if nonce == wantNonce {
				bindings = append(bindings, verdict)
			}
		},
	})
	t.Cleanup(func() { require.NoError(t, escrows.Close()) })
	escrows.ShareChainMaxNonce(snapshots.Snapshot().MaxNonce)
	require.NoError(t, escrows.Add(ctx, escrowID, model))
	closeSessionOrStore = nil
	if warmupOnly {
		checkWarmupProbeKeepsPayment(t, ctx, settings, escrows, session, escrowID, model, answer.InputTokens+answer.OutputTokens)
		return
	}
	races := newUsageChallengeEngine(t, escrows, capacity, participants, hosts, snapshots, settings, finishes)

	var stream bytes.Buffer
	finished := make(chan struct{})
	params.StartedAt = time.Now().Unix()
	params.Stream = true
	outcome, err := races.Run(ctx, engine.Request{
		RequestID: "challenge-stream", Model: model, Escrow: escrowID, InputTokens: params.InputLength,
		OutputTokens: params.MaxTokens, ClientStream: true, Params: params, OnFinished: func() { close(finished) },
	}, &stream)
	require.NoError(t, err)
	require.True(t, outcome.Succeeded)
	require.Len(t, outcome.Attempts, 1)
	require.Equal(t, wantNonce, outcome.WinnerNonce)
	require.Equal(t, servedStream, stream.String())
	select {
	case <-finished:
	case <-ctx.Done():
		require.FailNow(t, "the engine did not finish releasing the attempt")
	}

	require.NoError(t, session.DrainUnpinnedPending(ctx))
	if reportUsageChallenge != nil {
		require.Equal(t, []user.ServedBinding{user.ServedBindingMismatch}, bindings)
		due, applied, failed := schedule.Flush(ctx, escrowID, 0)
		require.Zero(t, due)
		require.Zero(t, applied)
		require.Zero(t, failed)
		require.False(t, escrows.IsBusy(escrowID))
		records, err := store.GetDiffs(escrowID, wantNonce, session.Nonce())
		require.NoError(t, err)
		require.NotEmpty(t, records)
		for _, record := range records {
			for _, tx := range record.Txs {
				require.Nil(t, tx.GetUsageChallenge())
				require.Nil(t, tx.GetUsageChallengeVote())
				require.Nil(t, tx.GetUsageChallengeVotes())
			}
		}
		record, live := machine.Inference(wantNonce)
		require.True(t, live)
		require.False(t, record.UsageChallenged)
		require.Equal(t, types.StatusFinished, record.Status)
		require.Positive(t, record.ActualCost)
		for slot, stats := range machine.ExportState().HostStats {
			want := types.HostStats{}
			if slot == record.ExecutorSlot {
				want.Finished = 1
				want.Cost = record.ActualCost
			}
			require.Equal(t, want, *stats, "slot %d", slot)
		}
		events.Flush()
		entries := logs.All()
		require.Len(t, entries, 2)
		require.Equal(t, "usage challenge opening", entries[1].Msg)
		require.Equal(t, []any{"escrow", escrowID, "nonce", wantNonce, "reason", "stream_unbound", "action", "skipped", "outcome", "version_unsupported"}, entries[1].Fields)
		const expected = `
# HELP devshard_gateway_usage_challenge_openings_total Gateway usage challenge opening events by reason, stage and outcome.
# TYPE devshard_gateway_usage_challenge_openings_total counter
devshard_gateway_usage_challenge_openings_total{outcome="",reason="stream_unbound",stage="triggered"} 1
devshard_gateway_usage_challenge_openings_total{outcome="version_unsupported",reason="stream_unbound",stage="skipped"} 1
`
		require.NoError(t, promtest.GatherAndCompare(telemetry.Registry(), strings.NewReader(expected), "devshard_gateway_usage_challenge_openings_total"))
		return
	}
	var openings []types.Diff
	diffs := session.Diffs()
	if recoverVersion != "" {
		diffs, err = session.DiffsAbove(wantNonce - 1)
		require.NoError(t, err)
	}
	for _, diff := range diffs {
		for _, tx := range diff.Txs {
			if open := tx.GetUsageChallenge(); open != nil {
				require.Equal(t, outcome.WinnerNonce, open.InferenceId)
				require.Equal(t, wantReason, open.Reason)
				openings = append(openings, diff)
			}
		}
	}
	if bound {
		require.Equal(t, []user.ServedBinding{user.ServedBindingBound}, bindings)
	} else {
		require.Equal(t, []user.ServedBinding{user.ServedBindingMismatch}, bindings)
	}
	if wantReason == 0 {
		require.Empty(t, openings)
		return
	}
	require.Len(t, openings, 1, "signed openings for %s", wantReason)
	require.NotEmpty(t, openings[0].UserSig)
	for _, hostMachine := range hostMachines {
		record, live := hostMachine.GetInference(outcome.WinnerNonce)
		if !live || !record.UsageChallenged {
			continue
		}
		require.Zero(t, record.UsageChallengeClosure)
		require.Equal(t, types.StatusFinished, record.Status)
		require.Equal(t, wantReason, record.UsageChallengeReason)
		var verifiers []string
		for _, slot := range group {
			if slot.SlotID != record.ExecutorSlot {
				verifiers = append(verifiers, slot.ValidatorAddress)
			}
		}
		require.ElementsMatch(t, verifiers, record.UsageChallengeQueue)
		if !bound {
			emptyStream.Store(hasEmptyShadow)
			checkShadowProbeDoesNotOpenUsageChallenge(t, ctx, escrows, session, escrowID, params,
				hasEmptyShadow, answer.InputTokens+answer.OutputTokens)
		}
		return
	}
	require.FailNow(t, "no host applied the signed opening")
	return
}

func runUsageChallengeHTTP(t *testing.T, request *usageClientRequest, inputClaim, outputClaim uint64, eventsOverride string, wantReason types.UsageChallengeReason) (trigger user.UsageChallengeEvent) {
	t.Helper()
	servedStream := inProcessUsageChallengeEvents + inProcessUsageChallengeDone
	if eventsOverride != "" {
		servedStream = eventsOverride + inProcessUsageChallengeDone
	}
	const height = 100
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	fixture := newHeaderTimeFixture(t)
	model := request.expected.Model
	fixture.rows[0].Model = model
	fixture.chain.escrow.EpochID = 1
	escrowID, balance := headerTimeEscrowID, uint64(headerTimeEscrowAmount)
	creator, signers := fixture.user, fixture.hosts
	group := testutil.MakeGroup(signers)
	sessionConfig := bridge.SessionConfigAtBind(len(group), &fixture.chain.escrow)
	verifier := signing.NewSecp256k1Verifier()
	oracle := host.StaticTipOracle(height)
	header, err := oracle.Latest(ctx)
	require.NoError(t, err)
	headerTimes := headertime.New()
	headerTimes.Observe(header, headertime.OriginChain, true)
	version := types.NormalizeVersion("")
	newMachine := func() *state.StateMachine {
		return statetest.MustStateMachine(t, escrowID, sessionConfig, group, balance, creator.Address(), verifier,
			state.WithVersion(version), state.WithHeaderTimes(headerTimes))
	}
	clients := make([]user.HostClient, len(group))
	hostMachines := make([]*state.StateMachine, len(group))
	servedPayload := make(chan host.InferencePayload, 1)
	answer := stub.NewInferenceEngine()
	answer.InputTokens = inputClaim
	answer.OutputTokens = outputClaim
	var emptyStream atomic.Bool
	lines := strings.Split(strings.TrimSpace(servedStream), "\n\n")
	answer.ResponseBody, err = json.Marshal(completionapi.SerializedStreamedResponse{Events: lines})
	require.NoError(t, err)
	sum := sha256.Sum256(answer.ResponseBody)
	answer.ResponseHash = sum[:]
	answer.ServedHash, err = stub.HashServedView(answer.ResponseBody)
	require.NoError(t, err)
	for i, signer := range signers {
		hostMachine := newMachine()
		hostNode, err := host.NewHost(hostMachine, signer, answer, escrowID, group, nil,
			host.WithGrace(100), host.WithChainOracle(oracle))
		require.NoError(t, err)
		t.Cleanup(hostNode.Close)
		hostMachines[i] = hostMachine
		clients[i] = hashingInProcessClient{InProcessClient: user.InProcessClient{Host: hostNode}, servedPayload: servedPayload, events: eventsOverride, emptyStream: &emptyStream}
	}
	allowanceChain := &servingAllowanceChain{settledChain: fixture.chain, replies: []allowanceReply{{value: request.allowance}}}
	open := servingSessions(fixture.rows, fixture.storageRoot, allowanceChain, config.HeightSync{}, nil, headerTimes, nil, "/devshard/v7", nil, nil)
	factory := func(ctx context.Context, id string) (registry.EscrowSession, error) {
		handle, err := open(ctx, id)
		if err != nil {
			return nil, err
		}
		serving := handle.UserSession()
		serving.SetDisableHeightSyncHeartbeat(true)
		serving.SetQuietSettleDelay(time.Hour)
		copy(serving.Clients(), clients)
		return handle, nil
	}
	var wantNonce uint64

	configuration := config.Defaults()
	configuration.Engine.MaxAttemptsPerRequest = 1
	configuration.Limits.Access = config.ModelAccessOpen
	configuration.Scheduler.WarmNewEscrows = false
	settings := config.NewHolder(&configuration)
	participants := limits.NewParticipantLimiter(limits.ParticipantConfigFromConfig(&configuration), time.Now)
	capacity := limits.NewCapacity(func(string, string) bool { return true })
	hosts := perf.NewTracker(settings, time.Now)
	snapshots := usageChallengeSnapshots{}
	finishes := &finishNotice{}
	var bindings []user.ServedBinding
	schedule := timeouts.New(timeouts.Config{})
	triggers := make(chan user.UsageChallengeEvent, 1)
	defer func() {
		select {
		case trigger = <-triggers:
		default:
		}
	}()
	escrows := registry.New(registry.Deps{
		ServingSessions: factory,
		Membership:      capacity,
		Timeouts:        schedule,
		UsageChallenges: func(event user.UsageChallengeEvent) {
			if event.Stage == user.UsageChallengeTriggered && event.Nonce == wantNonce {
				select {
				case triggers <- event:
				default:
				}
			}
		},
		ServedBindings: func(id, _, _ string, nonce uint64, verdict user.ServedBinding) {
			finishes.OnFinishApplied(id, nonce)
			if nonce == wantNonce {
				bindings = append(bindings, verdict)
			}
		},
	})
	t.Cleanup(func() { require.NoError(t, escrows.Close()) })
	escrows.ShareChainMaxNonce(snapshots.Snapshot().MaxNonce)
	require.NoError(t, escrows.Add(ctx, escrowID, model))
	handle, published := escrows.RoutableSession(escrowID)
	require.True(t, published)
	require.Len(t, allowanceChain.attempts, 1)
	require.Equal(t, model, allowanceChain.attempts[0].model)
	require.Equal(t, fixture.chain.escrow.EpochID, allowanceChain.attempts[0].epoch)
	session := handle.UserSession()
	machine := session.StateMachine()
	require.NoError(t, session.DriveTimeoutFloor(ctx))
	floor, err := machine.TimeoutFloorMs()
	require.NoError(t, err)
	require.Equal(t, header.Time.UnixMilli(), floor)
	wantNonce = session.Nonce() + 1
	races := newUsageChallengeEngine(t, escrows, capacity, participants, hosts, snapshots, settings, finishes)

	snapshot := cachePollSnapshot{chain.PhaseSnapshot{EpochIndex: fixture.chain.escrow.EpochID, EpochPhase: chain.EpochPhaseInference, MaxNonce: snapshots.Snapshot().MaxNonce, LastHealthyAt: time.Now()}}
	server := newCachePollServer(t, t.TempDir(), settings, snapshot, escrows, races)
	chat := httptest.NewRequestWithContext(ctx, http.MethodPost, "/v1/chat/completions", bytes.NewReader(request.body))
	chat.Header.Set("Content-Type", "application/json")
	reply := httptest.NewRecorder()
	var writer http.ResponseWriter = reply
	if request.failWrite {
		writer = failedUsageReply{reply}
	}
	server.Handler().ServeHTTP(writer, chat)
	synctest.Wait()
	require.Equal(t, http.StatusOK, reply.Code, reply.Body.String())
	require.Equal(t, escrowID, reply.Header().Get(api.EscrowHeader))
	switch {
	case request.failWrite:
		require.Empty(t, reply.Body.Bytes())
	case eventsOverride != "" && !request.expected.ClientStream:
		var body struct {
			Choices []struct {
				Message json.RawMessage `json:"message"`
			} `json:"choices"`
		}
		require.NoError(t, json.Unmarshal(reply.Body.Bytes(), &body))
		require.Len(t, body.Choices, 2)
		require.JSONEq(t, `{"role":"assistant","content":"stub","reasoning":"é","tool_calls":[{"type":"function","id":"query","function":{"name":"find","arguments":"{\"a\":1}"}}]}`, string(body.Choices[0].Message))
	case eventsOverride != "":
		var content strings.Builder
		filters.EachSSEDataPayload(reply.Body.Bytes(), func(payload []byte) bool {
			var event completionapi.Response
			require.NoError(t, json.Unmarshal(payload, &event))
			for _, choice := range event.Choices {
				require.Nil(t, choice.Message)
				if choice.Delta != nil && choice.Delta.Content != nil {
					content.WriteString(*choice.Delta.Content)
				}
			}
			return false
		})
		require.Equal(t, "forty bytes of text in one whole message", content.String())
		require.True(t, filters.HasSSEDone(reply.Body.Bytes()))
	default:
		require.Contains(t, reply.Body.String(), "stub")
	}

	require.NoError(t, session.DrainUnpinnedPending(ctx))
	record, live := machine.GetInference(wantNonce)
	require.True(t, live)
	require.Len(t, servedPayload, 1)
	sent := <-servedPayload
	require.Equal(t, request.expected.Body, sent.Prompt)
	effectiveLimit, err := completionapi.EffectiveMaxTokens(sent.Prompt)
	require.NoError(t, err)
	require.Equal(t, sent.MaxTokens, record.MaxTokens)
	require.Equal(t, effectiveLimit, record.MaxTokens, "the ML request and Start use the same max_tokens")
	require.Equal(t, uint64(len(sent.Prompt)), record.InputLength)
	require.Equal(t, inputClaim, record.InputTokens)
	require.Equal(t, outputClaim, record.OutputTokens)
	require.Equal(t, min(record.ReservedCost, (inputClaim+outputClaim)*sessionConfig.TokenPrice), record.ActualCost)
	var openings []types.Diff
	diffs, err := session.DiffsAbove(wantNonce - 1)
	require.NoError(t, err)
	for _, diff := range diffs {
		for _, tx := range diff.Txs {
			if open := tx.GetUsageChallenge(); open != nil {
				require.Equal(t, wantNonce, open.InferenceId)
				require.Equal(t, wantReason, open.Reason)
				openings = append(openings, diff)
			}
		}
	}
	require.Equal(t, []user.ServedBinding{user.ServedBindingBound}, bindings)
	if wantReason == types.UsageChallengeReason_USAGE_CHALLENGE_REASON_UNSPECIFIED {
		require.Empty(t, openings)
		return
	}
	require.Len(t, openings, 1, "signed openings for %s", wantReason)
	require.NotEmpty(t, openings[0].UserSig)
	for _, hostMachine := range hostMachines {
		record, live := hostMachine.GetInference(wantNonce)
		if !live || !record.UsageChallenged {
			continue
		}
		require.Zero(t, record.UsageChallengeClosure)
		require.Equal(t, types.StatusFinished, record.Status)
		require.Equal(t, wantReason, record.UsageChallengeReason)
		var verifiers []string
		for _, slot := range group {
			if slot.SlotID != record.ExecutorSlot {
				verifiers = append(verifiers, slot.ValidatorAddress)
			}
		}
		require.ElementsMatch(t, verifiers, record.UsageChallengeQueue)
		return
	}
	require.FailNow(t, "no host applied the signed opening")
	return
}

func newUsageChallengeEngine(t *testing.T, escrows *registry.Registry, capacity *limits.Capacity, participants *limits.ParticipantLimiter, hosts *perf.Tracker, snapshots usageChallengeSnapshots, settings *config.Holder, finishes *finishNotice) *engine.Engine {
	t.Helper()
	router, err := scheduler.NewScheduler(scheduler.Deps{
		Escrows: escrows, Capacity: capacity, Limiter: participants, Perf: hosts, Snapshots: snapshots, Config: settings,
	})
	require.NoError(t, err)
	t.Cleanup(router.Stop)
	races, err := engine.NewEngine(engine.Deps{
		Picker: router, Targets: api.NewSessions(escrows), Windows: participants, Perf: hosts, Snapshots: snapshots, Config: settings,
	})
	require.NoError(t, err)
	finishes.attach(races)
	t.Cleanup(races.Stop)
	return races
}

type shadowProbeResult chan shadow.Result

func (c shadowProbeResult) ShadowProbed(result shadow.Result) { c <- result }

func checkShadowProbeDoesNotOpenUsageChallenge(t *testing.T, ctx context.Context, escrows *registry.Registry, session *user.Session, escrowID string, params user.InferenceParams, empty bool, tokens uint64) {
	t.Helper()
	prepared, err := session.PrepareInference(ctx, params)
	require.NoError(t, err)
	before := session.StateMachine().ExportState()
	probe := shadow.New(time.Now, nil)
	results := make(shadowProbeResult, 1)
	probe.Bind(shadow.Binding{Escrows: escrows, Lifetime: ctx, Outcomes: results, HardTimeout: func() time.Duration { return time.Second }})
	t.Cleanup(probe.Stop)
	require.True(t, probe.Probe(scheduler.ProbeRequest{
		Assignment: scheduler.Assignment{Escrow: escrowID, Host: session.HostParticipantKeyList()[prepared.HostIdx()], Nonce: prepared},
		Model:      params.Model, Params: params,
	}))
	select {
	case result := <-results:
		require.NoError(t, result.Err)
		require.Equal(t, shadow.OutcomeServed, result.Outcome)
		require.Equal(t, !empty, result.Streamed)
	case <-ctx.Done():
		require.FailNow(t, "the shadow probe did not finish")
	}
	checkProbeFinishPayment(t, ctx, session, prepared.Nonce(), before, tokens)
}

type usageWarmupResult struct {
	nonce  uint64
	served bool
	err    error
}

type usageWarmupNotice chan usageWarmupResult

func (c usageWarmupNotice) WarmupFoundNoNonce(_ string, err error) {
	c <- usageWarmupResult{err: err}
}

func (c usageWarmupNotice) EscrowWarmed(_, _ string, nonce uint64, served bool, err error) {
	c <- usageWarmupResult{nonce: nonce, served: served, err: err}
}

func (usageWarmupNotice) WarmupLedgerOpenFailed(string, error) {}
func (usageWarmupNotice) WarmupVoted(string, uint64, engine.TimeoutAction, engine.TimeoutReason) {
}

func checkWarmupProbeKeepsPayment(t *testing.T, ctx context.Context, settings *config.Holder, escrows *registry.Registry, session *user.Session, escrowID, model string, tokens uint64) {
	t.Helper()
	before := session.StateMachine().ExportState()
	prober := warmup.New(settings, nil, usageChallengeSnapshots{}, time.Now)
	require.NotNil(t, prober)
	t.Cleanup(prober.Stop)
	prober.Serve(escrows)
	notice := make(usageWarmupNotice, 1)
	prober.SetNarrator(notice)
	prober.Start(ctx)
	prober.EscrowPublished(escrowID, model)
	select {
	case result := <-notice:
		require.NoError(t, result.err)
		require.True(t, result.served)
		require.Positive(t, result.nonce)
		checkProbeFinishPayment(t, ctx, session, result.nonce, before, tokens)
	case <-ctx.Done():
		require.FailNow(t, "the warmup probe did not finish")
	}
}

func checkProbeFinishPayment(t *testing.T, ctx context.Context, session *user.Session, nonce uint64, before *types.EscrowState, tokens uint64) {
	t.Helper()
	require.NoError(t, session.DrainUnpinnedPending(ctx))
	after := session.StateMachine().ExportState()
	record := after.Inferences[nonce]
	require.NotNil(t, record)
	require.Equal(t, types.StatusFinished, record.Status)
	require.False(t, record.UsageChallenged)
	cost := min(record.ReservedCost, tokens*before.Config.TokenPrice)
	require.Positive(t, cost)
	require.Equal(t, cost, record.ActualCost)
	var previous types.HostStats
	if stats := before.HostStats[record.ExecutorSlot]; stats != nil {
		previous = *stats
	}
	paid := after.HostStats[record.ExecutorSlot]
	require.NotNil(t, paid)
	require.Equal(t, previous.Cost+cost, paid.Cost)
	require.Equal(t, previous.Finished+1, paid.Finished)

	var finishes int
	for _, diff := range session.Diffs() {
		for _, tx := range diff.Txs {
			if finish := tx.GetFinishInference(); finish != nil && finish.InferenceId == nonce {
				require.NotEmpty(t, diff.UserSig)
				require.NotEmpty(t, finish.ProposerSig)
				require.Equal(t, tokens, finish.InputTokens+finish.OutputTokens)
				finishes++
			}
			if dispute := tx.GetUsageChallenge(); dispute != nil {
				require.NotEqual(t, nonce, dispute.InferenceId)
			}
		}
	}
	require.Equal(t, 1, finishes)
}
