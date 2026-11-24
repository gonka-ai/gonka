package host

import (
	"context"
	"database/sql"
	"fmt"
	"sync"
	"time"

	"google.golang.org/protobuf/proto"

	"devshard/types"

	_ "github.com/jackc/pgx/v5/stdlib"
	_ "modernc.org/sqlite"
)

const sqliteChallengeVoteSchema = `
CREATE TABLE IF NOT EXISTS challenge_votes (
	escrow_id TEXT NOT NULL,
	inference_id INTEGER NOT NULL,
	kind INTEGER NOT NULL,
	vote BLOB NOT NULL,
	updated_at INTEGER NOT NULL DEFAULT 0,
	PRIMARY KEY (escrow_id, inference_id, kind)
)`

const postgresChallengeVoteSchema = `
CREATE TABLE IF NOT EXISTS challenge_votes (
	escrow_id TEXT NOT NULL,
	inference_id BIGINT NOT NULL,
	kind INTEGER NOT NULL,
	vote BYTEA NOT NULL,
	updated_at BIGINT NOT NULL DEFAULT 0,
	PRIMARY KEY (escrow_id, inference_id, kind)
)`

type memoryVote struct {
	vote    *types.ChallengeVote
	updated time.Time
}

// MemoryChallengeVoteStore keeps votes in this process.
type MemoryChallengeVoteStore struct {
	mu    sync.Mutex
	votes map[challengeVoteKey]memoryVote
	now   func() time.Time
}

type challengeVoteKey struct {
	escrow string
	id     uint64
	kind   types.ChallengeKind
}

// NewMemoryChallengeVoteStore returns an empty in-memory store.
func NewMemoryChallengeVoteStore() *MemoryChallengeVoteStore {
	return &MemoryChallengeVoteStore{votes: make(map[challengeVoteKey]memoryVote), now: time.Now}
}

func (s *MemoryChallengeVoteStore) Get(_ context.Context, escrowID string, inferenceID uint64, kind types.ChallengeKind) (*types.ChallengeVote, bool, error) {
	if s == nil {
		return nil, false, nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	kept, ok := s.votes[challengeVoteKey{escrowID, inferenceID, kind}]
	if !ok {
		return nil, false, nil
	}
	return proto.Clone(kept.vote).(*types.ChallengeVote), true, nil
}

func (s *MemoryChallengeVoteStore) PutIfAbsent(_ context.Context, escrowID string, inferenceID uint64, kind types.ChallengeKind, vote *types.ChallengeVote) (*types.ChallengeVote, error) {
	if s == nil {
		return nil, fmt.Errorf("nil challenge vote store")
	}
	if vote == nil {
		return nil, fmt.Errorf("nil challenge vote")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.votes == nil {
		s.votes = make(map[challengeVoteKey]memoryVote)
	}
	key := challengeVoteKey{escrowID, inferenceID, kind}
	if kept, ok := s.votes[key]; ok {
		return proto.Clone(kept.vote).(*types.ChallengeVote), nil
	}
	now := time.Now()
	if s.now != nil {
		now = s.now()
	}
	kept := proto.Clone(vote).(*types.ChallengeVote)
	s.votes[key] = memoryVote{vote: kept, updated: now}
	return proto.Clone(kept).(*types.ChallengeVote), nil
}

func (s *MemoryChallengeVoteStore) PruneBefore(_ context.Context, cutoff time.Time) error {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for key, kept := range s.votes {
		if kept.updated.Before(cutoff) {
			delete(s.votes, key)
		}
	}
	return nil
}

// SQLChallengeVoteStore is the SQLite and Postgres vote store.
type SQLChallengeVoteStore struct {
	db     *sql.DB
	dollar bool
	schema string
	loc    string
}

// NewSQLiteChallengeVoteStore opens or creates path and ensures the vote table.
func NewSQLiteChallengeVoteStore(path string) (*SQLChallengeVoteStore, error) {
	db, err := sql.Open("sqlite", path)
	if err != nil {
		return nil, fmt.Errorf("open challenge vote store: %w", err)
	}
	db.SetMaxOpenConns(1)
	for _, pragma := range []string{
		"PRAGMA journal_mode=WAL",
		"PRAGMA synchronous=FULL",
		"PRAGMA busy_timeout=5000",
	} {
		if _, err := db.Exec(pragma); err != nil {
			_ = db.Close()
			return nil, fmt.Errorf("pragma %s: %w", pragma, err)
		}
	}
	store := &SQLChallengeVoteStore{db: db, schema: sqliteChallengeVoteSchema, loc: path}
	if err := store.ensureSchema(context.Background()); err != nil {
		_ = db.Close()
		return nil, err
	}
	return store, nil
}

// NewPostgresChallengeVoteStore opens dsn and ensures the vote table.
func NewPostgresChallengeVoteStore(ctx context.Context, dsn string) (*SQLChallengeVoteStore, error) {
	db, err := sql.Open("pgx", dsn)
	if err != nil {
		return nil, fmt.Errorf("open challenge vote store: %w", err)
	}
	store := &SQLChallengeVoteStore{db: db, dollar: true, schema: postgresChallengeVoteSchema, loc: dsn}
	if err := store.ensureSchema(ctx); err != nil {
		_ = db.Close()
		return nil, err
	}
	return store, nil
}

// Close releases the database.
func (s *SQLChallengeVoteStore) Close() error {
	if s == nil || s.db == nil {
		return nil
	}
	return s.db.Close()
}

func (s *SQLChallengeVoteStore) ensureSchema(ctx context.Context) error {
	if _, err := s.db.ExecContext(ctx, s.schema); err != nil {
		return fmt.Errorf("create challenge_votes: %w", err)
	}
	hasUpdated, err := s.hasUpdatedAt(ctx)
	if err != nil {
		return err
	}
	if hasUpdated {
		return nil
	}
	alter := `ALTER TABLE challenge_votes ADD COLUMN updated_at INTEGER NOT NULL DEFAULT 0`
	if s.dollar {
		alter = `ALTER TABLE challenge_votes ADD COLUMN updated_at BIGINT NOT NULL DEFAULT 0`
	}
	if _, err := s.db.ExecContext(ctx, alter); err != nil {
		return fmt.Errorf("add challenge_votes.updated_at: %w", err)
	}
	stamp := fmt.Sprintf(`UPDATE challenge_votes SET updated_at = %s WHERE updated_at = 0`, s.ph(1))
	if _, err := s.db.ExecContext(ctx, stamp, time.Now().UnixNano()); err != nil {
		return fmt.Errorf("stamp challenge_votes.updated_at: %w", err)
	}
	return nil
}

func (s *SQLChallengeVoteStore) hasUpdatedAt(ctx context.Context) (bool, error) {
	q := `SELECT 1 FROM pragma_table_info('challenge_votes') WHERE name = 'updated_at'`
	if s.dollar {
		q = `SELECT 1 FROM information_schema.columns WHERE table_name = 'challenge_votes' AND column_name = 'updated_at'`
	}
	var one int
	err := s.db.QueryRowContext(ctx, q).Scan(&one)
	if err == sql.ErrNoRows {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return true, nil
}

func (s *SQLChallengeVoteStore) Get(ctx context.Context, escrowID string, inferenceID uint64, kind types.ChallengeKind) (*types.ChallengeVote, bool, error) {
	if s == nil || s.db == nil {
		return nil, false, nil
	}
	q := fmt.Sprintf(`SELECT vote FROM challenge_votes WHERE escrow_id = %s AND inference_id = %s AND kind = %s`, s.ph(1), s.ph(2), s.ph(3))
	var raw []byte
	err := s.db.QueryRowContext(ctx, q, escrowID, inferenceID, int32(kind)).Scan(&raw)
	if err == sql.ErrNoRows {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	vote := &types.ChallengeVote{}
	if err := proto.Unmarshal(raw, vote); err != nil {
		return nil, false, fmt.Errorf("unmarshal challenge vote: %w", err)
	}
	return vote, true, nil
}

func (s *SQLChallengeVoteStore) PutIfAbsent(ctx context.Context, escrowID string, inferenceID uint64, kind types.ChallengeKind, vote *types.ChallengeVote) (*types.ChallengeVote, error) {
	if s == nil || s.db == nil {
		return nil, fmt.Errorf("nil challenge vote store")
	}
	if vote == nil {
		return nil, fmt.Errorf("nil challenge vote")
	}
	raw, err := proto.Marshal(vote)
	if err != nil {
		return nil, fmt.Errorf("marshal challenge vote: %w", err)
	}
	q := fmt.Sprintf(`INSERT INTO challenge_votes (escrow_id, inference_id, kind, vote, updated_at) VALUES (%s, %s, %s, %s, %s) ON CONFLICT (escrow_id, inference_id, kind) DO NOTHING`, s.ph(1), s.ph(2), s.ph(3), s.ph(4), s.ph(5))
	if _, err := s.db.ExecContext(ctx, q, escrowID, inferenceID, int32(kind), raw, time.Now().UnixNano()); err != nil {
		return nil, err
	}
	kept, ok, err := s.Get(ctx, escrowID, inferenceID, kind)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, fmt.Errorf("challenge vote missing after insert")
	}
	return kept, nil
}

func (s *SQLChallengeVoteStore) PruneBefore(ctx context.Context, cutoff time.Time) error {
	if s == nil || s.db == nil {
		return nil
	}
	q := fmt.Sprintf(`DELETE FROM challenge_votes WHERE updated_at < %s`, s.ph(1))
	_, err := s.db.ExecContext(ctx, q, cutoff.UnixNano())
	return err
}

func (s *SQLChallengeVoteStore) ph(n int) string {
	if s.dollar {
		return fmt.Sprintf("$%d", n)
	}
	return "?"
}
