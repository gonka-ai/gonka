package storage

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"devshard/observability"
	"devshard/types"
)

var ErrPersistExhausted = errors.New("diff persist retries exhausted")

const (
	DefaultPersistMaxAttempts = 4
	DefaultPersistBaseDelay   = 50 * time.Millisecond
)

func AppendDiffWithRetry(ctx context.Context, store Storage, escrowID string, rec types.DiffRecord) error {
	return AppendDiffWithRetryUnlocked(ctx, store, escrowID, rec, nil, nil)
}

// See docs/storage.md, "Retrying a batch".
func AppendDiffWithRetryUnlocked(ctx context.Context, store Storage, escrowID string, rec types.DiffRecord, lock, unlock func()) error {
	if store == nil {
		return fmt.Errorf("AppendDiffWithRetry: nil store")
	}
	if ctx == nil {
		ctx = context.Background()
	}

	var last error
	for attempt := 1; attempt <= DefaultPersistMaxAttempts; attempt++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		last = store.AppendDiff(escrowID, rec)
		if last == nil {
			if attempt > 1 {
				observability.IncDiffPersistRetry("success")
			}
			return nil
		}
		if errors.Is(last, ErrDiffFork) {
			return last
		}
		if attempt == DefaultPersistMaxAttempts {
			break
		}
		delay := DefaultPersistBaseDelay * time.Duration(1<<(attempt-1))
		timer := time.NewTimer(delay)
		if unlock != nil {
			unlock()
		}
		select {
		case <-ctx.Done():
			timer.Stop()
			if lock != nil {
				lock()
			}
			return ctx.Err()
		case <-timer.C:
		}
		if lock != nil {
			lock()
		}
	}
	observability.IncDiffPersistRetry("exhausted")
	slog.ErrorContext(ctx, "diff_persist_exhausted",
		"escrow_id", escrowID,
		"nonce", rec.Nonce,
		"attempts", DefaultPersistMaxAttempts,
		"error", last,
	)
	return fmt.Errorf("%w: %w", ErrPersistExhausted, last)
}
