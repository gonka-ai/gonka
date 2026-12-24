package storage

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
)

var errUsageChallengeParticipant = errors.New("usage challenge store belongs to another participant")

// BindUsageChallengeParticipant checks the participant on the backend owning this escrow.
func (h *HybridStorage) BindUsageChallengeParticipant(ctx context.Context, escrowID, participant string) error {
	votes, err := h.usageChallengeVoteBackend(escrowID)
	if err != nil {
		return err
	}
	return votes.BindUsageChallengeParticipant(ctx, escrowID, participant)
}

// BindUsageChallengeParticipant reserves this vote store for replicas of the same participant.
func (m *Memory) BindUsageChallengeParticipant(ctx context.Context, _ string, participant string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	if len(participant) == 0 {
		return errUsageChallengeParticipant
	}
	if len(m.usageChallengeParticipant) == 0 {
		m.usageChallengeParticipant = participant
	}
	if m.usageChallengeParticipant != participant {
		return errUsageChallengeParticipant
	}
	return nil
}

const sqliteUsageChallengeParticipant = "SELECT participant FROM usage_challenge_participant WHERE singleton = 1"

// BindUsageChallengeParticipant keeps one vote identity across epoch files and restarts.
func (s *SQLite) BindUsageChallengeParticipant(ctx context.Context, _ string, participant string) error {
	if len(participant) == 0 {
		return errUsageChallengeParticipant
	}
	var bound string
	err := s.metaDB.QueryRowContext(ctx, sqliteUsageChallengeParticipant).Scan(&bound)
	if errors.Is(err, sql.ErrNoRows) {
		if _, err := s.metaDB.ExecContext(ctx, `INSERT INTO usage_challenge_participant (singleton, participant)
			VALUES (1, ?) ON CONFLICT (singleton) DO NOTHING`, participant); err != nil {
			return err
		}
		err = s.metaDB.QueryRowContext(ctx, sqliteUsageChallengeParticipant).Scan(&bound)
	}
	if err != nil {
		return err
	}
	if bound != participant {
		return errUsageChallengeParticipant
	}
	return nil
}

// BindUsageChallengeParticipant lets replicas share votes only under the same participant address.
func (s *Postgres) BindUsageChallengeParticipant(ctx context.Context, _ string, participant string) error {
	if len(participant) == 0 {
		return errUsageChallengeParticipant
	}
	ctx, cancel := context.WithTimeout(ctx, postgresOpTimeout)
	defer cancel()
	if err := s.WaitReady(ctx); err != nil {
		return err
	}
	var bound *string
	if err := s.pool.QueryRow(ctx, `SELECT usage_challenge_participant FROM devshard_storage_identity WHERE singleton`).Scan(&bound); err != nil {
		return err
	}
	if bound == nil {
		if err := s.pool.QueryRow(ctx, `UPDATE devshard_storage_identity
			SET usage_challenge_participant = COALESCE(usage_challenge_participant, $1)
			WHERE singleton RETURNING usage_challenge_participant`, participant).Scan(&bound); err != nil {
			return fmt.Errorf("bind usage challenge participant: %w", err)
		}
	}
	if bound == nil || *bound != participant {
		return errUsageChallengeParticipant
	}
	return nil
}
