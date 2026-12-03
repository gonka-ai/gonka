package engine

import (
	"context"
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

// Test flow:
//  1. Build a paused coordinator with Budget 2 and Limit 3: an escalated attempt A and an attempt B sent a second later, both past their receipt deadline, so at 15 seconds A is written off and B's escalation is armed.
//  2. Queue A's receipt stamped at 14 seconds, before its write-off, and call `expire` with the armed trigger: the catch-up applies the receipt and A contends again.
//  3. Assert B is not marked escalated and no pick started.
//  4. Move the clock to 5 minutes and assert the plan arms B's escalation again and `nextDeadline` names it.
func TestAnEscalationTheCatchUpDisarmsStaysArmedUntilASeatFrees(t *testing.T) {
	fixture := newRaceFixture(livenessPolicy(), 4)
	fixture.host(60, 3, "host-spare", &hostScript{hold: true})
	first := &liveAttempt{nonce: 50, participant: "host-a", sendTime: testEpoch, escalated: true, cancel: func() {}}
	second := &liveAttempt{nonce: 51, participant: "host-b", sendTime: testEpoch.Add(time.Second), cancel: func() {}}
	first.receiptDeadline, second.receiptDeadline = deadlineMissed, deadlineMissed
	coordinator := pausedCoordinator(fixture, 2, first, second)
	coordinator.escrowID = "escrow-1"
	now := testEpoch.Add(15 * time.Second)
	coordinator.deps.Now = func() time.Time { return now }
	arm := nextDeadline(now, coordinator.plan())
	if arm.Trigger != triggerEscalation {
		t.Fatalf("trigger = %v, want an escalation armed once the first attempt is written off", arm.Trigger)
	}
	coordinator.events <- AttemptEvent{Kind: AttemptReceipt, Nonce: 50, At: testEpoch.Add(14 * time.Second)}

	coordinator.expire(arm)

	if coordinator.picking() {
		coordinator.pickCancel()
		t.Fatalf("a pick started although the receipt filled the budget again")
	}
	if second.escalated {
		t.Fatalf("the escalation was consumed with no pick, so no later write-off can rescue the race")
	}
	now = testEpoch.Add(5 * time.Minute)
	if got := nextDeadline(now, coordinator.plan()).Trigger; got != triggerEscalation {
		t.Fatalf("trigger at 5 minutes = %v, want the escalation armed again once both attempts are written off", got)
	}
}

// Test flow:
//  1. Build a paused coordinator with Budget 1 and one attempt sent at the epoch, with a 5 second receipt timeout and a 10 second silence window, so it is written off at 15 seconds.
//  2. For each case set the attempt's receipt time, read its phase at 21 seconds and try `startPick`.
//  3. Assert a receipt at 20 seconds, after the write-off, leaves the attempt written off and lets the pick start, and a receipt at 14 seconds keeps it awaiting and refuses the pick.
//  4. End the attempt at 25 seconds with no outcome and assert `attemptRecord` names 15 seconds as `WrittenOffAt`.
func TestAReceiptAfterTheWriteOffDoesNotGiveTheSeatBack(t *testing.T) {
	for _, testCase := range []struct {
		name        string
		receipt     time.Duration
		wantPhase   AttemptPhase
		wantPicking bool
	}{
		{"a receipt after the write-off", 20 * time.Second, PhaseWrittenOff, true},
		{"a receipt before the write-off", 14 * time.Second, PhaseAwaiting, false},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			fixture := newRaceFixture(livenessPolicy(), 4)
			fixture.host(60, 3, "host-spare", &hostScript{hold: true})
			attempt := &liveAttempt{nonce: 50, participant: "host-a", sendTime: testEpoch, receiptTime: testEpoch.Add(testCase.receipt), cancel: func() {}}
			coordinator := pausedCoordinator(fixture, 1, attempt)
			coordinator.escrowID = "escrow-1"
			now := testEpoch.Add(21 * time.Second)
			coordinator.deps.Now = func() time.Time { return now }

			facts := coordinator.escalationAttempt(attempt)
			if got := coordinator.deps.Policy.Phase(&facts, coordinator.escalationRequest(), now); got != testCase.wantPhase {
				t.Fatalf("phase at 21 seconds = %v, want %v", got, testCase.wantPhase)
			}
			coordinator.startPick(EscalationReasonFirstToken, nil)
			if coordinator.picking() != testCase.wantPicking {
				t.Fatalf("picking = %v, want %v", coordinator.picking(), testCase.wantPicking)
			}
			if coordinator.picking() {
				coordinator.pickCancel()
			}
			if testCase.wantPhase != PhaseWrittenOff {
				return
			}

			attempt.done, attempt.completed = true, testEpoch.Add(25*time.Second)
			want := testEpoch.Add(livenessReceipt + livenessSilence)
			if got := coordinator.attemptRecord(attempt).WrittenOffAt; !got.Equal(want) {
				t.Fatalf("WrittenOffAt = %v, want %v", got, want)
			}
		})
	}
}

// Test flow:
//  1. Build a paused coordinator with Budget 2 and Limit 3 over an escalated attempt and a second one sent a second later, both past their receipt deadline, and mark a pick as started and stopped but not yet returned.
//  2. At 15 seconds, when the first attempt is written off, call `expire` with the arm if the plan arms an escalation.
//  3. Assert the second attempt is not marked escalated.
//  4. Return the pick with no host, move the clock to 5 minutes and assert the plan arms the escalation again.
func TestAnEscalationStaysUnconsumedWhileAStoppedPickHasNotReturned(t *testing.T) {
	fixture := newRaceFixture(livenessPolicy(), 4)
	fixture.host(60, 3, "host-spare", &hostScript{hold: true})
	first := &liveAttempt{nonce: 50, participant: "host-a", sendTime: testEpoch, escalated: true, cancel: func() {}}
	second := &liveAttempt{nonce: 51, participant: "host-b", sendTime: testEpoch.Add(time.Second), cancel: func() {}}
	first.receiptDeadline, second.receiptDeadline = deadlineMissed, deadlineMissed
	coordinator := pausedCoordinator(fixture, 2, first, second)
	coordinator.escrowID = "escrow-1"
	now := testEpoch.Add(15 * time.Second)
	coordinator.deps.Now = func() time.Time { return now }
	_, cancel := context.WithCancel(context.Background())
	coordinator.pickCancel, coordinator.pickStarted, coordinator.pickStopped = cancel, testEpoch, true

	if arm := nextDeadline(now, coordinator.plan()); arm.Trigger == triggerEscalation {
		coordinator.expire(arm)
	}

	if second.escalated {
		t.Fatalf("the escalation was consumed while a stopped pick had not returned, so startPick refused it")
	}
	coordinator.applyPick(pickedHost{err: context.DeadlineExceeded})
	now = testEpoch.Add(5 * time.Minute)
	if got := nextDeadline(now, coordinator.plan()).Trigger; got != triggerEscalation {
		t.Fatalf("trigger at 5 minutes = %v, want the escalation armed once the pick returned", got)
	}
}

// Test flow:
//  1. Build a paused coordinator with Budget 1 and one attempt launched at the epoch whose catch-up found the host unreachable at the epoch, with a 5 second receipt timeout and a 10 second silence window, so it is written off at 15 seconds.
//  2. For each case set the attempt's send time and read its phase at 21 seconds.
//  3. Assert a send at 20 seconds, after the write-off, leaves the attempt written off, and a send at 14 seconds moves the write-off to 29 seconds and keeps it awaiting.
//  4. End the written-off attempt at 25 seconds with no outcome and assert `attemptRecord` names 15 seconds as `WrittenOffAt`.
func TestASendAfterTheWriteOffDoesNotGiveTheSeatBack(t *testing.T) {
	for _, testCase := range []struct {
		name      string
		send      time.Duration
		wantPhase AttemptPhase
	}{
		{"a send after the write-off", 20 * time.Second, PhaseWrittenOff},
		{"a send before the write-off", 14 * time.Second, PhaseAwaiting},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			fixture := newRaceFixture(livenessPolicy(), 4)
			attempt := &liveAttempt{nonce: 50, participant: "host-a", launchTime: testEpoch, catchUpFault: testEpoch, sendTime: testEpoch.Add(testCase.send), cancel: func() {}}
			coordinator := pausedCoordinator(fixture, 1, attempt)
			now := testEpoch.Add(21 * time.Second)

			facts := coordinator.escalationAttempt(attempt)
			if got := coordinator.deps.Policy.Phase(&facts, coordinator.escalationRequest(), now); got != testCase.wantPhase {
				t.Fatalf("phase at 21 seconds = %v, want %v", got, testCase.wantPhase)
			}
			if testCase.wantPhase != PhaseWrittenOff {
				return
			}
			attempt.done, attempt.completed = true, testEpoch.Add(25*time.Second)
			if got, want := coordinator.attemptRecord(attempt).WrittenOffAt, testEpoch.Add(15*time.Second); !got.Equal(want) {
				t.Fatalf("WrittenOffAt = %v, want %v", got, want)
			}
		})
	}
}
