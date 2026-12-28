package nonces

import (
	"context"
	"slices"
	"testing"
	"time"

	"devshard/cmd/gateway/accounting"
)

// Test flow:
//  1. Compose three service diffs on a fresh session, as the height-sync bootstrap composes them before any sweep.
//  2. Open the escrow in a ledger that holds nothing about it and watch the session for the first time.
//  3. Assert the journal is handed all three diffs.
//  4. Retire the escrow from the sweep and watch the same session again, then assert nothing is handed over twice.
func TestTheFirstWatchOfANewEscrowHandsOverTheDiffsComposedBeforeIt(t *testing.T) {
	const escrowID = "escrow-1"
	session, group := severedSession(t, escrowID)
	for range 3 {
		if err := session.SendFinalizeRound(context.Background()); err != nil {
			t.Fatalf("SendFinalizeRound() = %v, want the local diff to compose", err)
		}
	}
	retained := session.Diffs()
	if len(retained) != 3 {
		t.Fatalf("session retains %d diffs, want 3", len(retained))
	}
	book := accounting.NewBook(func() time.Time { return time.Time{} })
	if err := book.OpenEscrow(accounting.EscrowMetadata{EscrowID: escrowID, Model: "llama", Slots: group}); err != nil {
		t.Fatalf("OpenEscrow() = %v, want nil", err)
	}
	recorder, journal := recorderFor(&accounting.Service{Book: book}), &composedNonces{}

	recorder.watchDiffs(escrowID, watchedSession{session: session}, journal)
	want := []uint64{retained[0].Nonce, retained[1].Nonce, retained[2].Nonce}
	if !slices.Equal(journal.nonces, want) {
		t.Fatalf("journal took diffs %v, want %v", journal.nonces, want)
	}

	recorder.observing.Delete(escrowID)
	recorder.watchDiffs(escrowID, watchedSession{session: session}, journal)
	if !slices.Equal(journal.nonces, want) {
		t.Fatalf("journal took diffs %v after a second watch, want %v", journal.nonces, want)
	}
}
