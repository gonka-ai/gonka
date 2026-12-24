package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"
)

// OnDemandValidation is one answer the operator had validated, with what came of it. See README.md, "On-demand validation".
type OnDemandValidation struct {
	EscrowID      string
	Nonce         uint64
	Executor      string
	State         OnDemandState
	Reason        OnDemandNote
	Host          string
	HostSince     time.Time
	SilentCalls   int
	HostAnswers   map[string]string
	VotesValid    uint32
	VotesInvalid  uint32
	VoteThreshold uint32
	Requests      int64
	Final         bool
	RequestedAt   time.Time
	Deadline      time.Time
	UpdatedAt     time.Time
}

const onDemandValidationColumns = `escrow_id, nonce, executor, state, reason, host, host_since, silent_calls, host_answers,
	votes_valid, votes_invalid, vote_threshold, requests, final, requested_at, deadline, updated_at`

// SaveOnDemandValidation writes the row unless it is final or its request counter moved past knownRequests, and reports whether it did.
func (s *Store) SaveOnDemandValidation(ctx context.Context, validation OnDemandValidation, knownRequests int64) (bool, error) {
	answers, err := json.Marshal(validation.HostAnswers)
	if err != nil {
		return false, fmt.Errorf("encoding the host answers of on-demand validation %s/%d: %w", validation.EscrowID, validation.Nonce, err)
	}
	result, err := s.db.ExecContext(ctx, `
		INSERT INTO on_demand_validations (`+onDemandValidationColumns+`)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(escrow_id, nonce) DO UPDATE SET
			executor = excluded.executor, state = excluded.state,
			reason = excluded.reason, host = excluded.host, host_since = excluded.host_since, silent_calls = excluded.silent_calls,
			host_answers = excluded.host_answers, votes_valid = excluded.votes_valid, votes_invalid = excluded.votes_invalid,
			vote_threshold = excluded.vote_threshold, requests = excluded.requests,
			final = excluded.final, requested_at = excluded.requested_at, deadline = excluded.deadline, updated_at = excluded.updated_at
		WHERE on_demand_validations.requests = ? AND on_demand_validations.final = 0`,
		validation.EscrowID, validation.Nonce, validation.Executor, validation.State, validation.Reason,
		validation.Host, FormatTime(validation.HostSince), validation.SilentCalls, string(answers), validation.VotesValid, validation.VotesInvalid, validation.VoteThreshold,
		validation.Requests, validation.Final,
		FormatTime(validation.RequestedAt), FormatTime(validation.Deadline), FormatTime(validation.UpdatedAt), knownRequests)
	if err != nil {
		return false, fmt.Errorf("saving on-demand validation %s/%d: %w", validation.EscrowID, validation.Nonce, err)
	}
	written, err := result.RowsAffected()
	return written > 0, err
}

func (s *Store) FindOnDemandValidation(ctx context.Context, escrowID string, nonce uint64) (OnDemandValidation, bool, error) {
	validation, err := scanOnDemandValidation(s.db.QueryRowContext(ctx,
		`SELECT `+onDemandValidationColumns+` FROM on_demand_validations WHERE escrow_id = ? AND nonce = ?`, escrowID, nonce))
	if errors.Is(err, sql.ErrNoRows) {
		return OnDemandValidation{}, false, nil
	}
	if err != nil {
		return OnDemandValidation{}, false, fmt.Errorf("loading on-demand validation %s/%d: %w", escrowID, nonce, err)
	}
	return validation, true, nil
}

// UnsettledOnDemandValidations lists the validations whose verdict can still change, oldest first.
func (s *Store) UnsettledOnDemandValidations(ctx context.Context) ([]OnDemandValidation, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+onDemandValidationColumns+` FROM on_demand_validations WHERE final = 0 ORDER BY requested_at, escrow_id, nonce`)
	if err != nil {
		return nil, fmt.Errorf("listing unsettled on-demand validations: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var validations []OnDemandValidation
	for rows.Next() {
		validation, err := scanOnDemandValidation(rows)
		if err != nil {
			return nil, fmt.Errorf("reading an unsettled on-demand validation: %w", err)
		}
		validations = append(validations, validation)
	}
	return validations, rows.Err()
}

func (s *Store) DeleteOnDemandValidationsBefore(ctx context.Context, cutoff time.Time) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM on_demand_validations WHERE updated_at < ?`, FormatTime(cutoff))
	return err
}

func scanOnDemandValidation(row interface{ Scan(...any) error }) (OnDemandValidation, error) {
	var validation OnDemandValidation
	var answers, hostSince, requestedAt, deadline, updatedAt string
	if err := row.Scan(&validation.EscrowID, &validation.Nonce, &validation.Executor, &validation.State, &validation.Reason,
		&validation.Host, &hostSince, &validation.SilentCalls, &answers, &validation.VotesValid, &validation.VotesInvalid, &validation.VoteThreshold,
		&validation.Requests, &validation.Final, &requestedAt, &deadline, &updatedAt); err != nil {
		return OnDemandValidation{}, err
	}
	if err := json.Unmarshal([]byte(answers), &validation.HostAnswers); err != nil {
		return OnDemandValidation{}, err
	}
	var errs [4]error
	validation.HostSince, errs[0] = parseTime(hostSince)
	validation.RequestedAt, errs[1] = parseTime(requestedAt)
	validation.Deadline, errs[2] = parseTime(deadline)
	validation.UpdatedAt, errs[3] = parseTime(updatedAt)
	return validation, errors.Join(errs[:]...)
}
