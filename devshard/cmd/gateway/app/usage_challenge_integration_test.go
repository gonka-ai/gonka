package app

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	commonchain "common/chain"
	"common/completionapi"
	"common/httpguard"
	"common/nodemanager"
	nodemanagerpb "common/nodemanager/gen"
	"common/storage/payloads"
	promtest "github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"

	"devshard/chainoracle/blocks/headertime"
	"devshard/cmd/devshardd/inference"
	"devshard/cmd/gateway/api"
	"devshard/cmd/gateway/chain"
	"devshard/cmd/gateway/config"
	"devshard/cmd/gateway/engine"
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
	"devshard/transport"
	"devshard/types"
	"devshard/user"
)

type usageChallengeSnapshots struct{}

func (usageChallengeSnapshots) Snapshot() chain.PhaseSnapshot {
	return chain.PhaseSnapshot{EpochPhase: chain.EpochPhaseInference, MaxNonce: 10_000}
}

type usageErrorMLNode struct {
	nodemanagerpb.NodeManagerClient
	endpoint string
}

func (n usageErrorMLNode) AcquireMLNode(context.Context, *nodemanagerpb.AcquireMLNodeRequest, ...grpc.CallOption) (*nodemanagerpb.AcquireMLNodeResponse, error) {
	return &nodemanagerpb.AcquireMLNodeResponse{Endpoint: n.endpoint, NodeId: "ml-node", LockId: "lock"}, nil
}

func (usageErrorMLNode) ReleaseMLNode(context.Context, *nodemanagerpb.ReleaseMLNodeRequest, ...grpc.CallOption) (*nodemanagerpb.ReleaseMLNodeResponse, error) {
	return &nodemanagerpb.ReleaseMLNodeResponse{}, nil
}

type usageErrorChainParams struct{}

func (usageErrorChainParams) LogprobsMode() string { return "" }

type usageErrorStreamClient struct {
	*transport.RPCClient
	session        *user.Session
	slot           int
	tamper         bool
	finishFirst    bool
	finishWasEarly atomic.Bool
	missVotes      atomic.Int32
}

func (c *usageErrorStreamClient) Send(ctx context.Context, req host.HostRequest, stream io.Writer, receipt func(*host.HostResponse)) (*host.HostResponse, error) {
	if req.Payload == nil || stream == nil {
		return c.RPCClient.Send(ctx, req, stream, receipt)
	}
	var body bytes.Buffer
	reply, err := c.RPCClient.Send(ctx, req, &body, receipt)
	if err != nil {
		return reply, err
	}
	if c.finishFirst {
		if err := c.session.ProcessResponse(c.slot, reply, req.Nonce); err != nil {
			return reply, err
		}
		if err := c.session.SendPendingDiff(ctx); err != nil {
			return reply, err
		}
	}
	c.finishWasEarly.Store(c.session.IsNonceCanonicalFinished(req.Nonce))
	received := body.String()
	if c.tamper {
		received = strings.Replace(received, "ML node failed", "different error", 1)
		hasher := completionapi.NewReceivedResponseHasher()
		for line := range strings.SplitSeq(received, "\n") {
			hasher.Add(line)
		}
		reply.ReceivedResponseHashes = hasher.Sums()
	}
	_, err = io.WriteString(stream, received)
	return reply, err
}

func (c *usageErrorStreamClient) VerifyErrorMiss(ctx context.Context, nonce uint64, diffs []types.Diff, artifacts host.TimeoutArtifacts) (bool, []byte, uint32, []*types.DevshardTx, string, error) {
	c.missVotes.Add(1)
	return c.RPCClient.VerifyErrorMiss(ctx, nonce, diffs, artifacts)
}

func TestGatewayUsageChallengeBindsTheExecutorErrorInEitherFinishOrder(t *testing.T) {
	httpguard.SetAllowPrivate(true)
	t.Cleanup(func() { httpguard.SetAllowPrivate(false) })
	for _, order := range []struct {
		name        string
		finishFirst bool
	}{
		{name: "Finish after attempt"},
		{name: "Finish before attempt", finishFirst: true},
	} {
		t.Run(order.name, func(t *testing.T) {
			t.Run("bound error", func(t *testing.T) { testGatewayUsageChallengeExecutorError(t, order.finishFirst, false) })
			t.Run("altered error", func(t *testing.T) { testGatewayUsageChallengeExecutorError(t, order.finishFirst, true) })
		})
	}
}

func testGatewayUsageChallengeExecutorError(t *testing.T, finishFirst, tamper bool) {
	t.Helper()
	const balance, model = 1 << 20, "llama"
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	ml := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: {\"choices\":[],\"usage\":{\"prompt_tokens\":1,\"completion_tokens\":1}}\n\n"+
			"data: {\"error\":{\"message\":\"ML node failed\",\"type\":\"InternalServerError\",\"code\":500}}\n\ndata: [DONE]\n\n")
	}))
	t.Cleanup(ml.Close)
	owner := testutil.MustGenerateKey(t)
	signers := []*signing.Secp256k1Signer{testutil.MustGenerateKey(t), testutil.MustGenerateKey(t), testutil.MustGenerateKey(t)}
	group := testutil.MakeGroup(signers)
	cfg := testutil.DefaultConfig(len(group))
	cfg.InferenceSealGraceNonces = 64
	verifier := signing.NewSecp256k1Verifier()
	oracle := host.StaticTipOracle(100)
	header, err := oracle.Latest(ctx)
	require.NoError(t, err)
	times := headertime.New()
	times.Observe(header, headertime.OriginChain, true)
	newReplica := func() (*state.StateMachine, *storage.Memory) {
		db := storage.NewMemory()
		require.NoError(t, db.CreateSession(storage.CreateSessionParams{
			EscrowID: pollRPCEscrow, Version: "v7", Config: cfg, Group: group, CreatorAddr: owner.Address(), InitialBalance: balance,
		}))
		machine, err := state.NewStateMachine(pollRPCEscrow, cfg, group, balance, owner.Address(), verifier, db,
			state.WithVersion("v7"), state.WithHeaderTimes(times))
		require.NoError(t, err)
		return machine, db
	}
	clients := make([]user.HostClient, len(group))
	for slot, signer := range signers {
		replica, db := newReplica()
		phase := &commonchain.Phase{}
		phase.SetEpoch(1)
		executor := inference.NewEngine(nodemanager.ClientForTest(usageErrorMLNode{endpoint: ml.URL}), nil, nil,
			payloads.NewFileStorage(t.TempDir()), usageErrorChainParams{}, phase, false, nil)
		node, err := host.NewHost(replica, signer, executor, pollRPCEscrow, group, nil,
			host.WithGrace(100), host.WithChainOracle(oracle), host.WithStorage(db))
		require.NoError(t, err)
		t.Cleanup(node.Close)
		server, err := transport.NewServer(node, db, verifier, owner.Address())
		require.NoError(t, err)
		client := pollRPCClient(t, server, owner)
		require.NoError(t, client.WaitReady(ctx))
		clients[slot] = &usageErrorStreamClient{RPCClient: client, slot: slot, tamper: tamper, finishFirst: finishFirst}
	}
	machine, db := newReplica()
	session, err := user.NewSession(machine, owner, pollRPCEscrow, group, clients, verifier, user.WithStorage(db),
		user.WithDisableHeightSyncHeartbeat(true), user.WithQuietSettleDelay(time.Hour))
	require.NoError(t, err)
	for _, client := range clients {
		client.(*usageErrorStreamClient).session = session
	}
	settings := config.Defaults()
	settings.Engine.MaxStartedAttemptsPerRequest = 1
	settings.Scheduler.WarmNewEscrows = false
	holder := config.NewHolder(&settings)
	participants := limits.NewParticipantLimiter(limits.ParticipantConfigFromConfig(&settings), time.Now)
	capacity := limits.NewCapacity(func(string, string) bool { return true })
	tracker := perf.NewTracker(holder, time.Now)
	snapshots := usageChallengeSnapshots{}
	var binding user.ServedBinding
	schedule := timeouts.New(timeouts.Config{})
	escrows := registry.New(registry.Deps{
		ServingSessions: opening(registry.NewSessionHandle(session, machine)),
		Membership:      capacity,
		Timeouts:        schedule,
		ServedBindings:  func(_, _, _ string, _ uint64, verdict user.ServedBinding) { binding = verdict },
	})
	t.Cleanup(func() { require.NoError(t, escrows.Close()) })
	escrows.ShareChainMaxNonce(snapshots.Snapshot().MaxNonce)
	require.NoError(t, escrows.Add(ctx, pollRPCEscrow, model))
	require.NoError(t, session.DriveTimeoutFloor(ctx))
	nonce := session.Nonce() + 1
	release := schedule.Claim(pollRPCEscrow, nonce)
	defer release()

	router, err := scheduler.NewScheduler(scheduler.Deps{
		Escrows: escrows, Capacity: capacity, Limiter: participants, Perf: tracker, Snapshots: snapshots, Config: holder,
	})
	require.NoError(t, err)
	t.Cleanup(router.Stop)
	targets := api.NewSessions(escrows)
	races, err := engine.NewEngine(engine.Deps{
		Picker: router, Targets: targets, Windows: participants, Perf: tracker, Snapshots: snapshots, Config: holder,
	})
	require.NoError(t, err)
	t.Cleanup(races.Stop)
	params := journalTestParams()
	params.StartedAt, params.Stream = time.Now().Unix(), true
	finished := make(chan struct{})
	var outcome engine.RaceOutcome
	_, _ = races.Run(ctx, engine.Request{
		RequestID: "usage-error-stream", Model: model, Escrow: pollRPCEscrow, InputTokens: params.InputLength,
		OutputTokens: params.MaxTokens, ClientStream: true, Params: params, EmptyAnswerCountsTokens: true,
		OnOutcome:  func(result engine.RaceOutcome) { outcome = result },
		OnFinished: func() { close(finished) },
	}, io.Discard)
	select {
	case <-finished:
	case <-ctx.Done():
		t.Fatal("gateway did not complete the attempt")
	}
	races.Stop()
	// Drive the miss from the attempt's plan without waiting on the execution clock.
	steps := outcome.TimeoutPlan()
	require.Len(t, steps, 1)
	require.Equal(t, engine.SettleByMissClaim, steps[0].Kind)
	require.Equal(t, nonce, steps[0].Nonce)
	vote, err := engine.NewSessionTimeouts(session, nil).SettleTimeout(ctx, steps[0])
	if tamper {
		require.ErrorContains(t, err, "insufficient votes")
		require.Contains(t, vote.VerifyRejects, host.ErrorTimeoutRejectHashMismatch)
	} else {
		require.ErrorIs(t, err, user.ErrInferenceMissed)
	}
	require.NoError(t, session.DrainUnpinnedPending(ctx))
	require.Equal(t, finishFirst, clients[nonce%uint64(len(group))].(*usageErrorStreamClient).finishWasEarly.Load())
	var verifyCalls int32
	for _, client := range clients {
		verifyCalls += client.(*usageErrorStreamClient).missVotes.Load()
	}
	require.Positive(t, verifyCalls, "the terminal error still reaches the ErrorMiss verifier")
	record, live := machine.Inference(nonce)
	require.True(t, live)
	diffs, err := db.GetDiffs(pollRPCEscrow, nonce, session.Nonce())
	require.NoError(t, err)
	var hasErrorMiss bool
	for _, diff := range diffs {
		hasErrorMiss = hasErrorMiss || slices.ContainsFunc(diff.Txs, func(tx *types.DevshardTx) bool { return tx.GetErrorMiss() != nil })
	}
	if tamper {
		require.Equal(t, user.ServedBindingMismatch, binding)
		require.False(t, hasErrorMiss)
		require.True(t, record.UsageChallenged, "the unbound terminal error must leave an opening")
		require.Equal(t, types.UsageChallengeReason_USAGE_CHALLENGE_REASON_STREAM_UNBOUND, record.UsageChallengeReason)
		return
	}
	require.Equal(t, user.ServedBindingBound, binding)
	require.True(t, hasErrorMiss)
	require.Equal(t, types.StatusTimedOut, record.Status)
	require.False(t, record.UsageChallenged)
}

type hashingInProcessClient struct {
	user.InProcessClient
	emptyStream *atomic.Bool
}

func (c hashingInProcessClient) Send(ctx context.Context, req host.HostRequest, stream io.Writer, receipt func(*host.HostResponse)) (*host.HostResponse, error) {
	if stream == nil || c.emptyStream.Load() {
		return c.InProcessClient.Send(ctx, req, nil, receipt)
	}
	// The in-process client forwards the stream but leaves hashing to the caller.
	var received bytes.Buffer
	reply, err := c.InProcessClient.Send(ctx, req, io.MultiWriter(stream, &received), receipt)
	if reply != nil && received.Len() != 0 {
		hasher := completionapi.NewReceivedResponseHasher()
		for line := range strings.SplitSeq(received.String(), "\n") {
			hasher.Add(line)
		}
		reply.ReceivedResponseHashes = hasher.Sums()
	}
	return reply, err
}

const inProcessUsageChallengeStream = "data: {\"choices\":[{\"delta\":{\"role\":\"assistant\"}}]}\n\n" +
	"data: {\"choices\":[{\"delta\":{\"content\":\"stub\"}}]}\n\n" + "data: [DONE]\n\n"

func TestGatewayAttemptOpensUsageChallengeOnHost(t *testing.T) {
	t.Run("unbound stream opens dispute", func(t *testing.T) { runUsageChallengeAttempt(t, false, "", false) })
	t.Run("bound stream keeps serving normally", func(t *testing.T) { runUsageChallengeAttempt(t, true, "", false) })
	t.Run("warmup probe keeps its signed Finish payment", func(t *testing.T) {
		runUsageChallengeAttempt(t, false, "", true)
	})
}

func TestGatewayUsageChallengeUsesRecoveredSessionVersion(t *testing.T) {
	for _, version := range []string{"v6", "v6.1", "v7"} {
		t.Run(version, func(t *testing.T) { runUsageChallengeAttempt(t, false, version, false) })
	}
}

func runUsageChallengeAttempt(t *testing.T, bound bool, recoverVersion string, warmupOnly bool) {
	t.Helper()
	const (
		escrowID = "usage-challenge"
		model    = "llama"
		balance  = 1 << 30
		height   = 100
	)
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
	answer := stub.NewInferenceEngine()
	var emptyStream atomic.Bool
	if bound {
		// Sign the same SSE envelope the in-process transport will send.
		lines := strings.Split(strings.TrimSpace(inProcessUsageChallengeStream), "\n\n")
		answer.ResponseBody, err = json.Marshal(completionapi.SerializedStreamedResponse{Events: lines})
		require.NoError(t, err)
		sum := sha256.Sum256(answer.ResponseBody)
		answer.ResponseHash = sum[:]
		answer.ServedHash, err = stub.HashServedView(answer.ResponseBody)
		require.NoError(t, err)
	}
	for i, signer := range signers {
		hostMachine := newMachine()
		hostNode, err := host.NewHost(hostMachine, signer, answer, escrowID, group, nil,
			host.WithGrace(100), host.WithChainOracle(oracle))
		require.NoError(t, err)
		t.Cleanup(hostNode.Close)
		hostMachines[i] = hostMachine
		clients[i] = hashingInProcessClient{InProcessClient: user.InProcessClient{Host: hostNode}, emptyStream: &emptyStream}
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
	escrows := registry.New(registry.Deps{
		ServingSessions: opening(registry.NewSessionHandle(session, machine)),
		Membership:      capacity,
		Timeouts:        schedule,
		UsageChallenges: reportUsageChallenge,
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

	var stream bytes.Buffer
	finished := make(chan struct{})
	params := journalTestParams()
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
	require.Equal(t, inProcessUsageChallengeStream, stream.String())
	select {
	case <-finished:
	case <-ctx.Done():
		t.Fatal("the engine did not finish releasing the attempt")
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
				require.Equal(t, types.UsageChallengeReason_USAGE_CHALLENGE_REASON_STREAM_UNBOUND, open.Reason)
				openings = append(openings, diff)
			}
		}
	}
	if bound {
		require.Equal(t, []user.ServedBinding{user.ServedBindingBound}, bindings)
		require.Empty(t, openings)
		return
	}
	require.Equal(t, []user.ServedBinding{user.ServedBindingMismatch}, bindings)
	require.Len(t, openings, 1)
	require.NotEmpty(t, openings[0].UserSig)
	for _, hostMachine := range hostMachines {
		record, live := hostMachine.GetInference(outcome.WinnerNonce)
		if !live || !record.UsageChallenged {
			continue
		}
		require.Zero(t, record.UsageChallengeClosure)
		require.Equal(t, types.StatusFinished, record.Status)
		require.Equal(t, types.UsageChallengeReason_USAGE_CHALLENGE_REASON_STREAM_UNBOUND, record.UsageChallengeReason)
		var verifiers []string
		for _, slot := range group {
			if slot.SlotID != record.ExecutorSlot {
				verifiers = append(verifiers, slot.ValidatorAddress)
			}
		}
		require.ElementsMatch(t, verifiers, record.UsageChallengeQueue)
		for _, testCase := range []struct {
			name  string
			empty bool
		}{
			{name: "unbound shadow stream keeps its signed Finish payment"},
			{name: "empty shadow stream keeps its signed Finish payment", empty: true},
		} {
			t.Run(testCase.name, func(t *testing.T) {
				emptyStream.Store(testCase.empty)
				checkShadowProbeDoesNotOpenUsageChallenge(t, ctx, escrows, session, escrowID, params,
					testCase.empty, answer.InputTokens+answer.OutputTokens)
			})
		}
		return
	}
	t.Fatal("no host applied the signed opening")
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
		t.Fatal("the shadow probe did not finish")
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
		t.Fatal("the warmup probe did not finish")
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
