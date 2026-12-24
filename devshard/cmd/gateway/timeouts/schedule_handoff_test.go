package timeouts

import (
	"context"
	"testing"
	"testing/synctest"

	"github.com/stretchr/testify/require"
)

// Test flow:
//  1. Park a refusal on a claimed nonce and give its execution a separate terminal callback.
//  2. Hand the refusal to a new or registered execution and verify neither owner is notified yet.
//  3. Cancel the execution and check each owner receives the cancellation exactly once.
func TestHandoffPreservesBothRegisteredTerminalCallbacks(t *testing.T) {
	t.Parallel()
	check := func(t *testing.T, alreadyRegistered bool) {
		t.Helper()
		const (
			escrowID = "escrow"
			nonce    = 1
		)
		schedule := New(Config{})
		schedule.Open(escrowID, Lane{})
		release := schedule.Claim(escrowID, nonce)
		defer release()
		defer schedule.Stop(t.Context())
		var refusalDetails, executionDetails []string
		action := Action{EscrowID: escrowID, Nonce: nonce, Kind: Refused, Run: func(context.Context) Result { return Result{} }}
		action.Finished = func(detail string) { refusalDetails = append(refusalDetails, detail) }
		require.True(t, schedule.Register(action))
		action.Kind = Execution
		action.Finished = func(detail string) { executionDetails = append(executionDetails, detail) }
		if alreadyRegistered {
			require.True(t, schedule.Register(action))
			action.Finished = nil
		}
		require.True(t, schedule.Handoff(Refused, action))
		synctest.Wait()
		require.Empty(t, refusalDetails)
		require.Empty(t, executionDetails)
		schedule.CancelWithDetail(escrowID, nonce, Execution, DetailSessionClosed)
		synctest.Wait()
		require.Equal(t, []string{DetailSessionClosed}, refusalDetails)
		require.Equal(t, []string{DetailSessionClosed}, executionDetails)
	}
	t.Run("new execution", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) { check(t, false) })
	})
	t.Run("registered execution", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) { check(t, true) })
	})
}

// Test flow:
//  1. Replace a running poll while its first step waits for release.
//  2. Check that the successor runs only after release and only the entry owner receives its result.
func TestRunningReplacementKeepsTheOriginalTerminalOwner(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		const (
			escrowID = "escrow"
			nonce    = 1
			answer   = "answered"
		)
		schedule := New(Config{})
		schedule.Open(escrowID, Lane{})
		defer schedule.Stop(t.Context())
		release := make(chan struct{})
		started := make(chan struct{})
		var original, replacement []string
		action := Action{EscrowID: escrowID, Nonce: nonce, Kind: UsageChallenge}
		action.Finished = func(detail string) { original = append(original, detail) }
		action.Run = func(ctx context.Context) Result {
			close(started)
			select {
			case <-release:
			case <-ctx.Done():
			}
			return Result{}
		}
		require.True(t, schedule.Register(action))
		<-started
		ran := false
		action.Finished = func(detail string) { replacement = append(replacement, detail) }
		action.Run = func(context.Context) Result {
			ran = true
			return Result{Detail: answer}
		}
		require.True(t, schedule.Register(action))
		synctest.Wait()
		require.False(t, ran)
		close(release)
		synctest.Wait()
		require.True(t, ran)
		require.Equal(t, []string{answer}, original)
		require.Empty(t, replacement)
	})
}
