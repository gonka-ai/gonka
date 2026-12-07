package accounting

import (
	"testing"

	"devshard/cmd/gateway/engine"
)

func slotRecordOf(t *testing.T, book *Book, slotID uint32) SlotRecord {
	t.Helper()
	for _, record := range book.Query(QueryFilter{}) {
		for _, slot := range record.Slots {
			if slot.SlotID == slotID {
				return slot
			}
		}
	}
	t.Fatalf("slot %d absent from the ledger", slotID)
	return SlotRecord{}
}

// Test flow:
//  1. Record a race with one sent, acknowledged attempt on nonce 6, and no timeout event for it.
//  2. Record the applied-timeout fact a composed diff carries for nonce 6, of kind execution.
//  3. Assert the nonce left in-flight for `DispositionUnfinishedExecution` with the applied outcome, as a vote the schedule posted has no engine event.
func TestAnAppliedTimeoutFactSettlesASentNonceWithoutAnEngineEvent(t *testing.T) {
	book := newTestBook(t, 4)
	if err := book.RecordRace(testEscrow, []Attempt{{Nonce: 6, Sent: true, Acknowledged: true}}); err != nil {
		t.Fatalf("RecordRace(): %v", err)
	}

	if err := book.RecordAppliedTimeout(testEscrow, 6, engine.TimeoutKindExecution); err != nil {
		t.Fatalf("RecordAppliedTimeout(): %v", err)
	}

	assertDisposition(t, book, 6, 4, DispositionUnfinishedExecution)
	slot := slotRecordOf(t, book, slotOfNonce(6, 4))
	if slot.InFlight != 0 || slot.TimeoutOutcomes[TimeoutApplied] != 1 {
		t.Fatalf("slot in_flight = %d, timeout_outcomes = %v, want 0 and one applied", slot.InFlight, slot.TimeoutOutcomes)
	}
}

// Test flow:
//  1. Record a sent, never-acknowledged attempt on nonce 6 and a refusal vote that failed for lack of votes.
//  2. Record the applied-timeout fact for nonce 6, of kind refused, as a later round that reached the threshold.
//  3. Assert the nonce is `DispositionUnfinishedRefused` with the applied outcome and no insufficient-votes outcome.
func TestAnAppliedTimeoutFactReplacesAFailedVote(t *testing.T) {
	book := newTestBook(t, 4)
	if err := book.RecordRace(testEscrow, []Attempt{{Nonce: 6, Sent: true}}); err != nil {
		t.Fatalf("RecordRace(): %v", err)
	}
	if err := book.RecordTimeout(testEscrow, 6, engine.TimeoutKindRefused, engine.TimeoutActionFailed, engine.TimeoutReasonNotApplied); err != nil {
		t.Fatalf("RecordTimeout(): %v", err)
	}

	if err := book.RecordAppliedTimeout(testEscrow, 6, engine.TimeoutKindRefused); err != nil {
		t.Fatalf("RecordAppliedTimeout(): %v", err)
	}

	assertDisposition(t, book, 6, 4, DispositionUnfinishedRefused)
	slot := slotRecordOf(t, book, slotOfNonce(6, 4))
	if slot.TimeoutOutcomes[TimeoutApplied] != 1 || slot.TimeoutOutcomes[TimeoutInsufficientVotes] != 0 {
		t.Fatalf("timeout_outcomes = %v, want one applied and no insufficient votes", slot.TimeoutOutcomes)
	}
}

// Test flow:
//  1. Record the applied-timeout fact for nonce 6, which no race recorded.
//  2. Assert the slot holds no disposition: a nonce the ledger never tracked is not invented.
func TestAnAppliedTimeoutFactForAnUntrackedNonceAddsNoDisposition(t *testing.T) {
	book := newTestBook(t, 4)

	if err := book.RecordAppliedTimeout(testEscrow, 6, engine.TimeoutKindExecution); err != nil {
		t.Fatalf("RecordAppliedTimeout(): %v", err)
	}

	if dispositions := dispositionsOfSlot(t, book, slotOfNonce(6, 4)); len(dispositions) != 0 {
		t.Fatalf("dispositions = %v, want none for an untracked nonce", dispositions)
	}
}

// Test flow:
//  1. Record a sent attempt on nonce 6 and the applied-timeout fact that settles it.
//  2. Report a started, a skipped and a failed vote for nonce 6, as a vote re-registered after a restart reports once the timeout has already applied.
//  3. Assert the nonce keeps its applied outcome.
func TestAnAppliedTimeoutIsNotOverwrittenByALaterVoteReport(t *testing.T) {
	book := newTestBook(t, 4)
	if err := book.RecordRace(testEscrow, []Attempt{{Nonce: 6, Sent: true, Acknowledged: true}}); err != nil {
		t.Fatalf("RecordRace(): %v", err)
	}
	if err := book.RecordAppliedTimeout(testEscrow, 6, engine.TimeoutKindExecution); err != nil {
		t.Fatalf("RecordAppliedTimeout(): %v", err)
	}

	for _, action := range []engine.TimeoutAction{engine.TimeoutActionStarted, engine.TimeoutActionSkipped, engine.TimeoutActionFailed} {
		if err := book.RecordTimeout(testEscrow, 6, engine.TimeoutKindExecution, action, engine.TimeoutReasonNotApplied); err != nil {
			t.Fatalf("RecordTimeout(%s): %v", action, err)
		}
	}

	slot := slotRecordOf(t, book, slotOfNonce(6, 4))
	if slot.TimeoutOutcomes[TimeoutApplied] != 1 || len(slot.TimeoutOutcomes) != 1 {
		t.Fatalf("timeout_outcomes = %v, want only the applied one", slot.TimeoutOutcomes)
	}
}
