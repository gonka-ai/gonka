package user

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"devshard/chainoracle/blocks/headertime"
	"devshard/internal/testutil"
	"devshard/signing"
	"devshard/types"
)

// Test flow:
//  1. Confirm a nonce on the wall clock with its execution deadline a minute ahead.
//  2. Raise the floor past the execution mark.
//  3. Wait for the deadline under a short context and assert the wait ends with that context, not ready.
func TestAWallClockWaitIsNotOpenedByAFloorPastTheMark(t *testing.T) {
	hosts := []*signing.Secp256k1Signer{testutil.MustGenerateKey(t), testutil.MustGenerateKey(t), testutil.MustGenerateKey(t)}
	config := testutil.DefaultConfig(len(hosts))
	config.ExecutionTimeout = 5
	session, _, rig := armedSessionFor(t, testutil.MakeGroup(hosts), hosts, config, 1_000_000, 0)
	nonce := startedNonce(t, session, hosts, time.Now().Unix()+60)
	floor, _, _ := session.StateMachine().HeightSyncFloorAsOf(session.Nonce() + 1)
	rig.raise(t, session, floor+200)
	require.NoError(t, session.StateMachine().TimeoutDue(nonce, types.TimeoutReason_TIMEOUT_REASON_EXECUTION), "the floor is past the mark")

	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()
	_, ready, _, err := session.WaitTimeoutDeadline(ctx, nonce, time.Now())

	require.False(t, ready, "the wall deadline is still ahead")
	require.ErrorIs(t, err, context.DeadlineExceeded)
}

// chainHeaders is a header map whose newest block the test sets.
type chainHeaders struct {
	latestMs atomic.Int64
	reads    atomic.Int32
}

func (h *chainHeaders) HeaderTimeMs(uint64, []byte) (int64, error) { return 0, types.ErrHeaderPending }

func (h *chainHeaders) StoredAt(uint64) (headertime.Record, bool) {
	h.reads.Add(1)
	return headertime.Record{}, false
}

func (h *chainHeaders) LatestStored() (uint64, int64, bool) {
	h.reads.Add(1)
	latest := h.latestMs.Load()
	return 1, latest, latest > 0
}

// headerClockStarted confirms a nonce on the header clock and returns it with its carried confirm time.
func headerClockStarted(t *testing.T, windowSeconds int64) (*Session, uint64, int64) {
	t.Helper()
	hosts := []*signing.Secp256k1Signer{testutil.MustGenerateKey(t), testutil.MustGenerateKey(t), testutil.MustGenerateKey(t)}
	config := testutil.DefaultConfig(len(hosts))
	config.HeightsyncTimeoutClock = true
	config.ExecutionTimeout = windowSeconds
	session, _, rig := armedSessionFor(t, testutil.MakeGroup(hosts), hosts, config, 1_000_000, 0)
	nonce := startedNonceAged(t, session, hosts, rig, 0)
	record, tracked := session.StateMachine().GetInference(nonce)
	require.True(t, tracked)
	require.Positive(t, record.ConfirmedAtTimeMs)
	return session, nonce, record.ConfirmedAtTimeMs
}

// Test flow:
//  1. Confirm a nonce on the header clock with a sixty second window.
//  2. Give the header map a newest block sixty one seconds after the confirm and leave the floor where it is.
//  3. Assert the deadline has passed and the vote is ready.
func TestAHeaderClockVoteIsDueOnceTheNewestBlockPassesTheWindowAlthoughTheFloorLags(t *testing.T) {
	session, nonce, confirmedMs := headerClockStarted(t, 60)
	headers := &chainHeaders{}
	headers.latestMs.Store(confirmedMs + 61_000)
	session.StateMachine().SetHeaderTimes(headers)

	_, deadline := session.TimeoutDeadline(nonce, time.Now())
	check := session.TimeoutReady(t.Context(), nonce, types.TimeoutReason_TIMEOUT_REASON_EXECUTION)

	require.True(t, deadline.Before(time.Now()), "the newest block is past the window")
	require.True(t, check.Ready)
}

// Test flow:
//  1. Confirm a nonce on the header clock with a one second window and let the wall clock pass it.
//  2. Keep both the floor and the newest block inside the window.
//  3. Assert the deadline is still ahead, then wait under a one second context and assert it ends with that context without spinning.
func TestAHeaderClockVoteIsNotOpenedByTheWallClock(t *testing.T) {
	session, nonce, confirmedMs := headerClockStarted(t, 3600)
	headers := &chainHeaders{}
	headers.latestMs.Store(confirmedMs)
	session.StateMachine().SetHeaderTimes(headers)

	_, deadline := session.TimeoutDeadline(nonce, time.Now())
	require.True(t, deadline.After(time.Now()), "neither chain clock reached the window")
	headers.reads.Store(0)
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	_, ready, _, err := session.WaitTimeoutDeadline(ctx, nonce, time.Now())

	require.False(t, ready)
	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.Less(t, headers.reads.Load(), int32(200), "one pass per wake, not a spin")
}
