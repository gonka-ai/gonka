package storage

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// UsageChallengeVoteStore persists opaque signed replies. A missing vote reads
// as nil. Store returns the stored bytes, including when another writer won.
type UsageChallengeVoteStore interface {
	LoadUsageChallengeVote(ctx context.Context, escrowID string, inferenceID uint64) ([]byte, error)
	StoreUsageChallengeVote(ctx context.Context, escrowID string, inferenceID, epochID uint64, data []byte) ([]byte, error)
}

// AsUsageChallengeVoteStore resolves vote storage through the session wrappers.
func AsUsageChallengeVoteStore(s Storage) (UsageChallengeVoteStore, bool) {
	switch s := s.(type) {
	case *ManagedStorage:
		return AsUsageChallengeVoteStore(s.inner)
	case *ObsRepairGate:
		return AsUsageChallengeVoteStore(s.Storage)
	default:
		votes, ok := s.(UsageChallengeVoteStore)
		return votes, ok
	}
}

func (h *HybridStorage) usageChallengeVoteBackend(escrowID string) (UsageChallengeVoteStore, error) {
	backend, err := h.routed(escrowID)
	if err != nil {
		return nil, err
	}
	votes, ok := AsUsageChallengeVoteStore(backend)
	if !ok {
		return nil, fmt.Errorf("storage %T does not support usage challenge votes", backend)
	}
	return votes, nil
}

func (h *HybridStorage) LoadUsageChallengeVote(ctx context.Context, escrowID string, inferenceID uint64) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	votes, err := h.usageChallengeVoteBackend(escrowID)
	if errors.Is(err, ErrSessionNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return votes.LoadUsageChallengeVote(ctx, escrowID, inferenceID)
}

func (h *HybridStorage) StoreUsageChallengeVote(ctx context.Context, escrowID string, inferenceID, epochID uint64, data []byte) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	votes, err := h.usageChallengeVoteBackend(escrowID)
	if err != nil {
		return nil, err
	}
	return votes.StoreUsageChallengeVote(ctx, escrowID, inferenceID, epochID, data)
}

func (m *Memory) LoadUsageChallengeVote(ctx context.Context, escrowID string, inferenceID uint64) ([]byte, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if session := m.sessions[escrowID]; session != nil {
		return bytes.Clone(session.usageChallengeVotes[inferenceID]), nil
	}
	return nil, nil
}

func (m *Memory) StoreUsageChallengeVote(ctx context.Context, escrowID string, inferenceID, epochID uint64, data []byte) ([]byte, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if len(data) == 0 {
		return nil, errors.New("empty usage challenge vote")
	}
	session := m.sessions[escrowID]
	if session == nil {
		return nil, fmt.Errorf("%w: %s", ErrSessionNotFound, escrowID)
	}
	if session.epochID != epochID {
		return nil, fmt.Errorf("%w: escrow %s belongs to epoch %d, got %d", ErrSessionEpochConflict, escrowID, session.epochID, epochID)
	}
	if session.usageChallengeVotes == nil {
		session.usageChallengeVotes = make(map[uint64][]byte)
	}
	if _, ok := session.usageChallengeVotes[inferenceID]; !ok {
		session.usageChallengeVotes[inferenceID] = bytes.Clone(data)
	}
	return bytes.Clone(session.usageChallengeVotes[inferenceID]), nil
}

const sqliteLoadUsageChallengeVote = `SELECT data FROM usage_challenge_votes WHERE escrow_id = ? AND inference_id = ?`

func (s *SQLite) LoadUsageChallengeVote(ctx context.Context, escrowID string, inferenceID uint64) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	p, _, err := s.poolFor(escrowID)
	if errors.Is(err, ErrSessionNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var data []byte
	err = p.readDB.QueryRowContext(ctx, sqliteLoadUsageChallengeVote, escrowID, int64(inferenceID)).Scan(&data)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return data, err
}

func (s *SQLite) StoreUsageChallengeVote(ctx context.Context, escrowID string, inferenceID, epochID uint64, data []byte) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if len(data) == 0 {
		return nil, errors.New("empty usage challenge vote")
	}
	p, sessionEpoch, err := s.poolFor(escrowID)
	if err != nil {
		return nil, err
	}
	if sessionEpoch != epochID {
		return nil, fmt.Errorf("%w: escrow %s belongs to epoch %d, got %d", ErrSessionEpochConflict, escrowID, sessionEpoch, epochID)
	}
	tx, err := p.writeDB.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO usage_challenge_votes (escrow_id, inference_id, data)
		VALUES (?, ?, ?)
		ON CONFLICT (escrow_id, inference_id) DO NOTHING`, escrowID, int64(inferenceID), data); err != nil {
		return nil, err
	}
	var stored []byte
	if err := tx.QueryRowContext(ctx, sqliteLoadUsageChallengeVote, escrowID, int64(inferenceID)).Scan(&stored); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return stored, nil
}

const pgLoadUsageChallengeVote = `SELECT data FROM devshard_usage_challenge_votes WHERE epoch_id = $1 AND escrow_id = $2 AND inference_id = $3`

func (s *Postgres) LoadUsageChallengeVote(ctx context.Context, escrowID string, inferenceID uint64) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, postgresOpTimeout)
	defer cancel()
	if err := s.WaitReady(ctx); err != nil {
		return nil, err
	}
	epochID, err := s.lookupEpoch(escrowID)
	if errors.Is(err, ErrSessionNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var data []byte
	err = s.pool.QueryRow(ctx, pgLoadUsageChallengeVote, epochID, escrowID, int64(inferenceID)).Scan(&data)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	return data, err
}

func (s *Postgres) StoreUsageChallengeVote(ctx context.Context, escrowID string, inferenceID, epochID uint64, data []byte) ([]byte, error) {
	if len(data) == 0 {
		return nil, errors.New("empty usage challenge vote")
	}
	ctx, cancel := context.WithTimeout(ctx, postgresOpTimeout)
	defer cancel()
	if err := s.WaitReady(ctx); err != nil {
		return nil, err
	}
	sessionEpoch, err := s.lookupEpoch(escrowID)
	if err != nil {
		return nil, err
	}
	if sessionEpoch != epochID {
		return nil, fmt.Errorf("%w: escrow %s belongs to epoch %d, got %d", ErrSessionEpochConflict, escrowID, sessionEpoch, epochID)
	}
	stored, err := s.storeUsageChallengeVote(ctx, escrowID, inferenceID, epochID, data)
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) || pgErr.Code != "23514" {
		return stored, err
	}

	// A session may predate the vote table: its epoch is known, so the partition was never created.
	s.mu.Lock()
	delete(s.knownEpochs, epochID)
	s.mu.Unlock()
	if err := s.ensurePartition(ctx, epochID); err != nil {
		// A peer creating the same partition can win the catalog insert; the retry then finds it.
		if !errors.As(err, &pgErr) || pgErr.Code != pgUniqueViolation {
			return nil, err
		}
	}
	return s.storeUsageChallengeVote(ctx, escrowID, inferenceID, epochID, data)
}

func (s *Postgres) storeUsageChallengeVote(ctx context.Context, escrowID string, inferenceID, epochID uint64, data []byte) ([]byte, error) {
	// After a concurrent insert wins, the SELECT needs a fresh snapshot.
	tx, err := s.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(ctx)
	if _, err := tx.Exec(ctx, `
		INSERT INTO devshard_usage_challenge_votes (epoch_id, escrow_id, inference_id, data)
		SELECT epoch_id, escrow_id, $3::bigint, $4::bytea
		FROM devshard_sessions WHERE epoch_id = $1 AND escrow_id = $2
		ON CONFLICT (epoch_id, escrow_id, inference_id) DO NOTHING`, epochID, escrowID, int64(inferenceID), data); err != nil {
		return nil, err
	}
	var stored []byte
	err = tx.QueryRow(ctx, pgLoadUsageChallengeVote, epochID, escrowID, int64(inferenceID)).Scan(&stored)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, fmt.Errorf("%w: %s", ErrSessionNotFound, escrowID)
	}
	if err != nil {
		return nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	return stored, nil
}

var (
	_ UsageChallengeVoteStore = (*Memory)(nil)
	_ UsageChallengeVoteStore = (*SQLite)(nil)
	_ UsageChallengeVoteStore = (*Postgres)(nil)
	_ UsageChallengeVoteStore = (*HybridStorage)(nil)
)
