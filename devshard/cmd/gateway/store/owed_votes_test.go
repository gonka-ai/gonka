package store

import (
	"bytes"
	"slices"
	"testing"
	"testing/synctest"
	"time"
)

func openOwedVotes(t *testing.T, backend Backend) (*OwedVotes, Store) {
	t.Helper()
	composed := New(backend)
	owedVotes, err := composed.NewOwedVotes()
	if err != nil {
		t.Fatalf("NewOwedVotes() = %v, want nil", err)
	}
	return owedVotes, composed
}

func awaitPrune() {
	time.Sleep(owedVotePruneInterval)
	synctest.Wait()
}

func owedVote(nonce uint64, promptBytes int) OwedVote {
	return OwedVote{
		EscrowID: "301", Nonce: nonce, StartedAt: time.Unix(1_700_000_000, 0).UTC(),
		RequestID: "request-1", Participant: "participant-0", Model: "model-a", Prompt: bytes.Repeat([]byte("p"), promptBytes),
	}
}

// Test flow:
//  1. Owe one vote whose prompt is exactly the bound and one a byte over it.
//  2. Drain the writer and assert only the vote at the bound reached the backend.
func TestAnOwedVoteOverThePromptBoundIsNotKept(t *testing.T) {
	backend := &fakeBackend{}
	owedVotes, err := New(backend).NewOwedVotes()
	if err != nil {
		t.Fatalf("NewOwedVotes() = %v, want nil", err)
	}
	owedVotes.Owe(owedVote(1, maxOwedVotePromptBytes))
	owedVotes.Owe(owedVote(2, maxOwedVotePromptBytes+1))
	owedVotes.drain()
	if len(backend.savedVotes) != 1 || backend.savedVotes[0].Nonce != 1 {
		t.Fatalf("saved votes = %d, want the one at the bound only", len(backend.savedVotes))
	}
}

// Test flow:
//  1. Stall the backend's writes and owe more votes than the queue holds.
//  2. Release the writer and drain it.
//  3. Assert every vote not kept is counted as dropped, none as failed, and the kept ones are the queue plus the one the writer held.
func TestAFullOwedVoteQueueShedsInsteadOfBlocking(t *testing.T) {
	backend := &fakeBackend{hold: make(chan struct{})}
	owedVotes, err := New(backend).NewOwedVotes()
	if err != nil {
		t.Fatalf("NewOwedVotes() = %v, want nil", err)
	}
	owed := owedVoteQueueDepth + 10
	returned := make(chan struct{})
	go func() {
		defer close(returned)
		for nonce := range owed {
			owedVotes.Owe(owedVote(uint64(nonce), 16))
		}
	}()
	select {
	case <-returned:
	case <-time.After(stallBound):
		t.Fatal("Owe() blocked behind the stalled writer for 5s")
	}
	close(backend.hold)
	owedVotes.drain()
	kept := len(backend.savedVotes)
	if kept < owedVoteQueueDepth || kept > owedVoteQueueDepth+1 {
		t.Fatalf("kept %d votes of %d owed, want the queue depth %d or one more", kept, owed, owedVoteQueueDepth)
	}
	if stats := owedVotes.Stats(); stats.Dropped != int64(owed-kept) || stats.Failed != 0 {
		t.Fatalf("Stats() = %+v, want Dropped = %d and Failed = 0", stats, owed-kept)
	}
}

// Test flow:
//  1. Stall the backend's writes, owe votes until the queue is full, and pay the first of them.
//  2. Release the writer and drain it.
//  3. Assert the paid vote is not kept: a full queue sheds saves, never the end of a vote.
func TestAVotePaidWhileTheQueueIsFullIsPruned(t *testing.T) {
	backend := &fakeBackend{hold: make(chan struct{})}
	owedVotes, _ := openOwedVotes(t, backend)
	for nonce := range owedVoteQueueDepth + 10 {
		owedVotes.Owe(owedVote(uint64(nonce), 16))
	}
	owedVotes.Paid("301", 0)
	close(backend.hold)
	owedVotes.drain()

	if kept := backend.keptVotes(); len(kept) == 0 || slices.Contains(kept, 0) {
		t.Fatalf("keptVotes() = %d votes, nonce 0 among them = %v, want the queued ones without nonce 0", len(kept), slices.Contains(kept, 0))
	}
}

// Test flow:
//  1. Queue a vote's save with no writer running, and pay the vote before the save is written.
//  2. Prune, and empty whatever the queue still holds, as the writer would next.
//  3. Assert no row is kept: a save must not land after its own delete.
func TestAVotePaidBeforeItsSaveIsWrittenIsPruned(t *testing.T) {
	backend := &fakeBackend{}
	owedVotes := newOwedVotes(backend)
	owedVotes.Owe(owedVote(1, 16))
	owedVotes.Paid("301", 1)

	owedVotes.prune()
	for range len(owedVotes.saves) {
		owedVotes.save(<-owedVotes.saves)
	}

	if kept := backend.keptVotes(); len(kept) != 0 {
		t.Fatalf("kept nonces = %v, want none", kept)
	}
}

// Test flow:
//  1. Queue one vote's save, and while a prune writes it, owe and pay a second vote.
//  2. Prune once more.
//  3. Assert the second vote has no row: its save lands after the first prune took its marks, so its mark waits for the next one.
func TestAVoteOwedAndPaidDuringAPruneIsPrunedByTheNext(t *testing.T) {
	backend := &fakeBackend{}
	owedVotes := newOwedVotes(backend)
	backend.onSaveVote = func(vote OwedVote) {
		if vote.Nonce == 1 {
			owedVotes.Owe(owedVote(2, 16))
			owedVotes.Paid("301", 2)
		}
	}
	owedVotes.Owe(owedVote(1, 16))

	owedVotes.prune()
	owedVotes.prune()

	if kept := backend.keptVotes(); !slices.Equal(kept, []uint64{1}) {
		t.Fatalf("keptVotes() = %v, want the unpaid vote 1 only", kept)
	}
}

// Test flow:
//  1. Keep one vote and let the first prune pass, then make the backend refuse deletes, pay the vote and let a prune fail.
//  2. Let the backend delete but refuse to erase, and let another prune fail; then let it do both.
//  3. Assert the row is gone after the second prune, the erase was tried again after the third, each refusal was counted, and a prune with nothing due touches nothing.
func TestARefusedPruneIsTriedAgain(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		backend := &fakeBackend{}
		owedVotes, composed := openOwedVotes(t, backend)
		defer composed.Close()
		owedVotes.Owe(owedVote(1, 16))
		awaitPrune()

		backend.refuseVotes(errRefused, nil)
		owedVotes.Paid("301", 1)
		awaitPrune()
		if kept, failed := backend.keptVotes(), owedVotes.Stats().PruneFailed; len(kept) != 1 || failed != 1 {
			t.Fatalf("after a refused delete: kept %v, PruneFailed = %d, want the vote and 1", kept, failed)
		}
		backend.refuseVotes(nil, errRefused)
		awaitPrune()
		if kept, failed := backend.keptVotes(), owedVotes.Stats().PruneFailed; len(kept) != 0 || failed != 2 {
			t.Fatalf("after a refused erase: kept %v, PruneFailed = %d, want none and 2", kept, failed)
		}
		backend.refuseVotes(nil, nil)
		awaitPrune()
		awaitPrune()

		want := []string{"save vote", "erase votes", "delete vote", "delete vote", "erase votes", "erase votes"}
		if events := backend.recorded(); !slices.Equal(events, want) {
			t.Fatalf("backend events = %v, want %v", events, want)
		}
	})
}

// Test flow:
//  1. Make the backend refuse writes, owe one vote, pay another and drain the writer.
//  2. Assert the save is counted as failed, the prune on its own, and nothing as dropped.
//  3. Owe a vote to the drained writer and assert it is counted as dropped.
func TestAFailedOrLateOwedVoteWriteIsCounted(t *testing.T) {
	owedVotes, err := New(&fakeBackend{voteErr: errRefused}).NewOwedVotes()
	if err != nil {
		t.Fatalf("NewOwedVotes() = %v, want nil", err)
	}
	owedVotes.Owe(owedVote(1, 16))
	owedVotes.Paid("301", 2)
	owedVotes.drain()
	if stats, want := owedVotes.Stats(), (OwedVoteStats{Failed: 1, PruneFailed: 1}); stats != want {
		t.Fatalf("Stats() after a refused save and a refused prune = %+v, want %+v", stats, want)
	}
	owedVotes.Owe(owedVote(3, 16))
	if stats := owedVotes.Stats(); stats.Dropped != 1 {
		t.Fatalf("Stats() after owing to a drained writer = %+v, want Dropped = 1", stats)
	}
}

// Test flow:
//  1. Open the writer, owe a vote and pay another, then close the store.
//  2. Assert both writes reached the backend, in order, before it closed.
//  3. Assert a second writer is refused while the first is open.
func TestStoreCloseDrainsTheOwedVotesAndRefusesASecondWriter(t *testing.T) {
	backend := &fakeBackend{}
	composed := New(backend)
	owedVotes, err := composed.NewOwedVotes()
	if err != nil {
		t.Fatalf("NewOwedVotes() = %v, want nil", err)
	}
	if _, err := composed.NewOwedVotes(); err == nil {
		t.Fatal("second NewOwedVotes() = nil, want a refusal")
	}
	owedVotes.Owe(owedVote(1, 16))
	owedVotes.Paid("301", 2)
	if err := composed.Close(); err != nil {
		t.Fatalf("Close() = %v, want nil", err)
	}
	if len(backend.savedVotes) != 1 || backend.deletedVotes != 1 {
		t.Fatalf("backend saw %d saves and %d deletes, want 1 and 1", len(backend.savedVotes), backend.deletedVotes)
	}
	if want := []string{"save vote", "delete vote", "erase votes", "close"}; !slices.Equal(backend.recorded(), want) {
		t.Fatalf("backend events = %v, want %v", backend.recorded(), want)
	}
}
