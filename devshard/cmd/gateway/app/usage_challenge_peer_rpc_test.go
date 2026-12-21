//go:build devshard_test

package app

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	commonchain "common/chain"
	"common/completionapi"
	"common/nodemanager"
	nodemanagerpb "common/nodemanager/gen"
	"common/storage/payloads"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"

	devshardpkg "devshard"
	"devshard/chainoracle/blocks/headertime"
	"devshard/cmd/devshardd/inference"
	"devshard/cmd/gateway/accounting"
	"devshard/cmd/gateway/api"
	"devshard/cmd/gateway/chain"
	"devshard/cmd/gateway/config"
	"devshard/cmd/gateway/engine"
	"devshard/cmd/gateway/escrow"
	"devshard/cmd/gateway/internal/logcapture"
	"devshard/cmd/gateway/journal"
	"devshard/cmd/gateway/limits"
	"devshard/cmd/gateway/metrics"
	"devshard/cmd/gateway/nonces"
	"devshard/cmd/gateway/perf"
	"devshard/cmd/gateway/registry"
	"devshard/cmd/gateway/scheduler"
	"devshard/cmd/gateway/store"
	"devshard/cmd/gateway/timeouts"
	"devshard/host"
	"devshard/internal/testutil"
	"devshard/signing"
	"devshard/state"
	"devshard/storage"
	"devshard/stub"
	"devshard/transport"
	"devshard/transport/rpcserver"
	"devshard/types"
	"devshard/user"
)

const pollRPCEscrow = "106"

var (
	pollRPCValid = devshardpkg.UsageChallengeResult{
		Outcome: types.UsageChallengeOutcome_USAGE_CHALLENGE_OUTCOME_VALID,
	}
)

func pollRPCClient(t *testing.T, server *transport.Server, owner signing.Signer) *transport.RPCClient {
	t.Helper()
	address := server.Host().Signer().Address()
	auth := rpcserver.NewPeerAuthHandler(signing.NewSecp256k1Verifier(), address, rpcserver.PeerAuthConfig{})
	lookup := rpcserver.AdaptLookup(func(string) (*transport.Server, error) { return server, nil })
	mux := rpcserver.NewMux(auth, rpcserver.NewSessionHandler(lookup))
	const baseURL = "http://peer.example"
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mux.ServeHTTP(w, r.WithContext(rpcserver.WithEscrowID(r.Context(), pollRPCEscrow)))
	})
	t.Cleanup(auth.Close)
	peer, err := transport.NewAttachedPeerForTest(transport.PeerConnConfig{
		BaseURL: baseURL, HostAddress: address, Signer: owner, DirectMux: true, DoorEscrowID: pollRPCEscrow,
	}, testutil.HandlerRoundTripper{Handler: handler})
	require.NoError(t, err)
	t.Cleanup(peer.Close)
	client := transport.NewRPCClient(
		transport.NewHTTPClient(baseURL, pollRPCEscrow, owner, transport.DefaultClientConfig()),
		peer, transport.AllRPCEndpoints(),
	)
	t.Cleanup(client.Close)
	return client
}

// Test flow:
//  1. Poll a verifier through the peer RPC path.
//  2. Verify the signed result reaches the session.
func TestGatewayUsageChallengePollAcrossPeerRPC(t *testing.T) {
	for _, testCase := range []string{
		"refunded by the group", "paid after assigned valid", "closed by ML during a round",
		"negative ML verdict is recorded separately", "settlement checks the busy escrow during opening",
	} {
		t.Run(testCase, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) { testGatewayUsageChallengePoll(t, testCase) })
		})
	}
}

func testGatewayUsageChallengePoll(t *testing.T, mode string) {
	t.Helper()
	const hostCount, epoch, balance = 5, 1, 1 << 30
	ctx, cancel := context.WithTimeout(t.Context(), 45*time.Second)
	defer cancel()
	now := time.Now()
	clock := func() time.Time { return now }
	owner := testutil.MustGenerateKey(t)
	signers := make([]*signing.Secp256k1Signer, hostCount)
	for i := range signers {
		signers[i] = testutil.MustGenerateKey(t)
	}
	group := testutil.MakeGroup(signers)
	cfg := testutil.DefaultConfig(hostCount)
	cfg.InferenceSealGraceNonces = 64
	oracle := host.StaticTipOracle(100)
	header, err := oracle.Latest(ctx)
	require.NoError(t, err)
	headerTimes := headertime.New()
	headerTimes.Observe(header, headertime.OriginChain, true)
	verifier := signing.NewSecp256k1Verifier()
	newReplica := func() (*state.StateMachine, *storage.Memory) {
		t.Helper()
		replicaStore := storage.NewMemory()
		require.NoError(t, replicaStore.CreateSession(storage.CreateSessionParams{
			EscrowID: pollRPCEscrow, EpochID: epoch, Version: "v7", CreatorAddr: owner.Address(),
			Config: cfg, Group: group, InitialBalance: balance,
		}))
		machine, err := state.NewStateMachine(pollRPCEscrow, cfg, group, balance, owner.Address(), verifier, replicaStore,
			state.WithVersion("v7"), state.WithHeaderTimes(headerTimes))
		require.NoError(t, err)
		return machine, replicaStore
	}
	nodes := make([]*host.Host, hostCount)
	replicas := make([]*state.StateMachine, hostCount)
	validators := make([]*pollRPCValidator, hostCount)
	clients := make([]user.HostClient, hostCount)
	for slot, signer := range signers {
		machine, replicaStore := newReplica()
		validator := new(pollRPCValidator)
		validator.reply.Store(&pollRPCReply{result: pollRPCValid})
		node, err := host.NewHost(machine, signer, stub.NewInferenceEngine(), pollRPCEscrow, group, nil,
			host.WithGrace(100), host.WithChainOracle(oracle), host.WithStorage(replicaStore),
			host.WithEpochID(epoch), host.WithValidator(validator))
		require.NoError(t, err)
		t.Cleanup(node.Close)
		server, err := transport.NewServer(node, replicaStore, verifier, owner.Address())
		require.NoError(t, err)
		client := pollRPCClient(t, server, owner)
		require.NoError(t, client.WaitReady(ctx))
		replicas[slot], validators[slot], nodes[slot], clients[slot] = machine, validator, node, client
	}
	machine, replicaStore := newReplica()
	session, err := user.NewSession(machine, owner, pollRPCEscrow, group, clients, verifier,
		user.WithDisableHeightSyncHeartbeat(true), user.WithHeartbeatClock(clock), user.WithStorage(replicaStore))
	require.NoError(t, err)
	schedule := timeouts.New(timeouts.Config{Now: clock})
	replies := &repliesSpy{}
	var nonce uint64
	var reportUsageChallenge func(user.UsageChallengeEvent)
	var checkRecordedInvalid func(uint64)
	var usageLogs *logcapture.Recorder
	if mode == "negative ML verdict is recorded separately" || mode == "refunded by the group" {
		ledger := nonces.Open(config.NonceAccounting{Enabled: true}, t.TempDir(), nil, clock)
		require.NotNil(t, ledger)
		t.Cleanup(func() { require.NoError(t, ledger.Close()) })
		require.NoError(t, ledger.Book().OpenEscrow(accounting.EscrowMetadata{
			EscrowID: pollRPCEscrow, CreationEpoch: epoch, Model: "llama", Slots: group,
		}))
		usageLogs = &logcapture.Recorder{}
		events := journal.New(journal.Settings{Lines: usageLogs, Ledger: ledger})
		t.Cleanup(func() { require.NoError(t, events.Close()) })
		telemetry := metrics.New()
		observations := usageChallengeObservations{
			recorder: metrics.NewUsageChallengeRecorder(telemetry),
			bindings: metrics.NewServedBindingRecorder(telemetry),
			events:   events,
		}
		reportUsageChallenge = observations.report
		session.SetDiffObserver(func(diff types.Diff) { events.DiffComposed(pollRPCEscrow, &diff) })
		checkRecordedInvalid = func(want uint64) {
			t.Helper()
			events.Flush()
			rec, live := machine.Inference(nonce)
			require.True(t, live)
			var total uint64
			for _, row := range ledger.Book().Query(accounting.QueryFilter{EscrowIDs: []string{pollRPCEscrow}}) {
				if row.Participant != group[rec.ExecutorSlot].ValidatorAddress {
					require.Zero(t, row.CrossChecks.RecordedInvalid)
				}
				total += row.CrossChecks.RecordedInvalid
			}
			require.Equal(t, want, total)
		}
	}
	escrows := registry.New(registry.Deps{
		Timeouts: schedule, Now: clock,
		ServingSessions: watchUsageChallengeReplies(opening(registry.NewSessionHandle(session, machine)), replies),
		UsageChallenges: reportUsageChallenge,
	})
	t.Cleanup(func() {
		stopCtx, stop := context.WithTimeout(context.Background(), 2*time.Second)
		defer stop()
		schedule.Stop(stopCtx)
		require.NoError(t, escrows.Close())
	})
	escrows.ShareChainMaxNonce(10_000)
	require.NoError(t, escrows.Add(ctx, pollRPCEscrow, "llama"))
	require.NoError(t, session.DriveTimeoutFloor(ctx))
	floor, err := machine.TimeoutFloorMs()
	require.NoError(t, err)
	require.Equal(t, header.Time.UnixMilli(), floor)

	nonce = session.Nonce() + 1
	release := schedule.Claim(pollRPCEscrow, nonce)
	defer release()
	params := journalTestParams()
	params.StartedAt = now.Unix()
	_, err = session.SendInference(ctx, params)
	require.NoError(t, err)
	require.NoError(t, session.DrainUnpinnedPending(ctx))
	if mode == "settlement checks the busy escrow during opening" {
		testSettlementChecksBusyDuringUsageOpening(t, ctx, session, escrows, nonce)
		return
	}
	session.BindServedStream(nonce, user.ServedStreamFacts{Hashes: [][32]byte{{0xff}}}, user.UsageChallengeEligible)
	require.NoError(t, session.DrainUnpinnedPending(ctx))
	record, ok := machine.Inference(nonce)
	require.True(t, ok)
	require.Positive(t, record.ActualCost)
	require.True(t, record.UsageChallenged)
	require.Zero(t, record.UsageChallengeClosure)
	require.Len(t, record.UsageChallengeQueue, hostCount-1)
	require.True(t, escrows.IsBusy(pollRPCEscrow))
	if checkRecordedInvalid != nil {
		checkRecordedInvalid(0)
		require.True(t, slices.ContainsFunc(usageLogs.All(), func(line logcapture.Entry) bool {
			return line.Msg == "usage challenge opening" && logcapture.Field(line, "action") == "applied" &&
				logcapture.Field(line, "nonce") == nonce
		}))
	}
	before := machine.ExportState()
	verifierSlot := func(i int) int {
		t.Helper()
		slot := slices.IndexFunc(group, func(assignment types.SlotAssignment) bool {
			return assignment.ValidatorAddress == record.UsageChallengeQueue[i]
		})
		require.NotEqual(t, -1, slot)
		return slot
	}
	first := verifierSlot(0)
	if mode != "paid after assigned valid" {
		validators[first].reply.Store(&pollRPCReply{result: pollRPCViolation})
	}
	due, applied, failed, err := escrows.SweepBeforeFinalize(ctx, pollRPCEscrow, 8)
	require.NoError(t, err)
	require.Equal(t, 1, due)
	require.Equal(t, 1, applied)
	require.Zero(t, failed)
	require.EqualValues(t, 1, validators[first].calls.Load())
	require.Empty(t, replies.invalidated)
	wantStatus := types.StatusFinished
	wantClosure := types.UsageChallengeClosure_USAGE_CHALLENGE_CLOSURE_CPU
	wantCost, wantBalance := record.ActualCost, before.Balance
	switch mode {
	case "refunded by the group":
		for i := 1; i <= 2; i++ {
			validators[verifierSlot(i)].reply.Store(&pollRPCReply{result: pollRPCViolation})
		}
		due, applied, failed, err = escrows.SweepBeforeFinalize(ctx, pollRPCEscrow, 8)
		require.NoError(t, err)
		require.Equal(t, 1, due)
		require.Equal(t, 1, applied)
		require.Zero(t, failed)
		wantStatus, wantCost, wantBalance = types.StatusInvalidated, 0, before.Balance+record.ActualCost
	case "closed by ML during a round", "negative ML verdict is recorded separately":
		blocked := verifierSlot(1)
		entered := make(chan struct{})
		validators[blocked].reply.Store(&pollRPCReply{entered: entered})
		require.NoError(t, session.CatchUpAllHosts(ctx))
		type flushResult struct {
			due int
			err error
		}
		flushed := make(chan flushResult, 1)
		go func() {
			due, _, _, err := escrows.SweepBeforeFinalize(ctx, pollRPCEscrow, 8)
			flushed <- flushResult{due: due, err: err}
		}()
		select {
		case <-entered:
		case <-ctx.Done():
			require.NoError(t, ctx.Err(), "group RPC did not reach the blocked verifier")
		}
		ml := &types.MsgValidation{
			InferenceId: nonce, ValidatorSlot: uint32(first), Valid: mode != "negative ML verdict is recorded separately", EscrowId: pollRPCEscrow,
		}
		ml.ProposerSig = testutil.SignProposerTx(t, signers[first], ml)
		nodes[first].AddTx(&types.DevshardTx{Tx: &types.DevshardTx_Validation{Validation: ml}})
		resp, err := clients[first].Send(ctx, host.HostRequest{Nonce: session.Nonce()}, nil, nil)
		require.NoError(t, err)
		require.NoError(t, session.ProcessResponse(first, resp, nonce))
		require.NoError(t, session.SendPendingDiff(ctx))
		select {
		case result := <-flushed:
			require.NoError(t, result.err)
			require.Equal(t, 1, result.due)
		case <-ctx.Done():
			require.NoError(t, ctx.Err(), "ML closure did not cancel the group RPC")
		}
		require.NoError(t, session.DrainUnpinnedPending(ctx))
		wantClosure = types.UsageChallengeClosure_USAGE_CHALLENGE_CLOSURE_ML_HISTORY_RECORDED
		diffs, err := session.DiffsAbove(nonce)
		require.NoError(t, err)
		var history []*types.UsageChallengeVote
		for _, diff := range diffs {
			for _, tx := range diff.Txs {
				if batch := tx.GetUsageChallengeVotes(); batch != nil && batch.InferenceId == nonce && batch.ClosedByMl {
					require.Empty(t, history)
					history = batch.Votes
				}
			}
		}
		require.True(t, slices.ContainsFunc(history, func(v *types.UsageChallengeVote) bool { return v.VoterSlot == uint32(first) }))
		require.False(t, slices.ContainsFunc(history, func(v *types.UsageChallengeVote) bool { return v.VoterSlot == uint32(blocked) }))
		if !ml.Valid {
			wantStatus = types.StatusChallenged
		}
	}

	require.NoError(t, session.CatchUpAllHosts(ctx))
	due, applied, failed, err = escrows.SweepBeforeFinalize(ctx, pollRPCEscrow, 8)
	require.NoError(t, err)
	require.Zero(t, due)
	require.Zero(t, applied)
	require.Zero(t, failed)
	require.False(t, escrows.IsBusy(pollRPCEscrow))
	after := machine.ExportState()
	require.Equal(t, wantBalance, after.Balance)
	require.Equal(t, wantCost, after.HostStats[record.ExecutorSlot].Cost)
	require.Equal(t, wantStatus, after.Inferences[nonce].Status)
	require.Equal(t, wantClosure, after.Inferences[nonce].UsageChallengeClosure)
	if checkRecordedInvalid != nil {
		action := "batch"
		if wantStatus == types.StatusChallenged {
			checkRecordedInvalid(1)
			action = "history"
		} else {
			checkRecordedInvalid(0)
		}
		require.True(t, slices.ContainsFunc(usageLogs.All(), func(line logcapture.Entry) bool {
			return line.Msg == "usage challenge poll" && logcapture.Field(line, "action") == action &&
				logcapture.Field(line, "nonce") == nonce
		}))
	}
	if wantStatus == types.StatusInvalidated {
		require.Equal(t, []invalidatedReply{{escrowID: pollRPCEscrow, nonce: nonce}}, replies.invalidated)
	} else {
		require.Empty(t, replies.invalidated)
	}
	for _, replica := range replicas {
		require.Equal(t, after, replica.ExportState())
	}
}

func testSettlementChecksBusyDuringUsageOpening(t *testing.T, ctx context.Context, session *user.Session, escrows *registry.Registry, nonce uint64) {
	t.Helper()
	records := openedStore(t)
	require.NoError(t, records.UpsertDevshard(ctx, store.DevshardRecord{
		EscrowID: pollRPCEscrow, Model: "llama", PrivateKeyEnv: "TEST_ESCROW_KEY", Active: true,
	}))
	tx, err := chain.NewTxClient(chain.Config{Transport: chainWithoutADial{}})
	require.NoError(t, err)
	settings := config.Defaults()
	manager, err := escrow.NewManager(escrow.Deps{
		Tx: tx, Store: records, Snapshots: usageChallengeSnapshots{}, Settlement: escrows,
		Signer: environmentSigner{}, Config: config.NewHolder(&settings), Now: time.Now,
	})
	require.NoError(t, err)
	opening, release := make(chan struct{}), make(chan struct{})
	session.SetDiffObserver(func(diff types.Diff) {
		for _, tx := range diff.Txs {
			if tx.GetUsageChallenge().GetInferenceId() == nonce {
				close(opening)
				<-release
			}
		}
	})
	session.BindServedStream(nonce, user.ServedStreamFacts{Hashes: [][32]byte{{0xff}}}, user.UsageChallengeEligible)
	drained := make(chan error, 1)
	go func() { drained <- session.DrainUnpinnedPending(ctx) }()
	select {
	case <-opening:
	case <-ctx.Done():
		close(release)
		require.NoError(t, ctx.Err(), "the signed CPU opening never reached the diff observer")
	}

	settled := make(chan error, 1)
	go func() {
		_, err := manager.Settle(ctx, pollRPCEscrow, false)
		settled <- err
	}()
	synctest.Wait()
	wasBusy := len(settled) != 0
	close(release)
	require.NoError(t, <-drained)
	require.True(t, wasBusy, "settlement waited on the session lock")
	require.ErrorIs(t, <-settled, escrow.ErrDevshardBusy, "settlement must see the opening's hold without taking the session lock")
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

// Test flow:
//  1. Deliver an executor error before and after its Finish.
//  2. Check which proof the gateway binds to the attempt.
func TestGatewayUsageChallengeBindsTheExecutorErrorInEitherFinishOrder(t *testing.T) {
	for _, testCase := range []struct {
		name        string
		finishFirst bool
	}{
		{name: "Finish after attempt"},
		{name: "Finish before attempt", finishFirst: true},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			t.Run("bound error", func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) { testGatewayUsageChallengeExecutorError(t, testCase.finishFirst, false) })
			})
			t.Run("altered error", func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) { testGatewayUsageChallengeExecutorError(t, testCase.finishFirst, true) })
			})
		})
	}
}

func testGatewayUsageChallengeExecutorError(t *testing.T, finishFirst, tamper bool) {
	t.Helper()
	const balance, model = 1 << 20, "llama"
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	ml := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: {\"choices\":[],\"usage\":{\"prompt_tokens\":1,\"completion_tokens\":1}}\n\n"+
			"data: {\"error\":{\"message\":\"ML node failed\",\"type\":\"InternalServerError\",\"code\":500}}\n\ndata: [DONE]\n\n")
	})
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
		executor := inference.NewEngine(nodemanager.ClientForTest(usageErrorMLNode{endpoint: "http://ml.example"}), nil, nil,
			payloads.NewFileStorage(t.TempDir()), usageErrorChainParams{}, phase, false, nil)
		executor.SetHTTPTransportForTest(testutil.HandlerRoundTripper{Handler: ml})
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
		require.FailNow(t, "gateway did not complete the attempt")
	}
	races.Stop()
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
