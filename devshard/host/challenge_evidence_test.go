package host

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"devshard/storage/pgtest"
	"devshard/types"
)

func TestChallengeEvidenceStore_RoundTrip(t *testing.T) {
	snap := sampleEvidence()
	for _, backend := range evidenceBackends(t) {
		t.Run(backend.name, func(t *testing.T) {
			store := backend.open(t)
			require.NoError(t, store.Apply(context.Background(), "escrow-1", 7, "exec-a", snap))
			got, ok, err := store.Get(context.Background(), "escrow-1", 7, "exec-a")
			require.NoError(t, err)
			require.True(t, ok)
			require.Equal(t, []byte("hash"), got.Tail.ContentHash)
			require.True(t, got.StreamComplete)
			require.Len(t, got.Violations, 1)
			if backend.reopen != nil {
				reopened := backend.reopen(t, store)
				got, ok, err = reopened.Get(context.Background(), "escrow-1", 7, "exec-a")
				require.NoError(t, err)
				require.True(t, ok)
				require.Equal(t, []byte("hash"), got.Tail.ContentHash)
			}
		})
	}
}

func TestChallengeEvidenceStore_SurvivesReplicaRestart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "evidence.db")
	store, err := NewSQLiteChallengeEvidenceStore(path)
	require.NoError(t, err)
	require.NoError(t, store.Apply(context.Background(), "escrow-1", 3, "exec-a", sampleEvidence()))
	require.NoError(t, store.Close())
	reopened, err := NewSQLiteChallengeEvidenceStore(path)
	require.NoError(t, err)
	t.Cleanup(func() { _ = reopened.Close() })
	got, ok, err := reopened.Get(context.Background(), "escrow-1", 3, "exec-a")
	require.NoError(t, err)
	require.True(t, ok)
	require.Equal(t, []byte("span"), got.Violations[0].SpanBytes)
	require.Equal(t, []byte("hash"), got.Tail.ContentHash)
}

func TestChallengeEvidenceStore_ConcurrentAppendKeepsBothViolations(t *testing.T) {
	path := filepath.Join(t.TempDir(), "evidence.db")
	first := openSQLiteEvidence(t, path)
	second, err := NewSQLiteChallengeEvidenceStore(path)
	require.NoError(t, err)
	t.Cleanup(func() { _ = second.Close() })

	release := make(chan struct{})
	var reads atomic.Int32
	var closeOnce sync.Once
	evidenceReadBarrier = func() {
		n := reads.Add(1)
		if n == 2 {
			closeOnce.Do(func() { close(release) })
		}
		if n <= 2 {
			<-release
		}
	}
	t.Cleanup(func() { evidenceReadBarrier = nil })

	var wg sync.WaitGroup
	errCh := make(chan error, 2)
	for _, pair := range []struct {
		store *SQLChallengeEvidenceStore
		hash  string
	}{{first, "span-a"}, {second, "span-b"}} {
		wg.Add(1)
		go func(store *SQLChallengeEvidenceStore, hash string) {
			defer wg.Done()
			errCh <- store.Apply(context.Background(), "escrow-1", 1, "exec-a", violationSnap(hash))
		}(pair.store, pair.hash)
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		require.NoError(t, err)
	}

	got, ok, err := first.Get(context.Background(), "escrow-1", 1, "exec-a")
	require.NoError(t, err)
	require.True(t, ok)
	var hashes []string
	for _, span := range got.Violations {
		hashes = append(hashes, string(span.GetCur().GetContentHash()))
	}
	require.ElementsMatch(t, []string{"span-a", "span-b"}, hashes)
}

func TestChallengeEvidenceStore_ViolationFlushedBeforeClose(t *testing.T) {
	store := NewMemoryChallengeEvidenceStore()
	partial := ChatEvidenceSnapshot{Violations: []*types.ChatFrameSpanEvidence{{
		SpanBytes: []byte("bad"),
		Cur:       &types.ChatFrameEvidence{ContentHash: []byte("h")},
	}}}
	require.NoError(t, store.Apply(context.Background(), "escrow-1", 1, "exec-a", partial))
	got, ok, err := store.Get(context.Background(), "escrow-1", 1, "exec-a")
	require.NoError(t, err)
	require.True(t, ok)
	require.Equal(t, []byte("bad"), got.Violations[0].SpanBytes)
}

func TestChallengeEvidenceStore_PrunedAfterSealHorizon(t *testing.T) {
	store := NewMemoryChallengeEvidenceStore()
	store.now = func() time.Time { return time.Unix(0, 0) }
	require.NoError(t, store.Apply(context.Background(), "escrow-1", 1, "exec-a", sampleEvidence()))
	require.NoError(t, store.PruneBefore(context.Background(), time.Unix(0, 1)))
	_, ok, err := store.Get(context.Background(), "escrow-1", 1, "exec-a")
	require.NoError(t, err)
	require.False(t, ok)
}

func TestSQLChallengeEvidenceStore_PruneUsesUpdatedAt(t *testing.T) {
	store := openSQLiteEvidence(t, filepath.Join(t.TempDir(), "evidence.db"))
	oldSnap := sampleEvidence()
	oldSnap.RaceID = 11
	freshSnap := sampleEvidence()
	freshSnap.RaceID = 12
	require.NoError(t, store.Apply(context.Background(), "escrow-1", 1, "exec-a", oldSnap))
	require.NoError(t, store.Apply(context.Background(), "escrow-1", 2, "exec-a", freshSnap))
	require.NoError(t, store.SetWinner(context.Background(), "escrow-1", 11, 1, "exec-a"))
	require.NoError(t, store.SetWinner(context.Background(), "escrow-1", 12, 2, "exec-a"))
	old := time.Now().Add(-2 * time.Hour).UnixNano()
	_, err := store.db.Exec(`UPDATE challenge_evidence SET updated_at = ? WHERE inference_id = 1`, old)
	require.NoError(t, err)

	require.NoError(t, store.PruneBefore(context.Background(), time.Now().Add(-time.Hour)))
	_, ok, err := store.Get(context.Background(), "escrow-1", 1, "exec-a")
	require.NoError(t, err)
	require.False(t, ok)
	_, ok, err = store.Get(context.Background(), "escrow-1", 2, "exec-a")
	require.NoError(t, err)
	require.True(t, ok)
	_, _, ok, err = store.RaceWinner(context.Background(), "escrow-1", 11)
	require.NoError(t, err)
	require.False(t, ok)
	_, executor, ok, err := store.RaceWinner(context.Background(), "escrow-1", 12)
	require.NoError(t, err)
	require.True(t, ok)
	require.Equal(t, "exec-a", executor)
}

func TestChallengeEvidenceStore_PruneKeepsFreshRace(t *testing.T) {
	oldSnap := sampleEvidence()
	oldSnap.RaceID = 11
	freshSnap := sampleEvidence()
	freshSnap.RaceID = 12

	mem := NewMemoryChallengeEvidenceStore()
	mem.now = func() time.Time { return time.Unix(0, 0) }
	require.NoError(t, mem.Apply(context.Background(), "escrow-1", 7, "exec-old", oldSnap))
	mem.now = func() time.Time { return time.Now() }
	require.NoError(t, mem.Apply(context.Background(), "escrow-1", 7, "exec-new", freshSnap))
	require.NoError(t, mem.SetWinner(context.Background(), "escrow-1", 11, 7, "exec-old"))
	require.NoError(t, mem.SetWinner(context.Background(), "escrow-1", 12, 7, "exec-new"))
	require.NoError(t, mem.PruneBefore(context.Background(), time.Unix(0, 1)))
	_, ok, err := mem.Get(context.Background(), "escrow-1", 7, "exec-old")
	require.NoError(t, err)
	require.False(t, ok)
	_, ok, err = mem.Get(context.Background(), "escrow-1", 7, "exec-new")
	require.NoError(t, err)
	require.True(t, ok)
	_, _, ok, err = mem.RaceWinner(context.Background(), "escrow-1", 11)
	require.NoError(t, err)
	require.False(t, ok)
	_, executor, ok, err := mem.RaceWinner(context.Background(), "escrow-1", 12)
	require.NoError(t, err)
	require.True(t, ok)
	require.Equal(t, "exec-new", executor)

	store := openSQLiteEvidence(t, filepath.Join(t.TempDir(), "evidence.db"))
	require.NoError(t, store.Apply(context.Background(), "escrow-1", 7, "exec-old", oldSnap))
	require.NoError(t, store.Apply(context.Background(), "escrow-1", 7, "exec-new", freshSnap))
	require.NoError(t, store.SetWinner(context.Background(), "escrow-1", 11, 7, "exec-old"))
	require.NoError(t, store.SetWinner(context.Background(), "escrow-1", 12, 7, "exec-new"))
	var race int64
	require.NoError(t, store.db.QueryRow(`SELECT race_id FROM challenge_evidence WHERE executor = ?`, "exec-new").Scan(&race))
	require.Equal(t, int64(12), race)
	old := time.Now().Add(-2 * time.Hour).UnixNano()
	_, err = store.db.Exec(`UPDATE challenge_evidence SET updated_at = ? WHERE executor = ?`, old, "exec-old")
	require.NoError(t, err)

	require.NoError(t, store.PruneBefore(context.Background(), time.Now().Add(-time.Hour)))
	_, ok, err = store.Get(context.Background(), "escrow-1", 7, "exec-old")
	require.NoError(t, err)
	require.False(t, ok)
	_, ok, err = store.Get(context.Background(), "escrow-1", 7, "exec-new")
	require.NoError(t, err)
	require.True(t, ok)
	_, _, ok, err = store.RaceWinner(context.Background(), "escrow-1", 11)
	require.NoError(t, err)
	require.False(t, ok)
	_, executor, ok, err = store.RaceWinner(context.Background(), "escrow-1", 12)
	require.NoError(t, err)
	require.True(t, ok)
	require.Equal(t, "exec-new", executor)
}

func TestSQLChallengeEvidenceStore_OldSchemaFillsUpdatedAt(t *testing.T) {
	path := filepath.Join(t.TempDir(), "evidence.db")
	db, err := sql.Open("sqlite", path)
	require.NoError(t, err)
	_, err = db.Exec(`CREATE TABLE challenge_evidence (
		escrow_id TEXT NOT NULL,
		inference_id INTEGER NOT NULL,
		executor TEXT NOT NULL,
		row_json BLOB NOT NULL,
		PRIMARY KEY (escrow_id, inference_id, executor)
	)`)
	require.NoError(t, err)
	_, err = db.Exec(`CREATE TABLE challenge_evidence_winners (
		escrow_id TEXT NOT NULL,
		race_id INTEGER NOT NULL,
		inference_id INTEGER NOT NULL,
		executor TEXT NOT NULL,
		PRIMARY KEY (escrow_id, race_id)
	)`)
	require.NoError(t, err)
	past := time.Now().Add(-2 * time.Hour).UnixNano()
	dated, err := json.Marshal(evidenceRow{UpdatedAt: past, Complete: true, RaceID: 9})
	require.NoError(t, err)
	undated, err := json.Marshal(evidenceRow{Complete: true})
	require.NoError(t, err)
	_, err = db.Exec(`INSERT INTO challenge_evidence (escrow_id, inference_id, executor, row_json) VALUES (?, ?, ?, ?)`, "escrow-1", 1, "exec-a", dated)
	require.NoError(t, err)
	_, err = db.Exec(`INSERT INTO challenge_evidence (escrow_id, inference_id, executor, row_json) VALUES (?, ?, ?, ?)`, "escrow-1", 2, "exec-a", undated)
	require.NoError(t, err)
	_, err = db.Exec(`INSERT INTO challenge_evidence_winners (escrow_id, race_id, inference_id, executor) VALUES (?, ?, ?, ?)`, "escrow-1", 9, 1, "exec-a")
	require.NoError(t, err)
	require.NoError(t, db.Close())

	store, err := NewSQLiteChallengeEvidenceStore(path)
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	var at int64
	require.NoError(t, store.db.QueryRow(`SELECT updated_at FROM challenge_evidence WHERE inference_id = 1`).Scan(&at))
	require.Equal(t, past, at)
	var race int64
	require.NoError(t, store.db.QueryRow(`SELECT race_id FROM challenge_evidence WHERE inference_id = 1`).Scan(&race))
	require.Equal(t, int64(9), race)
	var stamped int64
	require.NoError(t, store.db.QueryRow(`SELECT updated_at FROM challenge_evidence WHERE inference_id = 2`).Scan(&stamped))
	require.NotZero(t, stamped)

	require.NoError(t, store.PruneBefore(context.Background(), time.Now().Add(-time.Hour)))
	_, ok, err := store.Get(context.Background(), "escrow-1", 1, "exec-a")
	require.NoError(t, err)
	require.False(t, ok)
	_, ok, err = store.Get(context.Background(), "escrow-1", 2, "exec-a")
	require.NoError(t, err)
	require.True(t, ok)
	_, _, ok, err = store.RaceWinner(context.Background(), "escrow-1", 9)
	require.NoError(t, err)
	require.False(t, ok)
}

func TestGateway_EvidenceRetentionCoversSealHorizon(t *testing.T) {
	cfg := types.DefaultSessionConfig(4)
	require.GreaterOrEqual(t, EvidenceRetention(cfg), SealHorizon(cfg))
	require.Equal(t, time.Duration(cfg.ExecutionTimeout)*time.Second+time.Duration(cfg.InferenceSealGraceSeconds)*time.Second, EvidenceRetention(cfg))
}

func violationSnap(hash string) ChatEvidenceSnapshot {
	return ChatEvidenceSnapshot{Violations: []*types.ChatFrameSpanEvidence{{
		SpanBytes: []byte(hash),
		Cur:       &types.ChatFrameEvidence{ContentHash: []byte(hash)},
	}}}
}

func sampleEvidence() ChatEvidenceSnapshot {
	return ChatEvidenceSnapshot{
		Tail:     &types.ChatFrameEvidence{EscrowId: "escrow-1", InferenceId: 7, ContentHash: []byte("hash"), TokenCount: 2, Sig: []byte("sig")},
		Complete: true,
		Violations: []*types.ChatFrameSpanEvidence{{
			SpanBytes: []byte("span"),
			Cur:       &types.ChatFrameEvidence{ContentHash: []byte("cur")},
		}},
	}
}

type evidenceBackend struct {
	name   string
	open   func(t *testing.T) ChallengeEvidenceStore
	reopen func(t *testing.T, store ChallengeEvidenceStore) ChallengeEvidenceStore
}

func evidenceBackends(t *testing.T) []evidenceBackend {
	t.Helper()
	return []evidenceBackend{
		{name: "memory", open: func(t *testing.T) ChallengeEvidenceStore {
			t.Helper()
			return NewMemoryChallengeEvidenceStore()
		}},
		{name: "sqlite", open: func(t *testing.T) ChallengeEvidenceStore {
			t.Helper()
			return openSQLiteEvidence(t, filepath.Join(t.TempDir(), "evidence.db"))
		}, reopen: func(t *testing.T, store ChallengeEvidenceStore) ChallengeEvidenceStore {
			t.Helper()
			sqlStore := store.(*SQLChallengeEvidenceStore)
			path := sqlStore.loc
			require.NoError(t, sqlStore.Close())
			return openSQLiteEvidence(t, path)
		}},
		{name: "postgres", open: func(t *testing.T) ChallengeEvidenceStore {
			t.Helper()
			return openPostgresEvidence(t)
		}, reopen: func(t *testing.T, store ChallengeEvidenceStore) ChallengeEvidenceStore {
			t.Helper()
			sqlStore := store.(*SQLChallengeEvidenceStore)
			dsn := sqlStore.loc
			require.NoError(t, sqlStore.Close())
			reopened, err := NewPostgresChallengeEvidenceStore(context.Background(), dsn)
			require.NoError(t, err)
			t.Cleanup(func() { _ = reopened.Close() })
			return reopened
		}},
	}
}

func openSQLiteEvidence(t *testing.T, path string) *SQLChallengeEvidenceStore {
	t.Helper()
	store, err := NewSQLiteChallengeEvidenceStore(path)
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	return store
}

func openPostgresEvidence(t *testing.T) *SQLChallengeEvidenceStore {
	t.Helper()
	if testing.Short() {
		t.Skip("skipping postgres challenge evidence store in -short mode")
	}
	ctx := context.Background()
	container, err := pgtest.Run(ctx)
	if err != nil {
		if errors.Is(err, pgtest.ErrDockerUnavailable) || evidenceDockerDown(err) {
			t.Skip(err.Error())
		}
		require.NoError(t, err)
	}
	t.Cleanup(func() { _ = container.Terminate(context.Background()) })
	dsn, err := container.ConnectionString(ctx, "sslmode=disable")
	require.NoError(t, err)
	store, err := NewPostgresChallengeEvidenceStore(ctx, dsn)
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	return store
}

func evidenceDockerDown(err error) bool {
	if err == nil {
		return false
	}
	msg := err.Error()
	return strings.Contains(msg, "Docker daemon") || strings.Contains(msg, "docker.sock") || strings.Contains(msg, "permission denied")
}
