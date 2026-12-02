package engine

import (
	"testing"
	"time"
)

// Test flow:
//  1. Build a paused coordinator with Budget 2 over attempts sent at the epoch, with a 5 second receipt timeout and a 10 second silence window, and queue a host for a pick.
//  2. For each case call `startPick` at the epoch: two attempts inside their write-off, one with content and one inside it, and two where one was sent long enough ago to be written off.
//  3. Assert a pick starts only when fewer than two attempts contend: a written-off attempt gives its seat back, an attempt with content keeps it.
func TestStartPickRefusesOnlyWhileContendersFillTheBudget(t *testing.T) {
	sentAt := func(offset time.Duration) *liveAttempt {
		return &liveAttempt{participant: "host-a", sendTime: testEpoch.Add(offset), cancel: func() {}}
	}
	withContent := sentAt(-time.Minute)
	withContent.firstContent = testEpoch
	for _, testCase := range []struct {
		name     string
		attempts []*liveAttempt
		want     bool
	}{
		{"two attempts inside their write-off", []*liveAttempt{sentAt(0), sentAt(-time.Second)}, false},
		{"an attempt with content and one inside its write-off", []*liveAttempt{withContent, sentAt(0)}, false},
		{"one written off and one inside its write-off", []*liveAttempt{sentAt(-time.Minute), sentAt(0)}, true},
		{"two written off", []*liveAttempt{sentAt(-time.Minute), sentAt(-time.Hour)}, true},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			fixture := newRaceFixture(livenessPolicy(), 4)
			fixture.host(60, 3, "host-spare", &hostScript{hold: true})
			for index, attempt := range testCase.attempts {
				attempt.nonce = uint64(50 + index)
			}
			coordinator := pausedCoordinator(fixture, 2, testCase.attempts...)
			coordinator.escrowID = "escrow-1"

			coordinator.startPick(EscalationReasonFirstToken, nil)

			if coordinator.picking() != testCase.want {
				t.Fatalf("picking = %v, want %v", coordinator.picking(), testCase.want)
			}
			if coordinator.picking() {
				coordinator.pickCancel()
			}
		})
	}
}

// Test flow:
//  1. Build a paused coordinator with a 5 second receipt timeout and a 10 second silence window, and four attempts: one that ended before its write-off, one that ended after it, one that sent content, and one sent but never receipted that ended at the write-off exactly.
//  2. Take `attemptRecord` for each.
//  3. Assert `WrittenOffAt` is the receipt deadline plus the window for the two silent attempts that ended at or past it, and zero for the other two.
func TestAnAttemptRecordNamesTheWriteOffOnlyOfASilentAttemptThatEndedPastIt(t *testing.T) {
	ended := func(nonce uint64, endedAfter time.Duration) *liveAttempt {
		return &liveAttempt{
			nonce: nonce, participant: "host-a", sendTime: testEpoch, done: true, completed: testEpoch.Add(endedAfter), cancel: func() {},
			outcome: &AttemptOutcome{Nonce: nonce, Terminal: TerminalClientCancelled, SendTime: testEpoch},
		}
	}
	early, late, atTheInstant := ended(1, 14*time.Second), ended(2, time.Minute), ended(4, 15*time.Second)
	answered := ended(3, time.Minute)
	answered.firstContent = testEpoch.Add(time.Second)
	coordinator := pausedCoordinator(newRaceFixture(livenessPolicy(), 4), 2, early, late, answered, atTheInstant)

	for _, testCase := range []struct {
		name    string
		attempt *liveAttempt
		want    time.Time
	}{
		{"ended one tick before its write-off", early, time.Time{}},
		{"ended past its write-off", late, testEpoch.Add(livenessReceipt + livenessSilence)},
		{"sent content", answered, time.Time{}},
		{"ended at its write-off", atTheInstant, testEpoch.Add(livenessReceipt + livenessSilence)},
	} {
		if got := coordinator.attemptRecord(testCase.attempt).WrittenOffAt; !got.Equal(testCase.want) {
			t.Fatalf("%s: WrittenOffAt = %v, want %v", testCase.name, got, testCase.want)
		}
	}
}

// Test flow:
//  1. Build a paused coordinator with a 30 second silence window and a suspicious host that sent content at the epoch and whose claim the coordinator holds.
//  2. Move the clock 40 seconds on, so the claim is released only then, with no other attempt to wait for, and end the attempt a second later.
//  3. Assert `racedTerminal` leaves the cancellation alone: the 40 seconds the host spent waiting for the gateway are not its silence.
func TestAHeldClaimsWaitIsNotCountedAsTheHostsSilence(t *testing.T) {
	policy := livenessPolicy()
	policy.InterChunkStall = 30 * time.Second
	held := &liveAttempt{nonce: 500, participant: "host-0", suspicious: true, firstContent: testEpoch, lastContent: testEpoch, cancel: func() {}}
	coordinator := pausedCoordinator(newRaceFixture(policy, 1), 1, held)
	reply := make(chan streamVerdict, 1)
	coordinator.answer(crownRequest{Nonce: 500, Reply: reply})
	releasedAt := testEpoch.Add(40 * time.Second)
	coordinator.deps.Now = func() time.Time { return releasedAt }

	coordinator.settleClaims()
	held.completed = releasedAt.Add(time.Second)

	if verdict := <-reply; verdict != streamWinner {
		t.Fatalf("verdict = %v, want the held claim crowned once no rival could serve", verdict)
	}
	cut := AttemptOutcome{Terminal: TerminalClientCancelled, ContentChunks: 1}
	if got := coordinator.racedTerminal(held, cut); got != TerminalClientCancelled {
		t.Fatalf("racedTerminal = %v, want the cancellation: the silence was the gateway's hold", got)
	}
}

// Test flow:
//  1. Wire a fleet tracker into a race with its trusted first attempt dispatched.
//  2. Apply the receipt and a content chunk, which are not first content, and then the first content.
//  3. Assert no sample was taken until the first content arrived.
func TestTheFleetSamplesFirstContentNotTheFirstByte(t *testing.T) {
	fleet := newFleetFirstToken()
	first := &liveAttempt{nonce: 1}
	coordinator := &raceCoordinator{
		deps:     raceDeps{Fleet: fleet},
		attempts: []*liveAttempt{first},
		byNonce:  map[uint64]*liveAttempt{1: first},
		decision: StartPrimary,
	}

	coordinator.apply(AttemptEvent{Kind: AttemptDispatched, Nonce: 1, At: raceStart})
	coordinator.apply(AttemptEvent{Kind: AttemptReceipt, Nonce: 1, At: raceStart.Add(time.Second)})
	coordinator.apply(AttemptEvent{Kind: AttemptChunk, Nonce: 1, At: raceStart.Add(2 * time.Second)})
	if fleet.filled != 0 {
		t.Fatalf("fleet samples = %d before any first content, want none", fleet.filled)
	}

	coordinator.apply(AttemptEvent{Kind: AttemptContent, Nonce: 1, At: raceStart.Add(3 * time.Second)})
	if fleet.filled != 1 {
		t.Fatalf("fleet samples = %d after the first content, want 1", fleet.filled)
	}
}
