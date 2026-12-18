package user

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"devshard/internal/testutil"
	"devshard/state"
	"devshard/storage"
	"devshard/types"
)

// Test flow:
//  1. Alternate Starts and empty service diffs in SQLite and mirror the journal in an uninterrupted state machine.
//  2. Save a snapshot at nonce 3, append three more diffs and reopen the database for recovery.
//  3. Verify exactly the three tail diffs replay and the recovered balance, fees, per-slot assignments and root match the reference.
//  4. Apply Start nonce 7 after recovery and verify its fee and slot assignment are added once.
func TestRecoverSession_InferenceAccountingSnapshotAndTail(t *testing.T) {
	const escrowID = "escrow-1"
	const initialBalance = 100000
	path := filepath.Join(t.TempDir(), "session.db")
	store, err := storage.NewSQLite(path)
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	config := testutil.DefaultConfig(3)
	config.FeePerNonce = 7
	live := setupStoredSessionWithConfig(t, store, initialBalance, config, "dev")
	uninterrupted := newTestStateMachine(t, escrowID, config, live.group, initialBalance, live.signer.Address(), live.verifier, state.WithStateRootAndProtocolVersion("dev"))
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
	start(live)
	service()
	start(live)
	require.NoError(t, live.FlushSnapshot())
	snapshotNonce, _, err := store.LoadSnapshot(escrowID)
	require.NoError(t, err)
	require.Equal(t, uint64(3), snapshotNonce)
	service()
	start(live)
	service()
	require.NoError(t, live.Close())

	reopened, err := storage.NewSQLite(path)
	require.NoError(t, err)
	t.Cleanup(func() { _ = reopened.Close() })
	spy := &replaySpyStore{Storage: reopened}
	recovered, sm, err := RecoverSession(spy, live.signer, live.verifier, escrowID,
		"dev", live.group, live.clients, state.WithStateRootAndProtocolVersion("dev"))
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
			require.Equal(t, count, got.HostStats[uint32(slot)].Assigned, "slot %d", slot)
		}
		gotRoot, err := sm.ComputeStateRoot()
		require.NoError(t, err)
		wantRoot, err := uninterrupted.ComputeStateRoot()
		require.NoError(t, err)
		require.Equal(t, wantRoot, gotRoot)
	}
	assertAccounting(3, []uint64{1, 1, 1})
	start(recovered)
	assertAccounting(4, []uint64{1, 2, 1})
}
