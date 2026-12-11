package journal

import (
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
//  4. Render an attempt with no outcome and assert it logs no frame check. A probe never reaches this line.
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
	if _, ok := lines.warned("chat_frame_token_count"); !ok {
		t.Error("missing chat_frame_token_count")
	}
	if _, ok := lines.warned("done_without_finish"); !ok {
		t.Error("missing done_without_finish")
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

	noOutcome := &warningLines{}
	renderAttemptFinished(noOutcome, &engine.RaceStep{HasOutcome: false})
	if len(noOutcome.warnings) != 0 {
		t.Fatalf("warnings = %+v, want none when the attempt has no outcome", noOutcome.warnings)
	}
}
