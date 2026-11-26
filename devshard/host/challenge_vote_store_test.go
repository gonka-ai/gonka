package host

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	"devshard/storage/pgtest"
	"devshard/types"
)

func TestChallengeVoteStore_RoundTrip(t *testing.T) {
	ctx := context.Background()
	kind := types.ChallengeKind_CHALLENGE_KIND_EMPTY_CHUNK
	for _, backend := range challengeVoteBackends(t) {
		t.Run(backend.name, func(t *testing.T) {
			vote := &types.ChallengeVote{
				VoterSlot: 2,
				Fault:     types.ChallengeFault_CHALLENGE_FAULT_STRIKE,
				Signature: []byte("round-trip"),
			}
			store := backend.open(t)
			kept, err := store.PutIfAbsent(ctx, "escrow-1", 7, kind, nil, vote)
			require.NoError(t, err)
			require.True(t, proto.Equal(vote, kept))
			got, ok, err := store.Get(ctx, "escrow-1", 7, kind, nil)
			require.NoError(t, err)
			require.True(t, ok)
			require.True(t, proto.Equal(vote, got))
			vote.Signature = []byte("mutated")
			got, ok, err = store.Get(ctx, "escrow-1", 7, kind, nil)
			require.NoError(t, err)
			require.True(t, ok)
			require.Equal(t, []byte("round-trip"), got.Signature)
			if backend.reopen != nil {
				reopened := backend.reopen(t, store)
				got, ok, err = reopened.Get(ctx, "escrow-1", 7, kind, nil)
				require.NoError(t, err)
				require.True(t, ok)
				require.True(t, proto.Equal(&types.ChallengeVote{
					VoterSlot: 2,
					Fault:     types.ChallengeFault_CHALLENGE_FAULT_STRIKE,
					Signature: []byte("round-trip"),
				}, got))
			}
		})
	}
}

func TestChallengeVoteStore_FirstSettleWins(t *testing.T) {
	ctx := context.Background()
	kind := types.ChallengeKind_CHALLENGE_KIND_TOKEN_COUNT
	for _, backend := range challengeVoteBackends(t) {
		t.Run(backend.name, func(t *testing.T) {
			store := backend.open(t)
			const n = 16
			winners := make([]*types.ChallengeVote, n)
			var wg sync.WaitGroup
			var errMu sync.Mutex
			var putErr error
			wg.Add(n)
			for i := 0; i < n; i++ {
				i := i
				go func() {
					defer wg.Done()
					vote := &types.ChallengeVote{
						VoterSlot: uint32(i),
						Fault:     types.ChallengeFault_CHALLENGE_FAULT_STRIKE,
						Signature: []byte{byte(i)},
					}
					kept, err := store.PutIfAbsent(ctx, "escrow-1", 9, kind, nil, vote)
					if err != nil {
						errMu.Lock()
						if putErr == nil {
							putErr = err
						}
						errMu.Unlock()
						return
					}
					winners[i] = kept
				}()
			}
			wg.Wait()
			require.NoError(t, putErr)
			for i := 1; i < n; i++ {
				require.True(t, proto.Equal(winners[0], winners[i]))
			}
			got, ok, err := store.Get(ctx, "escrow-1", 9, kind, nil)
			require.NoError(t, err)
			require.True(t, ok)
			require.True(t, proto.Equal(winners[0], got))
		})
	}
}

func TestChallengeVoteStore_PruneBeforeDropsOldVote(t *testing.T) {
	ctx := context.Background()
	kind := types.ChallengeKind_CHALLENGE_KIND_EMPTY_CHUNK
	vote := &types.ChallengeVote{VoterSlot: 1, Fault: types.ChallengeFault_CHALLENGE_FAULT_STRIKE, Signature: []byte("old")}
	for _, backend := range challengeVoteBackends(t) {
		t.Run(backend.name, func(t *testing.T) {
			store := backend.open(t)
			_, err := store.PutIfAbsent(ctx, "escrow-1", 4, kind, nil, vote)
			require.NoError(t, err)
			require.NoError(t, store.PruneBefore(ctx, time.Now().Add(-time.Hour)))
			_, ok, err := store.Get(ctx, "escrow-1", 4, kind, nil)
			require.NoError(t, err)
			require.True(t, ok)
			require.NoError(t, store.PruneBefore(ctx, time.Now().Add(time.Hour)))
			_, ok, err = store.Get(ctx, "escrow-1", 4, kind, nil)
			require.NoError(t, err)
			require.False(t, ok)
		})
	}
}

func TestChallengeVoteStore_FirstWriteKeepsUpdatedAt(t *testing.T) {
	store := NewMemoryChallengeVoteStore()
	old := time.Unix(1_000, 0)
	store.now = func() time.Time { return old }
	kind := types.ChallengeKind_CHALLENGE_KIND_TOKEN_COUNT
	_, err := store.PutIfAbsent(context.Background(), "escrow-1", 4, kind, nil, &types.ChallengeVote{Signature: []byte("first")})
	require.NoError(t, err)
	store.now = func() time.Time { return old.Add(time.Hour) }
	_, err = store.PutIfAbsent(context.Background(), "escrow-1", 4, kind, nil, &types.ChallengeVote{Signature: []byte("second")})
	require.NoError(t, err)
	require.NoError(t, store.PruneBefore(context.Background(), old.Add(time.Minute)))
	_, ok, err := store.Get(context.Background(), "escrow-1", 4, kind, nil)
	require.NoError(t, err)
	require.False(t, ok)
}

func TestChallengeVoteStore_OldSchemaStampsUpdatedAt(t *testing.T) {
	path := filepath.Join(t.TempDir(), "votes.db")
	db, err := sql.Open("sqlite", path)
	require.NoError(t, err)
	_, err = db.Exec(`CREATE TABLE challenge_votes (
		escrow_id TEXT NOT NULL,
		inference_id INTEGER NOT NULL,
		kind INTEGER NOT NULL,
		vote BLOB NOT NULL,
		PRIMARY KEY (escrow_id, inference_id, kind)
	)`)
	require.NoError(t, err)
	raw, err := proto.Marshal(&types.ChallengeVote{Signature: []byte("legacy")})
	require.NoError(t, err)
	_, err = db.Exec(`INSERT INTO challenge_votes (escrow_id, inference_id, kind, vote) VALUES (?, ?, ?, ?)`, "escrow-1", 4, int32(types.ChallengeKind_CHALLENGE_KIND_EMPTY_CHUNK), raw)
	require.NoError(t, err)
	require.NoError(t, db.Close())

	store, err := NewSQLiteChallengeVoteStore(path)
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	require.NoError(t, store.PruneBefore(context.Background(), time.Now().Add(-time.Hour)))
	got, ok, err := store.Get(context.Background(), "escrow-1", 4, types.ChallengeKind_CHALLENGE_KIND_EMPTY_CHUNK, nil)
	require.NoError(t, err)
	require.True(t, ok)
	require.Equal(t, []byte("legacy"), got.Signature)
	var updated int64
	require.NoError(t, store.db.QueryRow(`SELECT updated_at FROM challenge_votes`).Scan(&updated))
	require.NotZero(t, updated)
}

func TestRetentionPrunerDeletesOldVotes(t *testing.T) {
	store := NewMemoryChallengeVoteStore()
	store.now = func() time.Time { return time.Unix(0, 0) }
	kind := types.ChallengeKind_CHALLENGE_KIND_EMPTY_CHUNK
	_, err := store.PutIfAbsent(context.Background(), "escrow-1", 4, kind, nil, &types.ChallengeVote{Signature: []byte("old")})
	require.NoError(t, err)
	stop := StartRetentionPruner(store.PruneBefore, func() time.Duration { return time.Second }, 20*time.Millisecond)
	t.Cleanup(stop)
	require.Eventually(t, func() bool {
		_, ok, err := store.Get(context.Background(), "escrow-1", 4, kind, nil)
		return err == nil && !ok
	}, time.Second, 10*time.Millisecond)
}

func TestChallengeVoteStore_KeyedByResponseHash(t *testing.T) {
	ctx := context.Background()
	kind := types.ChallengeKind_CHALLENGE_KIND_CONTEXT_LIMIT
	firstHash := []byte("finish-a")
	secondHash := []byte("finish-b")
	first := &types.ChallengeVote{VoterSlot: 1, Fault: types.ChallengeFault_CHALLENGE_FAULT_STRIKE, Signature: []byte("a")}
	second := &types.ChallengeVote{VoterSlot: 2, Fault: types.ChallengeFault_CHALLENGE_FAULT_NONE, Signature: []byte("b")}
	for _, backend := range challengeVoteBackends(t) {
		t.Run(backend.name, func(t *testing.T) {
			store := backend.open(t)
			_, err := store.PutIfAbsent(ctx, "escrow-1", 3, kind, firstHash, first)
			require.NoError(t, err)
			kept, err := store.PutIfAbsent(ctx, "escrow-1", 3, kind, secondHash, second)
			require.NoError(t, err)
			require.True(t, proto.Equal(second, kept))
			gotFirst, ok, err := store.Get(ctx, "escrow-1", 3, kind, firstHash)
			require.NoError(t, err)
			require.True(t, ok)
			gotSecond, ok, err := store.Get(ctx, "escrow-1", 3, kind, secondHash)
			require.NoError(t, err)
			require.True(t, ok)
			require.True(t, proto.Equal(first, gotFirst))
			require.True(t, proto.Equal(second, gotSecond))
		})
	}
}

func TestChallengeVoteStore_KeyedByKind(t *testing.T) {
	ctx := context.Background()
	empty := &types.ChallengeVote{VoterSlot: 1, Fault: types.ChallengeFault_CHALLENGE_FAULT_NONE, Signature: []byte("empty")}
	token := &types.ChallengeVote{VoterSlot: 4, Fault: types.ChallengeFault_CHALLENGE_FAULT_STRIKE, Signature: []byte("token")}
	for _, backend := range challengeVoteBackends(t) {
		t.Run(backend.name, func(t *testing.T) {
			store := backend.open(t)
			_, err := store.PutIfAbsent(ctx, "escrow-1", 3, types.ChallengeKind_CHALLENGE_KIND_EMPTY_CHUNK, nil, empty)
			require.NoError(t, err)
			_, err = store.PutIfAbsent(ctx, "escrow-1", 3, types.ChallengeKind_CHALLENGE_KIND_TOKEN_COUNT, nil, token)
			require.NoError(t, err)
			gotEmpty, ok, err := store.Get(ctx, "escrow-1", 3, types.ChallengeKind_CHALLENGE_KIND_EMPTY_CHUNK, nil)
			require.NoError(t, err)
			require.True(t, ok)
			gotToken, ok, err := store.Get(ctx, "escrow-1", 3, types.ChallengeKind_CHALLENGE_KIND_TOKEN_COUNT, nil)
			require.NoError(t, err)
			require.True(t, ok)
			require.True(t, proto.Equal(empty, gotEmpty))
			require.True(t, proto.Equal(token, gotToken))
		})
	}
}

type challengeVoteBackend struct {
	name   string
	open   func(t *testing.T) ChallengeVoteStore
	reopen func(t *testing.T, store ChallengeVoteStore) ChallengeVoteStore
}

func challengeVoteBackends(t *testing.T) []challengeVoteBackend {
	t.Helper()
	return []challengeVoteBackend{
		{name: "memory", open: func(t *testing.T) ChallengeVoteStore {
			t.Helper()
			return NewMemoryChallengeVoteStore()
		}},
		{name: "sqlite", open: func(t *testing.T) ChallengeVoteStore {
			t.Helper()
			return openSQLiteChallengeVotes(t, filepath.Join(t.TempDir(), "votes.db"))
		}, reopen: func(t *testing.T, store ChallengeVoteStore) ChallengeVoteStore {
			t.Helper()
			sqlStore := store.(*SQLChallengeVoteStore)
			path := sqlStore.loc
			require.NoError(t, sqlStore.Close())
			return openSQLiteChallengeVotes(t, path)
		}},
		{name: "postgres", open: func(t *testing.T) ChallengeVoteStore {
			t.Helper()
			return openPostgresChallengeVotes(t)
		}, reopen: func(t *testing.T, store ChallengeVoteStore) ChallengeVoteStore {
			t.Helper()
			sqlStore := store.(*SQLChallengeVoteStore)
			dsn := sqlStore.loc
			require.NoError(t, sqlStore.Close())
			reopened, err := NewPostgresChallengeVoteStore(context.Background(), dsn)
			require.NoError(t, err)
			t.Cleanup(func() { _ = reopened.Close() })
			return reopened
		}},
	}
}

func openSQLiteChallengeVotes(t *testing.T, path string) *SQLChallengeVoteStore {
	t.Helper()
	store, err := NewSQLiteChallengeVoteStore(path)
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	store.db.SetConnMaxLifetime(0)
	return store
}

func openPostgresChallengeVotes(t *testing.T) *SQLChallengeVoteStore {
	t.Helper()
	if testing.Short() {
		t.Skip("skipping postgres challenge vote store in -short mode")
	}
	ctx := context.Background()
	container, err := pgtest.Run(ctx)
	if err != nil {
		if errors.Is(err, pgtest.ErrDockerUnavailable) || dockerDaemonUnavailable(err) {
			t.Skip(err.Error())
		}
		require.NoError(t, err)
	}
	t.Cleanup(func() { _ = container.Terminate(context.Background()) })
	dsn, err := container.ConnectionString(ctx, "sslmode=disable")
	require.NoError(t, err)
	store, err := NewPostgresChallengeVoteStore(ctx, dsn)
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	store.db.SetConnMaxLifetime(0)
	return store
}

func dockerDaemonUnavailable(err error) bool {
	if err == nil {
		return false
	}
	msg := err.Error()
	return strings.Contains(msg, "Docker daemon") || strings.Contains(msg, "docker.sock") || strings.Contains(msg, "permission denied")
}
