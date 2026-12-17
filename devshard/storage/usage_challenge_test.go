package storage

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	"devshard/storage/migrate"
	"devshard/types"
)

func usageChallengeVoteBytes(t *testing.T, voterSlot uint32) []byte {
	t.Helper()
	data, err := proto.Marshal(&types.UsageChallengeVote{
		VoterSlot: voterSlot,
		Signature: []byte{byte(voterSlot), 1},
	})
	require.NoError(t, err)
	return data
}

func mustUsageChallengeVoteStore(t *testing.T, store Storage) UsageChallengeVoteStore {
	t.Helper()
	votes, ok := AsUsageChallengeVoteStore(store)
	require.True(t, ok)
	return votes
}

func runUsageChallengeVoteRace(t *testing.T, writers ...UsageChallengeVoteStore) []byte {
	t.Helper()
	ctx := t.Context()
	const escrowID, inferenceID, epochID = "usage-vote", 12, 8
	votes := writers[0]
	missing, err := votes.LoadUsageChallengeVote(ctx, escrowID, inferenceID)
	require.NoError(t, err)
	require.Nil(t, missing)

	type result struct {
		data []byte
		err  error
	}
	start := make(chan struct{})
	results := make(chan result, len(writers))
	candidates := make([][]byte, len(writers))
	for i, writer := range writers {
		data := usageChallengeVoteBytes(t, uint32(i))
		candidates[i] = data
		go func() {
			<-start
			got, err := writer.StoreUsageChallengeVote(ctx, escrowID, inferenceID, epochID, data)
			results <- result{got, err}
		}()
	}
	close(start)
	winner := <-results
	require.NoError(t, winner.err)
	require.Contains(t, candidates, winner.data)
	for range len(writers) - 1 {
		other := <-results
		require.NoError(t, other.err)
		require.Equal(t, winner.data, other.data)
	}

	got, err := votes.StoreUsageChallengeVote(ctx, escrowID, inferenceID, epochID, usageChallengeVoteBytes(t, 3))
	require.NoError(t, err)
	require.Equal(t, winner.data, got)
	got[0] ^= 0xff
	loaded, err := votes.LoadUsageChallengeVote(ctx, escrowID, inferenceID)
	require.NoError(t, err)
	require.Equal(t, winner.data, loaded)
	return loaded
}

func TestMemoryUsageChallengeVoteFirstWrite(t *testing.T) {
	store := NewMemory()
	require.NoError(t, store.CreateSession(paramsForEpoch("usage-vote", 8)))
	votes := mustUsageChallengeVoteStore(t, store)
	runUsageChallengeVoteRace(t, votes, votes)
}

func TestSQLiteUsageChallengeVoteConcurrentAndReopened(t *testing.T) {
	dir := t.TempDir()
	open := func() *SQLite {
		db, err := NewSQLite(dir)
		require.NoError(t, err)
		t.Cleanup(func() { _ = db.Close() })
		return db
	}
	store := open()
	// SQLite builds its routing index at startup, so the second instance opens
	// after the session is present.
	require.NoError(t, store.CreateSession(paramsForEpoch("usage-vote", 8)))
	peer := open()
	winner := runUsageChallengeVoteRace(t, store, peer)
	require.NoError(t, peer.Close())
	require.NoError(t, store.Close())
	reopened := open()
	got, err := reopened.LoadUsageChallengeVote(t.Context(), "usage-vote", 12)
	require.NoError(t, err)
	require.Equal(t, winner, got)
}

func TestSQLiteUsageChallengeVoteMigratesExistingEpoch(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	const escrowID, epochID, nonce = "usage-vote", 8, 1
	params := paramsForEpoch(escrowID, epochID)
	params.Version = "v7"
	groupJSON, err := json.Marshal(params.Group)
	require.NoError(t, err)

	legacy, err := sql.Open("sqlite", filepath.Join(dir, "epoch_8.db"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = legacy.Close() })
	// The last step in the previous epoch schema added header_times_json.
	const lastLegacyStep = 9
	steps := SQLiteEpochMigrationSteps()
	require.Equal(t, lastLegacyStep, steps[lastLegacyStep-1].ID)
	require.Equal(t, "diffs_header_times", steps[lastLegacyStep-1].Name)
	require.NoError(t, migrate.ApplySQLite(ctx, legacy, steps[:lastLegacyStep]))
	_, err = legacy.ExecContext(ctx, `INSERT INTO sessions
		(escrow_id, version, creator_addr, config_json, group_json, initial_balance, latest_nonce)
		VALUES (?, ?, ?, '{}', ?, ?, ?)`,
		escrowID, params.Version, params.CreatorAddr, string(groupJSON), params.InitialBalance, nonce)
	require.NoError(t, err)
	txs, err := marshalTxs([]*types.DevshardTx{{Tx: &types.DevshardTx_FinalizeRound{FinalizeRound: &types.MsgFinalizeRound{}}}})
	require.NoError(t, err)
	stateHash := []byte{1, 2, 3}
	_, err = legacy.ExecContext(ctx, `INSERT INTO diffs (escrow_id, nonce, txs_proto, state_hash) VALUES (?, ?, ?, ?)`,
		escrowID, nonce, txs, stateHash)
	require.NoError(t, err)
	var voteTableCount int
	require.NoError(t, legacy.QueryRowContext(ctx,
		`SELECT count(*) FROM sqlite_schema WHERE type = 'table' AND name = 'usage_challenge_votes'`).Scan(&voteTableCount))
	require.Zero(t, voteTableCount)
	require.NoError(t, legacy.Close())

	metaDB, err := openMetaDB(filepath.Join(dir, metaDBFile))
	require.NoError(t, err)
	t.Cleanup(func() { _ = metaDB.Close() })
	_, err = metaDB.ExecContext(ctx, `INSERT INTO escrow_epoch (escrow_id, epoch_id) VALUES (?, ?)`, escrowID, epochID)
	require.NoError(t, err)
	require.NoError(t, metaDB.Close())

	open := func() *SQLite {
		db, err := NewSQLite(dir)
		require.NoError(t, err)
		t.Cleanup(func() { _ = db.Close() })
		return db
	}
	checkPreviousData := func(db *SQLite) {
		meta, err := db.GetSessionMeta(escrowID)
		require.NoError(t, err)
		require.Equal(t, params.EpochID, meta.EpochID)
		require.Equal(t, params.Version, meta.Version)
		require.Equal(t, params.CreatorAddr, meta.CreatorAddr)
		require.Equal(t, params.InitialBalance, meta.InitialBalance)
		require.Equal(t, params.Group, meta.Group)
		require.Equal(t, uint64(nonce), meta.LatestNonce)
		diffs, err := db.GetDiffs(escrowID, nonce, nonce)
		require.NoError(t, err)
		require.Len(t, diffs, 1)
		require.Equal(t, stateHash, diffs[0].StateHash)
		require.Len(t, diffs[0].Txs, 1)
		require.NotNil(t, diffs[0].Txs[0].GetFinalizeRound())
	}
	store := open()
	checkPreviousData(store)
	missing, err := store.LoadUsageChallengeVote(ctx, escrowID, nonce)
	require.NoError(t, err)
	require.Nil(t, missing)
	vote := usageChallengeVoteBytes(t, 1)
	saved, err := store.StoreUsageChallengeVote(ctx, escrowID, nonce, epochID, vote)
	require.NoError(t, err)
	require.Equal(t, vote, saved)
	require.NoError(t, store.Close())

	reopened := open()
	checkPreviousData(reopened)
	loaded, err := reopened.LoadUsageChallengeVote(ctx, escrowID, nonce)
	require.NoError(t, err)
	require.Equal(t, vote, loaded)
}

func openUsageChallengePostgres(t *testing.T) *Postgres {
	t.Helper()
	db, err := NewPostgres(t.Context())
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	require.NoError(t, db.WaitReady(t.Context()))
	return db
}

func TestPostgresUsageChallengeVoteConcurrentAndReopened(t *testing.T) {
	store := newTestPostgres(t)
	peer := openUsageChallengePostgres(t)
	require.NoError(t, store.CreateSession(paramsForEpoch("usage-vote", 8)))
	winner := runUsageChallengeVoteRace(t, store, peer)
	require.NoError(t, store.Close())
	require.NoError(t, peer.Close())
	reopened := openUsageChallengePostgres(t)
	got, err := reopened.LoadUsageChallengeVote(t.Context(), "usage-vote", 12)
	require.NoError(t, err)
	require.Equal(t, winner, got)
}

func TestPostgresUsageChallengeVoteForExistingEpoch(t *testing.T) {
	ctx := t.Context()
	pool, cleanup := setupDevshardPostgresPool(t, nil)
	t.Cleanup(cleanup)
	steps := PostgresMigrationSteps()
	require.NoError(t, migrate.ApplyPG(ctx, pool, steps[:len(steps)-1]))
	for _, parent := range postgresPartitionedParents {
		if parent != pgUsageChallengeVotesParent {
			_, err := pool.Exec(ctx, fmt.Sprintf(`CREATE TABLE %s_epoch_8 PARTITION OF %s FOR VALUES FROM (8) TO (9)`, parent, parent))
			require.NoError(t, err)
		}
	}
	_, err := pool.Exec(ctx, `INSERT INTO devshard_sessions
		(epoch_id, escrow_id, creator_addr, config_json, group_json, initial_balance)
		VALUES (8, 'usage-vote', 'creator', '{}', '[]', 1000)`)
	require.NoError(t, err)

	store := openUsageChallengePostgres(t)
	peer := openUsageChallengePostgres(t)
	require.NotContains(t, listDevshardPartitions(t, pool), pgUsageChallengeVotesPartition(8))
	runUsageChallengeVoteRace(t, store, peer)
	require.Contains(t, listDevshardPartitions(t, pool), pgUsageChallengeVotesPartition(8))
}

func runUsageChallengeVotePrune(t *testing.T, store Storage) {
	t.Helper()
	ctx := t.Context()
	managed := NewManagedStorage(store, 2, &fixedEpoch{n: 9})
	votes := mustUsageChallengeVoteStore(t, NewObsRepairGate(managed))
	data := usageChallengeVoteBytes(t, 0)
	for _, epoch := range []uint64{6, 7, 8, 9} {
		id := fmt.Sprint(epoch)
		require.NoError(t, managed.CreateSession(paramsForEpoch(id, epoch)))
		got, err := votes.StoreUsageChallengeVote(ctx, id, 12, epoch, data)
		require.NoError(t, err)
		require.Equal(t, data, got)
	}
	require.NoError(t, managed.PruneEpoch(7))
	require.Equal(t, uint64(8), managed.PruneCutoff())
	managed.PruneOnce(ctx)
	for _, epoch := range []uint64{6, 7, 8, 9} {
		got, err := votes.LoadUsageChallengeVote(ctx, fmt.Sprint(epoch), 12)
		require.NoError(t, err)
		if epoch < 8 {
			require.Nil(t, got)
		} else {
			require.Equal(t, data, got)
		}
	}
}

func TestMemoryUsageChallengeVotePrune(t *testing.T) {
	runUsageChallengeVotePrune(t, NewMemory())
}

func TestSQLiteUsageChallengeVotePrune(t *testing.T) {
	runUsageChallengeVotePrune(t, newTestSQLite(t))
}

func TestPostgresUsageChallengeVotePrune(t *testing.T) {
	store := newTestPostgres(t)
	runUsageChallengeVotePrune(t, store)
	for _, epoch := range []uint64{6, 7, 8, 9} {
		var exists bool
		err := store.pool.QueryRow(t.Context(), `SELECT to_regclass($1) IS NOT NULL`,
			fmt.Sprintf("devshard_usage_challenge_votes_epoch_%d", epoch)).Scan(&exists)
		require.NoError(t, err)
		require.Equal(t, epoch >= 8, exists)
	}
}

func TestHybridRoutesUsageChallengeVotes(t *testing.T) {
	ctx := t.Context()
	old := newTestSQLite(t)
	next := newTestSQLite(t)
	require.NoError(t, old.CreateSession(paramsForEpoch("old", 2)))
	require.NoError(t, next.CreateSession(paramsForEpoch("new", 3)))
	router := newHybridRouter(old, next, true, "")
	votes := mustUsageChallengeVoteStore(t, NewManagedStorage(NewObsRepairGate(router), 2, nil))
	data := usageChallengeVoteBytes(t, 1)
	for _, pair := range []struct {
		escrow string
		epoch  uint64
		owner  *SQLite
	}{
		{"old", 2, old},
		{"new", 3, next},
	} {
		got, err := votes.StoreUsageChallengeVote(ctx, pair.escrow, 12, pair.epoch, data)
		require.NoError(t, err)
		require.Equal(t, data, got)
		got, err = pair.owner.LoadUsageChallengeVote(ctx, pair.escrow, 12)
		require.NoError(t, err)
		require.Equal(t, data, got)
	}
}

func TestMigrateSQLiteSessionsUsageChallengeVotes(t *testing.T) {
	ctx := t.Context()
	src := newTestSQLite(t)
	require.NoError(t, src.CreateSession(paramsForEpoch("usage-vote", 8)))
	first := usageChallengeVoteBytes(t, 1)
	second := usageChallengeVoteBytes(t, 2)
	_, err := src.StoreUsageChallengeVote(ctx, "usage-vote", 12, 8, first)
	require.NoError(t, err)
	_, err = src.StoreUsageChallengeVote(ctx, "usage-vote", 13, 8, second)
	require.NoError(t, err)

	dst := newTestPostgres(t)
	checkVotes := func(store UsageChallengeVoteStore) {
		t.Helper()
		got, err := store.LoadUsageChallengeVote(ctx, "usage-vote", 12)
		require.NoError(t, err)
		require.Equal(t, first, got)
		got, err = store.LoadUsageChallengeVote(ctx, "usage-vote", 13)
		require.NoError(t, err)
		require.Equal(t, second, got)
	}
	copyVotes := func() {
		t.Helper()
		n, err := MigrateSQLiteSessions(src, dst)
		require.NoError(t, err)
		require.Equal(t, 1, n)
		checkVotes(dst)
	}
	copyVotes()

	require.NoError(t, src.Close())
	require.NoError(t, dst.Close())
	src, err = NewSQLite(src.baseDir)
	require.NoError(t, err)
	t.Cleanup(func() { _ = src.Close() })
	dst = openUsageChallengePostgres(t)
	require.Equal(t, []string{"usage-vote"}, dst.EscrowIDs())
	checkVotes(src)
	checkVotes(dst)
	copyVotes()

	_, err = src.StoreUsageChallengeVote(ctx, "usage-vote", 14, 8, first)
	require.NoError(t, err)
	_, err = dst.StoreUsageChallengeVote(ctx, "usage-vote", 14, 8, second)
	require.NoError(t, err)
	_, err = MigrateSQLiteSessions(src, dst)
	require.ErrorContains(t, err, "usage challenge vote conflict")
	got, err := dst.LoadUsageChallengeVote(ctx, "usage-vote", 14)
	require.NoError(t, err)
	require.Equal(t, second, got)
}

func TestUsageChallengeVoteStoreCanceled(t *testing.T) {
	store := NewMemory()
	require.NoError(t, store.CreateSession(paramsForEpoch("usage-vote", 8)))
	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	_, err := store.StoreUsageChallengeVote(canceled, "usage-vote", 12, 8, usageChallengeVoteBytes(t, 0))
	require.ErrorIs(t, err, context.Canceled)
	got, err := store.LoadUsageChallengeVote(t.Context(), "usage-vote", 12)
	require.NoError(t, err)
	require.Nil(t, got)
}
