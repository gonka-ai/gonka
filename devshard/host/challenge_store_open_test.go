package host

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"

	"devshard/types"
)

func TestOpenChallengeVoteStore_SQLiteSurvivesReopen(t *testing.T) {
	t.Setenv("DEVSHARD_STORAGE_MODE", "sqlite")
	t.Setenv("PGHOST", "127.0.0.1")
	dir := t.TempDir()
	ctx := context.Background()
	store, err := OpenChallengeVoteStore(ctx, dir)
	require.NoError(t, err)
	kind := types.ChallengeKind_CHALLENGE_KIND_EMPTY_CHUNK
	vote := &types.ChallengeVote{VoterSlot: 1, Signature: []byte("kept")}
	_, err = store.PutIfAbsent(ctx, "escrow", 3, kind, nil, vote)
	require.NoError(t, err)
	require.NoError(t, CloseChallengeStore(store))

	reopened, err := OpenChallengeVoteStore(ctx, dir)
	require.NoError(t, err)
	t.Cleanup(func() { _ = CloseChallengeStore(reopened) })
	got, ok, err := reopened.Get(ctx, "escrow", 3, kind, nil)
	require.NoError(t, err)
	require.True(t, ok)
	require.Equal(t, []byte("kept"), got.Signature)
}

func TestOpenChallengeVoteStore_PostgresModeRequiresPGHOST(t *testing.T) {
	t.Setenv("DEVSHARD_STORAGE_MODE", "postgres")
	t.Setenv("PGHOST", "")
	_, err := OpenChallengeVoteStore(context.Background(), t.TempDir())
	require.ErrorContains(t, err, "requires PGHOST")
}

func TestOpenChallengeEvidenceStore_SQLiteWinnerSurvivesReopen(t *testing.T) {
	t.Setenv("DEVSHARD_STORAGE_MODE", "sqlite")
	t.Setenv("PGHOST", "")
	dir := t.TempDir()
	ctx := context.Background()
	store, err := OpenChallengeEvidenceStore(ctx, dir)
	require.NoError(t, err)
	snap := sampleEvidence()
	snap.RaceID = 9
	require.NoError(t, store.Apply(ctx, "escrow", 4, "exec", snap))
	require.NoError(t, store.SetWinner(ctx, "escrow", 9, 4, "exec"))
	require.NoError(t, CloseChallengeStore(store))

	reopened, err := OpenChallengeEvidenceStore(ctx, dir)
	require.NoError(t, err)
	t.Cleanup(func() { _ = CloseChallengeStore(reopened) })
	exec, ok, err := reopened.WinnerExecutor(ctx, "escrow", 4)
	require.NoError(t, err)
	require.True(t, ok)
	require.Equal(t, "exec", exec)
	_, ok, err = reopened.WinnerExecutor(ctx, "escrow", 5)
	require.NoError(t, err)
	require.False(t, ok)
}
