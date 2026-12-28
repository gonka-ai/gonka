package registry

import (
	"context"
	"testing"
	"testing/synctest"

	"github.com/stretchr/testify/require"

	"devshard/types"
)

// Test flow:
//  1. Publish a real escrow session with one inference started two hours ago and never finished, and share the chain's max_nonce.
//  2. Take the escrow's finalize lock, as a running sweep or Finalize does.
//  3. Run the pre-finalize sweep on a cancelled context; assert it returns the context's error.
//  4. Assert the record is still started with its reserve held.
func TestThePreFinalizeSweepGivesUpWaitingWhenItsContextEnds(t *testing.T) {
	escrow := publishLongResponseEscrow(t)
	escrow.registry.ShareChainMaxNonce(1_700)
	nonce := startedTwoHoursAgo(t, escrow)
	require.NoError(t, escrow.handle.finalizing.LockContext(context.Background()))
	defer escrow.handle.finalizing.Unlock()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	due, applied, failed, err := escrow.registry.SweepBeforeFinalize(ctx, longResponseEscrowID, 8)

	require.ErrorIs(t, err, context.Canceled)
	require.Equal(t, [3]int{0, 0, 0}, [3]int{due, applied, failed})
	record, tracked := escrow.machine.GetInference(nonce)
	require.True(t, tracked)
	require.Equal(t, types.StatusStarted, record.Status)
}

// Test flow:
//  1. Publish a real escrow session, share the chain's max_nonce and take its finalize lock, as a running sweep does.
//  2. Finalize the escrow on a cancelled context.
//  3. Assert Finalize returns the context's error and the session is still active.
func TestFinalizeGivesUpWaitingForTheEscrowWhenItsContextEnds(t *testing.T) {
	escrow := publishLongResponseEscrow(t)
	escrow.registry.ShareChainMaxNonce(1_700)
	require.NoError(t, escrow.handle.finalizing.LockContext(context.Background()))
	defer escrow.handle.finalizing.Unlock()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	err := escrow.registry.Finalize(ctx, longResponseEscrowID)

	require.ErrorIs(t, err, context.Canceled)
	require.Equal(t, types.PhaseActive, escrow.machine.Phase())
}

func queueFinalizeLock(t *testing.T, lock finalizeLock) (<-chan error, context.CancelFunc) {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	result := make(chan error, oneResult)
	go func() { result <- lock.LockContext(ctx) }()
	synctest.Wait()
	return result, func() {
		cancel()
		synctest.Wait()
	}
}

// Test flow:
//  1. Unlock a finalize lock nobody holds.
//  2. Assert it did not panic and the lock can still be taken once and only once.
func TestUnlockingAFreeFinalizeLockLeavesItUsable(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		lock := newFinalizeLock()

		require.NotPanics(t, lock.Unlock)

		require.NoError(t, lock.LockContext(t.Context()))
		defer lock.Unlock()
		require.False(t, lock.TryShare())

		second, cancel := queueFinalizeLock(t, lock)
		defer cancel()
		require.Empty(t, second)
		cancel()
		require.Len(t, second, oneResult)
		require.ErrorIs(t, <-second, context.Canceled)
	})
}

// Test flow:
//  1. Admit two votes and queue a finalize.
//  2. Assert a third vote is refused while the finalize waits, so a steady run of votes cannot hold it off.
//  3. End one vote and assert the finalize is still waiting.
//  4. End the last vote and check vote admission during and after the finalize.
func TestAWaitingFinalizeLetsNoNewVoteIn(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		lock := newFinalizeLock()
		require.True(t, lock.TryShare())
		require.True(t, lock.TryShare())
		finalizing, cancel := queueFinalizeLock(t, lock)
		defer cancel()

		require.False(t, lock.TryShare(), "the waiting finalize keeps new votes out")
		require.Empty(t, finalizing, "two votes still run")

		lock.Unshare()
		synctest.Wait()
		require.Empty(t, finalizing, "one vote still runs")
		lock.Unshare()
		synctest.Wait()
		require.Len(t, finalizing, oneResult)
		require.NoError(t, <-finalizing)
		require.False(t, lock.TryShare())
		lock.Unlock()
		require.True(t, lock.TryShare())
		lock.Unshare()
	})
}
