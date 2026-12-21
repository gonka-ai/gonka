package storage

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"path/filepath"
	"slices"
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

// Test flow:
//  1. Store competing votes in memory.
//  2. Verify the first answer remains authoritative.
func TestMemoryUsageChallengeVoteFirstWrite(t *testing.T) {
	store := NewMemory()
	require.NoError(t, store.CreateSession(paramsForEpoch("usage-vote", 8)))
	votes := mustUsageChallengeVoteStore(t, store)
	runUsageChallengeVoteRace(t, votes, votes)
}

// Test flow:
//  1. Open a second writer after session creation so its routing index includes the session, then race both writers.
//  2. Reopen the store and check the winning answer.
func TestSQLiteUsageChallengeVoteConcurrentAndReopened(t *testing.T) {
	dir := t.TempDir()
	open := func() *SQLite {
		db, err := NewSQLite(dir)
		require.NoError(t, err)
		t.Cleanup(func() { _ = db.Close() })
		return db
	}
	store := open()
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

// Test flow:
//  1. Open a SQLite epoch migrated through the header_times_json step.
//  2. Verify vote storage works after migration.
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

// Test flow:
//  1. Race PostgreSQL writes for one inference.
//  2. Reopen the store and check the committed answer.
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

// Test flow:
//  1. Use an existing PostgreSQL epoch without vote storage.
//  2. Verify the first vote operation repairs the schema.
func TestPostgresUsageChallengeVoteForExistingEpoch(t *testing.T) {
	ctx := t.Context()
	pool, cleanup := setupDevshardPostgresPool(t, nil)
	t.Cleanup(cleanup)
	steps := PostgresMigrationSteps()
	voteMigration := slices.IndexFunc(steps, func(step migrate.Step) bool { return step.Name == pgUsageChallengeVotesParent })
	require.Positive(t, voteMigration)
	require.NoError(t, migrate.ApplyPG(ctx, pool, steps[:voteMigration]))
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

// Test flow:
//  1. Store votes for different epochs in memory.
//  2. Prune and check which answers remain.
func TestMemoryUsageChallengeVotePrune(t *testing.T) {
	runUsageChallengeVotePrune(t, NewMemory())
}

// Test flow:
//  1. Write votes across SQLite epochs.
//  2. Prune and check which answers remain.
func TestSQLiteUsageChallengeVotePrune(t *testing.T) {
	runUsageChallengeVotePrune(t, newTestSQLite(t))
}

// Test flow:
//  1. Write votes across PostgreSQL epochs.
//  2. Prune and check which answers remain.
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

// Test flow:
//  1. Use a hybrid store to save and read a reply.
//  2. Check which backend holds the vote.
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

// Test flow:
//  1. Migrate a SQLite session with a saved vote.
//  2. Compare the answer at the destination.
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

// Test flow:
//  1. Migrate a saved vote from SQLite to PostgreSQL with a bound participant.
//  2. Check the vote and participant binding on the first copy and after reopening and retrying.
func TestMigrateSQLiteSessionsUsageChallengeVotesWithParticipant(t *testing.T) {
	const epoch, inference = 8, 12
	ctx := t.Context()
	src := newTestSQLite(t)
	require.NoError(t, src.CreateSession(paramsForEpoch("usage-vote", epoch)))
	const participant = "participant"
	require.NoError(t, src.BindUsageChallengeParticipant(ctx, "usage-vote", participant))
	vote := usageChallengeVoteBytes(t, 1)
	_, err := src.StoreUsageChallengeVote(ctx, "usage-vote", inference, epoch, vote)
	require.NoError(t, err)

	dst := newTestPostgres(t)
	copyVotes := func() {
		t.Helper()
		count, err := MigrateSQLiteSessions(src, dst)
		require.NoError(t, err)
		require.Equal(t, 1, count)
		stored, err := dst.LoadUsageChallengeVote(ctx, "usage-vote", inference)
		require.NoError(t, err)
		require.Equal(t, vote, stored)
		require.ErrorIs(t, dst.BindUsageChallengeParticipant(ctx, "usage-vote", "other"), errUsageChallengeParticipant)
		require.NoError(t, dst.BindUsageChallengeParticipant(ctx, "usage-vote", participant))
	}
	copyVotes()

	require.NoError(t, src.Close())
	require.NoError(t, dst.Close())
	src, err = NewSQLite(src.baseDir)
	require.NoError(t, err)
	t.Cleanup(func() { _ = src.Close() })
	dst = openUsageChallengePostgres(t)
	copyVotes()
}

// Test flow:
//  1. Cancel the storage context before accessing votes.
//  2. Check the error and the saved state.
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

// Test flow:
//  1. Bind a wrapped hybrid vote store and reopen its SQLite backend.
//  2. Require replicas to keep the binding and reject another participant, including on another escrow.
func TestUsageChallengeParticipantSurvivesReopen(t *testing.T) {
	const (
		firstEscrow  = "first"
		secondEscrow = "second"
		epoch        = 8
		participant  = "participant"
		other        = "other"
	)
	store := newTestSQLite(t)
	require.NoError(t, store.CreateSession(paramsForEpoch(firstEscrow, epoch)))
	require.NoError(t, store.CreateSession(paramsForEpoch(secondEscrow, epoch+1)))
	router := newHybridRouter(store, nil, false, "")
	votes := mustUsageChallengeVoteStore(t, NewObsRepairGate(router))
	require.NoError(t, votes.BindUsageChallengeParticipant(t.Context(), firstEscrow, participant))
	require.ErrorIs(t, votes.BindUsageChallengeParticipant(t.Context(), secondEscrow, other), errUsageChallengeParticipant)
	require.NoError(t, store.Close())
	reopened, err := NewSQLite(store.baseDir)
	require.NoError(t, err)
	t.Cleanup(func() { _ = reopened.Close() })
	require.NoError(t, reopened.BindUsageChallengeParticipant(t.Context(), secondEscrow, participant))
	require.ErrorIs(t, reopened.BindUsageChallengeParticipant(t.Context(), firstEscrow, other), errUsageChallengeParticipant)
}

// Test flow:
//  1. Race two participants for the first binding through separate PostgreSQL pools.
//  2. Require both pools to keep the winner and reject the other participant.
func TestPostgresUsageChallengeParticipantRace(t *testing.T) {
	const escrow = "usage-vote"
	stores := []*Postgres{newTestPostgres(t), openUsageChallengePostgres(t)}
	participants := []string{"participant", "other"}
	results := make(chan int, len(stores))
	failures := make([]error, len(stores))
	for index, store := range stores {
		go func() {
			failures[index] = store.BindUsageChallengeParticipant(t.Context(), escrow, participants[index])
			results <- index
		}()
	}
	winner, loser := <-results, <-results
	if failures[winner] != nil {
		winner, loser = loser, winner
	}
	require.NoError(t, failures[winner])
	require.ErrorIs(t, failures[loser], errUsageChallengeParticipant)
	for _, store := range stores {
		require.NoError(t, store.BindUsageChallengeParticipant(t.Context(), escrow, participants[winner]))
		require.ErrorIs(t, store.BindUsageChallengeParticipant(t.Context(), escrow, participants[loser]), errUsageChallengeParticipant)
	}
}
