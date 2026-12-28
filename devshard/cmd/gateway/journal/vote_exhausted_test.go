package journal

import (
	"testing"

	"devshard/cmd/gateway/engine"
	"devshard/cmd/gateway/internal/logkey"
)

// levelLines records the level, message and fields of every line.
type levelLines struct {
	discardLines
	level   string
	message string
	fields  []any
}

func (lines *levelLines) Warn(message string, fields ...any) {
	lines.level, lines.message, lines.fields = "warn", message, fields
}

func (lines *levelLines) Error(message string, fields ...any) {
	lines.level, lines.message, lines.fields = "error", message, fields
}

func fieldOf(fields []any, key string) (any, bool) {
	for i := 0; i+1 < len(fields); i += 2 {
		if fields[i] == key {
			return fields[i+1], true
		}
	}
	return nil, false
}

// Test flow:
//  1. Render a failed timeout vote that used every round, and one that the group answered in its first round.
//  2. Assert the first is an error line naming its rounds, and the second stays the warning it was.
func TestATimeoutVoteThatUsedEveryRoundIsAnErrorLine(t *testing.T) {
	exhausted := &levelLines{}
	renderTimeoutVote(exhausted, &engine.TimeoutEvent{EscrowID: "e1", Nonce: 7, Kind: engine.TimeoutKindExecution, Action: engine.TimeoutActionFailed, Reason: engine.TimeoutReasonCollectionError, Rounds: 3, Exhausted: true})
	answered := &levelLines{}
	renderTimeoutVote(answered, &engine.TimeoutEvent{EscrowID: "e1", Nonce: 8, Kind: engine.TimeoutKindRefused, Action: engine.TimeoutActionFailed, Reason: engine.TimeoutReasonNotApplied, Rounds: 1})

	if exhausted.level != "error" {
		t.Fatalf("renderTimeoutVote(exhausted) level = %q, want error", exhausted.level)
	}
	if rounds, found := fieldOf(exhausted.fields, logkey.Rounds); !found || rounds != 3 {
		t.Fatalf("renderTimeoutVote(exhausted) rounds = %v, want 3", rounds)
	}
	if answered.level != "warn" {
		t.Fatalf("renderTimeoutVote(answered) level = %q, want warn", answered.level)
	}
}
