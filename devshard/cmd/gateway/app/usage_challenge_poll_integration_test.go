package app

import (
	"context"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"common/httpguard"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	devshardpkg "devshard"
	"devshard/chainoracle/blocks/headertime"
	"devshard/cmd/gateway/accounting"
	"devshard/cmd/gateway/chain"
	"devshard/cmd/gateway/config"
	"devshard/cmd/gateway/escrow"
	"devshard/cmd/gateway/internal/logcapture"
	"devshard/cmd/gateway/journal"
	"devshard/cmd/gateway/metrics"
	"devshard/cmd/gateway/nonces"
	"devshard/cmd/gateway/registry"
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
	pollRPCViolation = devshardpkg.UsageChallengeResult{
		Outcome: types.UsageChallengeOutcome_USAGE_CHALLENGE_OUTCOME_VIOLATION,
		Fault:   types.UsageChallengeFault_USAGE_CHALLENGE_FAULT_HASH_MISMATCH,
	}
)

type pollRPCReply struct {
	result  devshardpkg.UsageChallengeResult
	entered chan struct{}
}

type pollRPCValidator struct {
	reply atomic.Pointer[pollRPCReply]
	calls atomic.Int32
}

func (*pollRPCValidator) CanValidate(string) bool { return false }

func (*pollRPCValidator) Validate(context.Context, devshardpkg.ValidateRequest) (*devshardpkg.ValidateResult, error) {
	panic("unexpected ML replay in CPU poll fixture")
}

func (v *pollRPCValidator) CheckUsageChallenge(ctx context.Context, _ devshardpkg.ValidateRequest) (devshardpkg.UsageChallengeResult, error) {
	v.calls.Add(1)
	reply := v.reply.Load()
	if reply.entered != nil {
		close(reply.entered)
		<-ctx.Done()
		return devshardpkg.UsageChallengeResult{}, ctx.Err()
	}
	return reply.result, nil
}

func pollRPCClient(t *testing.T, server *transport.Server, owner signing.Signer) *transport.RPCClient {
	t.Helper()
	address := server.Host().Signer().Address()
	auth := rpcserver.NewPeerAuthHandler(signing.NewSecp256k1Verifier(), address, rpcserver.PeerAuthConfig{})
	lookup := rpcserver.AdaptLookup(func(string) (*transport.Server, error) { return server, nil })
	mux := rpcserver.NewMux(auth, rpcserver.NewSessionHandler(lookup))
	httpServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mux.ServeHTTP(w, r.WithContext(rpcserver.WithEscrowID(r.Context(), pollRPCEscrow)))
	}))
	t.Cleanup(httpServer.Close)
	t.Cleanup(auth.Close)
	peer := transport.NewPeerConn(transport.PeerConnConfig{
		BaseURL: httpServer.URL, HostAddress: address, Signer: owner, DirectMux: true, DoorEscrowID: pollRPCEscrow,
	})
	t.Cleanup(peer.Close)
	client := transport.NewRPCClient(
		transport.NewHTTPClient(httpServer.URL, pollRPCEscrow, owner, transport.DefaultClientConfig()),
		peer, transport.AllRPCEndpoints(),
	)
	t.Cleanup(client.Close)
	peer.Start()
	return client
}

func TestGatewayUsageChallengePollAcrossPeerRPC(t *testing.T) {
	httpguard.SetAllowPrivate(true)
	t.Cleanup(func() { httpguard.SetAllowPrivate(false) })
	for _, mode := range []string{
		"refunded by the group", "paid after assigned valid", "closed by ML during a round",
		"negative ML verdict is recorded separately", "settlement checks the busy escrow during opening",
	} {
		t.Run(mode, func(t *testing.T) { testGatewayUsageChallengePoll(t, mode) })
	}
}

func TestGatewayUsageChallengeKeepsAcceptedHistoryDuringFinalize(t *testing.T) {
	httpguard.SetAllowPrivate(true)
	t.Cleanup(func() { httpguard.SetAllowPrivate(false) })
	testGatewayUsageChallengePoll(t, "finalize with CPU history")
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
	sess, err := user.NewSession(machine, owner, pollRPCEscrow, group, clients, verifier,
		user.WithDisableHeightSyncHeartbeat(true), user.WithHeartbeatClock(clock), user.WithStorage(replicaStore))
	require.NoError(t, err)
	finalizing := mode == "finalize with CPU history"
	if finalizing {
		sess.SetQuietSettleDelay(time.Hour)
	}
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
		sess.SetDiffObserver(func(diff types.Diff) { events.DiffComposed(pollRPCEscrow, &diff) })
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
		ServingSessions: watchUsageChallengeReplies(opening(registry.NewSessionHandle(sess, machine)), replies),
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
	require.NoError(t, sess.DriveTimeoutFloor(ctx))
	floor, err := machine.TimeoutFloorMs()
	require.NoError(t, err)
	require.Equal(t, header.Time.UnixMilli(), floor)

	nonce = sess.Nonce() + 1
	// Flush ignores claims, letting the test drive one scheduled action at a time.
	release := schedule.Claim(pollRPCEscrow, nonce)
	defer release()
	params := journalTestParams()
	params.StartedAt = now.Unix()
	_, err = sess.SendInference(ctx, params)
	require.NoError(t, err)
	require.NoError(t, sess.DrainUnpinnedPending(ctx))
	if mode == "settlement checks the busy escrow during opening" {
		testSettlementChecksBusyDuringUsageOpening(t, ctx, sess, escrows, nonce)
		return
	}
	sess.BindServedStream(nonce, user.ServedStreamFacts{Hashes: [][32]byte{{0xff}}}, user.UsageChallengeEligible)
	require.NoError(t, sess.DrainUnpinnedPending(ctx))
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
	if finalizing {
		validators[first].reply.Store(&pollRPCReply{result: pollRPCViolation})
		result := sess.PollUsageChallengeAssigned(ctx, nonce)
		require.True(t, result.Applied)
		voteDiff, err := replicaStore.GetDiffs(pollRPCEscrow, sess.Nonce(), sess.Nonce())
		require.NoError(t, err)
		require.Len(t, voteDiff, 1)
		var accepted *types.UsageChallengeVote
		for _, tx := range voteDiff[0].Txs {
			if vote := tx.GetUsageChallengeVote(); vote != nil {
				accepted = vote.GetVote()
			}
		}
		require.NotNil(t, accepted)
		ml := &types.MsgValidation{
			InferenceId: nonce, ValidatorSlot: uint32(first), Valid: true, EscrowId: pollRPCEscrow,
		}
		ml.ProposerSig = testutil.SignProposerTx(t, signers[first], ml)
		nodes[first].AddTx(&types.DevshardTx{Tx: &types.DevshardTx_Validation{Validation: ml}})
		require.NoError(t, sess.CatchUpAllHosts(ctx))
		lastActive := sess.Nonce()
		// Catch-up skips a host that already has the last diff, so ask the verifier for its mempool.
		reply, err := clients[first].Send(ctx, host.HostRequest{Nonce: lastActive}, nil, nil)
		require.NoError(t, err)
		require.NoError(t, sess.ProcessResponse(first, reply, lastActive))
		require.NoError(t, sess.Finalize(ctx))
		final := machine.ExportState()
		require.Equal(t, types.PhaseSettlement, final.Phase)
		require.Equal(t, lastActive+1+hostCount, final.LatestNonce)
		require.Equal(t, before.Balance, final.Balance)
		require.Equal(t, record.ActualCost, final.HostStats[record.ExecutorSlot].Cost)
		require.True(t, machine.InferenceSealed(nonce))
		rounds, err := replicaStore.GetDiffs(pollRPCEscrow, lastActive+1, final.LatestNonce)
		require.NoError(t, err)
		require.Len(t, rounds, hostCount+1)
		require.True(t, slices.ContainsFunc(rounds[0].Txs, func(tx *types.DevshardTx) bool { return tx.GetFinalizeRound() != nil }))
		require.True(t, slices.ContainsFunc(rounds[0].Txs, func(tx *types.DevshardTx) bool { return proto.Equal(tx.GetValidation(), ml) }))
		var history *types.MsgUsageChallengeVotes
		for _, tx := range rounds[1].Txs {
			if batch := tx.GetUsageChallengeVotes(); batch != nil {
				history = batch
			}
		}
		require.NotNil(t, history, "the round after ML closure must carry the accepted CPU answer")
		require.Equal(t, nonce, history.InferenceId)
		require.True(t, history.ClosedByMl)
		require.Len(t, history.Votes, 1)
		require.True(t, proto.Equal(accepted, history.Votes[0]))
		return
	}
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
		require.NoError(t, sess.CatchUpAllHosts(ctx))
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
			t.Fatal("group RPC did not reach the blocked verifier")
		}
		ml := &types.MsgValidation{
			InferenceId: nonce, ValidatorSlot: uint32(first), Valid: mode != "negative ML verdict is recorded separately", EscrowId: pollRPCEscrow,
		}
		ml.ProposerSig = testutil.SignProposerTx(t, signers[first], ml)
		nodes[first].AddTx(&types.DevshardTx{Tx: &types.DevshardTx_Validation{Validation: ml}})
		resp, err := clients[first].Send(ctx, host.HostRequest{Nonce: sess.Nonce()}, nil, nil)
		require.NoError(t, err)
		require.NoError(t, sess.ProcessResponse(first, resp, nonce))
		require.NoError(t, sess.SendPendingDiff(ctx))
		select {
		case result := <-flushed:
			require.NoError(t, result.err)
			require.Equal(t, 1, result.due)
		case <-ctx.Done():
			t.Fatal("ML closure did not cancel the group RPC")
		}
		require.NoError(t, sess.DrainUnpinnedPending(ctx))
		wantClosure = types.UsageChallengeClosure_USAGE_CHALLENGE_CLOSURE_ML_HISTORY_RECORDED
		diffs, err := sess.DiffsAbove(nonce)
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

	require.NoError(t, sess.CatchUpAllHosts(ctx))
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

func testSettlementChecksBusyDuringUsageOpening(t *testing.T, ctx context.Context, sess *user.Session, escrows *registry.Registry, nonce uint64) {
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
	sess.SetDiffObserver(func(diff types.Diff) {
		for _, tx := range diff.Txs {
			if tx.GetUsageChallenge().GetInferenceId() == nonce {
				close(opening)
				<-release
			}
		}
	})
	sess.BindServedStream(nonce, user.ServedStreamFacts{Hashes: [][32]byte{{0xff}}}, user.UsageChallengeEligible)
	drained := make(chan error, 1)
	go func() { drained <- sess.DrainUnpinnedPending(ctx) }()
	select {
	case <-opening:
	case <-ctx.Done():
		close(release)
		t.Fatal("the signed CPU opening never reached the diff observer")
	}

	settled := make(chan error, 1)
	go func() {
		_, err := manager.Settle(ctx, pollRPCEscrow, false)
		settled <- err
	}()
	deadline := time.NewTimer(2 * time.Second)
	defer deadline.Stop()
	var settlementErr error
	select {
	case settlementErr = <-settled:
	case <-deadline.C:
	}
	close(release)
	require.NoError(t, <-drained)
	require.ErrorIs(t, settlementErr, escrow.ErrDevshardBusy, "settlement must see the opening's hold without taking the session lock")
}
