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

// emptyHeaders is a header map that holds no row and counts how often it is read.
type emptyHeaders struct{ reads atomic.Int32 }

func (h *emptyHeaders) HeaderTimeMs(uint64, []byte) (int64, error) { return 0, types.ErrHeaderPending }

func (h *emptyHeaders) StoredAt(uint64) (headertime.Record, bool) {
	h.reads.Add(1)
	return headertime.Record{}, false
}

// headerClockStarted confirms a nonce on the header clock and leaves its header map empty, so only the carried confirm time is known.
func headerClockStarted(t *testing.T, windowSeconds int64) (*Session, uint64, *emptyHeaders) {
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
	headers := &emptyHeaders{}
	session.StateMachine().SetHeaderTimes(headers)
	return session, nonce, headers
}

// Test flow:
//  1. Confirm a nonce on the header clock with a one second window and leave the floor inside it.
//  2. Wait for the deadline.
//  3. Assert the wall clock opens the vote although the floor has not reached the mark.
func TestAHeaderClockVoteIsOpenedByTheWallClockAlthoughTheFloorLags(t *testing.T) {
	session, nonce, _ := headerClockStarted(t, 1)
	require.Error(t, session.StateMachine().TimeoutDue(nonce, types.TimeoutReason_TIMEOUT_REASON_EXECUTION), "the floor is inside the mark")

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	reason, ready, _, err := session.WaitTimeoutDeadline(ctx, nonce, time.Now())

	require.NoError(t, err)
	require.True(t, ready)
	require.Equal(t, types.TimeoutReason_TIMEOUT_REASON_EXECUTION, reason)
}

// Test flow:
//  1. Confirm a nonce on the header clock with a one hour window.
//  2. Wait for the deadline under a one second context.
//  3. Assert the wait ends with that context, not ready, without spinning.
func TestAHeaderClockWaitSleepsToItsDeadlineWithoutSpinning(t *testing.T) {
	session, nonce, headers := headerClockStarted(t, 3600)
	_, deadline := session.TimeoutDeadline(nonce, time.Now())
	require.True(t, deadline.After(time.Now()))
	headers.reads.Store(0)

	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	_, ready, _, err := session.WaitTimeoutDeadline(ctx, nonce, time.Now())

	require.False(t, ready)
	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.Less(t, headers.reads.Load(), int32(200), "one pass per wake, not a spin")
}
