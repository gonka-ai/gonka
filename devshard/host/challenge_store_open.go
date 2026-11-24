package host

import (
	"context"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"

	"common/storage/mode"
	"common/storage/pgtimeouts"
)

// OpenChallengeVoteStore opens the vote store on the same backend the host
// process uses for its session data. sqlite keeps a file under dataDir.
// hybrid and postgres use the process PG* settings and fail closed when
// Postgres cannot be reached.
func OpenChallengeVoteStore(ctx context.Context, dataDir string) (ChallengeVoteStore, error) {
	postgres, path, err := challengeBackend(dataDir, "challenge_votes.db")
	if err != nil {
		return nil, err
	}
	if !postgres {
		return NewSQLiteChallengeVoteStore(path)
	}
	store, err := newPostgresVoteStore(ctx)
	if err != nil {
		return nil, fmt.Errorf("challenge vote store: %w", err)
	}
	store.db.SetMaxOpenConns(4)
	return store, nil
}

// OpenChallengeEvidenceStore opens the evidence store on the same backend the
// gateway uses for its other HA data. sqlite keeps a file under dataDir.
// hybrid and postgres use the process PG* settings and fail closed when
// Postgres cannot be reached.
func OpenChallengeEvidenceStore(ctx context.Context, dataDir string) (ChallengeEvidenceStore, error) {
	postgres, path, err := challengeBackend(dataDir, "challenge_evidence.db")
	if err != nil {
		return nil, err
	}
	if !postgres {
		return NewSQLiteChallengeEvidenceStore(path)
	}
	store, err := newPostgresEvidenceStore(ctx)
	if err != nil {
		return nil, fmt.Errorf("challenge evidence store: %w", err)
	}
	store.db.SetMaxOpenConns(4)
	return store, nil
}

// CloseChallengeStore closes a SQL vote or evidence store. A memory store has
// nothing to close.
func CloseChallengeStore(store any) error {
	c, ok := store.(interface{ Close() error })
	if !ok || c == nil {
		return nil
	}
	return c.Close()
}

func challengeBackend(dataDir, fileName string) (postgres bool, sqlitePath string, err error) {
	storageMode, err := mode.Resolve()
	if err != nil {
		return false, "", err
	}
	pgHost := strings.TrimSpace(os.Getenv("PGHOST"))
	if !storageMode.RequiresPGHOST() {
		if pgHost != "" {
			log.Printf("challenge store: %s=%s ignores PGHOST (%s)", mode.EnvStorageMode, storageMode, pgHost)
		}
		if err := os.MkdirAll(dataDir, 0o755); err != nil {
			return false, "", fmt.Errorf("challenge store: %w", err)
		}
		return false, filepath.Join(dataDir, fileName), nil
	}
	if pgHost == "" {
		return false, "", fmt.Errorf("challenge store: mode %s requires PGHOST", storageMode)
	}
	return true, "", nil
}

func newPostgresVoteStore(ctx context.Context) (*SQLChallengeVoteStore, error) {
	openCtx, cancel := context.WithTimeout(challengeCtx(ctx), pgtimeouts.ConnectTimeout())
	defer cancel()
	return NewPostgresChallengeVoteStore(openCtx, "")
}

func newPostgresEvidenceStore(ctx context.Context) (*SQLChallengeEvidenceStore, error) {
	openCtx, cancel := context.WithTimeout(challengeCtx(ctx), pgtimeouts.ConnectTimeout())
	defer cancel()
	return NewPostgresChallengeEvidenceStore(openCtx, "")
}

func challengeCtx(ctx context.Context) context.Context {
	if ctx == nil {
		return context.Background()
	}
	return ctx
}
