package user

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"devshard"
	"devshard/heightsync"
	"devshard/host"
	"devshard/internal/testutil"
	"devshard/signing"
	"devshard/state"
	"devshard/storage"
	"devshard/stub"
	"devshard/types"
)

type ensureFromRecorder struct {
	mu      sync.Mutex
	ensured []uint64
}

func (r *ensureFromRecorder) HeaderTimeMs(height uint64, _ []byte) (int64, error) {
	return 0, fmt.Errorf("%w: height %d", types.ErrHeaderPending, height)
}

func (r *ensureFromRecorder) EnsureFrom(height uint64) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.ensured = append(r.ensured, height)
}

func (r *ensureFromRecorder) takeEnsured() []uint64 {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := append([]uint64(nil), r.ensured...)
	r.ensured = nil
	return out
}

func newTestStateMachine(
	t *testing.T,
	escrowID string,
	config types.SessionConfig,
	group []types.SlotAssignment,
	balance uint64,
	userAddr string,
	verifier signing.Verifier,
	opts ...state.SMOption,
) *state.StateMachine {
	t.Helper()
	opts = append([]state.SMOption{
		state.WithStateRootAndProtocolVersion("v6"),
		state.WithHeaderTimes(polledSource(t)),
	}, opts...)
	sm, err := state.NewStateMachine(escrowID, config, group, balance, userAddr, verifier, testutil.MustMemoryStore(t, escrowID, userAddr, config, group, balance), opts...)
	require.NoError(t, err)
	return sm
}

func recoverForTest(
	t *testing.T,
	store storage.Storage,
	signer signing.Signer,
	verifier signing.Verifier,
	escrowID string,
	boundVersion string,
	group []types.SlotAssignment,
	clients []HostClient,
	smOpts ...state.SMOption,
) (*Session, *state.StateMachine, error) {
	t.Helper()
	smOpts = append([]state.SMOption{state.WithHeaderTimes(polledSource(t))}, smOpts...)
	return RecoverSession(store, signer, verifier, escrowID, boundVersion, group, clients, smOpts...)
}

func newTestStore(t *testing.T) *storage.SQLite {
	t.Helper()
	db, err := storage.NewSQLite(filepath.Join(t.TempDir(), "test.db"))
	require.NoError(t, err)
	t.Cleanup(func() { db.Close() })
	return db
}

func setupRecoverableSession(
	t *testing.T, numHosts int, numInferences int, store storage.Storage,
) ([]types.SlotAssignment, []*signing.Secp256k1Signer, *signing.Secp256k1Signer) {
	t.Helper()
	hosts := make([]*signing.Secp256k1Signer, numHosts)
	for i := range hosts {
		hosts[i] = testutil.MustGenerateKey(t)
	}
	user := testutil.MustGenerateKey(t)
	group := testutil.MakeGroup(hosts)
	config := testutil.DefaultConfig(numHosts)
	verifier := signing.NewSecp256k1Verifier()

	require.NoError(t, store.CreateSession(storage.CreateSessionParams{
		EscrowID:       "escrow-1",
		Version:        "v6",
		CreatorAddr:    user.Address(),
		Config:         config,
		Group:          group,
		InitialBalance: 100000,
	}))

	clients := make([]HostClient, numHosts)
	for i := range hosts {
		sm := newTestStateMachine(t, "escrow-1", config, group, 100000, user.Address(), verifier)
		engine := stub.NewInferenceEngine()
		h, err := host.NewHost(sm, hosts[i], engine, "escrow-1", group, nil, host.WithGrace(10))
		require.NoError(t, err)
		clients[i] = &InProcessClient{Host: h}
	}

	userSM := newTestStateMachine(t, "escrow-1", config, group, 100000, user.Address(), verifier)
	session, err := NewSession(userSM, user, "escrow-1", group, clients, verifier, WithStorage(store))
	require.NoError(t, err)

	ctx := context.Background()
	params := InferenceParams{
		Model: "llama", Prompt: testutil.TestPrompt,
		InputLength: 100, MaxTokens: testutil.TestMaxTokens, StartedAt: 1000,
	}

	for i := 0; i < numInferences; i++ {
		_, err := session.SendInference(ctx, params)
		require.NoError(t, err)
	}
	flushSignatureWriter(session)

	return group, hosts, user
}

func flushSignatureWriter(s *Session) {
	s.mu.Lock()
	writer := s.signatureWriter
	s.mu.Unlock()
	if writer != nil {
		writer.flush()
	}
}

func TestRecoverSession_HappyPath(t *testing.T) {
	store := newTestStore(t)
	numHosts := 3
	numInferences := 5

	group, hosts, user := setupRecoverableSession(t, numHosts, numInferences, store)

	config := testutil.DefaultConfig(numHosts)
	verifier := signing.NewSecp256k1Verifier()

	clients := make([]HostClient, numHosts)
	for i := range hosts {
		sm := newTestStateMachine(t, "escrow-1", config, group, 100000, user.Address(), verifier)
		engine := stub.NewInferenceEngine()
		h, err := host.NewHost(sm, hosts[i], engine, "escrow-1", group, nil, host.WithGrace(10))
		require.NoError(t, err)
		clients[i] = &InProcessClient{Host: h}
	}

	session, _, err := recoverForTest(t, store, user, verifier, "escrow-1", "v6", group, clients)
	require.NoError(t, err)
	t.Cleanup(func() { flushSignatureWriter(session) })
	require.Equal(t, uint64(numInferences), session.Nonce())
	require.Len(t, session.Diffs(), numInferences)

	ctx := context.Background()
	params := InferenceParams{
		Model: "llama", Prompt: testutil.TestPrompt,
		InputLength: 100, MaxTokens: testutil.TestMaxTokens, StartedAt: 1000,
	}
	resp, err := session.SendInference(ctx, params)
	require.NoError(t, err)
	require.Equal(t, uint64(numInferences+1), resp.Nonce)
}

// Test flow:
// 1. Persist one diff that starts an inference with max_tokens below the floor this build refuses.
// 2. Require restart to replay that diff and reach nonce 1 with one diff held.
func TestRecoverSession_ReplaysADiffWrittenBeforeTheMaxTokensFloor(t *testing.T) {
	store := newTestStore(t)
	numHosts := 3
	hosts := make([]*signing.Secp256k1Signer, numHosts)
	for i := range hosts {
		hosts[i] = testutil.MustGenerateKey(t)
	}
	user := testutil.MustGenerateKey(t)
	group := testutil.MakeGroup(hosts)
	config := testutil.DefaultConfig(numHosts)
	verifier := signing.NewSecp256k1Verifier()

	require.NoError(t, store.CreateSession(storage.CreateSessionParams{
		EscrowID:       "escrow-1",
		Version:        "v6",
		CreatorAddr:    user.Address(),
		Config:         config,
		Group:          group,
		InitialBalance: 100000,
	}))

	subFloor := []*types.DevshardTx{{Tx: &types.DevshardTx_StartInference{StartInference: &types.MsgStartInference{
		InferenceId: 1, PromptHash: []byte("prompt"), Model: "llama",
		InputLength: 100, MaxTokens: 0,
	}}}}

	writerSM := newTestStateMachine(t, "escrow-1", config, group, 100000, user.Address(), verifier)
	_, err := writerSM.ApplyLocal(1, subFloor)
	require.ErrorIs(t, err, types.ErrMaxTokensBelowFloor, "the fixture must be a diff this build refuses to author")
	root, err := writerSM.ApplyLocalPersisted(1, subFloor)
	require.NoError(t, err)
	require.NoError(t, store.AppendDiff("escrow-1", types.DiffRecord{
		Diff:      testutil.SignDiffWithRoot(t, user, "escrow-1", 1, subFloor, root),
		StateHash: root,
	}))

	clients := make([]HostClient, numHosts)
	for i := range hosts {
		sm := newTestStateMachine(t, "escrow-1", config, group, 100000, user.Address(), verifier)
		h, err := host.NewHost(sm, hosts[i], stub.NewInferenceEngine(), "escrow-1", group, nil, host.WithGrace(10))
		require.NoError(t, err)
		clients[i] = &InProcessClient{Host: h}
	}

	session, _, err := recoverForTest(t, store, user, verifier, "escrow-1", "v6", group, clients)
	require.NoError(t, err)
	require.Equal(t, uint64(1), session.Nonce())
	require.Len(t, session.Diffs(), 1)
}

func TestRecoverSession_EmptySession(t *testing.T) {
	store := newTestStore(t)
	hosts := make([]*signing.Secp256k1Signer, 3)
	for i := range hosts {
		hosts[i] = testutil.MustGenerateKey(t)
	}
	user := testutil.MustGenerateKey(t)
	group := testutil.MakeGroup(hosts)
	config := testutil.DefaultConfig(3)
	verifier := signing.NewSecp256k1Verifier()

	require.NoError(t, store.CreateSession(storage.CreateSessionParams{
		EscrowID:       "escrow-1",
		Version:        "v6",
		CreatorAddr:    user.Address(),
		Config:         config,
		Group:          group,
		InitialBalance: 100000,
	}))

	clients := make([]HostClient, 3)
	for i := range hosts {
		sm := newTestStateMachine(t, "escrow-1", config, group, 100000, user.Address(), verifier)
		h, err := host.NewHost(sm, hosts[i], stub.NewInferenceEngine(), "escrow-1", group, nil)
		require.NoError(t, err)
		clients[i] = &InProcessClient{Host: h}
	}

	session, _, err := recoverForTest(t, store, user, verifier, "escrow-1", "v6", group, clients)
	require.NoError(t, err)
	require.Equal(t, uint64(0), session.Nonce())
}

func setupRecoverableHeartbeatSession(
	t *testing.T,
	store storage.Storage,
	height *uint64,
	now *time.Time,
) (*Session, []types.SlotAssignment, []*signing.Secp256k1Signer, *signing.Secp256k1Signer) {
	t.Helper()
	return setupRecoverableHeartbeatSessionConfig(t, store, height, now, nil)
}

func setupRecoverableHeartbeatSessionConfig(
	t *testing.T,
	store storage.Storage,
	height *uint64,
	now *time.Time,
	mutateConfig func(*types.SessionConfig),
) (*Session, []types.SlotAssignment, []*signing.Secp256k1Signer, *signing.Secp256k1Signer) {
	t.Helper()
	session, group, hosts, user := setupRecoverableHeartbeatSessionWithOracles(
		t, store, height, now, newSessionOracles(3, *height, []byte{0xaa}), mutateConfig)
	seedFloorByInference(t, session)
	return session, group, hosts, user
}

func setupRecoverableSeedSession(
	t *testing.T,
	store storage.Storage,
	height uint64,
) (*Session, []types.SlotAssignment, []*signing.Secp256k1Signer, *signing.Secp256k1Signer, []*seededInProcessClient) {
	t.Helper()
	const numHosts = 3
	hosts := make([]*signing.Secp256k1Signer, numHosts)
	for i := range hosts {
		hosts[i] = testutil.MustGenerateKey(t)
	}
	user := testutil.MustGenerateKey(t)
	group := testutil.MakeGroup(hosts)
	config := testutil.DefaultConfig(numHosts)
	verifier := signing.NewSecp256k1Verifier()

	require.NoError(t, store.CreateSession(storage.CreateSessionParams{
		EscrowID:       "escrow-1",
		Version:        "v6",
		CreatorAddr:    user.Address(),
		Config:         config,
		Group:          group,
		InitialBalance: 100000,
	}))

	seedClients := make([]*seededInProcessClient, numHosts)
	clients := make([]HostClient, numHosts)
	for i := range hosts {
		sm := newTestStateMachine(t, "escrow-1", config, group, 100000, user.Address(), verifier)
		h, err := host.NewHost(sm, hosts[i], stub.NewInferenceEngine(), "escrow-1", group, nil, host.WithGrace(100))
		require.NoError(t, err)
		seedClients[i] = &seededInProcessClient{
			InProcessClient: &InProcessClient{Host: h},
			height:          height,
			hash:            []byte{0xaa, byte(i + 1)},
		}
		clients[i] = seedClients[i]
	}

	userSM := newTestStateMachine(t, "escrow-1", config, group, 100000, user.Address(), verifier)
	session, err := NewSession(userSM, user, "escrow-1", group, clients, verifier,
		WithStorage(store),
		WithHeightSyncCadence(10, uint64(numHosts)),
	)
	require.NoError(t, err)
	return session, group, hosts, user, seedClients
}

func setupRecoverableHeartbeatSessionWithOracles(
	t *testing.T,
	store storage.Storage,
	height *uint64,
	now *time.Time,
	oracles []*sessionOracle,
	mutateConfig ...func(*types.SessionConfig),
) (*Session, []types.SlotAssignment, []*signing.Secp256k1Signer, *signing.Secp256k1Signer) {
	t.Helper()
	const numHosts = 3
	require.Len(t, oracles, numHosts)
	hosts := make([]*signing.Secp256k1Signer, numHosts)
	for i := range hosts {
		hosts[i] = testutil.MustGenerateKey(t)
	}
	user := testutil.MustGenerateKey(t)
	group := testutil.MakeGroup(hosts)
	config := testutil.DefaultConfig(numHosts)
	for _, mutate := range mutateConfig {
		if mutate != nil {
			mutate(&config)
		}
	}
	verifier := signing.NewSecp256k1Verifier()

	require.NoError(t, store.CreateSession(storage.CreateSessionParams{
		EscrowID:       "escrow-1",
		Version:        "v6",
		CreatorAddr:    user.Address(),
		Config:         config,
		Group:          group,
		InitialBalance: 100000,
	}))

	clients := make([]HostClient, numHosts)
	for i := range hosts {
		sm := newTestStateMachine(t, "escrow-1", config, group, 100000, user.Address(), verifier)
		h, err := host.NewHost(sm, hosts[i], stub.NewInferenceEngine(), "escrow-1", group, nil,
			host.WithGrace(100),
			host.WithChainOracle(oracles[i]),
		)
		require.NoError(t, err)
		clients[i] = &InProcessClient{Host: h}
	}

	userSM := newTestStateMachine(t, "escrow-1", config, group, 100000, user.Address(), verifier)
	session, err := NewSession(userSM, user, "escrow-1", group, clients, verifier,
		WithStorage(store),
		WithHeightSyncCadence(10, uint64(numHosts)),
		WithObservedHeight(func() (uint64, []byte, bool) {
			h := *height
			if h == 0 {
				return 0, nil, false
			}
			return h, []byte{0xaa}, true
		}),
		WithHeartbeatClock(func() time.Time { return *now }),
	)
	require.NoError(t, err)
	return session, group, hosts, user
}

func recoverHeartbeatSession(
	t *testing.T,
	store storage.Storage,
	group []types.SlotAssignment,
	hosts []*signing.Secp256k1Signer,
	user *signing.Secp256k1Signer,
	height *uint64,
) *Session {
	t.Helper()
	config := testutil.DefaultConfig(len(hosts))
	verifier := signing.NewSecp256k1Verifier()
	clients := make([]HostClient, len(hosts))
	for i := range hosts {
		sm := newTestStateMachine(t, "escrow-1", config, group, 100000, user.Address(), verifier)
		h, err := host.NewHost(sm, hosts[i], stub.NewInferenceEngine(), "escrow-1", group, nil, host.WithGrace(100))
		require.NoError(t, err)
		clients[i] = &InProcessClient{Host: h}
	}
	session, _, err := recoverForTest(t, store, user, verifier, "escrow-1", "v6", group, clients)
	require.NoError(t, err)
	session.SetHeightSyncCadence(10, uint64(len(hosts)))
	session.SetObservedHeight(func() (uint64, []byte, bool) {
		h := *height
		if h == 0 {
			return 0, nil, false
		}
		return h, []byte{0xaa}, true
	})
	return session
}

func turnStarts(diffs []types.Diff, slots uint64) []uint64 {
	var starts []uint64
	var openEnd uint64
	for _, d := range diffs {
		hasHB := false
		for _, tx := range d.Txs {
			if tx.GetHeartbeat() != nil {
				hasHB = true
				break
			}
		}
		if !hasHB {
			continue
		}
		if len(starts) > 0 && d.Nonce <= openEnd {
			continue
		}
		starts = append(starts, d.Nonce)
		openEnd = d.Nonce + slots - 1
	}
	return starts
}

func nthTurn(diffs []types.Diff, slots, ordinal uint64) uint64 {
	starts := turnStarts(diffs, slots)
	if ordinal == 0 || ordinal > uint64(len(starts)) {
		return 0
	}
	return starts[ordinal-1]
}

func lastTurn(diffs []types.Diff, slots uint64) uint64 {
	starts := turnStarts(diffs, slots)
	if len(starts) == 0 {
		return 0
	}
	return starts[len(starts)-1]
}

func journalDiffs(t *testing.T, session *Session) []types.Diff {
	t.Helper()
	if session.store == nil || session.Nonce() == 0 {
		return session.Diffs()
	}
	recs, err := session.store.GetDiffs(session.escrowID, 1, session.Nonce())
	require.NoError(t, err)
	out := make([]types.Diff, len(recs))
	for i, rec := range recs {
		out[i] = rec.Diff
	}
	return out
}

func heartbeatTxForTurn(diffs []types.Diff, turnStart uint64) *types.MsgHeartbeat {
	if turnStart == 0 {
		return nil
	}
	for _, d := range diffs {
		if d.Nonce != turnStart {
			continue
		}
		for _, tx := range d.Txs {
			if inner := tx.GetHeartbeat(); inner != nil {
				return inner
			}
		}
	}
	return nil
}

func TestRecoverSession_HeartbeatContinuesTurnStart(t *testing.T) {
	store := newTestStore(t)
	var height uint64 = 100
	now := time.Unix(1000, 0).UTC()
	session, group, hosts, user := setupRecoverableHeartbeatSession(t, store, &height, &now)
	ctx := context.Background()
	interval := heightsync.DefaultHeartbeatConfig().Interval

	for turn := uint64(1); turn <= 3; turn++ {
		require.NoError(t, session.MaybeHeartbeat(ctx), "turn %d", turn)
		rec := session.HeartbeatTurnTracker().Latest()
		require.NotNil(t, rec, "turn %d", turn)
		require.Equal(t, heightsync.TurnComplete, rec.State, "turn %d", turn)
		if turn < 3 {
			now = now.Add(interval + time.Second)
		}
	}
	thirdTurn := lastTurn(journalDiffs(t, session), 3)
	require.Equal(t, thirdTurn, session.StateMachine().HeightSyncLatestTurnStart())
	require.NoError(t, session.FlushSnapshot())
	require.NoError(t, session.Close())

	recovered := recoverHeartbeatSession(t, store, group, hosts, user, &height)
	t.Cleanup(func() { _ = recovered.Close() })

	require.Equal(t, thirdTurn, recovered.StateMachine().HeightSyncLatestTurnStart(),
		"recovery restores the turn identity the log assigned")
	prev := recovered.HeartbeatTurnTracker().Latest()
	require.NotNil(t, prev, "recovered producer must hold turn 3 before composing turn 4")
	require.Equal(t, heightsync.TurnComplete, prev.State)

	require.NoError(t, recovered.MaybeHeartbeat(ctx))
	hb := heartbeatTxForTurn(journalDiffs(t, recovered), lastTurn(journalDiffs(t, recovered), 3))
	require.NotNil(t, hb, "recovery must compose a fresh turn")
	require.Greater(t, lastTurn(journalDiffs(t, recovered), 3), thirdTurn,
		"the new turn opens after the span the third turn owned")
	require.Len(t, hb.SyncVector, 3)
	for i, ent := range hb.SyncVector {
		require.Equal(t, types.AckStatus_ACKED, ent.Status, "slot %d", i)
	}
}

// Test flow:
// 1. Crash after persisting a drain nonce and before dispatch.
// 2. Require recovery catch-up to deliver it.
func TestRecoverSession_HeartbeatDrainCatchUpAfterCrashBeforeDispatch(t *testing.T) {
	store := newTestStore(t)
	var height uint64 = 100
	now := time.Unix(1000, 0).UTC()
	oracles := newSessionOracles(3, height, []byte{0xaa})
	session, group, hosts, user := setupRecoverableHeartbeatSessionWithOracles(t, store, &height, &now, oracles)
	seedFloorByInference(t, session)
	ctx := context.Background()
	seedNonce := session.Nonce()

	setSessionOraclesHeight(oracles, 150)
	height = 150
	_, err := session.SendInference(ctx, InferenceParams{
		Model: "llama", Prompt: testutil.TestPrompt,
		InputLength: 100, MaxTokens: testutil.TestMaxTokens, StartedAt: 1000,
	})
	require.NoError(t, err)

	now = now.Add(heightsync.DefaultHeartbeatConfig().Interval + time.Second)
	composed, err := session.composeHeartbeatSpan()
	require.NoError(t, err)
	require.NotEmpty(t, composed)

	confirmNonce, confirmH, ok := firstRaisingFinish(session.Diffs(), seedNonce)
	require.True(t, ok)
	require.Equal(t, uint64(150), confirmH)
	span := heartbeatDiffsAfter(session.Diffs(), seedNonce)
	require.NotEmpty(t, span)
	require.Greater(t, span[0].Nonce, confirmNonce)

	require.NoError(t, session.Close())

	recovered := recoverHeartbeatSession(t, store, group, hosts, user, &height)
	t.Cleanup(func() { _ = recovered.Close() })
	recovered.clock = func() time.Time { return now }

	for i, c := range recovered.Clients() {
		h, ok := c.(*InProcessClient)
		require.True(t, ok, "host %d", i)
		require.Zero(t, h.Host.LatestNonce(), "crash before dispatch: hosts never saw the drain")
	}

	_, err = recovered.SendInference(ctx, InferenceParams{
		Model: "llama", Prompt: testutil.TestPrompt,
		InputLength: 100, MaxTokens: testutil.TestMaxTokens, StartedAt: 1000,
	})
	require.NoError(t, err)
	var caught uint64
	for i, c := range recovered.Clients() {
		h, ok := c.(*InProcessClient)
		require.True(t, ok, "host %d", i)
		if n := h.Host.LatestNonce(); n > caught {
			caught = n
		}
	}
	require.GreaterOrEqual(t, caught, confirmNonce,
		"recovery catch-up must deliver the persisted drain confirm")
}

func TestRecoverSession_HeartbeatPendingAckLossDoesNotDuplicateTurnOrStall(t *testing.T) {
	store := newTestStore(t)
	var height uint64 = 100
	now := time.Unix(1000, 0).UTC()
	session, group, hosts, user := setupRecoverableHeartbeatSession(t, store, &height, &now)
	ctx := context.Background()
	base := session.Nonce()
	firstTurn := base + 1

	span, err := session.composeHeartbeatSpan()
	require.NoError(t, err)
	require.Len(t, span, 3, "sanity: the heartbeat span should address every slot")
	session.dispatchHeartbeatSpan(ctx, span)
	require.Len(t, heightAcksInTxs(session.PendingTxs()), 3,
		"host acks exist only in the recovered-away pending mempool before flush")
	require.Equal(t, base+3, session.Nonce())
	require.Equal(t, firstTurn, session.StateMachine().HeightSyncLatestTurnStart())
	require.Equal(t, heightsync.TurnOpen, session.HeartbeatTurnTracker().Record(firstTurn).State)
	require.NoError(t, session.Close())

	recovered, _, err := recoverForTest(t, store, user, signing.NewSecp256k1Verifier(),
		"escrow-1", "v6", group,
		recoveryHeartbeatClients(t, group, hosts, user))
	require.NoError(t, err)
	t.Cleanup(func() { _ = recovered.Close() })
	recovered.SetHeightSyncCadence(10, uint64(len(hosts)))
	recovered.SetObservedHeight(func() (uint64, []byte, bool) { return height, []byte{0xaa}, true })
	recoveredAt := time.Now()
	recovered.clock = func() time.Time { return recoveredAt }

	require.Empty(t, recovered.PendingTxs(), "pending height acks are process-local and disappear on restart")
	require.Equal(t, base+3, recovered.Nonce())
	require.Equal(t, firstTurn, recovered.StateMachine().HeightSyncLatestTurnStart())
	require.Equal(t, heightsync.TurnOpen, recovered.HeartbeatTurnTracker().Record(firstTurn).State)

	require.NoError(t, recovered.MaybeHeartbeat(ctx))
	require.Equal(t, base+3, recovered.Nonce(),
		"the recovered in-flight turn must suppress an immediate duplicate turn")
	require.Len(t, heartbeatsForTurn(journalDiffs(t, recovered), firstTurn, 3), 3)
	require.Empty(t, heartbeatsForTurn(journalDiffs(t, recovered), nthTurn(journalDiffs(t, recovered), 3, 2), 3))

	height = 101
	recoveredAt = recoveredAt.Add(recovered.heartbeat.Config().TurnTimeout + time.Second)
	require.NoError(t, recovered.MaybeHeartbeat(ctx))
	require.GreaterOrEqual(t, recovered.Nonce(), base+6,
		"lost pre-flush acks must not permanently stall the heartbeat producer")
	require.Len(t, heartbeatsForTurn(journalDiffs(t, recovered), firstTurn, 3), 3,
		"recovery must not replay or duplicate the abandoned first span")
	require.Len(t, heartbeatsForTurn(journalDiffs(t, recovered), nthTurn(journalDiffs(t, recovered), 3, 2), 3), 3,
		"after TurnTimeout the producer may abandon the lost-ack turn and open the next one")
	require.NotNil(t, recovered.HeartbeatTurnTracker().Latest())
	require.Equal(t, lastTurn(journalDiffs(t, recovered), 3), recovered.StateMachine().HeightSyncLatestTurnStart())
}

func TestRecoverSession_HeartbeatPartialPendingAckLossDoesNotStall(t *testing.T) {
	store := newTestStore(t)
	var height uint64 = 100
	now := time.Unix(1000, 0).UTC()
	session, group, hosts, user := setupRecoverableHeartbeatSession(t, store, &height, &now)
	ctx := context.Background()
	base := session.Nonce()
	firstTurn := base + 1

	span, err := session.composeHeartbeatSpan()
	require.NoError(t, err)
	require.Len(t, span, 3)
	session.dispatchHeartbeatSpan(ctx, span[:1])
	require.Len(t, heightAcksInTxs(session.PendingTxs()), 1,
		"only one volatile ack made it back before restart")
	require.NoError(t, session.Close())

	recovered, _, err := recoverForTest(t, store, user, signing.NewSecp256k1Verifier(),
		"escrow-1", "v6", group,
		recoveryHeartbeatClients(t, group, hosts, user))
	require.NoError(t, err)
	t.Cleanup(func() { _ = recovered.Close() })
	recovered.SetHeightSyncCadence(10, uint64(len(hosts)))
	recovered.SetObservedHeight(func() (uint64, []byte, bool) { return height, []byte{0xaa}, true })
	recoveredAt := time.Now()
	recovered.clock = func() time.Time { return recoveredAt }

	require.Empty(t, recovered.PendingTxs())
	require.Equal(t, base+3, recovered.Nonce())
	require.Equal(t, firstTurn, recovered.StateMachine().HeightSyncLatestTurnStart())
	require.Equal(t, heightsync.TurnOpen, recovered.HeartbeatTurnTracker().Record(firstTurn).State)
	require.NoError(t, recovered.MaybeHeartbeat(ctx))
	require.Equal(t, base+3, recovered.Nonce(), "open turn suppresses immediate duplicate span")
	require.Empty(t, heartbeatsForTurn(journalDiffs(t, recovered), nthTurn(journalDiffs(t, recovered), 3, 2), 3))

	height = 101
	recoveredAt = recoveredAt.Add(recovered.heartbeat.Config().TurnTimeout + time.Second)
	require.NoError(t, recovered.MaybeHeartbeat(ctx))
	require.Len(t, heartbeatsForTurn(journalDiffs(t, recovered), firstTurn, 3), 3)
	require.Len(t, heartbeatsForTurn(journalDiffs(t, recovered), nthTurn(journalDiffs(t, recovered), 3, 2), 3), 3)
	require.Equal(t, lastTurn(journalDiffs(t, recovered), 3), recovered.StateMachine().HeightSyncLatestTurnStart())
}

func TestRecoverSession_HeartbeatPartialAckDurableLossReportsSyncVector(t *testing.T) {
	store := newTestStore(t)
	var height uint64 = 100
	now := time.Unix(1000, 0).UTC()
	session, group, hosts, user := setupRecoverableHeartbeatSession(t, store, &height, &now)
	ctx := context.Background()
	base := session.Nonce()
	firstTurn := base + 1

	span, err := session.composeHeartbeatSpan()
	require.NoError(t, err)
	require.Len(t, span, 3)
	session.dispatchHeartbeatSpan(ctx, span[:1])
	require.Len(t, heightAcksInTxs(session.PendingTxs()), 1)
	session.mu.Lock()
	ackDiff, _, err := session.composeDiffLocked(context.Background(), nil)
	session.mu.Unlock()
	require.NoError(t, err)
	require.Len(t, heightAcksInDiffs([]types.Diff{ackDiff}), 1,
		"one ack reached durable diff before the remaining volatile acks were lost")
	rec := session.HeartbeatTurnTracker().Record(firstTurn)
	require.NotNil(t, rec)
	require.Equal(t, heightsync.TurnOpen, rec.State)
	require.NoError(t, session.Close())

	recovered, _, err := recoverForTest(t, store, user, signing.NewSecp256k1Verifier(),
		"escrow-1", "v6", group,
		recoveryHeartbeatClients(t, group, hosts, user))
	require.NoError(t, err)
	t.Cleanup(func() { _ = recovered.Close() })
	recovered.SetHeightSyncCadence(10, uint64(len(hosts)))
	recovered.SetObservedHeight(func() (uint64, []byte, bool) { return height, []byte{0xaa}, true })
	recoveredAt := time.Now().Add(recovered.heartbeat.Config().TurnTimeout + time.Second)
	recovered.clock = func() time.Time { return recoveredAt }

	require.Equal(t, base+4, recovered.Nonce())
	rec = recovered.HeartbeatTurnTracker().Record(firstTurn)
	require.NotNil(t, rec)
	require.Equal(t, heightsync.TurnOpen, rec.State)
	require.Len(t, rec.Acks, 1)

	height = 101
	require.NoError(t, recovered.MaybeHeartbeat(ctx))
	hb := heartbeatTxForTurn(journalDiffs(t, recovered), nthTurn(journalDiffs(t, recovered), 3, 2))
	require.NotNil(t, hb)
	require.Len(t, hb.SyncVector, 3)
	statuses := syncVectorStatuses(hb.SyncVector)
	require.Equal(t, types.AckStatus_ACKED, statuses[span[0].hostIdx])
	for slot := 0; slot < len(hosts); slot++ {
		if slot == span[0].hostIdx {
			continue
		}
		require.Equal(t, types.AckStatus_MISSING, statuses[slot], "slot %d", slot)
	}
}

func TestRecoverSession_HeartbeatLateOldAckDoesNotCreditNewTurn(t *testing.T) {
	store := newTestStore(t)
	var height uint64 = 100
	now := time.Unix(1000, 0).UTC()
	session, group, hosts, user := setupRecoverableHeartbeatSession(t, store, &height, &now)
	ctx := context.Background()

	span, err := session.composeHeartbeatSpan()
	require.NoError(t, err)
	require.Len(t, span, 3)
	session.dispatchHeartbeatSpan(ctx, span[:1])
	oldAck := heightAcksInTxs(session.PendingTxs())[0]
	require.NoError(t, session.Close())

	recovered, _, err := recoverForTest(t, store, user, signing.NewSecp256k1Verifier(),
		"escrow-1", "v6", group,
		recoveryHeartbeatClients(t, group, hosts, user))
	require.NoError(t, err)
	t.Cleanup(func() { _ = recovered.Close() })
	recovered.SetHeightSyncCadence(10, uint64(len(hosts)))
	recovered.SetObservedHeight(func() (uint64, []byte, bool) { return height, []byte{0xaa}, true })
	recoveredAt := time.Now().Add(recovered.heartbeat.Config().TurnTimeout + time.Second)
	recovered.clock = func() time.Time { return recoveredAt }

	height = 101
	require.NoError(t, recovered.MaybeHeartbeat(ctx))
	rec2Before := recovered.HeartbeatTurnTracker().Latest()
	require.NotNil(t, rec2Before)
	require.NotEmpty(t, rec2Before.Acks)
	rec2AcksBefore := ackNoncesBySlot(rec2Before)
	nonceAfterTurn2 := recovered.Nonce()
	rootBefore, err := recovered.StateMachine().ComputeStateRoot()
	require.NoError(t, err)
	floorBefore, floorHashBefore, floorKnownBefore := recovered.StateMachine().HeightSyncFloorAsOf(nonceAfterTurn2 + 1)

	require.NoError(t, recovered.ProcessResponse(span[0].hostIdx, &host.HostResponse{
		Nonce:   recovered.Nonce(),
		Mempool: []*types.DevshardTx{{Tx: &types.DevshardTx_HeightAck{HeightAck: oldAck}}},
	}, recovered.Nonce()))
	require.Empty(t, heightAcksInTxs(recovered.PendingTxs()),
		"the late old ack was already recovered through catch-up and must not be queued again")
	require.Equal(t, nonceAfterTurn2, recovered.Nonce())
	rec2After := recovered.HeartbeatTurnTracker().Latest()
	require.Equal(t, rec2AcksBefore, ackNoncesBySlot(rec2After),
		"a late ack for the first turn must not count as an ack for the second")
	rootAfter, err := recovered.StateMachine().ComputeStateRoot()
	require.NoError(t, err)
	require.Equal(t, rootBefore, rootAfter, "duplicate old ack must not change state root")
	floorAfter, floorHashAfter, floorKnownAfter := recovered.StateMachine().HeightSyncFloorAsOf(nonceAfterTurn2 + 1)
	require.Equal(t, floorKnownBefore, floorKnownAfter)
	require.Equal(t, floorBefore, floorAfter)
	require.Equal(t, floorHashBefore, floorHashAfter)
}

func TestRecoverSession_HeartbeatAckFlushPersistedBeforeHostCatchup(t *testing.T) {
	store := newTestStore(t)
	var height uint64 = 100
	now := time.Unix(1000, 0).UTC()
	session, group, hosts, user := setupRecoverableHeartbeatSession(t, store, &height, &now)
	ctx := context.Background()
	base := session.Nonce()
	firstTurn := base + 1

	span, err := session.composeHeartbeatSpan()
	require.NoError(t, err)
	require.Len(t, span, 3)
	session.dispatchHeartbeatSpan(ctx, span)
	require.Len(t, heightAcksInTxs(session.PendingTxs()), 3)
	session.mu.Lock()
	ackDiff, ackHostIdx, err := session.composeDiffLocked(context.Background(), nil)
	session.mu.Unlock()
	require.NoError(t, err)
	require.Equal(t, base+4, ackDiff.Nonce)
	require.Len(t, heightAcksInDiffs([]types.Diff{ackDiff}), 3)
	require.Equal(t, heightsync.TurnComplete, session.HeartbeatTurnTracker().Record(firstTurn).State)
	require.Less(t, session.hostSyncNonce[ackHostIdx], ackDiff.Nonce,
		"the ack-flush diff is durable before the target host receives it")
	require.NoError(t, session.Close())

	recoveryClients := recoveryHeartbeatClients(t, group, hosts, user)
	targetHost := recoveryClients[ackHostIdx].(*InProcessClient).Host
	require.Zero(t, targetHost.LatestNonce(),
		"fresh recovered host has not received the persisted ack-flush diff yet")

	recovered, _, err := recoverForTest(t, store, user, signing.NewSecp256k1Verifier(),
		"escrow-1", "v6", group,
		recoveryClients)
	require.NoError(t, err)
	t.Cleanup(func() { _ = recovered.Close() })
	recovered.SetHeightSyncCadence(10, uint64(len(hosts)))
	recovered.SetObservedHeight(func() (uint64, []byte, bool) { return height, []byte{0xaa}, true })

	require.Equal(t, base+4, recovered.Nonce())
	require.Less(t, recovered.hostSyncNonce[ackHostIdx], ackDiff.Nonce,
		"recovered cursor may still be behind the latest durable nonce")
	require.Equal(t, heightsync.TurnComplete, recovered.HeartbeatTurnTracker().Record(firstTurn).State)
	rootBefore, err := recovered.StateMachine().ComputeStateRoot()
	require.NoError(t, err)
	diffCountBefore := len(recovered.Diffs())
	require.NoError(t, recovered.sendCatchUp(ctx, ackHostIdx))
	require.Equal(t, ackDiff.Nonce, recovered.hostSyncNonce[ackHostIdx])
	require.Equal(t, ackDiff.Nonce, targetHost.LatestNonce(),
		"catch-up must apply the persisted ack-flush diff to the lagging host")
	require.Equal(t, base+4, recovered.Nonce(), "catch-up must not compose a duplicate ack-flush diff")
	require.Len(t, recovered.Diffs(), diffCountBefore, "catch-up replays existing diffs only")
	rootAfter, err := recovered.StateMachine().ComputeStateRoot()
	require.NoError(t, err)
	require.Equal(t, rootBefore, rootAfter, "catch-up must not mutate sequencer state")
	require.Empty(t, recovered.PendingTxs())
}

// Test flow:
// 1. Recover a producer with an empty courier view.
// 2. Require it to keep the cadence and stamp the floor rebuilt from the store.
func TestRecoverSession_BlindCourierStillHeartbeatsCarryingTheFloor(t *testing.T) {
	store := newTestStore(t)
	var height uint64 = 100
	now := time.Unix(1000, 0).UTC()
	session, group, hosts, user := setupRecoverableHeartbeatSession(t, store, &height, &now)
	ctx := context.Background()
	base := session.Nonce()

	span, err := session.composeHeartbeatSpan()
	require.NoError(t, err)
	require.Len(t, span, 3)
	session.dispatchHeartbeatSpan(ctx, span[:1])
	require.Len(t, heightAcksInTxs(session.PendingTxs()), 1)
	require.NoError(t, session.Close())

	recovered, _, err := recoverForTest(t, store, user, signing.NewSecp256k1Verifier(),
		"escrow-1", "v6", group,
		recoveryHeartbeatClients(t, group, hosts, user))
	require.NoError(t, err)
	t.Cleanup(func() { _ = recovered.Close() })
	recovered.SetHeightSyncCadence(10, uint64(len(hosts)))
	recovered.SetObservedHeight(func() (uint64, []byte, bool) { return 0, nil, false })
	recoveredAt := time.Now()
	recovered.clock = func() time.Time { return recoveredAt }

	floor, _, known := recovered.StateMachine().HeightSyncFloorAsOf(recovered.Nonce() + 1)
	require.True(t, known, "the floor is a fold of the log and survives the restart")
	require.Equal(t, uint64(100), floor)

	require.NoError(t, recovered.MaybeHeartbeat(ctx))
	require.Equal(t, base+3, recovered.Nonce(),
		"the recovered in-flight turn still suppresses an immediate duplicate")
	require.Empty(t, heartbeatsForTurn(journalDiffs(t, recovered), nthTurn(journalDiffs(t, recovered), 3, 2), 3))

	recoveredAt = recoveredAt.Add(recovered.heartbeat.Config().TurnTimeout + time.Second)
	require.NoError(t, recovered.MaybeHeartbeat(ctx))
	secondTurn := nthTurn(journalDiffs(t, recovered), 3, 2)
	require.Len(t, heartbeatsForTurn(journalDiffs(t, recovered), secondTurn, 3), 3,
		"after TurnTimeout the next turn opens, blank courier view or not")
	hb := heartbeatTxForTurn(journalDiffs(t, recovered), secondTurn)
	require.NotNil(t, hb)
	require.Equal(t, uint64(100), hb.ObservedHeight, "the stamp is F, which no local view can move")
	require.Zero(t, recovered.HeartbeatSkippedNoHeight(),
		"a missing courier tip is not a missing height: F is what the cadence needs")
	require.Equal(t, lastTurn(journalDiffs(t, recovered), 3), recovered.StateMachine().HeightSyncLatestTurnStart())
}

func TestRecoverSession_SeedBeforeFirstDurableDiffStaysVolatile(t *testing.T) {
	store := newTestStore(t)
	session, group, hosts, user, seedClients := setupRecoverableSeedSession(t, store, 55)
	ctx := context.Background()

	session.SeedHeightSync(ctx)
	seeded := 0
	for _, client := range seedClients {
		h, hash, ok := client.ObservedStampNow()
		if !ok {
			continue
		}
		seeded++
		require.Equal(t, uint64(55), h)
		require.NotEmpty(t, hash)
	}
	require.GreaterOrEqual(t, seeded*2, len(seedClients),
		"seed returns once half the slots expose a volatile anchor")
	require.Equal(t, uint64(0), session.Nonce())
	require.Empty(t, session.Diffs())
	require.Equal(t, uint64(0), session.StateMachine().HeightSyncLatestTurnStart())
	require.Equal(t, uint64(0), session.HeartbeatTurnTracker().LastCompletedHeight())
	require.NoError(t, session.Close())

	recovered, _, err := recoverForTest(t, store, user, signing.NewSecp256k1Verifier(),
		"escrow-1", "v6", group,
		recoveryHeartbeatClients(t, group, hosts, user))
	require.NoError(t, err)
	t.Cleanup(func() { _ = recovered.Close() })
	recovered.SetHeightSyncCadence(10, uint64(len(hosts)))

	require.Equal(t, uint64(0), recovered.Nonce())
	require.Empty(t, recovered.Diffs())
	require.Equal(t, uint64(0), recovered.StateMachine().HeightSyncLatestTurnStart())
	require.Equal(t, uint64(0), recovered.HeartbeatTurnTracker().LastCompletedHeight())
	rememberJournal(recovered)
	require.NoError(t, recovered.MaybeHeartbeat(ctx))
	require.NotEmpty(t, unstampedHeartbeats(seenDiffs(recovered)),
		"recovery must not promote a pre-diff seed into a heartbeat stamp")
	for _, d := range seenDiffs(recovered) {
		for _, tx := range d.Txs {
			if hb := tx.GetHeartbeat(); hb != nil {
				require.Zero(t, hb.ObservedHeight)
				require.Empty(t, hb.ObservedBlockHash)
			}
		}
	}
	floor, _, _ := recovered.StateMachine().HeightSyncFloorAsOf(recovered.Nonce() + 1)
	require.Zero(t, floor)
	require.Zero(t, recovered.HeartbeatSkippedNoHeight())

	recovered.SetObservedHeight(func() (uint64, []byte, bool) { return 55, []byte{0xaa}, true })
	nonce := recovered.Nonce()
	require.NoError(t, recovered.MaybeHeartbeat(ctx))
	require.Equal(t, nonce, recovered.Nonce())
	floor, _, _ = recovered.StateMachine().HeightSyncFloorAsOf(recovered.Nonce() + 1)
	require.Zero(t, floor)
}

func TestRecoverSession_ChangedHeartbeatConfigAffectsFutureCadenceOnly(t *testing.T) {
	store := newTestStore(t)
	var height uint64 = 100
	now := time.Unix(1000, 0).UTC()
	originalOracles := newSessionOracles(3, height, []byte{0xaa})
	session, group, hosts, user := setupRecoverableHeartbeatSessionWithOracles(t, store, &height, &now, originalOracles)
	ctx := context.Background()
	seedFloorByInference(t, session)
	firstTurn := session.Nonce() + 1

	require.NoError(t, session.MaybeHeartbeat(ctx))
	require.NotNil(t, heartbeatTxForTurn(journalDiffs(t, session), firstTurn))
	require.Equal(t, heightsync.TurnComplete, session.HeartbeatTurnTracker().Record(firstTurn).State)
	rootBefore, err := session.StateMachine().ComputeStateRoot()
	require.NoError(t, err)
	require.NoError(t, session.Close())

	shortCfg := heightsync.HeartbeatConfig{Interval: 40 * time.Millisecond}
	recoveredOracles := newSessionOracles(len(hosts), height, []byte{0xaa})
	recovered, recSM, err := recoverForTest(t, store, user, signing.NewSecp256k1Verifier(),
		"escrow-1", "v6", group,
		recoveryHeartbeatClientsWithOracles(t, group, hosts, user, recoveredOracles),
		state.WithHeartbeatConfig(shortCfg))
	require.NoError(t, err)
	t.Cleanup(func() { _ = recovered.Close() })
	recovered.SetHeightSyncCadence(10, uint64(len(hosts)))
	recovered.SetObservedHeight(func() (uint64, []byte, bool) {
		h := height
		if h == 0 {
			return 0, nil, false
		}
		return h, []byte{0xaa}, true
	})
	recovered.clock = func() time.Time { return now }

	rootAfter, err := recSM.ComputeStateRoot()
	require.NoError(t, err)
	require.Equal(t, rootBefore, rootAfter, "changed runtime config must not affect durable replay/root")
	require.Equal(t, shortCfg.Interval, recovered.heartbeat.Config().Interval)
	require.Less(t, recovered.heartbeat.Config().Interval, heightsync.DefaultHeartbeatConfig().Interval)

	height = 101
	setSessionOraclesHeight(recoveredOracles, height)
	require.NoError(t, recovered.MaybeHeartbeat(ctx))
	require.NotNil(t, heartbeatTxForTurn(journalDiffs(t, recovered), nthTurn(journalDiffs(t, recovered), 3, 2)))
	require.Equal(t, heightsync.TurnComplete, recovered.HeartbeatTurnTracker().Latest().State)

	now = now.Add(shortCfg.Interval - time.Millisecond)
	height = 102
	setSessionOraclesHeight(recoveredOracles, height)
	require.NoError(t, recovered.MaybeHeartbeat(ctx))
	require.Nil(t, heartbeatTxForTurn(journalDiffs(t, recovered), nthTurn(journalDiffs(t, recovered), 3, 3)),
		"future producer decisions should still honor the recovered overlay interval")

	now = now.Add(2 * time.Millisecond)
	require.NoError(t, recovered.MaybeHeartbeat(ctx))
	require.NotNil(t, heartbeatTxForTurn(journalDiffs(t, recovered), nthTurn(journalDiffs(t, recovered), 3, 3)),
		"after the recovered overlay interval elapses, the next turn should open")
}

func TestRecoverSession_HostRestartLosesLocalHeartbeatAckMempool(t *testing.T) {
	store := newTestStore(t)
	var height uint64 = 100
	now := time.Unix(1000, 0).UTC()
	session, group, hosts, user := setupRecoverableHeartbeatSession(t, store, &height, &now)
	t.Cleanup(func() { require.NoError(t, session.Close()) })
	ctx := context.Background()
	firstTurn := session.Nonce() + 1

	span, err := session.composeHeartbeatSpan()
	require.NoError(t, err)
	require.Len(t, span, 3)
	targetHostIdx := span[0].hostIdx
	targetClient := &dropHeightAckTurnClient{
		HostClient: session.clients[targetHostIdx],
		refNonce:   firstTurn,
		slotID:     uint32(targetHostIdx),
	}
	session.mu.Lock()
	session.clients[targetHostIdx] = targetClient
	session.mu.Unlock()

	session.dispatchHeartbeatSpan(ctx, span)
	require.True(t, targetClient.Dropped(),
		"target host generated its ack for the first turn, but it was lost with the local host mempool")
	require.Len(t, heightAcksInTxs(session.PendingTxs()), len(hosts)-1)

	require.NoError(t, session.flushHeartbeatAckRounds(ctx))
	require.Empty(t, session.PendingTxs())
	require.Len(t, heightAcksForTurn(journalDiffs(t, session), firstTurn, 3), len(hosts)-1)
	rec1 := session.HeartbeatTurnTracker().Record(firstTurn)
	require.NotNil(t, rec1)
	require.Equal(t, heightsync.TurnComplete, rec1.State,
		"the lost host-local ack should not keep quorum-complete turns stuck")
	require.Len(t, rec1.Acks, len(hosts)-1)

	freshTarget := recoveryHeartbeatClients(t, group, hosts, user)[targetHostIdx]
	session.mu.Lock()
	var floor uint64
	if len(session.diffs) > 0 {
		floor = session.diffs[0].Nonce - 1
	}
	session.mu.Unlock()
	if floor > 0 {
		recs, err := store.GetDiffs(session.escrowID, 1, floor)
		require.NoError(t, err)
		for _, rec := range recs {
			_, err := freshTarget.(*InProcessClient).Host.HandleRequest(ctx, host.HostRequest{
				Diffs: []types.Diff{rec.Diff},
				Nonce: rec.Nonce,
			})
			require.NoError(t, err)
		}
	}
	restartedTarget := &dropHeightAckTurnClient{
		HostClient: freshTarget,
		refNonce:   firstTurn,
		slotID:     uint32(targetHostIdx),
	}
	session.mu.Lock()
	session.clients[targetHostIdx] = restartedTarget
	session.hostSyncNonce[targetHostIdx] = floor
	session.mu.Unlock()

	require.NoError(t, session.sendCatchUp(ctx, targetHostIdx))
	require.True(t, restartedTarget.Dropped(),
		"catch-up to a restarted host must not let the lost old ack re-enter pending")
	require.Empty(t, heightAcksInTxs(session.PendingTxs()))
	require.Equal(t, session.Nonce(), freshTarget.(*InProcessClient).Host.LatestNonce())

	height = 101
	now = now.Add(session.heartbeat.Config().TurnTimeout + time.Second)
	require.NoError(t, session.MaybeHeartbeat(ctx))
	hb2 := heartbeatTxForTurn(journalDiffs(t, session), nthTurn(journalDiffs(t, session), 3, 2))
	require.NotNil(t, hb2)
	statuses := syncVectorStatuses(hb2.SyncVector)
	require.Equal(t, types.AckStatus_MISSING, statuses[targetHostIdx],
		"the host-restart ack loss is reported as a missing/no-blame slot in the next vector")
	for slot := range hosts {
		if slot == targetHostIdx {
			continue
		}
		require.Equal(t, types.AckStatus_ACKED, statuses[slot], "slot %d", slot)
	}
	require.Len(t, heartbeatsForTurn(journalDiffs(t, session), firstTurn, 3), len(hosts))
	require.Len(t, heartbeatsForTurn(journalDiffs(t, session), nthTurn(journalDiffs(t, session), 3, 2), 3), len(hosts))
	require.Empty(t, heartbeatsForTurn(journalDiffs(t, session), nthTurn(journalDiffs(t, session), 3, 3), 3))
	require.Equal(t, lastTurn(journalDiffs(t, session), 3), session.StateMachine().HeightSyncLatestTurnStart())
	require.Equal(t, heightsync.TurnComplete, session.HeartbeatTurnTracker().Latest().State)
	require.Empty(t, session.PendingTxs())
}

func TestRecoverSession_LateAckAfterTurnPruneComposesAndApplies(t *testing.T) {
	store := newTestStore(t)
	const numHosts = 3
	hosts := make([]*signing.Secp256k1Signer, numHosts)
	for i := range hosts {
		hosts[i] = testutil.MustGenerateKey(t)
	}
	user := testutil.MustGenerateKey(t)
	group := testutil.MakeGroup(hosts)
	config := testutil.DefaultConfig(numHosts)
	verifier := signing.NewSecp256k1Verifier()

	require.NoError(t, store.CreateSession(storage.CreateSessionParams{
		EscrowID:       "escrow-1",
		Version:        "v6",
		CreatorAddr:    user.Address(),
		Config:         config,
		Group:          group,
		InitialBalance: 100000,
	}))

	sm := newTestStateMachine(t, "escrow-1", config, group, 100000, user.Address(), verifier)
	finalNonce := (heightsync.DefaultTurnRetain + 5) * numHosts
	for nonce := uint64(1); nonce <= finalNonce; nonce++ {
		txs := []*types.DevshardTx{{
			Tx: &types.DevshardTx_Heartbeat{Heartbeat: &types.MsgHeartbeat{
				SlotsNum: numHosts,
				Reason:   "quiet_session",
			}},
		}}
		root, applied, err := sm.ApplyLocalBestEffort(nonce, txs)
		require.NoError(t, err)
		require.Len(t, applied, 1)
		diff := testutil.SignDiffWithRoot(t, user, "escrow-1", nonce, applied, root)
		require.NoError(t, store.AppendDiff("escrow-1", types.DiffRecord{Diff: diff, StateHash: root}))
	}
	require.Nil(t, sm.HeightSyncTurnRecord(1), "turn 1 should be pruned from the live record window")
	smTracker := sm.HeightSyncCloneTurnTracker()
	require.NotNil(t, smTracker)
	seq, ok := smTracker.HeartbeatTurn(1)
	require.True(t, ok, "heartbeatAt must keep the turn mapping after record prune")
	require.Equal(t, uint64(1), seq)
	saveSnapshot(store, sm, "escrow-1", finalNonce, map[int]uint64{0: finalNonce, 1: finalNonce, 2: finalNonce})

	recovered, _, err := recoverForTest(t, store, user, verifier, "escrow-1", "v6", group,
		buildRecoveryClients(t, hosts, group, user))
	require.NoError(t, err)
	t.Cleanup(func() { _ = recovered.Close() })
	require.Equal(t, finalNonce, recovered.Nonce())
	recTracker := recovered.HeartbeatTurnTracker()
	latestBefore := recTracker.LatestTurnStart()
	require.NotZero(t, latestBefore)
	require.Nil(t, recTracker.Record(1), "snapshot/recover should keep turn 1 pruned")
	seq, ok = recTracker.HeartbeatTurn(1)
	require.True(t, ok, "recovered heartbeatAt should still admit late acks for pruned turns")
	require.Equal(t, uint64(1), seq)

	ack := &types.MsgHeightAck{
		RefNonce:          1,
		SlotId:            0,
		ObservedHeight:    50,
		ObservedBlockHash: []byte{0xaa},
		SyncState:         types.SyncState_SYNCED,
		PeerSeen:          []byte{0xff},
	}
	require.NoError(t, heightsync.SignAck(hosts[0], ack))
	require.NoError(t, recovered.ProcessResponse(0, &host.HostResponse{
		Nonce: recovered.Nonce(),
		Mempool: []*types.DevshardTx{{
			Tx: &types.DevshardTx_HeightAck{HeightAck: ack},
		}},
	}, recovered.Nonce()))
	require.Len(t, heightAcksInTxs(recovered.PendingTxs()), 1)

	recovered.mu.Lock()
	lateAckDiff, _, err := recovered.composeDiffLocked(context.Background(), nil)
	recovered.mu.Unlock()
	require.NoError(t, err)
	require.Equal(t, finalNonce+1, lateAckDiff.Nonce)
	require.Len(t, heightAcksInDiffs([]types.Diff{lateAckDiff}), 1)
	require.Equal(t, finalNonce+1, recovered.Nonce())
	require.Empty(t, recovered.PendingTxs())
	require.Len(t, heightAcksForTurn(recovered.Diffs(), 1, 3), 1)
	recTracker = recovered.HeartbeatTurnTracker()
	require.Nil(t, recTracker.Record(1), "late ack must not unprune or pin an old turn record")
	seq, ok = recTracker.HeartbeatTurn(1)
	require.True(t, ok)
	require.Equal(t, uint64(1), seq)
	require.Equal(t, latestBefore, recTracker.LatestTurnStart(),
		"late ack for a pruned old turn must not rewind or advance the newest turn")
	require.Equal(t, latestBefore, recovered.StateMachine().HeightSyncLatestTurnStart())
}

func TestRecoverSession_OpenTurnRepairProbeStateIsVolatile(t *testing.T) {
	store := newTestStore(t)
	const numHosts = 3
	hosts := make([]*signing.Secp256k1Signer, numHosts)
	for i := range hosts {
		hosts[i] = testutil.MustGenerateKey(t)
	}
	user := testutil.MustGenerateKey(t)
	group := testutil.MakeGroup(hosts)
	config := testutil.DefaultConfig(numHosts)
	verifier := signing.NewSecp256k1Verifier()

	require.NoError(t, store.CreateSession(storage.CreateSessionParams{
		EscrowID:       "escrow-1",
		Version:        "v6",
		CreatorAddr:    user.Address(),
		Config:         config,
		Group:          group,
		InitialBalance: 100000,
	}))

	buildSM := func() *state.StateMachine {
		t.Helper()
		return newTestStateMachine(t, "escrow-1", config, group, 100000, user.Address(), verifier)
	}
	liveSM := buildSM()
	appendHeartbeatDiff(t, store, liveSM, user, 1, 1, 100)

	recovered, recSM, err := recoverForTest(t, store, user, verifier, "escrow-1", "v6", group,
		buildRecoveryClients(t, hosts, group, user))
	require.NoError(t, err)
	t.Cleanup(func() { _ = recovered.Close() })
	rec := recSM.HeightSyncTurnRecord(1)
	require.NotNil(t, rec)
	require.Equal(t, heightsync.TurnOpen, rec.State)

	oracle := &sessionOracle{hash: []byte{0xbb}}
	oracle.height.Store(200)
	oldHost, err := host.NewHost(recSM, hosts[0], stub.NewInferenceEngine(), "escrow-1", group, nil,
		host.WithChainOracle(oracle),
		host.WithRepairConfig(heightsync.RepairConfig{Stagger: 0, MaxProbesPerWindow: numHosts}),
	)
	require.NoError(t, err)
	oldHost.RepairBudget().Record(1, 1, heightsync.RepairOutcomeUnreachable)
	require.Equal(t, 1, oldHost.RepairBudget().ProbedCount(),
		"pre-restart repair budget state is host-local")

	cfg := heightsync.DefaultHeartbeatConfig()
	timeoutHeight := uint64(100) + cfg.AckDeadlineBlocks + 1
	appendHeartbeatAndHostAckDiff(t, store, recSM, user, hosts[0], 2, timeoutHeight)
	rec = recSM.HeightSyncTurnRecord(1)
	require.NotNil(t, rec)
	require.Equal(t, heightsync.TurnDegraded, rec.State)
	require.ElementsMatch(t, []uint32{1, 2}, recSM.HeightSyncMissingAcks(1))
	require.NotEmpty(t, recSM.HeightSyncRepairDue())

	recoveredHost, err := host.NewHost(recSM, hosts[0], stub.NewInferenceEngine(), "escrow-1", group, nil,
		host.WithChainOracle(oracle),
		host.WithRepairConfig(heightsync.RepairConfig{Stagger: 0, MaxProbesPerWindow: numHosts}),
	)
	require.NoError(t, err)
	require.Zero(t, recoveredHost.RepairBudget().ProbedCount(),
		"fresh recovered host must not inherit volatile repair budget state")

	var probes atomic.Int64
	recoveredHost.SetRepairProbe(func(ctx context.Context, targetSlot uint32, req *heightsync.RepairRequest) (*heightsync.RepairResponse, error) {
		require.Equal(t, uint64(1), req.TurnStart)
		require.NotEqual(t, uint32(0), targetSlot, "host must not probe its own missing slot")
		probes.Add(1)
		return nil, context.DeadlineExceeded
	})

	recoveredHost.MaybeRepair(context.Background())
	require.Equal(t, int64(2), probes.Load())
	require.Equal(t, 2, recoveredHost.RepairBudget().ProbedCount())
	require.Equal(t, 2, recoveredHost.RepairBudget().Count(heightsync.RepairOutcomeUnreachable))

	recoveredHost.MaybeRepair(context.Background())
	require.Equal(t, int64(2), probes.Load(), "second repair pass must not double-probe the same recovered turn slots")
	require.Equal(t, 2, recoveredHost.RepairBudget().ProbedCount())
	require.Equal(t, 2, recoveredHost.RepairBudget().Count(heightsync.RepairOutcomeUnreachable))
}

func TestRecoverSession_ReplayWithoutEnvelopeAfterEdgeMarkIsDeterministic(t *testing.T) {
	store := newTestStore(t)
	const numHosts = 3
	hosts := make([]*signing.Secp256k1Signer, numHosts)
	for i := range hosts {
		hosts[i] = testutil.MustGenerateKey(t)
	}
	user := testutil.MustGenerateKey(t)
	group := testutil.MakeGroup(hosts)
	config := testutil.DefaultConfig(numHosts)
	verifier := signing.NewSecp256k1Verifier()

	require.NoError(t, store.CreateSession(storage.CreateSessionParams{
		EscrowID:       "escrow-1",
		Version:        "v6",
		CreatorAddr:    user.Address(),
		Config:         config,
		Group:          group,
		InitialBalance: 100000,
	}))

	liveSM := newTestStateMachine(t, "escrow-1", config, group, 100000, user.Address(), verifier)
	hbDiff := appendHeartbeatDiff(t, store, liveSM, user, 1, 1, 250)
	ackTxs := make([]*types.DevshardTx, 0, len(hosts))
	for slot := range hosts {
		ack := &types.MsgHeightAck{
			RefNonce:          1,
			SlotId:            uint32(slot),
			ObservedHeight:    250,
			ObservedBlockHash: []byte{0x02, 0x50},
			SyncState:         types.SyncState_SYNCED,
			PeerSeen:          []byte{0xff},
		}
		require.NoError(t, heightsync.SignAck(hosts[slot], ack))
		ackTxs = append(ackTxs, &types.DevshardTx{Tx: &types.DevshardTx_HeightAck{HeightAck: ack}})
	}

	edgeMarks := heightsync.CheckEnvelopeBinding(heightsync.LogPlaneInput{
		Nonce: 2,
		Txs:   ackTxs,
		Sec: &heightsync.HeightSyncSection{
			ProofType:           heightsync.AnchorProofType,
			MainnetHeight:       250,
			MainnetBlockHashHex: "0250",
			Direction:           "response",
		},
		LocalAligned: 50_000,
	}, heightsync.DefaultHeartbeatConfig())
	require.NotEmpty(t, edgeMarks, "fixture must exercise an edge-only envelope mark")

	root2, applied, err := liveSM.ApplyLocalBestEffort(2, ackTxs)
	require.NoError(t, err)
	require.Len(t, applied, len(hosts))
	ackDiff := testutil.SignDiffWithRoot(t, user, "escrow-1", 2, applied, root2)
	require.NoError(t, store.AppendDiff("escrow-1", types.DiffRecord{Diff: ackDiff, StateHash: root2}))
	liveRoot, err := liveSM.ComputeStateRoot()
	require.NoError(t, err)
	require.Empty(t, liveSM.HeightSyncMarks(),
		"edge admission marks must not enter the replayed consensus state")

	recovered, recSM, err := recoverForTest(t, store, user, verifier, "escrow-1", "v6", group,
		buildRecoveryClients(t, hosts, group, user))
	require.NoError(t, err)
	t.Cleanup(func() { _ = recovered.Close() })
	recoveredRoot, err := recSM.ComputeStateRoot()
	require.NoError(t, err)
	require.Equal(t, liveRoot, recoveredRoot)
	require.Equal(t, uint64(2), recovered.Nonce())
	require.Empty(t, recSM.HeightSyncMarks(),
		"recover replay has no envelope and must not rederive edge-only marks")

	offlineSM := newTestStateMachine(t, "escrow-1", config, group, 100000, user.Address(), verifier)
	_, err = offlineSM.ApplyDiff(hbDiff)
	require.NoError(t, err)
	_, err = offlineSM.ApplyDiff(ackDiff)
	require.NoError(t, err)
	offlineRoot, err := offlineSM.ComputeStateRoot()
	require.NoError(t, err)
	require.Equal(t, recoveredRoot, offlineRoot)
	require.Equal(t, recSM.HeightSyncMarks(), offlineSM.HeightSyncMarks())
}

// Test flow:
// 1. Recover an empty log.
// 2. Require no turn start before the first heartbeat, an unstamped opening span, and the host's ack to seed F and the floor.
func TestRecoverSession_EmptyLogWaitsForTheFirstHostStamp(t *testing.T) {
	store := newTestStore(t)
	var height uint64 = 100
	now := time.Unix(1000, 0).UTC()
	session, group, hosts, user := setupRecoverableHeartbeatSessionWithOracles(
		t, store, &height, &now, newSessionOracles(3, height, []byte{0xaa}))
	require.Equal(t, uint64(0), session.Nonce())
	require.NoError(t, session.Close())

	recovered, _, err := recoverForTest(t, store, user, signing.NewSecp256k1Verifier(),
		"escrow-1", "v6", group,
		recoveryHeartbeatClientsWithOracles(t, group, hosts, user,
			newSessionOracles(len(hosts), height, []byte{0xaa})))
	require.NoError(t, err)
	t.Cleanup(func() { _ = recovered.Close() })
	recovered.SetHeightSyncCadence(10, uint64(len(hosts)))
	recovered.SetObservedHeight(func() (uint64, []byte, bool) { return height, []byte{0xaa}, true })
	require.Equal(t, uint64(0), recovered.StateMachine().HeightSyncLatestTurnStart())

	ctx := context.Background()
	rememberJournal(recovered)
	require.NoError(t, recovered.MaybeHeartbeat(ctx))
	require.NotEmpty(t, unstampedHeartbeats(seenDiffs(recovered)),
		"the opening span carries no height; the host ack is what seeds F")
	require.Zero(t, recovered.HeartbeatSkippedNoHeight())
	floor, hash, known := recovered.StateMachine().HeightSyncFloorAsOf(recovered.Nonce() + 1)
	require.True(t, known)
	require.Equal(t, height, floor)
	require.Equal(t, []byte{0xaa}, hash)
}

func recoveryHeartbeatClients(
	t *testing.T,
	group []types.SlotAssignment,
	hosts []*signing.Secp256k1Signer,
	user *signing.Secp256k1Signer,
) []HostClient {
	t.Helper()
	config := testutil.DefaultConfig(len(hosts))
	verifier := signing.NewSecp256k1Verifier()
	clients := make([]HostClient, len(hosts))
	for i := range hosts {
		sm := newTestStateMachine(t, "escrow-1", config, group, 100000, user.Address(), verifier)
		h, err := host.NewHost(sm, hosts[i], stub.NewInferenceEngine(), "escrow-1", group, nil, host.WithGrace(100))
		require.NoError(t, err)
		clients[i] = &InProcessClient{Host: h}
	}
	return clients
}

func recoveryHeartbeatClientsWithOracles(
	t *testing.T,
	group []types.SlotAssignment,
	hosts []*signing.Secp256k1Signer,
	user *signing.Secp256k1Signer,
	oracles []*sessionOracle,
) []HostClient {
	t.Helper()
	require.Len(t, oracles, len(hosts))
	config := testutil.DefaultConfig(len(hosts))
	verifier := signing.NewSecp256k1Verifier()
	clients := make([]HostClient, len(hosts))
	for i := range hosts {
		sm := newTestStateMachine(t, "escrow-1", config, group, 100000, user.Address(), verifier)
		h, err := host.NewHost(sm, hosts[i], stub.NewInferenceEngine(), "escrow-1", group, nil,
			host.WithGrace(100),
			host.WithChainOracle(oracles[i]),
		)
		require.NoError(t, err)
		clients[i] = &InProcessClient{Host: h}
	}
	return clients
}

type seededInProcessClient struct {
	*InProcessClient
	seeded atomic.Bool
	height uint64
	hash   []byte
}

type dropHeightAckTurnClient struct {
	HostClient
	dropped  atomic.Bool
	refNonce uint64
	slotID   uint32
}

func (c *dropHeightAckTurnClient) Send(ctx context.Context, req host.HostRequest, stream io.Writer, receiptHandler func(*host.HostResponse)) (*host.HostResponse, error) {
	resp, err := c.HostClient.Send(ctx, req, stream, receiptHandler)
	if err != nil || resp == nil {
		return resp, err
	}
	filtered := resp.Mempool[:0]
	for _, tx := range resp.Mempool {
		ack := tx.GetHeightAck()
		if ack != nil && ack.RefNonce == c.refNonce && ack.SlotId == c.slotID {
			c.dropped.Store(true)
			continue
		}
		filtered = append(filtered, tx)
	}
	resp.Mempool = filtered
	return resp, nil
}

func (c *dropHeightAckTurnClient) Dropped() bool {
	return c.dropped.Load()
}

func (c *seededInProcessClient) SeedHeightSync(context.Context) (bool, error) {
	c.seeded.Store(true)
	return true, nil
}

func (c *seededInProcessClient) ObservedStampNow() (uint64, []byte, bool) {
	if !c.seeded.Load() {
		return 0, nil, false
	}
	return c.height, append([]byte(nil), c.hash...), true
}

func newSessionOracles(n int, height uint64, hash []byte) []*sessionOracle {
	oracles := make([]*sessionOracle, n)
	for i := range oracles {
		oracles[i] = &sessionOracle{hash: append([]byte(nil), hash...)}
		oracles[i].height.Store(int64(height))
	}
	return oracles
}

func setSessionOraclesHeight(oracles []*sessionOracle, height uint64) {
	for _, oracle := range oracles {
		oracle.height.Store(int64(height))
	}
}

func appendHeartbeatAndHostAckDiff(
	t *testing.T,
	store storage.Storage,
	sm *state.StateMachine,
	user *signing.Secp256k1Signer,
	hostSigner *signing.Secp256k1Signer,
	nonce, ackHeight uint64,
) types.Diff {
	t.Helper()
	ack := &types.MsgHeightAck{
		RefNonce:          nonce,
		SlotId:            0,
		ObservedHeight:    ackHeight,
		ObservedBlockHash: []byte{0xaa},
		SyncState:         types.SyncState_SYNCED,
		PeerSeen:          []byte{0xff},
	}
	require.NoError(t, heightsync.SignAck(hostSigner, ack))
	txs := []*types.DevshardTx{
		{Tx: &types.DevshardTx_Heartbeat{Heartbeat: &types.MsgHeartbeat{
			SlotsNum: uint64(len(sm.SnapshotState().Group)),
			Reason:   "quiet_session",
		}}},
		{Tx: &types.DevshardTx_HeightAck{HeightAck: ack}},
	}
	root, applied, err := sm.ApplyLocalBestEffort(nonce, txs)
	require.NoError(t, err)
	require.Len(t, applied, 2)
	diff := testutil.SignDiffWithRoot(t, user, "escrow-1", nonce, applied, root)
	if store != nil {
		require.NoError(t, store.AppendDiff("escrow-1", types.DiffRecord{Diff: diff, StateHash: root}))
	}
	return diff
}

func appendHeartbeatDiff(
	t *testing.T,
	store storage.Storage,
	sm *state.StateMachine,
	user *signing.Secp256k1Signer,
	nonce uint64,
	turnSeq uint64,
	height uint64,
) types.Diff {
	t.Helper()
	txs := []*types.DevshardTx{{
		Tx: &types.DevshardTx_Heartbeat{Heartbeat: &types.MsgHeartbeat{
			ObservedHeight:    height,
			ObservedBlockHash: []byte{0xaa},
			SlotsNum:          uint64(len(sm.SnapshotState().Group)),
			Reason:            "quiet_session",
		}},
	}}
	root, applied, err := sm.ApplyLocalBestEffort(nonce, txs)
	require.NoError(t, err)
	require.Len(t, applied, 1)
	diff := testutil.SignDiffWithRoot(t, user, "escrow-1", nonce, applied, root)
	if store != nil {
		require.NoError(t, store.AppendDiff("escrow-1", types.DiffRecord{Diff: diff, StateHash: root}))
	}
	return diff
}

func heightAcksInTxs(txs []*types.DevshardTx) []*types.MsgHeightAck {
	var out []*types.MsgHeightAck
	for _, tx := range txs {
		if ack := tx.GetHeightAck(); ack != nil {
			out = append(out, ack)
		}
	}
	return out
}

func heartbeatsForTurn(diffs []types.Diff, turnStart, slots uint64) []*types.MsgHeartbeat {
	if turnStart == 0 {
		return nil
	}
	var out []*types.MsgHeartbeat
	for _, d := range diffs {
		if d.Nonce < turnStart || d.Nonce >= turnStart+slots {
			continue
		}
		for _, tx := range d.Txs {
			if hb := tx.GetHeartbeat(); hb != nil {
				out = append(out, hb)
			}
		}
	}
	return out
}

func heightAcksForTurn(diffs []types.Diff, turnStart, slots uint64) []*types.MsgHeightAck {
	var out []*types.MsgHeightAck
	for _, d := range diffs {
		for _, tx := range d.Txs {
			if ack := tx.GetHeightAck(); ack != nil &&
				ack.RefNonce >= turnStart && ack.RefNonce < turnStart+slots {
				out = append(out, ack)
			}
		}
	}
	return out
}

func syncVectorStatuses(vec []*types.SyncVectorEntry) map[int]types.AckStatus {
	out := make(map[int]types.AckStatus, len(vec))
	for _, ent := range vec {
		out[int(ent.SlotId)] = ent.Status
	}
	return out
}

func ackNoncesBySlot(rec *heightsync.SyncTurnRecord) map[uint32]uint64 {
	out := make(map[uint32]uint64, len(rec.Acks))
	for slot, ack := range rec.Acks {
		out[slot] = ack.Nonce
	}
	return out
}

func TestRecoverSession_WarmKeyDelta(t *testing.T) {
	store := newTestStore(t)
	numHosts := 3

	hosts := make([]*signing.Secp256k1Signer, numHosts)
	for i := range hosts {
		hosts[i] = testutil.MustGenerateKey(t)
	}
	warmKey := testutil.MustGenerateKey(t)
	user := testutil.MustGenerateKey(t)
	group := testutil.MakeGroup(hosts)
	config := testutil.DefaultConfig(numHosts)
	verifier := signing.NewSecp256k1Verifier()

	require.NoError(t, store.CreateSession(storage.CreateSessionParams{
		EscrowID:       "escrow-1",
		Version:        "v6",
		CreatorAddr:    user.Address(),
		Config:         config,
		Group:          group,
		InitialBalance: 100000,
	}))

	executorSlot := uint32(1 % numHosts)

	resolver := func(warm, cold string) (bool, error) {
		if warm == warmKey.Address() && cold == hosts[executorSlot].Address() {
			return true, nil
		}
		return false, nil
	}

	sm := newTestStateMachine(t, "escrow-1", config, group, 100000, user.Address(), verifier,
		state.WithWarmKeyResolver(resolver),
	)

	confirmSig := testutil.SignExecutorReceipt(t, hosts[executorSlot], "escrow-1", 1,
		testutil.TestPromptHash[:], "llama", 100, testutil.TestMaxTokens)
	txs1 := []*types.DevshardTx{
		testutil.StartTx(1),
		{Tx: &types.DevshardTx_ConfirmStart{ConfirmStart: &types.MsgConfirmStart{
			InferenceId: 1, ExecutorSig: confirmSig,
		}}},
	}
	root1, err := sm.ApplyLocal(1, txs1)
	require.NoError(t, err)

	diff1 := testutil.SignDiffWithRoot(t, user, "escrow-1", 1, txs1, root1)
	require.NoError(t, store.AppendDiff("escrow-1", types.DiffRecord{
		Diff: diff1, StateHash: root1,
	}))

	warmBefore := sm.WarmKeys()
	finishMsg := &types.MsgFinishInference{
		InferenceId: 1, ResponseHash: testutil.TestResponseHash, ServedHash: testutil.TestServedHash,
		InputTokens: 10, OutputTokens: 20, ExecutorSlot: executorSlot, EscrowId: "escrow-1",
	}
	finishMsg.ProposerSig = testutil.SignProposerTx(t, warmKey, finishMsg)

	txs2 := []*types.DevshardTx{{Tx: &types.DevshardTx_FinishInference{FinishInference: finishMsg}}}
	root2, err := sm.ApplyLocal(2, txs2)
	require.NoError(t, err)
	warmAfter := sm.WarmKeys()
	delta := types.ComputeWarmKeyDelta(warmBefore, warmAfter)
	require.NotNil(t, delta, "warm key delta must be non-nil after resolver resolves")

	diff2 := testutil.SignDiffWithRoot(t, user, "escrow-1", 2, txs2, root2)
	require.NoError(t, store.AppendDiff("escrow-1", types.DiffRecord{
		Diff: diff2, StateHash: root2, WarmKeyDelta: delta,
	}))

	clients := make([]HostClient, numHosts)
	for i := range hosts {
		sm2 := newTestStateMachine(t, "escrow-1", config, group, 100000, user.Address(), verifier)
		h, hErr := host.NewHost(sm2, hosts[i], stub.NewInferenceEngine(), "escrow-1", group, nil)
		require.NoError(t, hErr)
		clients[i] = &InProcessClient{Host: h}
	}

	session, recSM, err := recoverForTest(t, store, user, verifier, "escrow-1", "v6", group, clients)
	require.NoError(t, err)
	require.Equal(t, uint64(2), session.Nonce())

	recRoot, err := recSM.ComputeStateRoot()
	require.NoError(t, err)
	origRoot, err := sm.ComputeStateRoot()
	require.NoError(t, err)
	require.Equal(t, origRoot, recRoot)
}

func TestRecoverSession_WithSMOptions(t *testing.T) {
	store := newTestStore(t)
	numHosts := 3

	hosts := make([]*signing.Secp256k1Signer, numHosts)
	for i := range hosts {
		hosts[i] = testutil.MustGenerateKey(t)
	}
	user := testutil.MustGenerateKey(t)
	group := testutil.MakeGroup(hosts)
	config := testutil.DefaultConfig(numHosts)
	verifier := signing.NewSecp256k1Verifier()

	require.NoError(t, store.CreateSession(storage.CreateSessionParams{
		EscrowID:       "escrow-1",
		Version:        "v6",
		CreatorAddr:    user.Address(),
		Config:         config,
		Group:          group,
		InitialBalance: 100000,
	}))

	clients := make([]HostClient, numHosts)
	for i := range hosts {
		sm := newTestStateMachine(t, "escrow-1", config, group, 100000, user.Address(), verifier)
		h, err := host.NewHost(sm, hosts[i], stub.NewInferenceEngine(), "escrow-1", group, nil)
		require.NoError(t, err)
		clients[i] = &InProcessClient{Host: h}
	}

	resolverCalled := false
	resolver := func(warm, cold string) (bool, error) {
		resolverCalled = true
		return false, nil
	}

	session, recSM, err := recoverForTest(t, store, user, verifier, "escrow-1", "v6", group, clients,
		state.WithWarmKeyResolver(resolver),
	)
	require.NoError(t, err)
	require.Equal(t, uint64(0), session.Nonce())

	recSM.CheckWarmKey("unknown-addr", hosts[0].Address())
	require.True(t, resolverCalled, "resolver must be called after recovery with WithWarmKeyResolver")
}

func TestRecoverSession_WarmsHeaderCatchUpFromLowestUnfinishedStart(t *testing.T) {
	store := newTestStore(t)
	height := uint64(100)
	now := time.Now()
	session, group, hosts, user := setupRecoverableHeartbeatSession(t, store, &height, &now)

	floor, hash, known := session.StateMachine().HeightSyncFloorAsOf(session.Nonce() + 1)
	require.True(t, known)
	require.NotZero(t, floor)

	nonce := session.Nonce() + 1
	startTxs := []*types.DevshardTx{{Tx: &types.DevshardTx_StartInference{StartInference: &types.MsgStartInference{
		InferenceId: nonce, PromptHash: []byte("prompt"), Model: "llama",
		InputLength: 100, MaxTokens: testutil.TestMaxTokens,
		ObservedHeight: floor, ObservedBlockHash: append([]byte(nil), hash...),
	}}}}
	root, err := session.StateMachine().ApplyLocal(nonce, startTxs)
	require.NoError(t, err)
	rec, ok := session.StateMachine().GetInference(nonce)
	require.True(t, ok)
	require.Equal(t, floor, rec.StartedAtHeight)
	require.NoError(t, store.AppendDiff("escrow-1", types.DiffRecord{
		Diff:      testutil.SignDiffWithRoot(t, user, "escrow-1", nonce, startTxs, root),
		StateHash: root,
	}))

	clients := make([]HostClient, len(hosts))
	for i := range hosts {
		sm := newTestStateMachine(t, "escrow-1", testutil.DefaultConfig(len(hosts)), group, 100000, user.Address(), signing.NewSecp256k1Verifier())
		h, err := host.NewHost(sm, hosts[i], stub.NewInferenceEngine(), "escrow-1", group, nil, host.WithGrace(100))
		require.NoError(t, err)
		clients[i] = &InProcessClient{Host: h}
	}

	spy := &ensureFromRecorder{}
	recoverStarted := time.Now()
	recovered, recSM, err := recoverForTest(t, store, user, signing.NewSecp256k1Verifier(), "escrow-1", "v6", group, clients,
		state.WithHeaderTimes(spy),
	)
	require.NoError(t, err)
	require.Less(t, time.Since(recoverStarted), 2*time.Second, "replay must not wait on a missing header map")
	require.Equal(t, nonce, recovered.Nonce())
	require.Equal(t, floor, recSM.LowestUnfinishedStartHeight())
	require.Equal(t, []uint64{floor}, spy.takeEnsured())
}

func TestRecoverSession_SignaturesRestored(t *testing.T) {
	store := newTestStore(t)
	numHosts := 3
	numInferences := 3

	group, hosts, user := setupRecoverableSession(t, numHosts, numInferences, store)

	config := testutil.DefaultConfig(numHosts)
	verifier := signing.NewSecp256k1Verifier()

	clients := make([]HostClient, numHosts)
	for i := range hosts {
		sm := newTestStateMachine(t, "escrow-1", config, group, 100000, user.Address(), verifier)
		h, err := host.NewHost(sm, hosts[i], stub.NewInferenceEngine(), "escrow-1", group, nil, host.WithGrace(10))
		require.NoError(t, err)
		clients[i] = &InProcessClient{Host: h}
	}

	session, _, err := recoverForTest(t, store, user, verifier, "escrow-1", "v6", group, clients)
	require.NoError(t, err)

	sigs := session.Signatures()
	hasSigs := false
	for _, nonceSigs := range sigs {
		if len(nonceSigs) > 0 {
			hasSigs = true
			break
		}
	}
	require.True(t, hasSigs, "recovered session should have signatures")

	_, err = devshard.CanonicalPromptHash(testutil.TestPrompt)
	require.NoError(t, err)
}

// Test flow:
// 1. Recover after a final-nonce snapshot flush.
// 2. Require signatures reloaded from the store so settlement can proceed.
func TestRecoverSession_SnapshotOnly_RestoresSignatures(t *testing.T) {
	store := newTestStore(t)
	numHosts := 3
	numInferences := 4

	group, hosts, user := setupRecoverableSession(t, numHosts, numInferences, store)
	finalNonce := uint64(numInferences)

	stored, err := store.GetSignatures("escrow-1", finalNonce)
	require.NoError(t, err)
	if len(stored) == 0 {
		for slot := uint32(0); slot < uint32(numHosts); slot++ {
			require.NoError(t, store.AddSignature("escrow-1", finalNonce, slot, []byte{byte(slot + 1), 9, 9, 9}))
		}
		stored, err = store.GetSignatures("escrow-1", finalNonce)
		require.NoError(t, err)
	}
	require.NotEmpty(t, stored, "precondition: store must have signatures at final nonce")

	verifier := signing.NewSecp256k1Verifier()
	live, _, err := recoverForTest(t, store, user, verifier, "escrow-1", "v6", group,
		buildRecoveryClients(t, hosts, group, user))
	require.NoError(t, err)
	require.Equal(t, finalNonce, live.Nonce())
	live.mu.Lock()
	for i := 0; i < numHosts; i++ {
		live.hostSyncNonce[i] = finalNonce
	}
	live.mu.Unlock()
	require.NoError(t, live.FlushSnapshot())

	spy := &replaySpyStore{Storage: store}
	rec, _, err := recoverForTest(t, spy, user, verifier, "escrow-1", "v6", group,
		buildRecoveryClients(t, hosts, group, user))
	require.NoError(t, err)
	require.Equal(t, finalNonce, rec.Nonce())
	require.Zero(t, spy.replayedRecords(finalNonce), "must use snapshot-only early return")
	require.Empty(t, rec.Diffs(), "snapshot-only recovery keeps diffs empty when all hosts are caught up")

	got := rec.Signatures()[finalNonce]
	require.NotEmpty(t, got, "final-nonce signatures must be restored from store")
	for slotID, want := range stored {
		require.Equal(t, want, got[slotID], "slot %d", slotID)
	}
}

func TestRecoverSession_SnapshotOnly_ReseedsTrimmedPrefixKeys(t *testing.T) {
	store := newTestStore(t)
	var height uint64 = 100
	now := time.Unix(1000, 0).UTC()
	session, group, hosts, user := setupRecoverableHeartbeatSession(t, store, &height, &now)
	ctx := context.Background()
	base := session.Nonce()

	span, err := session.composeHeartbeatSpan()
	require.NoError(t, err)
	require.Len(t, span, 3)
	session.dispatchHeartbeatSpan(ctx, span)
	require.Len(t, heightAcksInTxs(session.PendingTxs()), 3)
	session.mu.Lock()
	ackDiff, _, err := session.composeDiffLocked(context.Background(), nil)
	for i := range hosts {
		session.hostSyncNonce[i] = ackDiff.Nonce
	}
	session.mu.Unlock()
	require.NoError(t, err)
	require.Equal(t, base+4, ackDiff.Nonce)
	acks := heightAcksInDiffs([]types.Diff{ackDiff})
	require.Len(t, acks, 3)
	require.NoError(t, session.FlushSnapshot())
	require.NoError(t, session.Close())

	spy := &replaySpyStore{Storage: store}
	recovered, _, err := recoverForTest(t, spy, user, signing.NewSecp256k1Verifier(),
		"escrow-1", "v6", group,
		recoveryHeartbeatClients(t, group, hosts, user))
	require.NoError(t, err)
	t.Cleanup(func() { _ = recovered.Close() })
	require.Equal(t, ackDiff.Nonce, recovered.Nonce())
	require.Zero(t, spy.replayedRecords(ackDiff.Nonce), "must use snapshot-only early return")
	require.Empty(t, recovered.Diffs(), "snapshot-only recovery keeps diffs empty when all hosts are caught up")

	ackTx := &types.DevshardTx{Tx: &types.DevshardTx_HeightAck{HeightAck: acks[0]}}
	recovered.mu.Lock()
	_, seeded := recovered.appliedTxKeys[devshardTxKey(ackTx)]
	recovered.mu.Unlock()
	require.True(t, seeded, "a caught-up snapshot keeps no diffs, so the prefix ack is re-seeded from the journal")

	rootBefore, err := recovered.StateMachine().ComputeStateRoot()
	require.NoError(t, err)
	require.NoError(t, recovered.ProcessResponse(int(acks[0].SlotId), &host.HostResponse{
		Nonce:   recovered.Nonce(),
		Mempool: []*types.DevshardTx{ackTx},
	}, recovered.Nonce()))
	require.Empty(t, heightAcksInTxs(recovered.PendingTxs()), "an ack already in the journal is not re-queued")
	require.Equal(t, ackDiff.Nonce, recovered.Nonce())
	rootAfter, err := recovered.StateMachine().ComputeStateRoot()
	require.NoError(t, err)
	require.Equal(t, rootBefore, rootAfter)
}

func TestRecoverSession_SnapshotOnly_ReseedsHostTxKeys(t *testing.T) {
	tests := []struct {
		name string
		tx   *types.DevshardTx
	}{
		{
			name: "finish",
			tx: &types.DevshardTx{Tx: &types.DevshardTx_FinishInference{
				FinishInference: &types.MsgFinishInference{ServedHash: testutil.TestServedHash, InferenceId: 7, ExecutorSlot: 1, EscrowId: "escrow-1"},
			}},
		},
		{
			name: "confirm",
			tx: &types.DevshardTx{Tx: &types.DevshardTx_ConfirmStart{
				ConfirmStart: &types.MsgConfirmStart{InferenceId: 7},
			}},
		},
		{
			name: "validation",
			tx: &types.DevshardTx{Tx: &types.DevshardTx_Validation{
				Validation: &types.MsgValidation{InferenceId: 7, ValidatorSlot: 1, EscrowId: "escrow-1"},
			}},
		},
		{
			name: "validation_vote",
			tx: &types.DevshardTx{Tx: &types.DevshardTx_ValidationVote{
				ValidationVote: &types.MsgValidationVote{InferenceId: 7, VoterSlot: 2, EscrowId: "escrow-1"},
			}},
		},
		{
			name: "reveal_seed",
			tx: &types.DevshardTx{Tx: &types.DevshardTx_RevealSeed{
				RevealSeed: &types.MsgRevealSeed{SlotId: 2, EscrowId: "escrow-1"},
			}},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			recovered := recoverSnapshotOnlyWithDurableHostTx(t, tc.tx)
			t.Cleanup(func() { _ = recovered.Close() })

			key := devshardTxKey(tc.tx)
			require.NotEmpty(t, key)
			recovered.mu.Lock()
			_, seeded := recovered.appliedTxKeys[key]
			recovered.mu.Unlock()
			require.True(t, seeded, "snapshot-only recovery re-seeds %s from the journal", tc.name)

			require.NoError(t, recovered.ProcessResponse(0, &host.HostResponse{
				Nonce:   recovered.Nonce(),
				Mempool: []*types.DevshardTx{tc.tx},
			}, recovered.Nonce()))
			require.Equal(t, uint64(1), recovered.Nonce())
			require.Empty(t, recovered.PendingTxs(), "%s already in the journal is not re-queued", tc.name)
		})
	}
}

func TestRecoverSession_SnapshotOnly_RestoresSealedInferenceIndexes(t *testing.T) {
	store := newTestStore(t)
	const escrowID = "escrow-1"
	hosts := []*signing.Secp256k1Signer{
		testutil.MustGenerateKey(t),
		testutil.MustGenerateKey(t),
		testutil.MustGenerateKey(t),
	}
	user := testutil.MustGenerateKey(t)
	group := testutil.MakeGroup(hosts)
	config := testutil.DefaultConfig(len(hosts))
	verifier := signing.NewSecp256k1Verifier()
	require.NoError(t, store.CreateSession(storage.CreateSessionParams{
		EscrowID:       escrowID,
		Version:        "v6",
		CreatorAddr:    user.Address(),
		Config:         config,
		Group:          group,
		InitialBalance: 100000,
	}))

	sm, err := state.NewStateMachine(escrowID, config, group, 100000, user.Address(), verifier, store,
		state.WithStateRootAndProtocolVersion("v6"))
	require.NoError(t, err)
	appendAppliedDiff := func(nonce uint64, txs []*types.DevshardTx) {
		t.Helper()
		root, err := sm.ApplyLocal(nonce, txs)
		require.NoError(t, err)
		diff := testutil.SignDiffWithRoot(t, user, escrowID, nonce, txs, root)
		require.NoError(t, store.AppendDiff(escrowID, types.DiffRecord{Diff: diff, StateHash: root}))
	}

	promptHash, err := devshard.CanonicalPromptHash(testutil.TestPrompt)
	require.NoError(t, err)
	appendAppliedDiff(1, []*types.DevshardTx{{Tx: &types.DevshardTx_StartInference{
		StartInference: &types.MsgStartInference{
			InferenceId: 1, PromptHash: promptHash, Model: "llama",
			InputLength: 100, MaxTokens: testutil.TestMaxTokens,
		},
	}}})
	execSig := testutil.SignExecutorReceipt(t, hosts[1], escrowID, 1, promptHash, "llama", 100, testutil.TestMaxTokens)
	appendAppliedDiff(2, []*types.DevshardTx{{Tx: &types.DevshardTx_ConfirmStart{
		ConfirmStart: &types.MsgConfirmStart{InferenceId: 1, ExecutorSig: execSig},
	}}})
	finish := &types.MsgFinishInference{
		InferenceId: 1, ResponseHash: testutil.TestResponseHash, ServedHash: testutil.TestServedHash,
		InputTokens: 10, OutputTokens: 20, ExecutorSlot: 1, EscrowId: escrowID,
	}
	finish.ProposerSig = testutil.SignProposerTx(t, hosts[1], finish)
	appendAppliedDiff(3, []*types.DevshardTx{{Tx: &types.DevshardTx_FinishInference{FinishInference: finish}}})

	require.NoError(t, sm.SealInference(1))
	_, live := sm.SnapshotState().Inferences[1]
	require.False(t, live, "precondition: sealed inference must be absent from live state")
	before, ok := sm.ExportAllInferenceRecords()[1]
	require.True(t, ok)
	require.Equal(t, types.StatusFinished, before.Status)
	row, ok, err := store.GetSealedInference(escrowID, 1)
	require.NoError(t, err)
	require.True(t, ok)
	require.True(t, row.ObsPresent)

	saveSnapshot(store, sm, escrowID, 3, map[int]uint64{0: 3, 1: 3, 2: 3})
	spy := &replaySpyStore{Storage: store}
	recovered, recSM, err := recoverForTest(t, spy, user, verifier, escrowID, "v6", group,
		buildRecoveryClients(t, hosts, group, user))
	require.NoError(t, err)
	t.Cleanup(func() { _ = recovered.Close() })
	require.Equal(t, uint64(3), recovered.Nonce())
	require.Empty(t, recovered.Diffs(), "all hosts are caught up, so recovery should be snapshot-only")
	require.Zero(t, spy.replayedRecords(3), "must use snapshot-only early return")

	records := recSM.ExportAllInferenceRecords()
	got, ok := records[1]
	require.True(t, ok, "sealed inference must remain visible after snapshot-only recovery")
	require.Equal(t, types.StatusFinished, got.Status)
	require.Equal(t, "llama", got.Model)
	require.Equal(t, uint64(10), got.InputTokens)
	require.Equal(t, uint64(20), got.OutputTokens)
	sealed, ok := recSM.LookupSealedInference(1)
	require.True(t, ok)
	require.Equal(t, got.Status, sealed.Status)
	_, live = recSM.SnapshotState().Inferences[1]
	require.False(t, live, "sealed inference must not be resurrected into live state")

	lateValidation := &types.MsgValidation{
		InferenceId:   1,
		ValidatorSlot: 2,
		Valid:         false,
		EscrowId:      escrowID,
	}
	lateValidation.ProposerSig = testutil.SignProposerTx(t, hosts[2], lateValidation)
	_, err = recSM.ApplyLocal(4, []*types.DevshardTx{{Tx: &types.DevshardTx_Validation{
		Validation: lateValidation,
	}}})
	require.ErrorIs(t, err, types.ErrInferenceSealed)
}

func recoverSnapshotOnlyWithDurableHostTx(t *testing.T, tx *types.DevshardTx) *Session {
	t.Helper()
	store := newTestStore(t)
	const escrowID = "escrow-1"
	hosts := []*signing.Secp256k1Signer{
		testutil.MustGenerateKey(t),
		testutil.MustGenerateKey(t),
		testutil.MustGenerateKey(t),
	}
	user := testutil.MustGenerateKey(t)
	group := testutil.MakeGroup(hosts)
	config := testutil.DefaultConfig(len(hosts))
	verifier := signing.NewSecp256k1Verifier()
	require.NoError(t, store.CreateSession(storage.CreateSessionParams{
		EscrowID:       escrowID,
		Version:        "v6",
		CreatorAddr:    user.Address(),
		Config:         config,
		Group:          group,
		InitialBalance: 100000,
	}))
	diff := types.Diff{Nonce: 1, Txs: []*types.DevshardTx{tx}}
	require.NoError(t, store.AppendDiff(escrowID, types.DiffRecord{Diff: diff}))

	stateSnapshot := newTestStateMachine(t, escrowID, config, group, 100000, user.Address(), verifier).SnapshotState()
	stateSnapshot.LatestNonce = 1
	blob, err := json.Marshal(sessionSnapshot{
		State:         &stateSnapshot,
		HostSyncNonce: map[int]uint64{0: 1, 1: 1, 2: 1},
	})
	require.NoError(t, err)
	require.NoError(t, store.SaveSnapshot(escrowID, 1, blob))

	spy := &replaySpyStore{Storage: store}
	recovered, _, err := recoverForTest(t, spy, user, verifier, escrowID, "v6", group,
		buildRecoveryClients(t, hosts, group, user))
	require.NoError(t, err)
	require.Equal(t, uint64(1), recovered.Nonce())
	require.Empty(t, recovered.Diffs(), "all hosts are caught up, so recovery should be snapshot-only")
	require.Zero(t, spy.replayedRecords(1), "must use snapshot-only early return")
	return recovered
}

func buildRecoveryClients(t *testing.T, hosts []*signing.Secp256k1Signer, group []types.SlotAssignment, user *signing.Secp256k1Signer) []HostClient {
	t.Helper()
	config := testutil.DefaultConfig(len(hosts))
	verifier := signing.NewSecp256k1Verifier()
	clients := make([]HostClient, len(hosts))
	for i := range hosts {
		sm := newTestStateMachine(t, "escrow-1", config, group, 100000, user.Address(), verifier)
		h, err := host.NewHost(sm, hosts[i], stub.NewInferenceEngine(), "escrow-1", group, nil, host.WithGrace(10))
		require.NoError(t, err)
		clients[i] = &InProcessClient{Host: h}
	}
	return clients
}

// Test flow:
// 1. Recover a wrapped snapshot with host cursors.
// 2. Require them restored verbatim.
func TestRecoverSession_NewFormatSnapshot_RestoresHostCursor(t *testing.T) {
	store := newTestStore(t)
	numHosts := 3
	numInferences := 4

	group, hosts, user := setupRecoverableSession(t, numHosts, numInferences, store)

	verifier := signing.NewSecp256k1Verifier()
	config := testutil.DefaultConfig(numHosts)
	sm := newTestStateMachine(t, "escrow-1", config, group, 100000, user.Address(), verifier)
	records, err := store.GetDiffs("escrow-1", 1, uint64(numInferences))
	require.NoError(t, err)
	for _, rec := range records {
		_, err := sm.ApplyLocal(rec.Nonce, rec.Txs)
		require.NoError(t, err)
	}
	cursor := map[int]uint64{
		0: uint64(numInferences) - 2,
		1: uint64(numInferences),
		2: uint64(numInferences) - 1,
	}
	saveSnapshot(store, sm, "escrow-1", uint64(numInferences), cursor)

	session, _, err := recoverForTest(t, store, user, verifier, "escrow-1", "v6", group, buildRecoveryClients(t, hosts, group, user))
	require.NoError(t, err)
	require.Equal(t, uint64(numInferences), session.Nonce())

	session.mu.Lock()
	got := make(map[int]uint64, len(session.hostSyncNonce))
	for k, v := range session.hostSyncNonce {
		got[k] = v
	}
	session.mu.Unlock()
	require.Equal(t, cursor, got, "hostSyncNonce must round-trip through snapshot")
}

// Test flow:
// 1. Snapshot at nonce N with one host three diffs behind.
// 2. Require the gap diffs backfilled so the next request is sequential.
func TestRecoverSession_NewFormatSnapshot_BackfillsStrandedHost(t *testing.T) {
	store := newTestStore(t)
	numHosts := 3
	numInferences := 6

	group, hosts, user := setupRecoverableSession(t, numHosts, numInferences, store)

	verifier := signing.NewSecp256k1Verifier()
	config := testutil.DefaultConfig(numHosts)
	sm := newTestStateMachine(t, "escrow-1", config, group, 100000, user.Address(), verifier)
	records, err := store.GetDiffs("escrow-1", 1, uint64(numInferences))
	require.NoError(t, err)
	for _, rec := range records {
		_, err := sm.ApplyLocal(rec.Nonce, rec.Txs)
		require.NoError(t, err)
	}
	stranded := uint64(numInferences) - 3
	cursor := map[int]uint64{
		0: stranded,
		1: uint64(numInferences),
		2: uint64(numInferences),
	}
	saveSnapshot(store, sm, "escrow-1", uint64(numInferences), cursor)

	session, _, err := recoverForTest(t, store, user, verifier, "escrow-1", "v6", group, buildRecoveryClients(t, hosts, group, user))
	require.NoError(t, err)
	require.Equal(t, uint64(numInferences), session.Nonce())

	diffs := session.Diffs()
	require.Equal(t, int(uint64(numInferences)-stranded), len(diffs),
		"sess.diffs must span (stranded=%d, latest=%d] for catch-up", stranded, numInferences)
	require.Equal(t, stranded+1, diffs[0].Nonce, "first diff must be stranded+1")
	require.Equal(t, uint64(numInferences), diffs[len(diffs)-1].Nonce, "last diff must be latest")
}

func TestRecoverSession_NewFormatSnapshot_ProcessResponseUsesActualDiffNonce(t *testing.T) {
	store := newTestStore(t)
	numHosts := 3
	numInferences := 6

	group, hosts, user := setupRecoverableSession(t, numHosts, numInferences, store)

	verifier := signing.NewSecp256k1Verifier()
	config := testutil.DefaultConfig(numHosts)
	sm := newTestStateMachine(t, "escrow-1", config, group, 100000, user.Address(), verifier)
	records, err := store.GetDiffs("escrow-1", 1, uint64(numInferences))
	require.NoError(t, err)
	for _, rec := range records {
		_, err := sm.ApplyLocal(rec.Nonce, rec.Txs)
		require.NoError(t, err)
	}

	cursor := map[int]uint64{
		0: uint64(numInferences) - 3,
		1: uint64(numInferences),
		2: uint64(numInferences),
	}
	saveSnapshot(store, sm, "escrow-1", uint64(numInferences), cursor)

	session, _, err := recoverForTest(t, store, user, verifier, "escrow-1", "v6", group, buildRecoveryClients(t, hosts, group, user))
	require.NoError(t, err)

	diffs := session.Diffs()
	require.Len(t, diffs, 3)
	require.Equal(t, uint64(4), diffs[0].Nonce)
	require.Equal(t, uint64(5), diffs[1].Nonce)

	err = session.ProcessResponse(0, &host.HostResponse{
		Nonce:     diffs[1].Nonce,
		StateHash: diffs[1].PostStateRoot,
	}, diffs[1].Nonce)
	require.NoError(t, err)
}

// Test flow:
// 1. Store a bare `EscrowState` snapshot with a tampered balance.
// 2. Require a journal replay from nonce 1 that ignores the blob.
func TestRecoverSession_BareSnapshotIsIgnored(t *testing.T) {
	session, recSM, honest := recoverIgnoringSnapshot(t, func(honest types.EscrowState) []byte {
		honest.Balance++
		bare, err := json.Marshal(honest)
		require.NoError(t, err)
		return bare
	})
	require.Equal(t, honest.Balance, recSM.SnapshotState().Balance)
	require.Len(t, session.Diffs(), int(honest.LatestNonce))
	session.mu.Lock()
	cursorLen := len(session.hostSyncNonce)
	session.mu.Unlock()
	require.Zero(t, cursorLen)

	_, snapData, err := session.store.LoadSnapshot("escrow-1")
	require.NoError(t, err)
	var blob sessionSnapshot
	require.NoError(t, json.Unmarshal(snapData, &blob))
	require.NotNil(t, blob.State)
	require.Equal(t, honest.Balance, blob.State.Balance, "the replay save replaces the bare blob")
}

// Test flow:
// 1. Restore a snapshot with no `host_sync_nonce`.
// 2. Require every host at 0 and the backfill from nonce 1.
func TestRecoverSession_SnapshotWithoutCursorIsRestored(t *testing.T) {
	const n = 5
	store := newTestStore(t)
	group, hosts, user := setupRecoverableSession(t, 3, n, store)
	saveHonestSnapshot(t, store, group, user, n, nil)

	session, _, err := recoverForTest(t, store, user, signing.NewSecp256k1Verifier(), "escrow-1", "v6",
		group, buildRecoveryClients(t, hosts, group, user))
	require.NoError(t, err)
	require.Equal(t, map[int]uint64{0: 0, 1: 0, 2: 0}, hostCursorOf(session))
	require.Len(t, session.Diffs(), n)
	require.Equal(t, uint64(1), session.Diffs()[0].Nonce)
}

// Test flow:
// 1. Restore a cursor that misses one host.
// 2. Require the other cursors kept and the snapshot on disk unchanged across restarts.
func TestRecoverSession_SilentHostKeepsTheSnapshot(t *testing.T) {
	const n = 5
	store := newTestStore(t)
	group, hosts, user := setupRecoverableSession(t, 3, n, store)
	answered := map[int]uint64{0: n, 1: n}
	saveHonestSnapshot(t, store, group, user, n, answered)

	for restart := range 2 {
		session, _, err := recoverForTest(t, store, user, signing.NewSecp256k1Verifier(), "escrow-1", "v6",
			group, buildRecoveryClients(t, hosts, group, user))
		require.NoError(t, err)
		require.Equal(t, map[int]uint64{0: n, 1: n, 2: 0}, hostCursorOf(session), "restart %d", restart)
		require.Len(t, session.Diffs(), n, "restart %d: the silent host is backfilled from nonce 1", restart)

		_, data, err := store.LoadSnapshot("escrow-1")
		require.NoError(t, err)
		_, cursor, _, _, _, err := decodeSnapshot(data)
		require.NoError(t, err)
		require.Equal(t, answered, cursor, "restart %d: the snapshot keeps the answering hosts' cursors", restart)
	}
}

// Test flow:
// 1. Restore a cursor past the snapshot nonce.
// 2. Require it clamped, since the journal cannot back the claim.
func TestRecoverSession_CursorPastSnapshotIsClamped(t *testing.T) {
	const n = 5
	store := newTestStore(t)
	group, hosts, user := setupRecoverableSession(t, 3, n, store)
	saveHonestSnapshot(t, store, group, user, n, map[int]uint64{0: n + 50, 1: n, 2: n})

	session, _, err := recoverForTest(t, store, user, signing.NewSecp256k1Verifier(), "escrow-1", "v6",
		group, buildRecoveryClients(t, hosts, group, user))
	require.NoError(t, err)
	require.Equal(t, map[int]uint64{0: n, 1: n, 2: n}, hostCursorOf(session))
}

func saveHonestSnapshot(t *testing.T, store storage.Storage, group []types.SlotAssignment, user *signing.Secp256k1Signer, nonce uint64, cursor map[int]uint64) {
	t.Helper()
	sm := newTestStateMachine(t, "escrow-1", testutil.DefaultConfig(len(group)), group, 100000, user.Address(), signing.NewSecp256k1Verifier())
	records, err := store.GetDiffs("escrow-1", 1, nonce)
	require.NoError(t, err)
	for _, rec := range records {
		_, err := sm.ApplyLocal(rec.Nonce, rec.Txs)
		require.NoError(t, err)
	}
	saveSnapshot(store, sm, "escrow-1", nonce, cursor)
}

func hostCursorOf(session *Session) map[int]uint64 {
	session.mu.Lock()
	defer session.mu.Unlock()
	return maps.Clone(session.hostSyncNonce)
}

func recoverIgnoringSnapshot(t *testing.T, encode func(types.EscrowState) []byte) (*Session, *state.StateMachine, types.EscrowState) {
	t.Helper()
	store := newTestStore(t)
	numHosts := 3
	numInferences := 5
	group, hosts, user := setupRecoverableSession(t, numHosts, numInferences, store)

	verifier := signing.NewSecp256k1Verifier()
	config := testutil.DefaultConfig(numHosts)
	sm := newTestStateMachine(t, "escrow-1", config, group, 100000, user.Address(), verifier)
	records, err := store.GetDiffs("escrow-1", 1, uint64(numInferences))
	require.NoError(t, err)
	for _, rec := range records {
		_, err := sm.ApplyLocal(rec.Nonce, rec.Txs)
		require.NoError(t, err)
	}
	honest := sm.ExportState()
	require.NoError(t, store.SaveSnapshot("escrow-1", uint64(numInferences), encode(*honest)))

	session, recSM, err := recoverForTest(t, store, user, verifier, "escrow-1", "v6", group, buildRecoveryClients(t, hosts, group, user))
	require.NoError(t, err)
	require.Equal(t, uint64(numInferences), session.Nonce())
	return session, recSM, *honest
}

func TestRecoverSession_ReplaysOnePageAtATime(t *testing.T) {
	store := newTestStore(t)
	numHosts := 3
	numInferences := 4
	group, hosts, user := setupRecoverableSession(t, numHosts, numInferences, store)
	verifier := signing.NewSecp256k1Verifier()
	spy := &clearSpyStore{replaySpyStore: &replaySpyStore{Storage: store}}

	session, sm, err := recoverForTest(t, spy, user, verifier, "escrow-1", "v6", group, buildRecoveryClients(t, hosts, group, user))
	require.NoError(t, err)
	require.Equal(t, uint64(numInferences), session.Nonce())
	require.Len(t, session.Diffs(), numInferences)

	require.Equal(t, [][2]uint64{{1, 4}, {1, 4}}, spy.diffRanges(),
		"replay and the validation-obs rebuild each read the four-nonce journal as one page")
	require.Equal(t, 1, spy.clearCalls())

	records, err := store.GetDiffs("escrow-1", 1, uint64(numInferences))
	require.NoError(t, err)
	fresh := newTestStore(t)
	require.NoError(t, fresh.CreateSession(storage.CreateSessionParams{
		EscrowID: "escrow-1", EpochID: 1, Version: "v6",
	}))
	require.NoError(t, storage.RebuildValidationObsFromDiffs(fresh, "escrow-1", records, storage.SealedInferenceIDsSorted(sm.ExportSealedNonces())))
	want, err := fresh.GetValidationObservability("escrow-1")
	require.NoError(t, err)
	got, err := store.GetValidationObservability("escrow-1")
	require.NoError(t, err)
	require.Equal(t, want, got, "a paged full-replay rebuild matches a one-shot rebuild")
}

func TestRecoverSession_CursorZeroBackfillIsPaged(t *testing.T) {
	store := newTestStore(t)
	numHosts := 3
	numInferences := 4
	group, hosts, user := setupRecoverableSession(t, numHosts, numInferences, store)

	verifier := signing.NewSecp256k1Verifier()
	config := testutil.DefaultConfig(numHosts)
	sm := newTestStateMachine(t, "escrow-1", config, group, 100000, user.Address(), verifier)
	records, err := store.GetDiffs("escrow-1", 1, uint64(numInferences))
	require.NoError(t, err)
	for _, rec := range records {
		_, err := sm.ApplyLocal(rec.Nonce, rec.Txs)
		require.NoError(t, err)
	}
	saveSnapshot(store, sm, "escrow-1", uint64(numInferences), map[int]uint64{
		0: 0,
		1: uint64(numInferences),
		2: uint64(numInferences),
	})

	spy := &replaySpyStore{Storage: store}
	session, _, err := recoverForTest(t, spy, user, verifier, "escrow-1", "v6", group, buildRecoveryClients(t, hosts, group, user))
	require.NoError(t, err)
	require.Equal(t, uint64(numInferences), session.Nonce())
	require.Zero(t, spy.replayedRecords(uint64(numInferences)), "snapshot is current, so nothing after it is replayed")

	diffs := session.Diffs()
	require.Len(t, diffs, numInferences)
	require.Equal(t, uint64(1), diffs[0].Nonce, "host 0 at cursor 0 is backfilled from nonce 1")

	require.Equal(t, [][2]uint64{{1, 4}, {1, 4}, {1, 4}}, spy.diffRanges(),
		"the height-sync fold, the cursor-0 backfill and the applied-key reload each read one page; validation obs is not rebuilt")
}

// Test flow:
// 1. Restore from a snapshot.
// 2. Require existing obs rows kept and applied keys paged from the whole journal.
func TestRecoverSession_SnapshotPathSkipsObsRebuild(t *testing.T) {
	store := newTestStore(t)
	hosts := make([]*signing.Secp256k1Signer, 3)
	for i := range hosts {
		hosts[i] = testutil.MustGenerateKey(t)
	}
	user := testutil.MustGenerateKey(t)
	group := testutil.MakeGroup(hosts)
	config := testutil.DefaultConfig(len(hosts))
	verifier := signing.NewSecp256k1Verifier()
	require.NoError(t, store.CreateSession(storage.CreateSessionParams{
		EscrowID:       "escrow-1",
		Version:        "v6",
		CreatorAddr:    user.Address(),
		Config:         config,
		Group:          group,
		InitialBalance: 100000,
	}))
	require.NoError(t, store.AppendDiff("escrow-1", validationRecord(1, 1, 0)))
	require.NoError(t, store.AppendDiff("escrow-1", validationRecord(2, 2, 0)))
	require.NoError(t, store.RecordValidationsAppliedOnce("escrow-1", []storage.ValidationObsEntry{
		{InferenceID: 9, SlotID: 1},
	}))

	snap := newTestStateMachine(t, "escrow-1", config, group, 100000, user.Address(), verifier).ExportState()
	snap.LatestNonce = 2
	writeSnapshot(store, "escrow-1", 2, snap, map[int]uint64{0: 1, 1: 2, 2: 2}, nil, nil, nil)

	spy := &clearSpyStore{replaySpyStore: &replaySpyStore{Storage: store}}
	session, _, err := recoverForTest(t, spy, user, verifier, "escrow-1", "v6", group, buildRecoveryClients(t, hosts, group, user))
	require.NoError(t, err)
	require.Equal(t, uint64(2), session.Nonce())
	require.Len(t, session.Diffs(), 1)
	require.Equal(t, uint64(2), session.Diffs()[0].Nonce)
	require.Zero(t, spy.clearCalls(), "a snapshot restore must not clear durable obs rows")

	rows, err := store.GetValidationObservability("escrow-1")
	require.NoError(t, err)
	require.Len(t, rows, 1)
	require.Equal(t, uint32(1), rows[0].SlotID)
	require.Equal(t, uint32(1), rows[0].CompletedValidations)

	require.Equal(t, [][2]uint64{{1, 2}, {2, 2}, {1, 2}}, spy.diffRanges(),
		"height-sync folds 1..snapshot, backfill reads the stranded suffix, then applied keys page the journal")

	session.mu.Lock()
	_, prefix := session.appliedTxKeys["validation:1:0"]
	_, suffix := session.appliedTxKeys["validation:2:0"]
	session.mu.Unlock()
	require.True(t, prefix, "a tx only in the trimmed prefix is re-seeded from the journal")
	require.True(t, suffix, "a tx in the backfill suffix is re-seeded")
}

type obsFaultStore struct {
	storage.Storage
	failDrain bool
	failClear bool
}

func (s *obsFaultStore) DrainInferenceValidationObsBatch(escrowID string, ids []uint64) error {
	if s.failDrain {
		return fmt.Errorf("drain refused")
	}
	return s.Storage.DrainInferenceValidationObsBatch(escrowID, ids)
}

func (s *obsFaultStore) ClearValidationObs(escrowID string) error {
	if s.failClear {
		return fmt.Errorf("clear refused")
	}
	return s.Storage.ClearValidationObs(escrowID)
}

func requireObsRebuildPending(t *testing.T, store storage.Storage, want bool) {
	t.Helper()
	pending, err := store.ValidationObsRebuildPending("escrow-1")
	require.NoError(t, err)
	require.Equal(t, want, pending)
}

// Test flow:
// 1. Fail an obs rebuild after its clear.
// 2. Require the mark to make the next snapshot restore repeat it.
func TestRecoverSession_FailedObsRebuildRepeatsAfterRestart(t *testing.T) {
	store := newTestStore(t)
	group, hosts, user := setupRecoverableSession(t, 3, 4, store)
	verifier := signing.NewSecp256k1Verifier()

	faulty := &obsFaultStore{Storage: store, failDrain: true}
	_, _, err := recoverForTest(t, faulty, user, verifier, "escrow-1", "v6", group, buildRecoveryClients(t, hosts, group, user))
	require.ErrorContains(t, err, "drain refused")
	requireObsRebuildPending(t, store, true)
	snapNonce, _, err := store.LoadSnapshot("escrow-1")
	require.NoError(t, err)
	require.Equal(t, uint64(4), snapNonce, "the snapshot landed before the rebuild failed")

	spy := &clearSpyStore{replaySpyStore: &replaySpyStore{Storage: store}}
	session, _, err := recoverForTest(t, spy, user, verifier, "escrow-1", "v6", group, buildRecoveryClients(t, hosts, group, user))
	require.NoError(t, err)
	require.Equal(t, uint64(4), session.Nonce())
	require.Equal(t, 1, spy.clearCalls(), "the snapshot restore repeats the unfinished rebuild")
	requireObsRebuildPending(t, store, false)

	again := &clearSpyStore{replaySpyStore: &replaySpyStore{Storage: store}}
	_, _, err = recoverForTest(t, again, user, verifier, "escrow-1", "v6", group, buildRecoveryClients(t, hosts, group, user))
	require.NoError(t, err)
	require.Zero(t, again.clearCalls(), "a finished rebuild is not repeated")
}

// Test flow:
// 1. Retry a pending obs rebuild from the whole journal, once clean and once with its clear failing.
// 2. Require the cleared rows rebuilt and the mark dropped on success; on failure, the mark kept and the session running.
func TestRecoverSession_PendingObsRebuildOnSnapshotPath(t *testing.T) {
	setup := func(t *testing.T) (*storage.SQLite, []types.SlotAssignment, []*signing.Secp256k1Signer, *signing.Secp256k1Signer) {
		t.Helper()
		store := newTestStore(t)
		hosts := make([]*signing.Secp256k1Signer, 3)
		for i := range hosts {
			hosts[i] = testutil.MustGenerateKey(t)
		}
		user := testutil.MustGenerateKey(t)
		group := testutil.MakeGroup(hosts)
		config := testutil.DefaultConfig(len(hosts))
		require.NoError(t, store.CreateSession(storage.CreateSessionParams{
			EscrowID:       "escrow-1",
			Version:        "v6",
			CreatorAddr:    user.Address(),
			Config:         config,
			Group:          group,
			InitialBalance: 100000,
		}))
		require.NoError(t, store.AppendDiff("escrow-1", validationRecord(1, 1, 0)))
		require.NoError(t, store.AppendDiff("escrow-1", validationRecord(2, 2, 0)))
		snap := newTestStateMachine(t, "escrow-1", config, group, 100000, user.Address(), signing.NewSecp256k1Verifier()).ExportState()
		snap.LatestNonce = 2
		writeSnapshot(store, "escrow-1", 2, snap, map[int]uint64{0: 2, 1: 2, 2: 2}, nil, nil, nil)
		require.NoError(t, store.SetValidationObsRebuildPending("escrow-1", true))
		return store, group, hosts, user
	}

	t.Run("rebuilds the cleared rows", func(t *testing.T) {
		store, group, hosts, user := setup(t)
		spy := &clearSpyStore{replaySpyStore: &replaySpyStore{Storage: store}}
		_, _, err := recoverForTest(t, spy, user, signing.NewSecp256k1Verifier(), "escrow-1", "v6", group, buildRecoveryClients(t, hosts, group, user))
		require.NoError(t, err)
		require.Equal(t, 1, spy.clearCalls())
		requireObsRebuildPending(t, store, false)

		rows, err := store.GetValidationObservability("escrow-1")
		require.NoError(t, err)
		require.Len(t, rows, 1)
		require.Equal(t, uint32(0), rows[0].SlotID)
		require.Equal(t, uint32(2), rows[0].CompletedValidations, "both journal validations are counted again")
	})

	t.Run("a failed retry keeps the mark and recovers", func(t *testing.T) {
		store, group, hosts, user := setup(t)
		faulty := &obsFaultStore{Storage: store, failClear: true}
		session, _, err := recoverForTest(t, faulty, user, signing.NewSecp256k1Verifier(), "escrow-1", "v6", group, buildRecoveryClients(t, hosts, group, user))
		require.NoError(t, err)
		require.Equal(t, uint64(2), session.Nonce())
		requireObsRebuildPending(t, store, true)

		session.mu.Lock()
		_, applied := session.appliedTxKeys["validation:1:0"]
		session.mu.Unlock()
		require.True(t, applied, "applied keys are still re-seeded when the retry fails")
	})
}

func validationRecord(nonce, inferenceID uint64, slot uint32) types.DiffRecord {
	return types.DiffRecord{Diff: types.Diff{
		Nonce: nonce,
		Txs: []*types.DevshardTx{{Tx: &types.DevshardTx_Validation{Validation: &types.MsgValidation{
			InferenceId:   inferenceID,
			ValidatorSlot: slot,
			EscrowId:      "escrow-1",
		}}}},
	}}
}

type legacyMetaWrapper struct {
	storage.Storage
	legacyEscrow string
}

func (w *legacyMetaWrapper) GetSessionMeta(escrowID string) (*storage.SessionMeta, error) {
	meta, err := w.Storage.GetSessionMeta(escrowID)
	if err != nil {
		return nil, err
	}
	if escrowID == w.legacyEscrow {
		meta.Version = ""
	}
	return meta, nil
}

// Test flow:
// 1. Recover a session whose stored meta has an empty version.
// 2. Require the caller's bound version used and stamped on the state machine.
func TestRecoverSession_LegacyEmptyMetaVersion(t *testing.T) {
	store := newTestStore(t)
	numHosts := 3
	numInferences := 3

	group, hosts, user := setupRecoverableSession(t, numHosts, numInferences, store)

	legacy := &legacyMetaWrapper{Storage: store, legacyEscrow: "escrow-1"}

	config := testutil.DefaultConfig(numHosts)
	verifier := signing.NewSecp256k1Verifier()

	clients := make([]HostClient, numHosts)
	for i := range hosts {
		sm := newTestStateMachine(t, "escrow-1", config, group, 100000, user.Address(), verifier)
		h, err := host.NewHost(sm, hosts[i], stub.NewInferenceEngine(), "escrow-1", group, nil, host.WithGrace(10))
		require.NoError(t, err)
		clients[i] = &InProcessClient{Host: h}
	}

	session, recSM, err := recoverForTest(t, legacy, user, verifier, "escrow-1",
		"v6", group, clients)
	require.NoError(t, err, "recovery must bridge empty stored Version to boundVersion")
	require.Equal(t, uint64(numInferences), session.Nonce())

	exported := recSM.ExportState()
	require.NotNil(t, exported)
	require.Equal(t, "v6", exported.StateRootAndProtocolVersion,
		"recovered state machine uses the session protocol version")
}

// Test flow:
// 1. Recover with no version from storage or caller.
// 2. Require an error.
func TestRecoverSession_EmptyVersionRejected(t *testing.T) {
	store := newTestStore(t)
	numHosts := 3

	group, hosts, user := setupRecoverableSession(t, numHosts, 1, store)
	legacy := &legacyMetaWrapper{Storage: store, legacyEscrow: "escrow-1"}

	config := testutil.DefaultConfig(numHosts)
	verifier := signing.NewSecp256k1Verifier()

	clients := make([]HostClient, numHosts)
	for i := range hosts {
		sm := newTestStateMachine(t, "escrow-1", config, group, 100000, user.Address(), verifier)
		h, err := host.NewHost(sm, hosts[i], stub.NewInferenceEngine(), "escrow-1", group, nil, host.WithGrace(10))
		require.NoError(t, err)
		clients[i] = &InProcessClient{Host: h}
	}

	_, _, err := recoverForTest(t, legacy, user, verifier, "escrow-1", "", group, clients)
	require.Error(t, err)
	require.Contains(t, err.Error(), "session version required")
}

// Test flow:
// 1. Check a gap, a missing tail and a contiguous range with `validateDiffRange`.
// 2. Require ErrLocalStateUnrecoverable for the gap, the missing tail and the missing head, and no error for the contiguous ranges.
func TestValidateDiffRange(t *testing.T) {
	recs := func(nonces ...uint64) []types.DiffRecord {
		out := make([]types.DiffRecord, len(nonces))
		for i, n := range nonces {
			out[i] = types.DiffRecord{Diff: types.Diff{Nonce: n}}
		}
		return out
	}

	require.NoError(t, validateDiffRange(recs(1, 2, 3), 1, 3))
	require.NoError(t, validateDiffRange(recs(7, 8), 7, 8))
	require.NoError(t, validateDiffRange(nil, 5, 4), "empty range after snapshot")

	err := validateDiffRange(recs(1, 2, 3, 4, 5, 6, 151, 152), 1, 152)
	require.ErrorIs(t, err, ErrLocalStateUnrecoverable)
	require.ErrorContains(t, err, "missing nonce 7, next stored nonce is 151")

	err = validateDiffRange(recs(1, 2, 3, 4, 5, 6), 1, 152)
	require.ErrorIs(t, err, ErrLocalStateUnrecoverable)
	require.ErrorContains(t, err, "missing trailing nonces 7..152")

	err = validateDiffRange(recs(12), 11, 12)
	require.ErrorIs(t, err, ErrLocalStateUnrecoverable)
	require.ErrorContains(t, err, "missing nonce 11")
}

// Test flow:
// 1. Remove a diff inside the backfill range of a current snapshot.
// 2. Require an unrecoverable error instead of a non-contiguous success.
func TestRecoverSession_BackfillGapUnrecoverable(t *testing.T) {
	store := newTestStore(t)
	numHosts := 3

	hosts := make([]*signing.Secp256k1Signer, numHosts)
	for i := range hosts {
		hosts[i] = testutil.MustGenerateKey(t)
	}
	user := testutil.MustGenerateKey(t)
	group := testutil.MakeGroup(hosts)
	config := testutil.DefaultConfig(numHosts)
	verifier := signing.NewSecp256k1Verifier()

	require.NoError(t, store.CreateSession(storage.CreateSessionParams{
		EscrowID:       "escrow-1",
		Version:        "v6",
		CreatorAddr:    user.Address(),
		Config:         config,
		Group:          group,
		InitialBalance: 100000,
	}))
	for _, n := range []uint64{1, 2, 4} {
		require.NoError(t, store.AppendDiff("escrow-1", types.DiffRecord{Diff: types.Diff{Nonce: n}}))
	}
	sm := newTestStateMachine(t, "escrow-1", config, group, 100000, user.Address(), verifier)
	saveSnapshot(store, sm, "escrow-1", 4, map[int]uint64{0: 2, 1: 4, 2: 4})

	_, _, err := recoverForTest(t, store, user, verifier, "escrow-1", "v6", group,
		buildRecoveryClients(t, hosts, group, user))

	require.ErrorIs(t, err, ErrLocalStateUnrecoverable)
	require.ErrorContains(t, err, "backfill diffs 3..4")
	require.ErrorContains(t, err, "missing nonce 3, next stored nonce is 4")
}

// Test flow:
// 1. Present a snapshot ahead of `latest_nonce`.
// 2. Require it ignored, a replay from 1 and no backfill validation against its nonce.
func TestRecoverSession_IgnoredFutureSnapshotRecovers(t *testing.T) {
	store := newTestStore(t)
	numHosts := 3

	hosts := make([]*signing.Secp256k1Signer, numHosts)
	for i := range hosts {
		hosts[i] = testutil.MustGenerateKey(t)
	}
	user := testutil.MustGenerateKey(t)
	group := testutil.MakeGroup(hosts)
	config := testutil.DefaultConfig(numHosts)
	verifier := signing.NewSecp256k1Verifier()

	require.NoError(t, store.CreateSession(storage.CreateSessionParams{
		EscrowID:       "escrow-1",
		Version:        "v6",
		CreatorAddr:    user.Address(),
		Config:         config,
		Group:          group,
		InitialBalance: 100000,
	}))
	for _, n := range []uint64{1, 2, 3} {
		require.NoError(t, store.AppendDiff("escrow-1", types.DiffRecord{Diff: types.Diff{Nonce: n}}))
	}
	sm := newTestStateMachine(t, "escrow-1", config, group, 100000, user.Address(), verifier)
	saveSnapshot(store, sm, "escrow-1", 5, map[int]uint64{0: 5, 1: 5, 2: 5})

	session, _, err := recoverForTest(t, store, user, verifier, "escrow-1", "v6", group,
		buildRecoveryClients(t, hosts, group, user))

	require.NoError(t, err)
	require.Equal(t, uint64(3), session.Nonce())
	require.Len(t, session.Diffs(), 3)
}

// Test flow:
// 1. Replay a diff that starts an inference with max_tokens 0, written before the build enforced its floor.
// 2. Require the session to start.
func TestRecoverSession_ReplaysADiffWrittenBeforeTheMinTokensFloor(t *testing.T) {
	store := newTestStore(t)
	group, hosts, user := setupRecoverableSession(t, 2, 0, store)
	verifier := signing.NewSecp256k1Verifier()
	config := testutil.DefaultConfig(len(hosts))

	sm := newTestStateMachine(t, "escrow-1", config, group, 100000, user.Address(), verifier)
	belowFloor := []*types.DevshardTx{{Tx: &types.DevshardTx_StartInference{
		StartInference: &types.MsgStartInference{
			InferenceId: 1,
			PromptHash:  testutil.TestPromptHash[:],
			Model:       "llama",
			InputLength: 100,
			MaxTokens:   0,
		},
	}}}
	root, err := sm.ApplyLocalPersisted(1, belowFloor)
	require.NoError(t, err, "seeding the diff an earlier build would have written")
	require.NoError(t, store.AppendDiff("escrow-1", types.DiffRecord{
		Diff:      testutil.SignDiffWithRoot(t, user, "escrow-1", 1, belowFloor, root),
		StateHash: root,
	}))

	clients := make([]HostClient, len(hosts))
	session, recovered, err := recoverForTest(t, store, user, verifier, "escrow-1", "v6", group, clients)

	require.NoError(t, err, "recovery must replay history the running policy would no longer create")
	require.NotNil(t, session)
	require.Equal(t, types.StatusPending, recovered.SnapshotState().Inferences[1].Status)
}

func TestDecodeSnapshot_HeightSyncFloor(t *testing.T) {
	blob, err := json.Marshal(sessionSnapshot{
		State: &types.EscrowState{EscrowID: "escrow-1", LatestNonce: 3},
		HeightSyncFloor: &types.FloorIndexProto{
			Truncated: true,
			Entries: []*types.FloorIndexEntryProto{{
				Nonce:  3,
				Height: 50,
				Hash:   []byte{0xaa},
				Author: 1,
			}},
		},
	})
	require.NoError(t, err)

	st, _, _, _, floor, err := decodeSnapshot(blob)
	require.NoError(t, err)
	require.Equal(t, "escrow-1", st.EscrowID)
	require.NotNil(t, floor)
	require.True(t, floor.Truncated)
	require.Equal(t, uint64(50), floor.Entries[0].Height)
	require.Equal(t, []byte{0xaa}, floor.Entries[0].Hash)

	legacy, err := json.Marshal(types.EscrowState{EscrowID: "escrow-2"})
	require.NoError(t, err)
	_, _, _, _, _, err = decodeSnapshot(legacy)
	require.ErrorContains(t, err, "snapshot state missing")
}
