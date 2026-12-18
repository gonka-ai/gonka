package app

import (
	"reflect"
	"testing"

	"devshard/cmd/gateway/engine"
	"devshard/cmd/gateway/registry"
	"devshard/types"
	"devshard/user"
)

// Test flow:
//  1. Map each stage a scheduled timeout vote reports: started, skipped, given up after the group answered, and given up after every round failed to collect.
//  2. Assert each becomes the timeout event an engine vote would report, with the kind, action, reason and rounds the ledger and the journal read.
func TestAScheduledVoteStageBecomesTheTimeoutEventTheLedgerReads(t *testing.T) {
	for _, testCase := range []struct {
		name     string
		progress registry.VoteProgress
		want     engine.TimeoutEvent
	}{
		{
			name:     "started",
			progress: registry.VoteProgress{EscrowID: "e1", Nonce: 4, Kind: types.TimeoutReason_TIMEOUT_REASON_EXECUTION, Stage: registry.VoteStarted, Participant: "p", Model: "m"},
			want:     engine.TimeoutEvent{EscrowID: "e1", Nonce: 4, Participant: "p", Model: "m", Kind: engine.TimeoutKindExecution, Action: engine.TimeoutActionStarted, Reason: engine.TimeoutReasonNone},
		},
		{
			name:     "skipped",
			progress: registry.VoteProgress{EscrowID: "e1", Nonce: 5, Kind: types.TimeoutReason_TIMEOUT_REASON_REFUSED, Stage: registry.VoteSkipped},
			want:     engine.TimeoutEvent{EscrowID: "e1", Nonce: 5, Kind: engine.TimeoutKindRefused, Action: engine.TimeoutActionSkipped, Reason: engine.TimeoutReasonNonceFinished},
		},
		{
			name:     "answered no",
			progress: registry.VoteProgress{EscrowID: "e1", Nonce: 6, Kind: types.TimeoutReason_TIMEOUT_REASON_REFUSED, Stage: registry.VoteGaveUp, Rounds: 1, Outcome: user.TimeoutOutcomeInsufficientVotes},
			want:     engine.TimeoutEvent{EscrowID: "e1", Nonce: 6, Kind: engine.TimeoutKindRefused, Action: engine.TimeoutActionFailed, Reason: engine.TimeoutReasonNotApplied, Rounds: 1},
		},
		{
			name:     "every round failed to collect",
			progress: registry.VoteProgress{EscrowID: "e1", Nonce: 7, Kind: types.TimeoutReason_TIMEOUT_REASON_EXECUTION, Stage: registry.VoteGaveUp, Rounds: 3, Exhausted: true, Outcome: user.TimeoutOutcomeVoteCollectionFailed},
			want:     engine.TimeoutEvent{EscrowID: "e1", Nonce: 7, Kind: engine.TimeoutKindExecution, Action: engine.TimeoutActionFailed, Reason: engine.TimeoutReasonCollectionError, Rounds: 3, Exhausted: true},
		},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			if got := scheduledVoteEvent(testCase.progress); !reflect.DeepEqual(got, testCase.want) {
				t.Errorf("scheduledVoteEvent(%+v) = %+v, want %+v", testCase.progress, got, testCase.want)
			}
		})
	}
}
