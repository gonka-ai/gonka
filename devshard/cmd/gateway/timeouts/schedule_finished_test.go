package timeouts

import (
	"context"
	"testing"
	"testing/synctest"

	"github.com/stretchr/testify/require"
)

// Test flow:
//  1. Claim a nonce and register a pending action with a terminal callback.
//  2. Replace it, run one step with a successor, hand it off, or leave it unchanged.
//  3. Check that the callback waits for cancellation and reports its detail exactly once.
func TestSchedulePreservesTheTerminalCallbackAcrossActionChanges(t *testing.T) {
	t.Parallel()
	const (
		escrowID = "escrow"
		nonce    = 1
		limit    = 1
	)
	for _, testCase := range []struct {
		name          string
		initialKind   Kind
		finalKind     Kind
		shouldFlush   bool
		shouldReplace bool
	}{
		{name: "cancel directly", initialKind: UsageChallenge, finalKind: UsageChallenge},
		{name: "replace pending", initialKind: UsageChallenge, finalKind: UsageChallenge, shouldReplace: true},
		{name: "chain successor", initialKind: UsageChallenge, finalKind: UsageChallenge, shouldFlush: true},
		{name: "hand off refusal", initialKind: Refused, finalKind: Execution},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				schedule := New(Config{})
				schedule.Open(escrowID, Lane{})
				release := schedule.Claim(escrowID, nonce)
				defer release()
				defer schedule.Stop(t.Context())
				var details []string
				next := Action{EscrowID: escrowID, Nonce: nonce, Kind: testCase.finalKind, Run: func(context.Context) Result {
					return Result{}
				}}
				require.True(t, schedule.Register(Action{
					EscrowID: escrowID, Nonce: nonce, Kind: testCase.initialKind,
					Finished: func(detail string) { details = append(details, detail) },
					Run:      func(context.Context) Result { return Result{Next: &next} },
				}))
				switch {
				case testCase.shouldFlush:
					due, _, _ := schedule.Flush(t.Context(), escrowID, limit)
					require.Equal(t, limit, due)
				case testCase.initialKind != testCase.finalKind:
					require.True(t, schedule.Handoff(testCase.initialKind, next))
				case testCase.shouldReplace:
					require.True(t, schedule.Register(next))
				}
				synctest.Wait()
				require.Empty(t, details)
				schedule.CancelWithDetail(escrowID, nonce, testCase.finalKind, DetailSessionClosed)
				synctest.Wait()
				require.Equal(t, []string{DetailSessionClosed}, details)
			})
		})
	}
}
