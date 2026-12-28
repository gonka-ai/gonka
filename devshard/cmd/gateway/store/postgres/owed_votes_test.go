package postgres

import (
	"bytes"
	"context"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"devshard/cmd/gateway/store"
)

const (
	erasedPromptBytes = 64 << 10
	votesTableBytes   = `SELECT pg_relation_size('owed_refusal_votes') + pg_relation_size(reltoastrelid) FROM pg_class WHERE oid = 'owed_refusal_votes'::regclass`
)

func voteWithPrompt(nonce uint64) store.OwedVote {
	return store.OwedVote{EscrowID: "301", Nonce: nonce, StartedAt: time.Unix(1_700_000_000, 0).UTC(), Prompt: bytes.Repeat([]byte{byte(nonce)}, erasedPromptBytes)}
}

// Test flow:
//  1. Keep two votes, and open a transaction elsewhere in the database whose snapshot still sees both, as a long report's does.
//  2. Delete the first vote and erase: the kept vote is read back unchanged.
//  3. Delete the second and erase again.
//  4. Assert the table's files are empty while the old snapshot is still open: a vacuum would leave both prompts there and report success.
func TestAnOldSnapshotDoesNotKeepADeletedPrompt(t *testing.T) {
	dsn := freshDSN(t)
	backend, err := openBackend(context.Background(), Options{ConnectionString: dsn})
	if err != nil {
		t.Fatalf("openBackend(): %v", err)
	}
	defer backend.Close()
	for nonce := uint64(1); nonce <= 2; nonce++ {
		if err := backend.SaveOwedVote(context.Background(), voteWithPrompt(nonce)); err != nil {
			t.Fatalf("SaveOwedVote(%d) = %v, want nil", nonce, err)
		}
	}
	report, err := adminConnection(t, dsn).BeginTx(context.Background(), pgx.TxOptions{IsoLevel: pgx.RepeatableRead})
	if err != nil {
		t.Fatalf("BeginTx(): %v", err)
	}
	defer report.Rollback(context.Background())
	if _, err := report.Exec(context.Background(), `SELECT count(*) FROM schema_version`); err != nil {
		t.Fatalf("taking the old snapshot: %v", err)
	}
	erase := func(nonce uint64) {
		if err := backend.DeleteOwedVote(context.Background(), "301", nonce); err != nil {
			t.Fatalf("DeleteOwedVote(%d) = %v, want nil", nonce, err)
		}
		if err := backend.EraseDeletedOwedVotes(context.Background()); err != nil {
			t.Fatalf("EraseDeletedOwedVotes() after vote %d = %v, want nil", nonce, err)
		}
	}

	erase(1)
	kept, err := backend.LoadOwedVotes(context.Background())
	if err != nil || len(kept) != 1 || kept[0].Nonce != 2 || !bytes.Equal(kept[0].Prompt, voteWithPrompt(2).Prompt) {
		t.Fatalf("LoadOwedVotes() = %d votes, %v, want vote 2 unchanged", len(kept), err)
	}
	erase(2)

	if left := countRows(t, adminConnection(t, dsn), votesTableBytes); left != 0 {
		t.Fatalf("the table's files hold %d bytes, want 0", left)
	}
}
