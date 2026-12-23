package sqlite

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math/rand/v2"
	"os"
	"path/filepath"
	"testing"
	"testing/synctest"
	"time"

	"devshard/cmd/gateway/store"
)

const (
	paidPromptText      = "PAID-PROMPT-TEXT"
	inlinePromptBytes   = 200
	overflowPromptBytes = 64 << 10
	pastOnePrune        = 20 * time.Second
)

func voteWithPrompt(nonce uint64, text string, promptBytes int) store.OwedVote {
	return store.OwedVote{
		EscrowID: "301", Nonce: nonce, StartedAt: time.Unix(1_700_000_000, 0).UTC(),
		RequestID: "request-1", Participant: "participant-0", Model: "model-a", Prompt: bytes.Repeat([]byte(text), promptBytes/len(text)),
	}
}

func openOwedVotes(t *testing.T, storageDir string) (store.Store, *store.OwedVotes) {
	t.Helper()
	gatewayStore, err := Open(storageDir)
	if err != nil {
		t.Fatalf("Open(): %v", err)
	}
	owedVotes, err := gatewayStore.NewOwedVotes()
	if err != nil {
		t.Fatalf("NewOwedVotes() = %v, want nil", err)
	}
	return gatewayStore, owedVotes
}

func awaitPrune() {
	time.Sleep(pastOnePrune)
	synctest.Wait()
}

func databaseFiles(t *testing.T, storageDir string) map[string][]byte {
	t.Helper()
	files := map[string][]byte{}
	for _, name := range []string{gatewayDatabaseFileName, gatewayDatabaseFileName + "-wal"} {
		content, err := os.ReadFile(filepath.Join(storageDir, name))
		if err != nil {
			t.Fatalf("reading %s: %v", name, err)
		}
		files[name] = content
	}
	return files
}

func paidPromptCopies(t *testing.T, storageDir string) int {
	t.Helper()
	copies := 0
	for _, content := range databaseFiles(t, storageDir) {
		copies += bytes.Count(content, []byte(paidPromptText))
	}
	return copies
}

// Test flow:
//  1. Owe two votes with a recognisable prompt, one that fits its page and one that overflows it, and a third vote with other text, and assert the text is in the database's files.
//  2. Pay the first two and let one prune pass with the store still open.
//  3. Assert neither the database file nor its log holds the paid text, and the third vote is still kept.
func TestAPaidVotesPromptLeavesTheDisk(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		storageDir := t.TempDir()
		gatewayStore, owedVotes := openOwedVotes(t, storageDir)
		defer gatewayStore.Close()
		owedVotes.Owe(voteWithPrompt(1, paidPromptText, inlinePromptBytes))
		owedVotes.Owe(voteWithPrompt(2, paidPromptText, overflowPromptBytes))
		owedVotes.Owe(voteWithPrompt(3, "OWED-PROMPT-TEXT", overflowPromptBytes))
		awaitPrune()
		if paidPromptCopies(t, storageDir) == 0 {
			t.Fatal("the prompts of votes still owed are not in the database's files")
		}

		owedVotes.Paid("301", 1)
		owedVotes.Paid("301", 2)
		awaitPrune()

		if copies := paidPromptCopies(t, storageDir); copies != 0 {
			t.Errorf("paidPromptCopies() = %d, want 0", copies)
		}
		kept, err := owedVotes.Load(context.Background())
		if err != nil {
			t.Fatalf("Load() = %v, want nil", err)
		}
		if len(kept) != 1 || kept[0].Nonce != 3 {
			t.Errorf("Load() = %d votes, want the unpaid one only", len(kept))
		}
	})
}

// Test flow:
//  1. Keep a vote, delete its row, and copy the database file and its log aside, as a crash before the log was emptied leaves them.
//  2. Open a store on the copy and let one prune pass.
//  3. Assert neither file of the copy holds the deleted prompt.
func TestALogLeftByACrashIsEmptied(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		storageDir, survivorDir := t.TempDir(), t.TempDir()
		crashed, err := openBackend(storageDir)
		if err != nil {
			t.Fatalf("openBackend(): %v", err)
		}
		defer crashed.Close()
		vote := voteWithPrompt(1, paidPromptText, overflowPromptBytes)
		if err := crashed.SaveOwedVote(context.Background(), vote); err != nil {
			t.Fatalf("SaveOwedVote() = %v, want nil", err)
		}
		if err := crashed.DeleteOwedVote(context.Background(), vote.EscrowID, vote.Nonce); err != nil {
			t.Fatalf("DeleteOwedVote() = %v, want nil", err)
		}
		for name, content := range databaseFiles(t, storageDir) {
			if err := os.WriteFile(filepath.Join(survivorDir, name), content, 0o600); err != nil {
				t.Fatalf("copying %s: %v", name, err)
			}
		}
		if paidPromptCopies(t, survivorDir) == 0 {
			t.Fatal("the log the crash left does not hold the deleted prompt")
		}

		survivor, _ := openOwedVotes(t, survivorDir)
		defer survivor.Close()
		awaitPrune()

		if copies := paidPromptCopies(t, survivorDir); copies != 0 {
			t.Errorf("paidPromptCopies() = %d, want 0", copies)
		}
	})
}

// Test flow:
//  1. In a fixed pseudo-random order, keep votes with small prompts of different sizes, several to a page, and delete most of the older ones, so SQLite rebalances pages and moves the rows left in them.
//  2. Erase after each round.
//  3. Assert after each round that no deleted prompt is in the database file or its log, and that the votes left are read back unchanged.
func TestAPromptItsPageMovedLeavesTheDisk(t *testing.T) {
	const (
		rounds           = 20
		savedPerRound    = 12
		keptRecentNonces = 30
		keptOfTen        = 2
		smallestPrompt   = 40
		promptSizeRange  = 560
	)
	storageDir := t.TempDir()
	backend, err := openBackend(storageDir)
	if err != nil {
		t.Fatalf("openBackend(): %v", err)
	}
	defer backend.Close()
	random := rand.New(rand.NewPCG(4, 0))
	promptText := func(nonce uint64) string { return fmt.Sprintf("<PROMPT-%04d>", nonce) }
	kept := map[uint64]store.OwedVote{}
	saved := uint64(0)
	for round := range rounds {
		for range savedPerRound {
			saved++
			kept[saved] = voteWithPrompt(saved, promptText(saved), smallestPrompt+random.IntN(promptSizeRange))
			if err := backend.SaveOwedVote(context.Background(), kept[saved]); err != nil {
				t.Fatalf("SaveOwedVote(%d) = %v, want nil", saved, err)
			}
		}
		for nonce := uint64(1); nonce+keptRecentNonces < saved; nonce++ {
			if _, isKept := kept[nonce]; !isKept || random.IntN(10) < keptOfTen {
				continue
			}
			if err := backend.DeleteOwedVote(context.Background(), "301", nonce); err != nil {
				t.Fatalf("DeleteOwedVote(%d) = %v, want nil", nonce, err)
			}
			delete(kept, nonce)
		}
		if err := backend.EraseDeletedOwedVotes(context.Background()); err != nil {
			t.Fatalf("EraseDeletedOwedVotes() = %v, want nil", err)
		}
		for name, content := range databaseFiles(t, storageDir) {
			for nonce := uint64(1); nonce <= saved; nonce++ {
				if _, isKept := kept[nonce]; !isKept && bytes.Contains(content, []byte(promptText(nonce))) {
					t.Errorf("round %d: %s still holds the prompt of deleted vote %d", round, name, nonce)
				}
			}
		}
		left, err := backend.LoadOwedVotes(context.Background())
		if err != nil || len(left) != len(kept) {
			t.Fatalf("round %d: LoadOwedVotes() = %d votes, %v, want %d", round, len(left), err, len(kept))
		}
		for _, vote := range left {
			if !bytes.Equal(vote.Prompt, kept[vote.Nonce].Prompt) || !vote.StartedAt.Equal(kept[vote.Nonce].StartedAt) {
				t.Errorf("round %d: vote %d came back changed", round, vote.Nonce)
			}
		}
	}
}

// Test flow:
//  1. Delete a vote's row while another connection, as an operator's shell would, reads the database in an open transaction.
//  2. Erase, and assert it reports the log it could not empty without waiting for the reader.
//  3. End the read, assert the connection waits for locks again and the next erase leaves nothing of the prompt.
func TestAnEraseDoesNotWaitForAnOutsideReader(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		storageDir := t.TempDir()
		backend, err := openBackend(storageDir)
		if err != nil {
			t.Fatalf("openBackend(): %v", err)
		}
		defer backend.Close()
		if err := backend.SaveOwedVote(context.Background(), voteWithPrompt(1, paidPromptText, overflowPromptBytes)); err != nil {
			t.Fatalf("SaveOwedVote() = %v, want nil", err)
		}
		outside, err := sql.Open("sqlite", DatabasePath(storageDir))
		if err != nil {
			t.Fatalf("sql.Open(): %v", err)
		}
		defer outside.Close()
		reading, err := outside.Begin()
		if err != nil {
			t.Fatalf("Begin(): %v", err)
		}
		defer reading.Rollback()
		var rows int
		if err := reading.QueryRow(`SELECT count(*) FROM owed_refusal_votes`).Scan(&rows); err != nil || rows != 1 {
			t.Fatalf("the outside reader sees %d votes, %v, want 1", rows, err)
		}
		if err := backend.DeleteOwedVote(context.Background(), "301", 1); err != nil {
			t.Fatalf("DeleteOwedVote() = %v, want nil", err)
		}

		erasedAt := time.Now()
		if err := backend.EraseDeletedOwedVotes(context.Background()); !errors.Is(err, errCheckpointBusy) {
			t.Fatalf("EraseDeletedOwedVotes() = %v, want %v", err, errCheckpointBusy)
		}
		if waited := time.Since(erasedAt); waited != 0 {
			t.Errorf("EraseDeletedOwedVotes() waited %v for the reader, want 0", waited)
		}
		if err := reading.Rollback(); err != nil {
			t.Fatalf("Rollback(): %v", err)
		}
		var lockWaitMs int
		if err := backend.db.QueryRow("PRAGMA busy_timeout").Scan(&lockWaitMs); err != nil || lockWaitMs != 5000 {
			t.Errorf("busy_timeout after the erase = %d, %v, want 5000", lockWaitMs, err)
		}
		if err := backend.EraseDeletedOwedVotes(context.Background()); err != nil {
			t.Fatalf("EraseDeletedOwedVotes() after the read ended = %v, want nil", err)
		}
		if copies := paidPromptCopies(t, storageDir); copies != 0 {
			t.Errorf("paidPromptCopies() = %d, want 0", copies)
		}
	})
}

// Test flow:
//  1. Insert a vote's row with its prompt alone, as a store written before the page of zeros holds it, and save another vote the usual way.
//  2. Assert both prompts are loaded as they were owed.
func TestAPromptStoredWithoutThePageOfZerosIsLoaded(t *testing.T) {
	backend, err := openBackend(t.TempDir())
	if err != nil {
		t.Fatalf("openBackend(): %v", err)
	}
	defer backend.Close()
	want := voteWithPrompt(1, "OLDER-PROMPT-TEXT", inlinePromptBytes)
	if _, err := backend.db.Exec(`INSERT INTO owed_refusal_votes (escrow_id, nonce, started_at, prompt) VALUES (?, ?, ?, ?)`,
		want.EscrowID, want.Nonce, store.FormatTime(want.StartedAt), want.Prompt); err != nil {
		t.Fatalf("inserting the older row: %v", err)
	}
	if err := backend.SaveOwedVote(context.Background(), voteWithPrompt(2, paidPromptText, inlinePromptBytes)); err != nil {
		t.Fatalf("SaveOwedVote() = %v, want nil", err)
	}

	votes, err := backend.LoadOwedVotes(context.Background())

	if err != nil || len(votes) != 2 {
		t.Fatalf("LoadOwedVotes() = %d votes, %v, want 2", len(votes), err)
	}
	if !bytes.Equal(votes[0].Prompt, want.Prompt) || !bytes.Equal(votes[1].Prompt, voteWithPrompt(2, paidPromptText, inlinePromptBytes).Prompt) {
		t.Errorf("LoadOwedVotes() prompts = %q and %q, want them as owed", votes[0].Prompt, votes[1].Prompt)
	}
}
