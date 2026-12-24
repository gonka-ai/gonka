package journal

import (
	"testing"

	"devshard/cmd/gateway/internal/logcapture"
	"devshard/cmd/gateway/internal/logkey"
	"devshard/cmd/gateway/store"
)

// Test flow:
//  1. Build a journal with a `logcapture.Recorder` and report a finished validation.
//  2. Flush and expect its one line with who executed and validated the answer, and the result.
func TestAFinishedValidationWritesItsLine(t *testing.T) {
	lines := &logcapture.Recorder{}
	events := newJournal(t, Settings{Lines: lines})
	events.OnDemandValidationFinished(store.OnDemandValidation{
		EscrowID: "5", Nonce: 7, Executor: hostAlpha, Host: hostBravo, State: store.OnDemandInvalidated, VotesValid: 1, VotesInvalid: 9,
	})
	events.Flush()

	lines.RequireLine(t, logcapture.Entry{Level: "info", Msg: "on-demand validation finished", Fields: []any{
		logkey.Escrow, "5", logkey.Nonce, uint64(7), logkey.Executor, hostAlpha, logkey.Result, store.OnDemandInvalidated,
		logkey.Reason, store.OnDemandNoteNone, logkey.ValidatedBy, hostBravo,
		logkey.VotesValid, uint32(1), logkey.VotesInvalid, uint32(9),
	}})
}
