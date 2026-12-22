package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
)

type rowQuerier interface {
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

func checkpoint(ctx context.Context, database rowQuerier, mode checkpointMode) error {
	var busy, logFrames, checkpointedFrames int
	if err := database.QueryRowContext(ctx, "PRAGMA wal_checkpoint("+string(mode)+")").Scan(&busy, &logFrames, &checkpointedFrames); err != nil {
		return fmt.Errorf("checkpointing: %w", err)
	}
	if busy != checkpointNotBusy {
		return errCheckpointBusy
	}
	return nil
}

func (s *Backend) emptyLog(ctx context.Context) error {
	connection, err := s.db.Conn(ctx)
	if err != nil {
		return fmt.Errorf("taking the connection: %w", err)
	}
	defer func() { _ = connection.Close() }()
	if _, err := connection.ExecContext(ctx, "PRAGMA "+doNotWaitForLocks); err != nil {
		return fmt.Errorf("lifting the lock wait: %w", err)
	}
	emptied := checkpoint(ctx, connection, checkpointTruncate)
	_, restored := connection.ExecContext(context.WithoutCancel(ctx), "PRAGMA "+waitForLocks)
	return errors.Join(emptied, restored)
}
