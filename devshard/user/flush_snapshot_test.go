package user

import (
	"context"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"

	"devshard/host"
	"devshard/internal/testutil"
	"devshard/signing"
	"devshard/state"
	"devshard/storage"
	"devshard/stub"
	"devshard/types"
)

type replaySpyStore struct {
	storage.Storage
	mu    sync.Mutex
	calls []spyGetDiffs
}

type spyGetDiffs struct {
	from, to uint64
	count    int
}

func (s *replaySpyStore) GetDiffs(escrowID string, from, to uint64) ([]types.DiffRecord, error) {
	recs, err := s.Storage.GetDiffs(escrowID, from, to)
	s.mu.Lock()
	s.calls = append(s.calls, spyGetDiffs{from: from, to: to, count: len(recs)})
	s.mu.Unlock()
	return recs, err
}

type clearSpyStore struct {
	*replaySpyStore
	mu     sync.Mutex
	clears int
}

func (s *clearSpyStore) ClearValidationObs(escrowID string) error {
	s.mu.Lock()
	s.clears++
	s.mu.Unlock()
	return s.Storage.ClearValidationObs(escrowID)
}

func (s *clearSpyStore) clearCalls() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.clears
}

func (s *replaySpyStore) diffRanges() [][2]uint64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([][2]uint64, len(s.calls))
	for i, c := range s.calls {
		out[i] = [2]uint64{c.from, c.to}
	}
	return out
}

func (s *replaySpyStore) replayedRecords(snapNonce uint64) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	total := 0
	for _, c := range s.calls {
		if c.from > snapNonce {
			total += c.count
		}
	}
	return total
}

func buildLiveSession(
	t *testing.T, numHosts int, store storage.Storage,
) (*Session, *state.StateMachine, []types.SlotAssignment, []*signing.Secp256k1Signer, *signing.Secp256k1Signer) {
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
		Version:        testutil.SessionVersion(),
		CreatorAddr:    user.Address(),
		Config:         config,
		Group:          group,
		InitialBalance: 100000,
	}))

	clients := make([]HostClient, numHosts)
	for i := range hosts {
		hostStore := testutil.MustMemoryStore(t, "escrow-1", user.Address(), config, group, 100000)
		sm, err := state.NewStateMachine("escrow-1", config, group, 100000, user.Address(), verifier, hostStore)
		require.NoError(t, err)
		h, err := host.NewHost(sm, hosts[i], stub.NewInferenceEngine(), "escrow-1", group, nil, host.WithGrace(10))
		require.NoError(t, err)
		clients[i] = &InProcessClient{Host: h}
	}

	userSM, err := state.NewStateMachine("escrow-1", config, group, 100000, user.Address(), verifier, store)
	require.NoError(t, err)
	session, err := NewSession(userSM, user, "escrow-1", group, clients, verifier, WithStorage(store))
	require.NoError(t, err)

	return session, userSM, group, hosts, user
}

// Test flow:
// 1. Advance an escrow past its last periodic snapshot and call `FlushSnapshot`.
// 2. Require `RecoverSession` to replay no diffs.
func TestFlushSnapshot_RetiredEscrowRebuildsWithoutReplay(t *testing.T) {
	store := newTestStore(t)
	numHosts := 3
	numInferences := 5

	session, liveSM, group, hosts, user := buildLiveSession(t, numHosts, store)

	ctx := context.Background()
	params := InferenceParams{
		Model: "llama", Prompt: testutil.TestPrompt,
		InputLength: 100, MaxTokens: testutil.TestMaxTokens, StartedAt: 1000,
	}
	for i := 0; i < numInferences; i++ {
		_, err := session.SendInference(ctx, params)
		require.NoError(t, err)
	}
	require.Equal(t, uint64(numInferences), session.Nonce())

	_, _, err := store.LoadSnapshot("escrow-1")
	require.ErrorIs(t, err, storage.ErrSnapshotNotFound)

	require.NoError(t, session.FlushSnapshot())

	snapNonce, _, err := store.LoadSnapshot("escrow-1")
	require.NoError(t, err)
	require.Equal(t, uint64(numInferences), snapNonce, "flush must snapshot at the frozen nonce")

	verifier := signing.NewSecp256k1Verifier()
	spy := &replaySpyStore{Storage: store}
	rec, recSM, err := recoverForTest(t, spy, user, verifier, "escrow-1", testutil.SessionVersion(), group, buildRecoveryClients(t, hosts, group, user))
	require.NoError(t, err)
	require.Equal(t, uint64(numInferences), rec.Nonce())
	require.Zero(t, spy.replayedRecords(snapNonce), "retired escrow must rebuild with zero diff replay")

	recRoot, err := recSM.ComputeStateRoot()
	require.NoError(t, err)
	liveRoot, err := liveSM.ComputeStateRoot()
	require.NoError(t, err)
	require.Equal(t, liveRoot, recRoot, "flushed snapshot must reproduce the live state root")
}

// Test flow:
// 1. Call `FlushSnapshot` with no store and at nonce 0.
// 2. Require a no-op.
func TestFlushSnapshot_NoStoreOrEmptyIsNoop(t *testing.T) {
	store := newTestStore(t)
	session, _, _, _, _ := buildLiveSession(t, 3, store)
	require.Equal(t, uint64(0), session.Nonce())
	require.NoError(t, session.FlushSnapshot())
	_, _, err := store.LoadSnapshot("escrow-1")
	require.ErrorIs(t, err, storage.ErrSnapshotNotFound, "flush at nonce 0 must not write a snapshot")

	verifier := signing.NewSecp256k1Verifier()
	hostSigner := testutil.MustGenerateKey(t)
	user := testutil.MustGenerateKey(t)
	group := testutil.MakeGroup([]*signing.Secp256k1Signer{hostSigner})
	config := testutil.DefaultConfig(1)
	hostStore := testutil.MustMemoryStore(t, "escrow-1", user.Address(), config, group, 100000)
	hostSM, err := state.NewStateMachine("escrow-1", config, group, 100000, user.Address(), verifier, hostStore)
	require.NoError(t, err)
	h, err := host.NewHost(hostSM, hostSigner, stub.NewInferenceEngine(), "escrow-1", group, nil, host.WithGrace(10))
	require.NoError(t, err)
	userStore := testutil.MustMemoryStore(t, "escrow-1", user.Address(), config, group, 100000)
	sm, err := state.NewStateMachine("escrow-1", config, group, 100000, user.Address(), verifier, userStore)
	require.NoError(t, err)
	noStore, err := NewSession(sm, user, "escrow-1", group, []HostClient{&InProcessClient{Host: h}}, verifier)
	require.NoError(t, err)
	require.NoError(t, noStore.FlushSnapshot())
}
