package user

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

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

// Test flow:
//  1. Confirm a nonce on the header clock with a one second execution window and let it pass.
//  2. Keep the chain height still, so the floor stays inside the mark.
//  3. Wait under a one second context and assert the wait reads the header map a bounded number of times.
func TestAHeaderClockWaitForTheFloorDoesNotSpin(t *testing.T) {
	hosts := []*signing.Secp256k1Signer{testutil.MustGenerateKey(t), testutil.MustGenerateKey(t), testutil.MustGenerateKey(t)}
	config := testutil.DefaultConfig(len(hosts))
	config.HeightsyncTimeoutClock = true
	config.ExecutionTimeout = 1
	session, _, rig := armedSessionFor(t, testutil.MakeGroup(hosts), hosts, config, 1_000_000, 0)
	nonce := startedNonceAged(t, session, hosts, rig, 0)
	require.Eventually(t, func() bool {
		_, deadline := session.TimeoutDeadline(nonce, time.Now())
		return !time.Now().Before(deadline)
	}, 10*time.Second, 50*time.Millisecond, "the header deadline passes")
	require.True(t, session.awaitingFloor(nonce, types.TimeoutReason_TIMEOUT_REASON_EXECUTION), "the floor is inside the mark")
	headers := &countingHeaders{}
	session.StateMachine().SetHeaderTimes(headers)

	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	_, ready, _, err := session.WaitTimeoutDeadline(ctx, nonce, time.Now())

	require.False(t, ready)
	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.Less(t, headers.storedCalls.Load()+headers.calls.Load(), int32(200), "one pass per floor round, not a spin")
}
