package user

import (
	"context"
	"errors"
	"fmt"
	"io"
	"testing"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/require"

	"devshard/host"
	"devshard/storage"
	"devshard/transport"
)

func reconcileGapResponse() error {
	err := connect.NewError(connect.CodeFailedPrecondition, errors.New("missing journal prefix"))
	err.Meta().Set(transport.HeaderDevshardError, transport.DevshardErrorReconcileGap)
	return err
}

// Test flow:
//  1. Compose more diffs than the memory limit and leave an empty host behind a stale gateway cursor.
//  2. Return a structured gap response to the first catch-up chunk.
//  3. Verify catch-up replays from the durable beginning and reaches the requested tip.
func TestCatchUp_RewindsMissingPrefixAndReadsStoredHistory(t *testing.T) {
	session := setupStoredSession(t, storage.NewMemory())
	t.Cleanup(func() { _ = session.Close() })
	const tip = maxRetainedDiffs + 20
	composeEmptyDiffs(t, session, tip)
	require.Greater(t, session.diffs[0].Nonce, uint64(1))
	session.mu.Lock()
	session.hostSyncNonce[0] = 80
	session.mu.Unlock()
	client := wrapFaulty(session, 0, reconcileGapResponse())

	require.NoError(t, session.sendCatchUpThrough(t.Context(), 0, client, tip))

	sends := client.sent()
	require.Equal(t, uint64(81), sends[0][0])
	require.Equal(t, uint64(1), sends[1][0])
	require.Equal(t, uint64(tip), hostCursor(session, 0))
	require.Equal(t, uint64(tip), client.Host.LatestNonce())
}

// Test flow:
//  1. Give a host a stale cursor and return a gap on every catch-up attempt.
//  2. Run catch-up once.
//  3. Verify it rewinds once and returns the second gap without retrying the same chunk.
func TestCatchUp_RepeatedGapStopsAfterOneRewind(t *testing.T) {
	session := setupStoredSession(t, storage.NewMemory())
	t.Cleanup(func() { _ = session.Close() })
	composeEmptyDiffs(t, session, 10)
	session.mu.Lock()
	session.hostSyncNonce[0] = 5
	session.mu.Unlock()
	client := wrapFaulty(session, 0, reconcileGapResponse(), reconcileGapResponse())

	err := session.sendCatchUpThrough(t.Context(), 0, client, 10)

	require.Error(t, err)
	require.Equal(t, [][2]uint64{{6, 10}, {1, 10}}, client.sent())
	require.Zero(t, hostCursor(session, 0))
	require.Zero(t, client.Host.LatestNonce())
}

// Test flow:
//  1. Drop the journal's first four diffs and remove its durable backing.
//  2. Return a gap and let catch-up retry from the earliest retained diff against an empty host.
//  3. Verify it reports the remaining gap without advancing the host or claiming the missing prefix exists.
func TestCatchUp_MissingRetainedPrefixStillFails(t *testing.T) {
	session := setupStoredSession(t, storage.NewMemory())
	t.Cleanup(func() { _ = session.Close() })
	composeEmptyDiffs(t, session, 10)
	session.mu.Lock()
	session.store = nil
	session.diffs = session.diffs[4:]
	session.hostSyncNonce[0] = 8
	session.mu.Unlock()
	client := wrapFaulty(session, 0, reconcileGapResponse())

	err := session.sendCatchUpThrough(t.Context(), 0, client, 10)

	require.ErrorIs(t, err, host.ErrReconcileGap)
	require.Equal(t, [][2]uint64{{9, 10}, {5, 10}}, client.sent())
	require.Equal(t, uint64(4), hostCursor(session, 0))
	require.Zero(t, client.Host.LatestNonce())
}

type cancelingGapClient struct {
	*faultyChunkClient
	cancel context.CancelFunc
}

func (c *cancelingGapClient) Send(ctx context.Context, req host.HostRequest, stream io.Writer, onReceipt func(*host.HostResponse)) (*host.HostResponse, error) {
	resp, err := c.faultyChunkClient.Send(ctx, req, stream, onReceipt)
	c.cancel()
	return resp, err
}

// Test flow:
//  1. Cancel the catch-up request as its stale-cursor chunk returns a gap.
//  2. Verify catch-up returns without rewinding or sending a replay.
func TestCatchUp_CanceledGapDoesNotRewind(t *testing.T) {
	session := setupStoredSession(t, storage.NewMemory())
	t.Cleanup(func() { _ = session.Close() })
	composeEmptyDiffs(t, session, 10)
	session.mu.Lock()
	session.hostSyncNonce[0] = 5
	session.mu.Unlock()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	client := &cancelingGapClient{faultyChunkClient: wrapFaulty(session, 0, reconcileGapResponse()), cancel: cancel}

	require.Error(t, session.sendCatchUpThrough(ctx, 0, client, 10))

	require.ErrorIs(t, ctx.Err(), context.Canceled)
	require.Equal(t, [][2]uint64{{6, 10}}, client.sent())
	require.Equal(t, uint64(5), hostCursor(session, 0))
}

// Test flow:
//  1. Classify a structured gap and a local gap as catch-up send failures.
//  2. Verify neither is retried unchanged or counted as an unreachable host.
func TestCatchUp_GapNeedsReplayRatherThanIdenticalResends(t *testing.T) {
	for _, err := range []error{reconcileGapResponse(), fmt.Errorf("apply: %w", host.ErrReconcileGap)} {
		require.False(t, catchUpChunkRetryable(err))
		require.False(t, catchUpHostUnreachable(err))
	}
}
