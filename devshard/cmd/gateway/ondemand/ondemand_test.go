package ondemand

import (
	"context"
	"errors"
	"slices"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"devshard/cmd/gateway/internal/logcapture"
	"devshard/cmd/gateway/store"
	"devshard/host"
	"devshard/transport"
	"devshard/types"
)

const (
	testEscrow   = "7"
	testNonce    = uint64(40)
	testExecutor = "A"
)

var (
	errNoReply = errors.New("connection refused")
	testStart  = time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
)

type reply struct {
	answer host.OnDemandAnswer
	err    error
}

type scriptedSession struct {
	mu           sync.Mutex
	group        []types.SlotAssignment
	phase        types.SessionPhase
	records      map[uint64]types.InferenceRecord
	sealed       map[uint64]types.InferenceRecord
	replies      map[string][]reply
	unreachable  map[string]bool
	hangs        string
	takesFor     time.Duration
	onCall       func()
	asked        []string
	collected    int
	collectFails func(ctx context.Context) error
}

func (s *scriptedSession) Inference(id uint64) (types.InferenceRecord, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	record, found := s.records[id]
	return record, found
}

func (s *scriptedSession) SealedInference(id uint64) (types.InferenceRecord, bool) {
	record, found := s.sealed[id]
	return record, found
}

func (s *scriptedSession) SnapshotStateNoInferences() types.EscrowState {
	return types.EscrowState{Group: s.group, Phase: s.phase, Config: types.SessionConfig{ExecutionTimeout: 1200, InferenceSealGraceSeconds: 3600}}
}

func (s *scriptedSession) HostParticipantKeyList() []string {
	keys := make([]string, len(s.group))
	for i, slot := range s.group {
		keys[i] = "participant-" + slot.ValidatorAddress
	}
	return keys
}

func (s *scriptedSession) VoteThreshold() uint32 { return uint32(len(s.group)) / 2 }

func (s *scriptedSession) RequestValidation(ctx context.Context, hostIdx int, _ uint64) (host.OnDemandAnswer, error) {
	address := s.group[hostIdx].ValidatorAddress
	s.mu.Lock()
	s.asked = append(s.asked, address)
	onCall := s.onCall
	s.mu.Unlock()
	if onCall != nil {
		onCall()
	}
	if address == s.hangs {
		wait, cancel := context.WithTimeout(ctx, s.takesFor)
		defer cancel()
		<-wait.Done()
		if ctx.Err() != nil {
			return host.OnDemandAnswerUnspecified, ctx.Err()
		}
		return host.OnDemandAnswerTaken, nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	script := s.replies[address]
	if len(script) == 0 {
		return host.OnDemandAnswerTaken, nil
	}
	if len(script) > 1 {
		s.replies[address] = script[1:]
	}
	return script[0].answer, script[0].err
}

func (s *scriptedSession) CollectVerdicts(ctx context.Context, _ map[uint64]struct{}) (map[string]bool, error) {
	s.collected++
	if s.collectFails != nil {
		return nil, s.collectFails(ctx)
	}
	answered := make(map[string]bool)
	for _, slot := range s.group {
		answered[slot.ValidatorAddress] = !s.unreachable[slot.ValidatorAddress]
	}
	return answered, nil
}

func (s *scriptedSession) change(edit func(record *types.InferenceRecord)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	record := s.records[testNonce]
	edit(&record)
	s.records[testNonce] = record
}

func (s *scriptedSession) validatedBy(address string) {
	s.change(func(record *types.InferenceRecord) {
		record.ValidatedBy.Set(s.group[addressIndex(s.group, address)].SlotID)
	})
}

func (s *scriptedSession) seal() {
	s.sealed = map[uint64]types.InferenceRecord{testNonce: s.records[testNonce]}
	delete(s.records, testNonce)
}

type rig struct {
	*Service
	t        *testing.T
	session  *scriptedSession
	store    *store.Store
	now      time.Time
	gone     bool
	finished []store.OnDemandState
	invalid  []string
	lines    []store.OnDemandValidation
}

func (r *rig) HoldSession(escrowID string) (Session, func(), bool) {
	return r.session, func() {}, !r.gone && escrowID == testEscrow
}
func (r *rig) Finished(state store.OnDemandState) {
	r.finished = append(r.finished, state)
}
func (r *rig) Invalid(executor string) { r.invalid = append(r.invalid, executor) }
func (r *rig) OnDemandValidationFinished(validation store.OnDemandValidation) {
	r.lines = append(r.lines, validation)
}

func (r *rig) restart() {
	r.Service = New(Deps{Store: r.store, Escrows: r, Recorder: r, Narrator: r, Retention: 24 * time.Hour, Now: func() time.Time { return r.now }})
}

func newRig(t *testing.T, addresses ...string) *rig {
	t.Helper()
	opened, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatalf("store.Open() = %v, want nil", err)
	}
	t.Cleanup(func() { _ = opened.Close() })
	session := &scriptedSession{phase: types.PhaseActive, replies: map[string][]reply{}, unreachable: map[string]bool{}}
	for i, address := range addresses {
		session.group = append(session.group, types.SlotAssignment{SlotID: uint32(i), ValidatorAddress: address})
	}
	session.records = map[uint64]types.InferenceRecord{testNonce: {
		Status: types.StatusFinished, ConfirmedAt: testStart.Unix(),
		ExecutorSlot: uint32(slices.Index(addresses, testExecutor)),
	}}
	r := &rig{t: t, session: session, store: opened, now: testStart}
	r.restart()
	return r
}

func (r *rig) request() store.OnDemandValidation {
	r.t.Helper()
	validation, err := r.Request(r.t.Context(), testEscrow, testNonce)
	if err != nil {
		r.t.Fatalf("Request() = %v, want nil", err)
	}
	return validation
}

func (r *rig) stepTimes(count int) {
	for range count {
		r.now = r.now.Add(stepInterval)
		r.step(r.t.Context())
	}
}

func (r *rig) expectState(state store.OnDemandState, reason store.OnDemandNote) store.OnDemandValidation {
	r.t.Helper()
	validation, found, err := r.Find(r.t.Context(), testEscrow, testNonce)
	if err != nil || !found {
		r.t.Fatalf("Find() = found %v, error %v, want a stored validation", found, err)
	}
	if validation.State != state || validation.Reason != reason {
		r.t.Fatalf("validation is %q with reason %q, want %q with %q", validation.State, validation.Reason, state, reason)
	}
	return validation
}

func (r *rig) expectAsked(want ...string) {
	r.t.Helper()
	if !slices.Equal(r.session.asked, want) {
		r.t.Fatalf("asked hosts %v, want %v", r.session.asked, want)
	}
}

// Test flow:
//  1. Let the first host in the order give one kind of reply and the second one take the validation.
//  2. Request a validation and run two steps.
//  3. Expect the second host asked after exactly the calls that kind of reply is worth.
func TestTheNextHostIsAsked(t *testing.T) {
	cases := map[string]struct {
		first []reply
		want  []string
	}{
		"after its quota is used up":                 {first: []reply{{answer: host.OnDemandAnswerQuota}}, want: []string{"B", "C", "C"}},
		"after another refusal":                      {first: []reply{{answer: host.OnDemandAnswerNoCredit}}, want: []string{"B", "C", "C"}},
		"past a host from before the call":           {first: []reply{{err: transport.ErrRequestValidationUnsupported}}, want: []string{"B", "C", "C"}},
		"after two silent calls":                     {first: []reply{{err: errNoReply}}, want: []string{"B", "B", "C"}},
		"not after one silent call":                  {first: []reply{{err: errNoReply}, {answer: host.OnDemandAnswerTaken}}, want: []string{"B", "B"}},
		"after a taken validation without a verdict": {first: []reply{{answer: host.OnDemandAnswerTaken}, {answer: host.OnDemandAnswerCannotValidate}}, want: []string{"B", "B", "C"}},
	}
	for name, test := range cases {
		t.Run(name, func(t *testing.T) {
			r := newRig(t, "A", "B", "C")
			r.session.replies["B"] = test.first
			r.request()
			r.stepTimes(2)
			r.expectAsked(test.want...)
			r.expectState(store.OnDemandWaiting, store.OnDemandNoteNone)
		})
	}
}

// Test flow:
//  1. Request a validation of an answer that every host takes and then cannot judge, as when a video fails and such a failure gives no vote.
//  2. Run steps until every host was asked.
//  3. Expect each host called twice and the state that says no host could validate.
func TestAnAnswerNoHostCanJudge(t *testing.T) {
	r := newRig(t, "A", "B", "C")
	for _, address := range []string{"B", "C"} {
		r.session.replies[address] = []reply{{answer: host.OnDemandAnswerTaken}, {answer: host.OnDemandAnswerCannotValidate}}
	}
	r.request()
	r.stepTimes(4)
	r.expectAsked("B", "B", "C", "C")
	r.expectState(store.OnDemandNoHostCouldValidate, store.OnDemandNoteNone)
}

// Test flow:
//  1. Give the executor two of five slots and let every host refuse.
//  2. Request a validation and run a step.
//  3. Expect every other address asked once, from the executor's first slot on, and the executor never.
//  4. Expect the state that says no host could validate, which a fresh request may leave again.
func TestNoHostCouldValidate(t *testing.T) {
	r := newRig(t, "D", "A", "B", "A", "C")
	for _, address := range []string{"B", "C", "D"} {
		r.session.replies[address] = []reply{{answer: host.OnDemandAnswerQuota}}
	}
	r.request()
	r.stepTimes(1)
	r.expectAsked("B", "C", "D")
	r.expectState(store.OnDemandNoHostCouldValidate, store.OnDemandNoteNone)
	if !slices.Equal(r.finished, []store.OnDemandState{store.OnDemandNoHostCouldValidate}) || len(r.lines) != 1 {
		t.Fatalf("recorded %v and %d journal lines, want one of each", r.finished, len(r.lines))
	}
	r.request()
	r.stepTimes(1)
	r.expectAsked("B", "C", "D", "B", "C", "D")
}

// Test flow:
//  1. Start the loop on a fake clock with a host that takes the validation and then says it is still at it.
//  2. Pass four intervals and expect the same host called once in each.
//  3. Let its verdict appear, pass two more intervals and expect no further call.
func TestATakenValidationIsRepeatedUntilAVerdict(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := newRig(t, "A", "B", "C")
		r.session.replies["B"] = []reply{{answer: host.OnDemandAnswerTaken}, {answer: host.OnDemandAnswerAlreadyValidated}}
		r.request()
		r.Start(t.Context())
		time.Sleep(4*stepInterval + time.Second)
		synctest.Wait()
		r.expectAsked("B", "B", "B", "B")
		r.session.validatedBy("B")
		time.Sleep(2 * stepInterval)
		synctest.Wait()
		r.Stop()
		r.expectAsked("B", "B", "B", "B")
		r.expectState(store.OnDemandValid, store.OnDemandNoteNone)
	})
}

// Test flow:
//  1. Let the asked host answer that it is too late, once at the first call and once after it took the validation.
//  2. Run three steps.
//  3. Expect no other host asked, and "no result" only when a host had taken the validation.
func TestTooLateEndsTheValidation(t *testing.T) {
	r := newRig(t, "A", "B", "C")
	r.session.replies["B"] = []reply{{answer: host.OnDemandAnswerTooLate}}
	r.request()
	r.stepTimes(3)
	r.expectAsked("B")
	r.expectState(store.OnDemandNotValidated, store.OnDemandNoteTooLate)

	taken := newRig(t, "A", "B", "C")
	taken.session.replies["B"] = []reply{{answer: host.OnDemandAnswerTaken}, {answer: host.OnDemandAnswerTooLate}}
	taken.request()
	taken.stepTimes(3)
	taken.expectAsked("B", "B")
	taken.expectState(store.OnDemandNoResult, store.OnDemandNoteNone)
}

// Test flow:
//  1. Request a validation that host B takes, and put the record into the state each row names.
//  2. Run a step and expect the verdict with its tallies.
//  3. Build a new service over the same store, take the session away, and expect the same verdict still readable.
func TestVerdictStatesSurviveARestart(t *testing.T) {
	cases := map[string]struct {
		change  func(session *scriptedSession)
		state   store.OnDemandState
		reason  store.OnDemandNote
		invalid []string
	}{
		"waiting":         {change: func(*scriptedSession) {}, state: store.OnDemandWaiting},
		"valid by a host": {change: func(session *scriptedSession) { session.validatedBy("B") }, state: store.OnDemandValid},
		"vote open": {change: func(session *scriptedSession) {
			session.validatedBy("B")
			session.change(func(record *types.InferenceRecord) { record.Status, record.VotesInvalid = types.StatusChallenged, 1 })
		}, state: store.OnDemandVoteOpen, invalid: []string{"participant-A"}},
		"invalidated and refunded": {change: func(session *scriptedSession) {
			session.validatedBy("B")
			session.change(func(record *types.InferenceRecord) { record.Status, record.VotesInvalid = types.StatusInvalidated, 2 })
			session.seal()
		}, state: store.OnDemandInvalidated, invalid: []string{"participant-A"}},
		"validated by the vote": {change: func(session *scriptedSession) {
			session.validatedBy("B")
			session.change(func(record *types.InferenceRecord) { record.Status, record.VotesValid = types.StatusValidated, 2 })
		}, state: store.OnDemandValidatedByVote, invalid: []string{"participant-A"}},
		"not enough votes when the escrow closed": {change: func(session *scriptedSession) {
			session.validatedBy("B")
			session.change(func(record *types.InferenceRecord) { record.Status, record.VotesInvalid = types.StatusChallenged, 1 })
			session.phase = types.PhaseSettlement
		}, state: store.OnDemandVoteUnresolved, invalid: []string{"participant-A"}},
		"never finished": {change: func(session *scriptedSession) {
			session.change(func(record *types.InferenceRecord) { record.Status = types.StatusTimedOut })
		}, state: store.OnDemandNotValidated, reason: store.OnDemandNoteNotFinished},
	}
	for name, test := range cases {
		t.Run(name, func(t *testing.T) {
			r := newRig(t, "A", "B", "C")
			r.request()
			r.stepTimes(1)
			test.change(r.session)
			r.stepTimes(2)
			before := r.expectState(test.state, test.reason)
			if !slices.Equal(r.invalid, test.invalid) {
				t.Fatalf("invalid results counted %v, want %v", r.invalid, test.invalid)
			}
			if record, _, found := findRecord(r.session, testNonce); found && (before.VotesInvalid != record.VotesInvalid || before.VotesValid != record.VotesValid) {
				t.Fatalf("validation carries %d/%d votes, want %d/%d", before.VotesValid, before.VotesInvalid, record.VotesValid, record.VotesInvalid)
			}
			r.gone = true
			r.restart()
			r.stepTimes(1)
			r.expectState(test.state, test.reason)
		})
	}
}

// Test flow:
//  1. Let a host take the validation, and restart the service.
//  2. Expect the next step to repeat the call to the same host, not to ask a second one.
//  3. Take the session away until after the deadline and expect "no result".
//  4. Let the drained escrow finalize later with the vote decided, and expect that verdict to replace it.
func TestARestartGoesOnWithTheSameHost(t *testing.T) {
	r := newRig(t, "A", "B", "C")
	r.request()
	r.stepTimes(1)
	r.restart()
	r.stepTimes(1)
	r.expectAsked("B", "B")
	r.gone = true
	r.now = r.now.Add(2 * time.Hour)
	r.stepTimes(1)
	r.expectState(store.OnDemandNoResult, store.OnDemandNoteNone)
	r.session.validatedBy("B")
	r.session.change(func(record *types.InferenceRecord) { record.Status, record.VotesInvalid = types.StatusInvalidated, 2 })
	r.session.phase = types.PhaseSettlement
	r.EscrowClosing(testEscrow, r.session)
	if validation := r.expectState(store.OnDemandInvalidated, store.OnDemandNoteNone); !validation.Final || !slices.Equal(r.invalid, []string{"participant-A"}) {
		t.Fatalf("final %v with invalid results %v, want a final validation counted once for the executor", validation.Final, r.invalid)
	}
}

// Test flow:
//  1. Read a waiting validation as a slow step would, and let finalize decide it meanwhile.
//  2. Save the old row with a change.
//  3. Expect the write refused and the final verdict still there.
func TestAFinalVerdictIsNotOverwritten(t *testing.T) {
	r := newRig(t, "A", "B", "C")
	stale := r.request()
	r.session.change(func(record *types.InferenceRecord) { record.Status = types.StatusInvalidated })
	r.session.phase = types.PhaseSettlement
	r.EscrowClosing(testEscrow, r.session)
	changed := stale
	changed.Host = "B"
	r.save(t.Context(), stale, changed)
	r.expectState(store.OnDemandInvalidated, store.OnDemandNoteNone)
}

// Test flow:
//  1. On a fake clock let the first host take the call and never reply.
//  2. Run two steps and expect each call cut off, the second host asked and both rows of the step saved.
func TestAHostThatNeverRepliesDoesNotHoldTheStep(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := newRig(t, "A", "B", "C")
		r.session.hangs, r.session.takesFor = "B", time.Hour
		r.request()
		started := time.Now()
		r.stepTimes(2)
		if took := time.Since(started); took != 2*callTimeout {
			t.Fatalf("two steps took %v, want %v", took, 2*callTimeout)
		}
		r.expectAsked("B", "B", "C")
		if validation := r.expectState(store.OnDemandWaiting, store.OnDemandNoteNone); validation.Host != "C" {
			t.Fatalf("asked host %q stored, want C", validation.Host)
		}
	})
}

// Test flow:
//  1. Let host B take the validation and the deadline pass, then request again.
//  2. Expect host C asked, and a late "valid" of B still recognised.
func TestAHostThatTookTheValidationIsRememberedAfterNoResult(t *testing.T) {
	r := newRig(t, "A", "B", "C")
	r.request()
	r.stepTimes(1)
	r.now = r.now.Add(2 * time.Hour)
	r.stepTimes(1)
	r.expectState(store.OnDemandNoResult, store.OnDemandNoteNone)
	r.now = testStart
	r.request()
	r.stepTimes(1)
	r.expectAsked("B", "C")
	r.session.validatedBy("B")
	r.stepTimes(1)
	r.expectState(store.OnDemandValid, store.OnDemandNoteNone)
}

// Test flow:
//  1. Let host B take the validation of a text answer and of a video, and say for ever that it is still at it.
//  2. Expect no other host asked before the wait for a verdict of that kind is over, and host C asked in the step that ends it.
//  3. Let the verdict of B appear and expect it to decide the validation.
func TestAHostThatDeliversNoVerdictIsNotWaitedForAlone(t *testing.T) {
	for name, kind := range map[string]struct {
		inputTokens uint64
		wait        time.Duration
	}{
		"text":  {inputTokens: 80, wait: verdictWait},
		"video": {inputTokens: 0, wait: videoVerdictWait},
	} {
		t.Run(name, func(t *testing.T) {
			r := newRig(t, "A", "B", "C", "D")
			r.session.change(func(record *types.InferenceRecord) { record.InputTokens, record.OutputTokens = kind.inputTokens, 40 })
			r.session.replies["B"] = []reply{{answer: host.OnDemandAnswerTaken}, {answer: host.OnDemandAnswerAlreadyValidated}}
			r.request()
			r.stepTimes(int(kind.wait / stepInterval))
			if slices.Contains(r.session.asked, "C") {
				t.Fatalf("asked hosts %v before the wait was over, want only B", r.session.asked)
			}
			r.stepTimes(1)
			if last := r.session.asked[len(r.session.asked)-1]; last != "C" {
				t.Fatalf("the last host asked is %s, want C", last)
			}
			r.expectState(store.OnDemandWaiting, store.OnDemandNoteNone)
			r.session.validatedBy("B")
			r.stepTimes(1)
			if validation := r.expectState(store.OnDemandValid, store.OnDemandNoteNone); validation.Host != "B" {
				t.Fatalf("the validating host is %q, want B", validation.Host)
			}
		})
	}
}

// Test flow:
//  1. Let host B take the validation without a verdict, and let the only other host refuse it, once per refusal.
//  2. Expect the validation still waiting after the wait for B, and the late verdict of B to decide it.
//  3. Without that verdict expect "no result" at the deadline.
func TestATakenValidationStaysOpenWhenNoOtherHostTakesIt(t *testing.T) {
	for _, refusal := range []host.OnDemandAnswer{host.OnDemandAnswerQuota, host.OnDemandAnswerTooLate} {
		t.Run(refusal.String(), func(t *testing.T) {
			open := func() *rig {
				r := newRig(t, "A", "B", "C")
				r.session.replies["C"] = []reply{{answer: refusal}}
				r.request()
				r.stepTimes(int(verdictWait/stepInterval) + 2)
				if !slices.Contains(r.session.asked, "C") {
					t.Fatalf("asked hosts %v, want C among them", r.session.asked)
				}
				r.expectState(store.OnDemandWaiting, store.OnDemandNoteNone)
				return r
			}
			decided := open()
			decided.session.validatedBy("B")
			decided.stepTimes(1)
			decided.expectState(store.OnDemandValid, store.OnDemandNoteNone)

			undecided := open()
			undecided.now = undecided.now.Add(2 * time.Hour)
			undecided.stepTimes(1)
			undecided.expectState(store.OnDemandNoResult, store.OnDemandNoteNone)
		})
	}
}

// Test flow:
//  1. Date the confirmation of an answer further before its start than the whole window, and start it now.
//  2. Expect a host asked in the first step.
func TestAnAnswerConfirmedBeforeItsStartIsValidated(t *testing.T) {
	r := newRig(t, "A", "B", "C")
	r.session.change(func(record *types.InferenceRecord) {
		record.StartedAt, record.ConfirmedAt = testStart.Unix(), testStart.Add(-2*time.Hour).Unix()
	})
	r.request()
	r.stepTimes(1)
	r.expectAsked("B")
	r.expectState(store.OnDemandWaiting, store.OnDemandNoteNone)
}

// Test flow:
//  1. Request a video a day after its confirmation, long past the deadline of a text.
//  2. Expect a host asked in the first step, and the request closed once the usual time has passed since it.
func TestAVideoIsValidatedLongAfterItsConfirmation(t *testing.T) {
	r := newRig(t, "A", "B", "C")
	r.session.change(func(record *types.InferenceRecord) { record.OutputTokens = 40 })
	r.now = r.now.Add(24 * time.Hour)
	r.request()
	r.stepTimes(1)
	r.expectAsked("B")
	r.expectState(store.OnDemandWaiting, store.OnDemandNoteNone)
	r.now = r.now.Add(2 * time.Hour)
	r.stepTimes(1)
	r.expectState(store.OnDemandNoResult, store.OnDemandNoteNone)
}

// Test flow:
//  1. Request an answer for the first time when no host can take it any more: past the deadline, sealed, and while the escrow finalizes.
//  2. Expect "too late" at once, the same row stored, nothing counted and no host asked.
//  3. Do the same with a sealed answer that a vote rejected and expect that verdict instead.
func TestALateRequestCountsNothing(t *testing.T) {
	tests := []struct {
		name   string
		change func(r *rig)
		state  store.OnDemandState
		reason store.OnDemandNote
	}{
		{"past the deadline", func(r *rig) { r.now = r.now.Add(2 * time.Hour) }, store.OnDemandNotValidated, store.OnDemandNoteTooLate},
		{"sealed", func(r *rig) { r.session.seal() }, store.OnDemandNotValidated, store.OnDemandNoteTooLate},
		{"finalizing", func(r *rig) { r.session.phase = types.PhaseFinalizing }, store.OnDemandNotValidated, store.OnDemandNoteTooLate},
		{"sealed as invalidated", func(r *rig) {
			r.session.change(func(record *types.InferenceRecord) { record.Status = types.StatusInvalidated })
			r.session.seal()
		}, store.OnDemandInvalidated, store.OnDemandNoteNone},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := newRig(t, "A", "B", "C")
			tt.change(r)
			returned := r.request()
			r.stepTimes(1)
			stored := r.expectState(tt.state, tt.reason)
			if returned.State != tt.state || returned.Reason != tt.reason {
				t.Fatalf("Request() = %q with reason %q, want %q with %q", returned.State, returned.Reason, tt.state, tt.reason)
			}
			if stored.Requests != 0 {
				t.Fatalf("the late request counts %d, want 0", stored.Requests)
			}
			r.expectAsked()
		})
	}
}

// Test flow:
//  1. Let host B take the validation and the deadline pass without a verdict.
//  2. Request again, run a step, and expect the same row, no second validation counted and no further call.
func TestALateRepeatIsNotCounted(t *testing.T) {
	r := newRig(t, "A", "B", "C")
	r.request()
	r.stepTimes(1)
	r.now = r.now.Add(2 * time.Hour)
	r.stepTimes(1)
	r.expectState(store.OnDemandNoResult, store.OnDemandNoteNone)
	r.request()
	r.stepTimes(1)
	if validation := r.expectState(store.OnDemandNoResult, store.OnDemandNoteNone); validation.Requests != 1 {
		t.Fatalf("the row counts %d requests, want 1", validation.Requests)
	}
	r.expectAsked("B")
}

// Test flow:
//  1. Let host B confirm the answer and request it again.
//  2. Expect host C asked and the state back at waiting.
//  3. Let C's result open a vote and expect that the "valid" of B does not hide it.
func TestASecondValidationAfterValidAsksAnotherHost(t *testing.T) {
	r := newRig(t, "A", "B", "C")
	r.request()
	r.stepTimes(1)
	r.session.validatedBy("B")
	r.stepTimes(1)
	r.expectState(store.OnDemandValid, store.OnDemandNoteNone)
	r.request()
	r.stepTimes(1)
	r.expectAsked("B", "C")
	r.expectState(store.OnDemandWaiting, store.OnDemandNoteNone)
	r.session.validatedBy("C")
	r.session.change(func(record *types.InferenceRecord) { record.Status, record.VotesInvalid = types.StatusChallenged, 1 })
	r.stepTimes(1)
	r.expectState(store.OnDemandVoteOpen, store.OnDemandNoteNone)
}

// Test flow:
//  1. Request a validation of a running one and expect the same row and no second round.
//  2. Name an unknown nonce and an unknown escrow, and expect the two errors.
func TestRequestOfARunningOrUnknownAnswer(t *testing.T) {
	r := newRig(t, "A", "B", "C")
	r.request()
	if again := r.request(); again.Requests != 1 {
		t.Fatalf("the running validation counts %d requests, want 1", again.Requests)
	}
	if _, err := r.Request(t.Context(), testEscrow, 41); !errors.Is(err, ErrUnknownAnswer) {
		t.Fatalf("Request(unknown nonce) = %v, want %v", err, ErrUnknownAnswer)
	}
	if _, err := r.Request(t.Context(), "8", testNonce); !errors.Is(err, ErrUnknownEscrow) {
		t.Fatalf("Request(unknown escrow) = %v, want %v", err, ErrUnknownEscrow)
	}
}

// Test flow:
//  1. Tell the service that an escrow leaves routing while it is still active, and expect no decision.
//  2. Tell it again after finalize settled the record as invalidated.
//  3. Expect the final verdict without a step.
func TestAClosingEscrowGetsALastLook(t *testing.T) {
	r := newRig(t, "A", "B", "C")
	r.request()
	r.stepTimes(1)
	r.EscrowClosing(testEscrow, r.session)
	r.expectState(store.OnDemandWaiting, store.OnDemandNoteNone)
	r.session.validatedBy("B")
	r.session.change(func(record *types.InferenceRecord) { record.Status, record.VotesInvalid = types.StatusInvalidated, 2 })
	r.session.phase = types.PhaseSettlement
	r.EscrowClosing(testEscrow, r.session)
	if validation := r.expectState(store.OnDemandInvalidated, store.OnDemandNoteNone); !validation.Final || validation.VotesInvalid != 2 {
		t.Fatalf("final %v with %d votes against, want a final validation with 2", validation.Final, validation.VotesInvalid)
	}
}

// Test flow:
//  1. Finish a validation and pass the retention.
//  2. Expect the row gone.
func TestOldValidatesAreDeleted(t *testing.T) {
	r := newRig(t, "A", "B", "C")
	r.session.change(func(record *types.InferenceRecord) { record.Status = types.StatusTimedOut })
	r.request()
	r.stepTimes(1)
	r.now = r.now.Add(25 * time.Hour)
	r.stepTimes(1)
	if _, found, err := r.Find(t.Context(), testEscrow, testNonce); found || err != nil {
		t.Fatalf("Find() = found %v, error %v, want no row", found, err)
	}
}

type failingStore struct {
	*store.Store
	readFails, deleteFails func(ctx context.Context) error
}

func (f *failingStore) UnsettledOnDemandValidations(ctx context.Context) ([]store.OnDemandValidation, error) {
	if f.readFails != nil {
		return nil, f.readFails(ctx)
	}
	return f.Store.UnsettledOnDemandValidations(ctx)
}

func (f *failingStore) DeleteOnDemandValidationsBefore(ctx context.Context, cutoff time.Time) error {
	if f.deleteFails != nil {
		return f.deleteFails(ctx)
	}
	return f.Store.DeleteOnDemandValidationsBefore(ctx, cutoff)
}

// Test flow:
//  1. Let one call of a step fail: the read of the rows, the collection of verdicts or the delete of old rows.
//  2. Let the loop run on, stop during that call, or let the step run out of time in it.
//  3. Expect the failure logged unless the loop was stopped.
func TestAStoppedLoopLogsNoFailure(t *testing.T) {
	const notRead, notCollected, notDeleted = "on-demand validations not read", "verdicts of on-demand validations not collected", "old on-demand validations not deleted"
	runsOn := func(context.Context, context.CancelFunc) {}
	stops := func(_ context.Context, stop context.CancelFunc) { stop() }
	runsOutOfTime := func(ctx context.Context, _ context.CancelFunc) { <-ctx.Done() }
	for name, test := range map[string]struct {
		line   string
		during func(ctx context.Context, stop context.CancelFunc)
		logged bool
	}{
		"read fails":                  {line: notRead, during: runsOn, logged: true},
		"stopped in the read":         {line: notRead, during: stops},
		"collection fails":            {line: notCollected, during: runsOn, logged: true},
		"collection runs out of time": {line: notCollected, during: runsOutOfTime, logged: true},
		"stopped in the collection":   {line: notCollected, during: stops},
		"delete fails":                {line: notDeleted, during: runsOn, logged: true},
		"stopped in the delete":       {line: notDeleted, during: stops},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				logs := logcapture.Install(t)
				r := newRig(t, "A", "B", "C")
				r.request()
				ctx, stop := context.WithCancel(t.Context())
				defer stop()
				reached := false
				fails := func(ctx context.Context) error {
					reached = true
					test.during(ctx, stop)
					return errors.New("interrupted")
				}
				failing := &failingStore{Store: r.store}
				r.deps.Store = failing
				switch test.line {
				case notRead:
					failing.readFails = fails
				case notCollected:
					r.session.collectFails = fails
				case notDeleted:
					failing.deleteFails = fails
				}
				r.step(ctx)
				if _, logged := logs.Find(test.line); !reached || logged != test.logged {
					t.Fatalf("failing call reached %v, %q logged %v, want it reached and logged %v", reached, test.line, logged, test.logged)
				}
			})
		})
	}
}

// Test flow:
//  1. Request a validation while the executor does not answer, and expect no host asked and the reason shown.
//  2. Bring the executor back and expect the first host asked.
//  3. In a second escrow leave it away, and expect no host asked in the last step before the wait is over and the first one asked in the next.
//  4. In a third one let the deadline pass within the wait and expect the same reason in the final state.
func TestAnUnreachableExecutorHoldsTheValidationBackForAWhile(t *testing.T) {
	r := newRig(t, "A", "B", "C")
	r.session.unreachable[testExecutor] = true
	r.request()
	r.stepTimes(2)
	r.expectAsked()
	r.expectState(store.OnDemandWaiting, store.OnDemandNoteExecutorUnreachable)
	r.session.unreachable[testExecutor] = false
	r.stepTimes(1)
	r.expectAsked("B")
	r.expectState(store.OnDemandWaiting, store.OnDemandNoteNone)

	away := newRig(t, "A", "B", "C")
	away.session.unreachable[testExecutor] = true
	away.request()
	away.stepTimes(int(executorWait/stepInterval) - 1)
	away.expectAsked()
	away.stepTimes(1)
	away.expectAsked("B")
	away.expectState(store.OnDemandWaiting, store.OnDemandNoteNone)

	late := newRig(t, "A", "B", "C")
	late.session.unreachable[testExecutor] = true
	late.now = testStart.Add(80*time.Minute - 2*stepInterval)
	late.request()
	late.stepTimes(2)
	late.expectAsked()
	late.expectState(store.OnDemandNotValidated, store.OnDemandNoteExecutorUnreachable)
}

// Test flow:
//  1. Let host B stay silent twice though it took the validation, let host C take it too, and let both confirm the answer.
//  2. Request again and run a step.
//  3. Expect host D asked, and the old results of B and C not taken for a new one.
func TestASecondValidationForgetsEveryHostThatConfirmed(t *testing.T) {
	r := newRig(t, "A", "B", "C", "D")
	r.session.replies["B"] = []reply{{err: errNoReply}}
	r.request()
	r.stepTimes(2)
	r.session.validatedBy("B")
	r.session.validatedBy("C")
	r.stepTimes(1)
	r.expectState(store.OnDemandValid, store.OnDemandNoteNone)
	r.request()
	r.stepTimes(1)
	r.expectAsked("B", "B", "C", "D")
	r.expectState(store.OnDemandWaiting, store.OnDemandNoteNone)
}

// Test flow:
//  1. On a fake clock request more validations than a step advances at once, all of answers whose first host takes 19 seconds to reply, and one behind them that another host is asked for.
//  2. Run one step and expect every validation asked and saved, within the time of two rounds of calls.
func TestASlowHostDoesNotHoldBackTheOtherValidations(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := newRig(t, "A", "B", "C", "D")
		r.session.hangs, r.session.takesFor = "B", 19*time.Second
		const slowValidations = validationsAtOnce + 1
		for index := range slowValidations + 1 {
			nonce, executor := uint64(100+index), "A"
			if index == slowValidations {
				executor = "B"
			}
			r.session.records[nonce] = types.InferenceRecord{
				Status: types.StatusFinished, ConfirmedAt: testStart.Unix(), ExecutorSlot: uint32(addressIndex(r.session.group, executor)),
			}
			r.now = r.now.Add(time.Second)
			if _, err := r.Request(t.Context(), testEscrow, nonce); err != nil {
				t.Fatalf("Request(%d) = %v, want nil", nonce, err)
			}
		}
		started := time.Now()
		r.stepTimes(1)
		if took, limit := time.Since(started), 2*r.session.takesFor; took > limit {
			t.Fatalf("the step took %v, want at most %v", took, limit)
		}
		for index := range slowValidations + 1 {
			validation, _, err := r.Find(t.Context(), testEscrow, uint64(100+index))
			if err != nil || len(validation.HostAnswers) != 1 {
				t.Fatalf("validation %d has answers %v and error %v, want one answer", validation.Nonce, validation.HostAnswers, err)
			}
		}
	})
}

// Test flow:
//  1. Let a step learn a verdict while its own context has already ended.
//  2. Expect the verdict saved.
func TestAVerdictIsSavedAfterTheStepRanOut(t *testing.T) {
	r := newRig(t, "A", "B", "C")
	r.request()
	r.stepTimes(1)
	r.session.validatedBy("B")
	validation := r.expectState(store.OnDemandWaiting, store.OnDemandNoteNone)
	ended, end := context.WithCancel(t.Context())
	end()
	r.advance(ended, r.session, validation, nil)
	r.expectState(store.OnDemandValid, store.OnDemandNoteNone)
}

// Test flow:
//  1. Read the stored row from inside the first call to a host.
//  2. Expect that host in it, so a gateway that stops during the call repeats it to the same host.
func TestTheHostIsStoredBeforeItIsCalled(t *testing.T) {
	r := newRig(t, "A", "B", "C")
	r.request()
	var storedDuringTheCall string
	r.session.onCall = func() {
		validation, _, _ := r.Find(t.Context(), testEscrow, testNonce)
		storedDuringTheCall = validation.Host
	}
	r.stepTimes(1)
	if storedDuringTheCall != "B" {
		t.Fatalf("host %q stored during the call, want B", storedDuringTheCall)
	}
}

// Test flow:
//  1. Let a sampled validation of a host nobody asked open the vote.
//  2. Expect the vote shown and nothing counted against the executor, because the on-demand validation did not find it.
func TestAVoteOpenedByAnotherHostIsNotCounted(t *testing.T) {
	r := newRig(t, "A", "B", "C")
	r.request()
	r.stepTimes(1)
	r.session.validatedBy("C")
	r.session.change(func(record *types.InferenceRecord) { record.Status = types.StatusChallenged })
	r.stepTimes(1)
	r.expectState(store.OnDemandVoteOpen, store.OnDemandNoteNone)
	if len(r.invalid) != 0 {
		t.Fatalf("invalid results counted %v, want none", r.invalid)
	}
}
