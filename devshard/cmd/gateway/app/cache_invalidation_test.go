package app

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"common/completionapi"
	"github.com/stretchr/testify/require"

	"devshard/chainoracle/blocks/headertime"
	"devshard/cmd/gateway/api"
	"devshard/cmd/gateway/chain"
	"devshard/cmd/gateway/config"
	"devshard/cmd/gateway/engine"
	"devshard/cmd/gateway/journal"
	"devshard/cmd/gateway/limits"
	"devshard/cmd/gateway/metrics"
	"devshard/cmd/gateway/nonces"
	"devshard/cmd/gateway/perf"
	"devshard/cmd/gateway/registry"
	"devshard/cmd/gateway/scheduler"
	"devshard/cmd/gateway/store"
	"devshard/cmd/gateway/store/sqlite"
	"devshard/cmd/gateway/timeouts"
	"devshard/host"
	"devshard/internal/testutil"
	"devshard/signing"
	"devshard/state"
	"devshard/storage"
	"devshard/stub"
	"devshard/types"
	"devshard/user"
)

type invalidatedReply struct {
	escrowID string
	nonce    uint64
}

type repliesSpy struct{ invalidated []invalidatedReply }

func (s *repliesSpy) InvalidateCachedReply(escrowID string, nonce uint64) {
	s.invalidated = append(s.invalidated, invalidatedReply{escrowID, nonce})
}

type diffsSpy struct{ composed int }

func (s *diffsSpy) DiffComposed(string, *types.Diff) { s.composed++ }

func validationTx(nonce uint64, valid bool) *types.DevshardTx {
	return &types.DevshardTx{Tx: &types.DevshardTx_Validation{Validation: &types.MsgValidation{InferenceId: nonce, Valid: valid}}}
}

// Test flow:
//  1. Compose a diff carrying a valid vote on nonce 4, an invalid vote on nonce 5 and an invalid vote on nonce 6.
//  2. Hand it to the verdict-watching journal.
//  3. Assert the wrapped journal got the diff and only the two invalid votes revoked a cached reply.
func TestAnInvalidVoteInAComposedDiffRevokesTheCachedReply(t *testing.T) {
	spy := &repliesSpy{}
	diffs := &diffsSpy{}
	watching := verdictWatchingDiffs{diffs: diffs, replies: spy}

	watching.DiffComposed("escrow-1", &types.Diff{Txs: []*types.DevshardTx{validationTx(4, true), validationTx(5, false), validationTx(6, false)}})

	want := []invalidatedReply{{"escrow-1", 5}, {"escrow-1", 6}}
	if diffs.composed != 1 || !slices.Equal(spy.invalidated, want) {
		t.Fatalf("composed %d diffs, revoked %v, want 1 and %v", diffs.composed, spy.invalidated, want)
	}
}

func TestReplayedCPUChallengeTransactionsDoNotRevokeCachedReplies(t *testing.T) {
	spy := &repliesSpy{}
	diffs := &diffsSpy{}
	watching := verdictWatchingDiffs{diffs: diffs, replies: spy}
	watching.DiffComposed("escrow-1", &types.Diff{Txs: []*types.DevshardTx{
		{Tx: &types.DevshardTx_UsageChallenge{UsageChallenge: &types.MsgUsageChallenge{InferenceId: 7}}},
		{Tx: &types.DevshardTx_UsageChallengeVote{UsageChallengeVote: &types.MsgUsageChallengeVote{InferenceId: 7}}},
		{Tx: &types.DevshardTx_UsageChallengeVotes{UsageChallengeVotes: &types.MsgUsageChallengeVotes{InferenceId: 7}}},
	}})
	if diffs.composed != 1 || len(spy.invalidated) != 0 {
		t.Fatalf("replayed %d diffs, revoked %v; want one replay and no invalidations", diffs.composed, spy.invalidated)
	}
}

const (
	cachePollEscrow = "106"
	cachePollModel  = "llama"
	cachePollBody   = `{"model":"llama","messages":[{"role":"user","content":"hi"}],"stream":true,"max_tokens":128}`
)

type cachePollClient struct{ user.InProcessClient }

func (c *cachePollClient) Send(ctx context.Context, req host.HostRequest, stream io.Writer, receipt func(*host.HostResponse)) (*host.HostResponse, error) {
	if stream == nil {
		return c.InProcessClient.Send(ctx, req, nil, receipt)
	}
	var received bytes.Buffer
	reply, err := c.InProcessClient.Send(ctx, req, &received, receipt)
	if reply == nil || received.Len() == 0 {
		return reply, err
	}
	// Complete the in-process SSE fixture so it can be admitted to the cache.
	const finish = `data: {"choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}` + "\n\n"
	completed := strings.Replace(received.String(), "data: [DONE]", finish+"data: [DONE]", 1)
	hasher := completionapi.NewReceivedResponseHasher()
	for line := range strings.SplitSeq(completed, "\n") {
		hasher.Add(line)
	}
	reply.ReceivedResponseHashes = hasher.Sums()
	for event := range strings.SplitAfterSeq(completed, "\n\n") {
		if event == "" {
			continue
		}
		if _, writeErr := io.WriteString(stream, event); writeErr != nil {
			return reply, errors.Join(err, writeErr)
		}
	}
	return reply, err
}

func (c *cachePollClient) VerifyUsageChallenge(ctx context.Context, nonce uint64, diffs []types.Diff, failures []*types.UsageChallengeRPCFailure) (*types.UsageChallengeVote, error) {
	return c.Host.VerifyUsageChallenge(ctx, nonce, diffs, failures)
}

type cachePollSnapshot struct{ chain.PhaseSnapshot }

func (s cachePollSnapshot) Snapshot() chain.PhaseSnapshot { return s.PhaseSnapshot }

type cachePollCapacity struct{}

func (cachePollCapacity) ForModel(string) limits.ModelCapacity {
	return limits.ModelCapacity{ScaleFactor: 1}
}

// Test flow:
//  1. Serve and cache a reply whose signed Finish opens a usage challenge.
//  2. Apply the assigned verifier's violation and replay the cached reply.
//  3. Let the group invalidate the reply on the serving or temporarily restored session.
//  4. Send the same HTTP request and assert it misses the cache and starts a new inference.
func TestUsageChallengeGroupInvalidationEvictsTheClientReply(t *testing.T) {
	for _, testCase := range []struct {
		name            string
		nonceAccounting bool
		temporary       bool
	}{
		{name: "serving before the first accounting sweep", nonceAccounting: true},
		{name: "serving with nonce accounting disabled"},
		{name: "temporary settlement with nonce accounting disabled", temporary: true},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				testUsageChallengeGroupInvalidatesClientReply(t, testCase.nonceAccounting, testCase.temporary)
			})
		})
	}
}

func testUsageChallengeGroupInvalidatesClientReply(t *testing.T, nonceAccounting, temporary bool) {
	t.Helper()
	const hostCount, epoch, balance = 5, 1, 1 << 30
	ctx := t.Context()
	owner := testutil.MustGenerateKey(t)
	signers := make([]*signing.Secp256k1Signer, hostCount)
	for slot := range signers {
		signers[slot] = testutil.MustGenerateKey(t)
	}
	group := testutil.MakeGroup(signers)
	sessionConfig := testutil.DefaultConfig(hostCount)
	sessionConfig.InferenceSealGraceNonces = 64
	oracle := host.StaticTipOracle(100)
	header, err := oracle.Latest(ctx)
	require.NoError(t, err)
	headerTimes := headertime.New()
	headerTimes.Observe(header, headertime.OriginChain, true)
	verifier := signing.NewSecp256k1Verifier()
	newReplica := func() (*state.StateMachine, *storage.Memory) {
		replica := storage.NewMemory()
		require.NoError(t, replica.CreateSession(storage.CreateSessionParams{
			EscrowID: cachePollEscrow, EpochID: epoch, Version: "v7", CreatorAddr: owner.Address(),
			Config: sessionConfig, Group: group, InitialBalance: balance,
		}))
		machine, err := state.NewStateMachine(cachePollEscrow, sessionConfig, group, balance, owner.Address(), verifier, replica,
			state.WithVersion("v7"), state.WithHeaderTimes(headerTimes))
		require.NoError(t, err)
		return machine, replica
	}
	clients := make([]user.HostClient, hostCount)
	for slot, signer := range signers {
		machine, replica := newReplica()
		validator := new(pollRPCValidator)
		validator.reply.Store(&pollRPCReply{result: pollRPCViolation})
		node, err := host.NewHost(machine, signer, stub.NewInferenceEngine(), cachePollEscrow, group, nil,
			host.WithGrace(100), host.WithChainOracle(oracle), host.WithStorage(replica),
			host.WithEpochID(epoch), host.WithValidator(validator))
		require.NoError(t, err)
		t.Cleanup(node.Close)
		clients[slot] = &cachePollClient{InProcessClient: user.InProcessClient{Host: node}}
	}
	initialMachine, replica := newReplica()
	var opened []*user.Session
	factory := func(_ context.Context, escrowID string) (registry.EscrowSession, error) {
		var session *user.Session
		machine := initialMachine
		var err error
		if len(opened) == 0 {
			session, err = user.NewSession(machine, owner, escrowID, group, clients, verifier,
				user.WithDisableHeightSyncHeartbeat(true), user.WithStorage(replica))
		} else {
			session, machine, err = user.RecoverSession(replica, owner, verifier, escrowID, "v7", group, clients,
				state.WithHeaderTimes(headerTimes))
		}
		if err != nil {
			return nil, err
		}
		opened = append(opened, session)
		return registry.NewSessionHandle(session, machine), nil
	}

	configuration := config.Defaults()
	configuration.Limits.Access = config.ModelAccessOpen
	configuration.Engine.MaxAttemptsPerRequest = 1
	configuration.NonceAccounting.Enabled = nonceAccounting
	settings := config.NewHolder(&configuration)
	snapshots := cachePollSnapshot{chain.PhaseSnapshot{
		EpochIndex: epoch, EpochPhase: chain.EpochPhaseInference, MaxNonce: 10_000, LastHealthyAt: time.Now(),
	}}
	storageDir := t.TempDir()
	accounted := nonces.Open(configuration.NonceAccounting, storageDir, snapshots, time.Now)
	require.Equal(t, nonceAccounting, accounted != nil)
	t.Cleanup(func() { require.NoError(t, accounted.Close()) })

	participants := limits.NewParticipantLimiter(limits.ParticipantConfigFromConfig(&configuration), time.Now)
	capacity := limits.NewCapacity(func(string, string) bool { return true })
	hosts := perf.NewTracker(settings, time.Now)
	schedule := timeouts.New(timeouts.Config{})
	finishes := &finishNotice{}
	invalidation := &replyInvalidationNotice{}
	escrows := registry.New(registry.Deps{
		ServingSessions: watchUsageChallengeReplies(factory, invalidation),
		Membership:      capacity,
		Timeouts:        schedule,
		Rehydrated:      accounted.EscrowRehydrated,
		ServedBindings: func(escrowID, _, _ string, nonce uint64, _ user.ServedBinding) {
			finishes.OnFinishApplied(escrowID, nonce)
		},
	})
	t.Cleanup(func() {
		schedule.Stop(context.Background())
		require.NoError(t, escrows.Close())
	})
	escrows.ShareChainMaxNonce(snapshots.MaxNonce)
	require.NoError(t, escrows.Add(ctx, cachePollEscrow, cachePollModel))
	session := opened[0]
	require.NoError(t, session.DriveTimeoutFloor(ctx))
	nonce := session.Nonce() + 1
	release := schedule.Claim(cachePollEscrow, nonce)
	defer release()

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
	server := newCachePollServer(t, storageDir, settings, snapshots, escrows, races)
	invalidation.server.Store(server)

	first := requestCachePollReply(t, server)
	_, _, entries, _ := server.CacheStats()
	require.EqualValues(t, 1, entries, "the first reply must be stored before polling")
	require.NoError(t, session.DrainUnpinnedPending(ctx))
	record, live := initialMachine.Inference(nonce)
	require.True(t, live)
	require.True(t, record.UsageChallenged)
	require.Equal(t, types.StatusFinished, record.Status)

	sweep := func() {
		t.Helper()
		due, applied, failed, err := escrows.SweepBeforeFinalize(ctx, cachePollEscrow, 8)
		require.NoError(t, err)
		require.Equal(t, 1, due)
		require.Equal(t, 1, applied)
		require.Zero(t, failed)
	}
	sweep()
	record, live = initialMachine.Inference(nonce)
	require.True(t, live)
	require.Positive(t, record.UsageChallengeGroupAdmittedAtMs)
	afterAssigned := session.Nonce()
	require.Equal(t, first, requestCachePollReply(t, server))
	require.Equal(t, afterAssigned, session.Nonce(), "the repeated request must use the stored answer")
	hits, misses, entries, _ := server.CacheStats()
	require.EqualValues(t, 1, hits)
	require.EqualValues(t, 1, misses)
	require.EqualValues(t, 1, entries)

	if temporary {
		// Drop the in-memory job and retire the original session. The signed
		// dispute and assigned vote will be recovered for the settlement sweep.
		schedule.Cancel(cachePollEscrow, nonce, timeouts.UsageChallenge)
		synctest.Wait()
		require.NoError(t, escrows.Retire(cachePollEscrow))
		require.False(t, escrows.HoldsSession(cachePollEscrow))
		_, _, entries, _ := server.CacheStats()
		require.EqualValues(t, 1, entries, "retiring the session must leave the reply for the CPU verdict")

		sweep()
		require.Len(t, opened, 2, "the group must run on a newly recovered session")
		require.False(t, escrows.HoldsSession(cachePollEscrow))
		session = opened[1]
	} else {
		release()
		synctest.Wait()
	}
	record, live = session.StateMachine().Inference(nonce)
	require.True(t, live)
	require.Equal(t, types.UsageChallengeClosure_USAGE_CHALLENGE_CLOSURE_CPU, record.UsageChallengeClosure)
	require.Equal(t, types.StatusInvalidated, record.Status)
	_, _, entries, _ = server.CacheStats()
	require.Zero(t, entries, "the committed CPU verdict must evict the stored reply")
	if temporary {
		// Publish only to make the same client route eligible for a fresh race.
		require.NoError(t, escrows.Add(ctx, cachePollEscrow, cachePollModel))
		session = opened[2]
	}
	next := session.Nonce() + 1
	defer schedule.Claim(cachePollEscrow, next)()
	requestCachePollReply(t, server)
	require.GreaterOrEqual(t, session.Nonce(), next, "the original reply must race again")
	hits, misses, _, _ = server.CacheStats()
	require.EqualValues(t, 1, hits)
	require.EqualValues(t, 2, misses)
}

func newCachePollServer(t *testing.T, storageDir string, settings *config.Holder, snapshots cachePollSnapshot, escrows *registry.Registry, races *engine.Engine) *api.Server {
	t.Helper()
	gatewayStore, err := sqlite.Open(storageDir)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, gatewayStore.Close()) })
	ledger, err := gatewayStore.NewLedger(store.Retention{MaxAge: time.Hour, MaxRows: 100}, time.Now)
	require.NoError(t, err)
	suspicious, err := newSuspiciousHosts(t.Context(), gatewayStore)
	require.NoError(t, err)
	modelFilters, err := newModelFilters(t.Context(), gatewayStore, time.Now)
	require.NoError(t, err)
	events := journal.New(journal.Settings{})
	t.Cleanup(func() { require.NoError(t, events.Close()) })

	configuration := settings.Load()
	server, err := api.New(api.Deps{
		Config: settings, Escrows: escrows, Inference: races,
		Limiter:  limits.NewGatewayLimiter(limits.GatewayConfigFromConfig(configuration)),
		Capacity: cachePollCapacity{}, Snapshots: snapshots, Control: gatewayStore, Accounting: ledger,
		Operations: &operations{}, Suspicious: suspicious, ModelFilters: modelFilters,
		Telemetry: metrics.New(), Journal: events, StorageDir: storageDir, Now: time.Now,
		Buffers:       api.NewBufferBudget(configuration.Limits.MaxBufferedResponseBytes),
		RequestBodies: api.NewBufferBudget(configuration.Limits.MaxBufferedRequestBytes),
	})
	require.NoError(t, err)
	return server
}

func requestCachePollReply(t *testing.T, server *api.Server) string {
	t.Helper()
	request := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/v1/chat/completions", strings.NewReader(cachePollBody))
	request.Header.Set("Content-Type", "application/json")
	reply := httptest.NewRecorder()
	server.Handler().ServeHTTP(reply, request)
	synctest.Wait()
	require.Equal(t, http.StatusOK, reply.Code, reply.Body.String())
	require.Equal(t, cachePollEscrow, reply.Header().Get(api.EscrowHeader))
	require.Contains(t, reply.Body.String(), "stub")
	return reply.Body.String()
}
