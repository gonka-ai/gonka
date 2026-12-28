package journal

import (
	"reflect"
	"testing"

	"devshard/cmd/gateway/engine"
	"devshard/host"
)

type warningLines struct {
	warnings []warningLine
}

type warningLine struct {
	msg    string
	fields []any
}

func (*warningLines) Info(string, ...any)  {}
func (*warningLines) Error(string, ...any) {}

func (c *warningLines) Warn(msg string, keyvals ...any) {
	c.warnings = append(c.warnings, warningLine{msg: msg, fields: keyvals})
}

func (c *warningLines) warned(msg string) (warningLine, bool) {
	for _, line := range c.warnings {
		if line.msg == msg {
			return line, true
		}
	}
	return warningLine{}, false
}

// Test flow:
//  1. Render a finished attempt whose frame check has an invalid signature, a token-count mismatch, and a [DONE] with no finish reason.
//  2. Assert each fact is its own warning, and the finish fields carry the frame counts.
//  3. Render a check with no signed frame and assert it logs none of the signature warnings, while [DONE] without a finish reason is still logged.
//  4. Render an attempt whose only fault is unreadable data and assert one warning names the host and the count.
//  5. Render an attempt with no outcome and assert it logs no frame check. A probe never reaches this line.
func TestChatFrameCheckWarnings(t *testing.T) {
	lines := &warningLines{}
	step := engine.RaceStep{
		Kind: engine.RaceStepAttemptFinished, HasOutcome: true,
		RequestID: "request-1", EscrowID: "escrow-1", Nonce: 9, Participant: "host-1",
		Outcome: engine.AttemptOutcome{ChatFrames: host.ChatFrameCheck{
			Frames: 4, Signed: 3, Invalid: "bad signature",
			TokenCounts: []uint64{5}, TokenCount: 5, ContentTokens: 4, TokenCountMismatch: true,
			DoneWithoutFinish: true,
		}},
	}
	renderAttemptFinished(lines, &step)

	invalid, ok := lines.warned("chat_frame_signature_invalid")
	if !ok {
		t.Fatal("missing chat_frame_signature_invalid")
	}
	if got, _ := loggedValue(invalid.fields, "error"); got != "bad signature" {
		t.Errorf("error = %v, want bad signature", got)
	}
	tokenWarn, ok := lines.warned("chat_frame_token_count")
	if !ok {
		t.Fatal("missing chat_frame_token_count")
	}
	if _, held := loggedValue(tokenWarn.fields, "chat_frame_token_count_event"); held {
		t.Error("unexpected chat_frame_token_count_event when TokenCountEvent == 0")
	}
	if _, held := loggedValue(tokenWarn.fields, "chat_frame_token_count_event_claimed"); held {
		t.Error("unexpected chat_frame_token_count_event_claimed when TokenCountEvent == 0")
	}
	if _, held := loggedValue(tokenWarn.fields, "chat_frame_token_count_event_actual"); held {
		t.Error("unexpected chat_frame_token_count_event_actual when TokenCountEvent == 0")
	}
	if _, ok := lines.warned("done_without_finish"); !ok {
		t.Error("missing done_without_finish")
	}

	perEvent := &warningLines{}
	perEventStep := step
	perEventStep.Outcome.ChatFrames = host.ChatFrameCheck{
		Frames: 3, Signed: 1,
		TokenCounts: []uint64{9}, TokenCount: 9, ContentTokens: 9,
		TokenCountMismatch: true,
		TokenCountEvent:    2, TokenCountEventClaimed: 0, TokenCountEventActual: 1,
	}
	renderAttemptFinished(perEvent, &perEventStep)
	perEventWarn, ok := perEvent.warned("chat_frame_token_count")
	if !ok {
		t.Fatal("missing chat_frame_token_count for per-event mismatch")
	}
	if got, _ := loggedValue(perEventWarn.fields, "chat_frame_token_count"); got != uint64(9) {
		t.Errorf("chat_frame_token_count = %v, want 9", got)
	}
	if got, _ := loggedValue(perEventWarn.fields, "chat_frame_content_tokens"); got != uint64(9) {
		t.Errorf("chat_frame_content_tokens = %v, want 9", got)
	}
	if got, ok := loggedValue(perEventWarn.fields, "chat_frame_token_count_event"); !ok || got != 2 {
		t.Errorf("chat_frame_token_count_event = (%v, %v), want (2, true)", got, ok)
	}
	if got, ok := loggedValue(perEventWarn.fields, "chat_frame_token_count_event_claimed"); !ok || got != uint64(0) {
		t.Errorf("chat_frame_token_count_event_claimed = (%v, %v), want (0, true)", got, ok)
	}
	if got, ok := loggedValue(perEventWarn.fields, "chat_frame_token_count_event_actual"); !ok || got != uint64(1) {
		t.Errorf("chat_frame_token_count_event_actual = (%v, %v), want (1, true)", got, ok)
	}

	fields := appendAttemptDeliveryFields(nil, &step.Outcome)
	if got, _ := loggedValue(fields, "chat_frames"); got != uint64(4) {
		t.Errorf("chat_frames = %v, want 4", got)
	}
	if got, _ := loggedValue(fields, "chat_frames_signed"); got != uint64(3) {
		t.Errorf("chat_frames_signed = %v, want 3", got)
	}
	if _, held := loggedValue(fields, "chat_frame_token_counts"); !held {
		t.Error("chat_frame_token_counts missing")
	}

	quiet := &warningLines{}
	unsigned := step
	unsigned.Outcome.ChatFrames = host.ChatFrameCheck{}
	renderAttemptFinished(quiet, &unsigned)
	if len(quiet.warnings) != 0 {
		t.Fatalf("warnings = %+v, want none for an unsigned check", quiet.warnings)
	}

	doneOnly := &warningLines{}
	unsigned.Outcome.ChatFrames = host.ChatFrameCheck{DoneWithoutFinish: true}
	renderAttemptFinished(doneOnly, &unsigned)
	if _, ok := doneOnly.warned("done_without_finish"); !ok {
		t.Fatal("missing done_without_finish for an unsigned body")
	}
	if _, ok := doneOnly.warned("chat_frame_signature_invalid"); ok {
		t.Fatal("signature warning logged without a signed frame")
	}

	unreadable := &warningLines{}
	unreadStep := step
	unreadStep.Outcome = engine.AttemptOutcome{UnreadablePayloads: 3}
	unreadStep.Participant = "gonka1hostxxxx"
	renderAttemptFinished(unreadable, &unreadStep)
	line, ok := unreadable.warned("host sent data the race cannot read")
	if !ok {
		t.Fatal("missing unreadable-payload warning")
	}
	if got, _ := loggedValue(line.fields, "host"); got != "hostxxxx" {
		t.Errorf("host = %v, want the host named", got)
	}
	if got, _ := loggedValue(line.fields, "unreadable_payloads"); got != 3 {
		t.Errorf("unreadable_payloads = %v, want 3", got)
	}
	if len(unreadable.warnings) != 1 {
		t.Fatalf("warnings = %d, want one per attempt", len(unreadable.warnings))
	}

	noOutcome := &warningLines{}
	renderAttemptFinished(noOutcome, &engine.RaceStep{HasOutcome: false})
	if len(noOutcome.warnings) != 0 {
		t.Fatalf("warnings = %+v, want none when the attempt has no outcome", noOutcome.warnings)
	}
}

type chatFrameLines struct {
	infos    []warningLine
	warnings []warningLine
}

func (r *chatFrameLines) Info(msg string, keyvals ...any) {
	r.infos = append(r.infos, warningLine{msg: msg, fields: keyvals})
}

func (r *chatFrameLines) Warn(msg string, keyvals ...any) {
	r.warnings = append(r.warnings, warningLine{msg: msg, fields: keyvals})
}

func (*chatFrameLines) Error(string, ...any) {}

func (r *chatFrameLines) findInfo(msg string) (warningLine, bool) {
	for _, line := range r.infos {
		if line.msg == msg {
			return line, true
		}
	}
	return warningLine{}, false
}

func (r *chatFrameLines) findWarn(msg string) (warningLine, bool) {
	for _, line := range r.warnings {
		if line.msg == msg {
			return line, true
		}
	}
	return warningLine{}, false
}

func TestChatFrameTokenCountsLogIsCappedAt64(t *testing.T) {
	t.Run("length 200 renders 64-entry head/tail sample on finish and invalid warning", func(t *testing.T) {
		counts := make([]uint64, 200)
		for i := range counts {
			counts[i] = uint64(i + 1)
		}
		wantSample := make([]uint64, 0, 64)
		for i := uint64(1); i <= 32; i++ {
			wantSample = append(wantSample, i)
		}
		for i := uint64(169); i <= 200; i++ {
			wantSample = append(wantSample, i)
		}

		step := engine.RaceStep{
			Kind: engine.RaceStepAttemptFinished, HasOutcome: true,
			RequestID: "request-1", EscrowID: "escrow-1", Nonce: 9, Participant: "host-1",
			Outcome: engine.AttemptOutcome{ChatFrames: host.ChatFrameCheck{
				Frames:      200,
				Signed:      200,
				Invalid:     "bad",
				TokenCounts: counts,
			}},
		}
		lines := &chatFrameLines{}
		renderAttemptFinished(lines, &step)

		finished, ok := lines.findInfo("attempt finished")
		if !ok {
			t.Fatal("missing attempt finished info log")
		}
		if got, _ := loggedValue(finished.fields, "chat_frames_signed"); got != uint64(200) {
			t.Errorf("attempt finished chat_frames_signed = %v, want 200", got)
		}
		gotFinishCounts, ok := loggedValue(finished.fields, "chat_frame_token_counts")
		if !ok {
			t.Fatal("attempt finished missing chat_frame_token_counts")
		}
		finishSlice, ok := gotFinishCounts.([]uint64)
		if !ok {
			t.Fatalf("attempt finished chat_frame_token_counts type = %T, want []uint64", gotFinishCounts)
		}
		if len(finishSlice) != 64 || !reflect.DeepEqual(finishSlice, wantSample) {
			t.Errorf("attempt finished chat_frame_token_counts = len %d (%v), want len 64 (%v)", len(finishSlice), finishSlice, wantSample)
		}

		invalid, ok := lines.findWarn("chat_frame_signature_invalid")
		if !ok {
			t.Fatal("missing chat_frame_signature_invalid warn log")
		}
		if got, _ := loggedValue(invalid.fields, "chat_frames_signed"); got != uint64(200) {
			t.Errorf("chat_frame_signature_invalid chat_frames_signed = %v, want 200", got)
		}
		gotWarnCounts, ok := loggedValue(invalid.fields, "chat_frame_token_counts")
		if !ok {
			t.Fatal("chat_frame_signature_invalid missing chat_frame_token_counts")
		}
		warnSlice, ok := gotWarnCounts.([]uint64)
		if !ok {
			t.Fatalf("chat_frame_signature_invalid chat_frame_token_counts type = %T, want []uint64", gotWarnCounts)
		}
		if len(warnSlice) != 64 || !reflect.DeepEqual(warnSlice, wantSample) {
			t.Errorf("chat_frame_signature_invalid chat_frame_token_counts = len %d (%v), want len 64 (%v)", len(warnSlice), warnSlice, wantSample)
		}

		if len(step.Outcome.ChatFrames.TokenCounts) != 200 || step.Outcome.ChatFrames.TokenCounts[32] != 33 {
			t.Errorf("input TokenCounts was mutated: len=%d", len(step.Outcome.ChatFrames.TokenCounts))
		}
	})

	for _, n := range []int{10, 64} {
		t.Run("length_at_or_below_64_untouched", func(t *testing.T) {
			counts := make([]uint64, n)
			for i := range counts {
				counts[i] = uint64(i + 1)
			}
			step := engine.RaceStep{
				Kind: engine.RaceStepAttemptFinished, HasOutcome: true,
				RequestID: "request-1", EscrowID: "escrow-1", Nonce: 9, Participant: "host-1",
				Outcome: engine.AttemptOutcome{ChatFrames: host.ChatFrameCheck{
					Frames:      uint64(n),
					Signed:      uint64(n),
					Invalid:     "bad",
					TokenCounts: counts,
				}},
			}
			lines := &chatFrameLines{}
			renderAttemptFinished(lines, &step)

			finished, ok := lines.findInfo("attempt finished")
			if !ok {
				t.Fatal("missing attempt finished info log")
			}
			if got, _ := loggedValue(finished.fields, "chat_frame_token_counts"); !reflect.DeepEqual(got, counts) {
				t.Errorf("n=%d attempt finished chat_frame_token_counts = %v, want %v", n, got, counts)
			}

			invalid, ok := lines.findWarn("chat_frame_signature_invalid")
			if !ok {
				t.Fatal("missing chat_frame_signature_invalid warn log")
			}
			if got, _ := loggedValue(invalid.fields, "chat_frame_token_counts"); !reflect.DeepEqual(got, counts) {
				t.Errorf("n=%d chat_frame_signature_invalid chat_frame_token_counts = %v, want %v", n, got, counts)
			}
		})
	}
}

func TestWarnChatFrameCheck_CleanCheckZeroAllocs(t *testing.T) {
	lines := &warningLines{}
	cases := []struct {
		name  string
		check host.ChatFrameCheck
	}{
		{
			name: "clean_signed",
			check: host.ChatFrameCheck{
				Frames:        12,
				Signed:        3,
				TokenCounts:   []uint64{1, 6, 12},
				TokenCount:    12,
				ContentTokens: 12,
			},
		},
		{
			name: "clean_unsigned",
			check: host.ChatFrameCheck{
				Frames: 12,
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			step := engine.RaceStep{
				Kind:        engine.RaceStepAttemptFinished,
				HasOutcome:  true,
				RequestID:   "request-1",
				EscrowID:    "escrow-1",
				Nonce:       9,
				Participant: "host-1",
				Outcome:     engine.AttemptOutcome{ChatFrames: tc.check},
			}
			allocs := testing.AllocsPerRun(100, func() {
				warnChatFrameCheck(lines, &step)
			})
			if len(lines.warnings) != 0 {
				t.Fatalf("warnings = %+v, want none", lines.warnings)
			}
			if allocs != 0 {
				t.Fatalf("warnChatFrameCheck(%s) allocs/op = %.1f, want 0", tc.name, allocs)
			}
		})
	}
}
