package user

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"

	promtestutil "github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/stretchr/testify/require"

	"devshard/host"
	"devshard/internal/testutil"
	"devshard/observability"
	"devshard/signing"
	"devshard/state"
	"devshard/storage"
	"devshard/stub"
	"devshard/types"
)

type flakyUserAppendStore struct {
	storage.Storage
	failsLeft atomic.Int32
	calls     atomic.Int32
}

func (s *flakyUserAppendStore) AppendDiff(escrowID string, rec types.DiffRecord) error {
	s.calls.Add(1)
	if s.failsLeft.Add(-1) >= 0 {
		return errors.New("transient append failure")
	}
	return s.Storage.AppendDiff(escrowID, rec)
}

func setupStoredSession(t testing.TB, store storage.Storage) *Session {
	t.Helper()
	return setupStoredSessionFunded(t, store, 100000)
}

func setupStoredSessionFunded(t testing.TB, store storage.Storage, balance uint64) *Session {
	t.Helper()
	return setupStoredSessionWithConfig(t, store, balance, testutil.DefaultConfig(3))
}

func setupStoredSessionWithConfig(t testing.TB, store storage.Storage, balance uint64, config types.SessionConfig, versions ...string) *Session {
	t.Helper()
	version := testutil.SessionVersion()
	if len(versions) > 0 {
		version = versions[0]
	}
	numHosts := 3
	hosts := make([]*signing.Secp256k1Signer, numHosts)
	for i := range hosts {
		hosts[i] = testutil.MustGenerateKey(t)
	}
	user := testutil.MustGenerateKey(t)
	group := testutil.MakeGroup(hosts)
	verifier := signing.NewSecp256k1Verifier()

	require.NoError(t, store.CreateSession(storage.CreateSessionParams{
		EscrowID:       "escrow-1",
		Version:        version,
		CreatorAddr:    user.Address(),
		Config:         config,
		Group:          group,
		InitialBalance: balance,
	}))

	clients := make([]HostClient, numHosts)
	for i := range hosts {
		hostStore := testutil.MustMemoryStore(t, "escrow-1", user.Address(), config, group, balance)
		sm, err := state.NewStateMachine("escrow-1", config, group, balance, user.Address(), verifier, hostStore, state.WithStateRootAndProtocolVersion(version))
		require.NoError(t, err)
		h, err := host.NewHost(sm, hosts[i], stub.NewInferenceEngine(), "escrow-1", group, nil, host.WithGrace(10))
		require.NoError(t, err)
		clients[i] = &InProcessClient{Host: h}
	}

	userSM, err := state.NewStateMachine("escrow-1", config, group, balance, user.Address(), verifier, store, state.WithStateRootAndProtocolVersion(version))
	require.NoError(t, err)
	session, err := NewSession(userSM, user, "escrow-1", group, clients, verifier, WithStorage(store))
	require.NoError(t, err)
	return session
}

func TestSession_ComposeDiff_PersistRetryThenSuccess(t *testing.T) {
	inner := storage.NewMemory()
	store := &flakyUserAppendStore{Storage: inner}
	store.failsLeft.Store(2)
	config := testutil.DefaultConfig(3)
	config.FeePerNonce = 7
	session := setupStoredSessionWithConfig(t, store, 100000, config, "dev")
	before := session.sm.SnapshotState()

	params := InferenceParams{
		Model: "llama", Prompt: testutil.TestPrompt,
		InputLength: 100, MaxTokens: testutil.TestMaxTokens, StartedAt: 1000,
	}
	beforeRetry := promtestutil.ToFloat64(observability.DiffPersistRetryForTest("success"))
	prepared, err := session.PrepareInference(context.Background(), params)
	require.NoError(t, err)
	require.NotNil(t, prepared)
	require.Equal(t, uint64(1), session.Nonce())
	require.Equal(t, int32(3), store.calls.Load())
	after := session.sm.SnapshotState()
	require.Equal(t, before.Fees+config.FeePerNonce, after.Fees, "append retries must charge only once")
	require.Equal(t, before.Balance-(params.InputLength+params.MaxTokens)*config.TokenPrice-config.FeePerNonce, after.Balance)
	require.Equal(t, uint64(1), after.HostStats[1].Assigned)
	require.Zero(t, after.HostStats[0].Assigned)
	require.Zero(t, after.HostStats[2].Assigned)
	require.Equal(t, beforeRetry+1, promtestutil.ToFloat64(observability.DiffPersistRetryForTest("success")))

	meta, err := inner.GetSessionMeta("escrow-1")
	require.NoError(t, err)
	require.Equal(t, uint64(1), meta.LatestNonce)
}

// Canceled caller ctx must not abort gateway persist retries (WithoutCancel):
// s.mu is held across backoff, and durable append must finish.
func TestSession_ComposeDiff_PersistIgnoresCallerCancel(t *testing.T) {
	inner := storage.NewMemory()
	store := &flakyUserAppendStore{Storage: inner}
	store.failsLeft.Store(2)
	config := testutil.DefaultConfig(3)
	config.FeePerNonce = 7
	session := setupStoredSessionWithConfig(t, store, 100000, config, "dev")
	before := session.sm.SnapshotState()

	params := InferenceParams{
		Model: "llama", Prompt: testutil.TestPrompt,
		InputLength: 100, MaxTokens: testutil.TestMaxTokens, StartedAt: 1000,
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	prepared, err := session.PrepareInference(ctx, params)
	require.NoError(t, err)
	require.NotNil(t, prepared)
	require.Equal(t, uint64(1), session.Nonce())
	require.Equal(t, int32(3), store.calls.Load())
	after := session.sm.SnapshotState()
	require.Equal(t, before.Fees+config.FeePerNonce, after.Fees, "append retries must charge only once")
	require.Equal(t, before.Balance-(params.InputLength+params.MaxTokens)*config.TokenPrice-config.FeePerNonce, after.Balance)
	require.Equal(t, uint64(1), after.HostStats[1].Assigned)
	require.Zero(t, after.HostStats[0].Assigned)
	require.Zero(t, after.HostStats[2].Assigned)
}

func TestSession_ComposeDiff_PersistFirst_FailureLeavesSequencerUnchanged(t *testing.T) {
	inner := storage.NewMemory()
	store := &flakyUserAppendStore{Storage: inner}
	store.failsLeft.Store(100)
	config := testutil.DefaultConfig(3)
	config.FeePerNonce = 7
	session := setupStoredSessionWithConfig(t, store, 100000, config, "dev")
	before := session.sm.SnapshotState()

	params := InferenceParams{
		Model: "llama", Prompt: testutil.TestPrompt,
		InputLength: 100, MaxTokens: testutil.TestMaxTokens, StartedAt: 1000,
	}
	beforeExhausted := promtestutil.ToFloat64(observability.DiffPersistRetryForTest("exhausted"))
	_, err := session.PrepareInference(context.Background(), params)
	require.Error(t, err)
	require.ErrorIs(t, err, storage.ErrPersistExhausted)
	require.Equal(t, before, session.sm.SnapshotState(), "failed persistence must roll back fees, reservation and assignments")
	require.Equal(t, uint64(0), session.Nonce(), "persist-first must not advance sequencer on persist fail")
	require.Equal(t, int32(storage.DefaultPersistMaxAttempts), store.calls.Load())
	require.Equal(t, beforeExhausted+1, promtestutil.ToFloat64(observability.DiffPersistRetryForTest("exhausted")))

	meta, err := inner.GetSessionMeta("escrow-1")
	require.NoError(t, err)
	require.Equal(t, uint64(0), meta.LatestNonce)

	// Same session, heal store, re-compose allocates nonce 1 and persists — no reload.
	store.failsLeft.Store(0)
	store.calls.Store(0)
	prepared, err := session.PrepareInference(context.Background(), params)
	require.NoError(t, err)
	require.Equal(t, uint64(1), prepared.diff.Nonce)
	after := session.sm.SnapshotState()
	require.Equal(t, before.Fees+config.FeePerNonce, after.Fees, "healing the store must charge exactly one Start")
	require.Equal(t, before.Balance-(params.InputLength+params.MaxTokens)*config.TokenPrice-config.FeePerNonce, after.Balance)
	require.Equal(t, uint64(1), after.HostStats[1].Assigned)
	require.Zero(t, after.HostStats[0].Assigned)
	require.Zero(t, after.HostStats[2].Assigned)
	require.Equal(t, uint64(1), session.Nonce())
	meta, err = inner.GetSessionMeta("escrow-1")
	require.NoError(t, err)
	require.Equal(t, uint64(1), meta.LatestNonce)
}
