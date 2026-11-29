package user

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"devshard/internal/testutil"
	"devshard/storage"
	"devshard/types"
)

func TestRecoverSession_InferenceAccountingSnapshotAndTail(t *testing.T) {
	const escrowID = "escrow-1"
	const initialBalance = 100000
	path := filepath.Join(t.TempDir(), "session.db")
	store, err := storage.NewSQLite(path)
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	config := testutil.DefaultConfig(3)
	config.FeePerNonce = 7
	live := setupStoredSessionWithConfig(t, store, initialBalance, config)
	// This state machine never restarts or loads a snapshot. It is the reference
	// for the recovered session, using exactly the same signed transaction log.
	uninterrupted := newTestStateMachine(t, escrowID, config, live.group, initialBalance, live.signer.Address(), live.verifier)
	ctx := context.Background()
	params := InferenceParams{Model: "llama", Prompt: testutil.TestPrompt,
		InputLength: 100, MaxTokens: testutil.TestMaxTokens, StartedAt: 1000}
	applyToReference := func(diff types.Diff) {
		t.Helper()
		root, err := uninterrupted.ApplyLocal(diff.Nonce, diff.Txs)
		require.NoError(t, err)
		require.Equal(t, diff.PostStateRoot, root)
	}
	start := func(s *Session) {
		t.Helper()
		prepared, err := s.PrepareInference(ctx, params)
		require.NoError(t, err)
		applyToReference(prepared.diff)
	}
	service := func() {
		t.Helper()
		live.mu.Lock()
		diff, _, err := live.composeDiffLocked(ctx, nil)
		live.mu.Unlock()
		require.NoError(t, err)
		require.Empty(t, diff.Txs, "this diff must not introduce an inference")
		applyToReference(diff)
	}
	start(live) // 1: slot 1
	service()   // 2
	start(live) // 3: slot 0
	require.NoError(t, live.FlushSnapshot())
	snapshotNonce, _, err := store.LoadSnapshot(escrowID)
	require.NoError(t, err)
	require.Equal(t, uint64(3), snapshotNonce)
	service()   // 4
	start(live) // 5: slot 2
	service()   // 6
	require.NoError(t, live.Close())

	// Reopen the database so the test exercises durable snapshot + journal
	// recovery, rather than serializing a state and keeping the session alive.
	reopened, err := storage.NewSQLite(path)
	require.NoError(t, err)
	t.Cleanup(func() { _ = reopened.Close() })
	spy := &replaySpyStore{Storage: reopened}
	recovered, sm, err := RecoverSession(spy, live.signer, live.verifier, escrowID,
		testutil.RuntimeTestVersion, live.group, live.clients)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, recovered.Close()) })
	require.Equal(t, 3, spy.replayedRecords(snapshotNonce), "replay exactly the three post-snapshot diffs")
	assertAccounting := func(starts uint64, assignments []uint64) {
		t.Helper()
		got, want := sm.SnapshotState(), uninterrupted.SnapshotState()
		require.Equal(t, want.LatestNonce, recovered.Nonce())
		require.Equal(t, want.Balance, got.Balance)
		require.Equal(t, want.Fees, got.Fees)
		require.Equal(t, want.HostStats, got.HostStats)
		require.Equal(t, starts*config.FeePerNonce, got.Fees)
		require.Equal(t, uint64(initialBalance)-starts*((params.InputLength+params.MaxTokens)*config.TokenPrice+config.FeePerNonce), got.Balance)
		for slot, count := range assignments {
			require.Equal(t, count, got.HostStats[uint32(slot)].AssignedInferences, "slot %d", slot)
		}
		gotRoot, err := sm.ComputeStateRoot()
		require.NoError(t, err)
		wantRoot, err := uninterrupted.ComputeStateRoot()
		require.NoError(t, err)
		require.Equal(t, wantRoot, gotRoot)
	}
	assertAccounting(3, []uint64{1, 1, 1})
	start(recovered) // 7: slot 1, charged once on top of the restored state
	assertAccounting(4, []uint64{1, 2, 1})
}
