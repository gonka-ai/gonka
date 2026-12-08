package user

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"devshard/heightsync"
	"devshard/host"
	"devshard/internal/statetest"
	"devshard/internal/testutil"
	"devshard/signing"
	"devshard/types"
)

// Test flow:
//  1. Ask TimeoutReady about a closed nonce, a nonce past the cap, and a record with no anchor.
//  2. Assert each is a skip, and none of them waits.
func TestTimeoutReadySkipsWhatCannotBeVoted(t *testing.T) {
	session, signers, _, rig := setupArmedSession(t, 3, 100000, 10)
	ctx := context.Background()
	nonce := prepareNonce(t, session)
	started := time.Now()

	rec, ok := session.StateMachine().GetInference(nonce)
	require.True(t, ok)
	exec := signers[rec.ExecutorSlot]
	require.NoError(t, session.ProcessResponse(int(rec.ExecutorSlot), &host.HostResponse{Mempool: []*types.DevshardTx{
		confirmTxFor(t, exec, nonce, &rec, time.Now().Unix()),
		finishTxFor(t, exec, nonce, rec.ExecutorSlot, testutil.TestResponseHash),
	}}, nonce))
	closed := session.TimeoutReady(ctx, nonce, types.TimeoutReason_TIMEOUT_REASON_REFUSED)
	require.Equal(t, TimeoutDetailNonceClosed, closed.Skipped.DetailReason)
	require.False(t, closed.Ready)

	capped, _, _, _ := setupArmedSession(t, 3, 100000, 10)
	cappedNonce := prepareNonce(t, capped)
	capped.SetChainMaxNonce(uint32(capped.Nonce()))
	capCheck := capped.TimeoutReady(ctx, cappedNonce, types.TimeoutReason_TIMEOUT_REASON_REFUSED)
	require.Equal(t, TimeoutDetailNonceCapReached, capCheck.Skipped.DetailReason)

	unarmed, _, _, _ := setupArmedSession(t, 3, 100000, 10)
	unarmedNonce := prepareNonce(t, unarmed)
	sm := unarmed.StateMachine()
	st := sm.ExportState()
	// Unarmed under either clock: no wall anchor, no stamp, no carried time.
	st.Inferences[unarmedNonce].StartedAt = 0
	st.Inferences[unarmedNonce].StartedAtHeight = 0
	st.Inferences[unarmedNonce].StartedAtBlockHash = nil
	st.Inferences[unarmedNonce].StartedAtTimeMs = 0
	floor, err := heightsync.FloorIndexFromProto(heightsync.FloorConfig{}, sm.ExportHeightSyncFloor())
	require.NoError(t, err)
	require.NoError(t, sm.RestoreStateWithFloor(st, floor))
	unarmedCheck := unarmed.TimeoutReady(ctx, unarmedNonce, types.TimeoutReason_TIMEOUT_REASON_REFUSED)
	require.Equal(t, TimeoutDetailNotArmed, unarmedCheck.Skipped.DetailReason)

	require.Less(t, time.Since(started), time.Second, "a skip does not sleep")
	_ = rig
}

// Test flow:
//  1. Queue a finish for a nonce whose deadline is still ahead.
//  2. Ask TimeoutReady.
//  3. Assert the finish was published and the vote is skipped.
func TestTimeoutReadyPublishesAQueuedFinishAndSkips(t *testing.T) {
	session, signers, _, rig := setupArmedSession(t, 3, 100000, 10)
	params := InferenceParams{
		Model: "llama", Prompt: testutil.TestPrompt,
		InputLength: 100, MaxTokens: testutil.TestMaxTokens, StartedAt: 1000,
	}
	prepared, err := session.PrepareInference(context.Background(), params)
	require.NoError(t, err)
	rig.raise(t, session, 100_000)
	nonce := prepared.Nonce()
	rec, ok := session.StateMachine().Inference(nonce)
	require.True(t, ok)
	exec := signers[rec.ExecutorSlot]
	require.NoError(t, session.ProcessResponse(int(rec.ExecutorSlot), &host.HostResponse{Mempool: []*types.DevshardTx{
		confirmTxFor(t, exec, nonce, rec, time.Now().Unix()),
		finishTxFor(t, exec, nonce, rec.ExecutorSlot, testutil.TestResponseHash),
	}}, nonce))
	require.Equal(t, types.StatusPending, session.StateMachine().SnapshotState().Inferences[nonce].Status,
		"the finish is queued, not applied yet")

	check := session.TimeoutReady(context.Background(), nonce, types.TimeoutReason_TIMEOUT_REASON_EXECUTION)

	require.Equal(t, TimeoutDetailNonceClosed, check.Skipped.DetailReason)
	require.Equal(t, types.StatusFinished, session.StateMachine().SnapshotState().Inferences[nonce].Status)
}

// Test flow:
//  1. Queue a confirm for a pending nonce.
//  2. Ask TimeoutReady for a refusal.
//  3. Assert the confirm was published, the record started, and the refusal is a hand-off. The call does not sleep.
func TestTimeoutReadyPublishesAQueuedConfirmAndHandsOff(t *testing.T) {
	session, hosts, _, _ := setupArmedSession(t, 3, 100000, 10)
	nonce := prepareNonce(t, session)
	resp, _ := stampedReceiptResponse(t, session, hosts[executorOf(t, session, nonce)], nonce)
	require.True(t, session.confirmStartOnReceipt(nonce, resp))
	require.Equal(t, types.StatusPending, session.StateMachine().SnapshotState().Inferences[nonce].Status)

	started := time.Now()
	check := session.TimeoutReady(context.Background(), nonce, types.TimeoutReason_TIMEOUT_REASON_REFUSED)

	require.True(t, check.Handoff)
	require.Equal(t, TimeoutDetailConfirmedBeforeVote, check.Skipped.DetailReason)
	require.False(t, check.Ready)
	require.Equal(t, types.StatusStarted, session.StateMachine().SnapshotState().Inferences[nonce].Status)
	require.Less(t, time.Since(started), time.Second)
}

// Test flow:
//  1. On the header clock, ask TimeoutReady for a pending refusal whose start block is fresh.
//  2. Date the start block past the refusal window and ask for the deadline again.
//  3. Assert the record is ready without sleeping either time, and only the second deadline has passed.
func TestTimeoutReadyLeavesTheDueQuestionToTheDeadline(t *testing.T) {
	hosts := []*signing.Secp256k1Signer{testutil.MustGenerateKey(t), testutil.MustGenerateKey(t), testutil.MustGenerateKey(t)}
	config := testutil.DefaultConfig(len(hosts))
	config.HeightsyncTimeoutClock = true
	session, _, _ := armedSessionFor(t, testutil.MakeGroup(hosts), hosts, config, 100000, 10)
	nonce := prepareNonce(t, session)
	record, tracked := session.StateMachine().GetInference(nonce)
	require.True(t, tracked)
	headers := &countingHeaders{}
	headers.byHeight = map[uint64]int64{record.StartedAtHeight: time.Now().UnixMilli()}
	session.StateMachine().SetHeaderTimes(headers)

	started := time.Now()
	early := session.TimeoutReady(context.Background(), nonce, types.TimeoutReason_TIMEOUT_REASON_REFUSED)
	_, earlyDeadline := session.TimeoutDeadline(nonce, time.Now())
	require.True(t, early.Ready)
	require.True(t, earlyDeadline.After(time.Now()), "the start block is inside the window")
	require.Less(t, time.Since(started), time.Second, "asking does not sleep")

	window := time.Duration(config.RefusalTimeout) * time.Second
	headers.byHeight = map[uint64]int64{record.StartedAtHeight: time.Now().Add(-window - time.Second).UnixMilli()}
	_, dueDeadline := session.TimeoutDeadline(nonce, time.Now())
	require.False(t, dueDeadline.After(time.Now()), "the start block is past the window")
}

// Test flow:
//  1. Cancel the context of a refusal whose floor has not reached the mark, and of one whose floor has.
//  2. Ask the sleeping wait for each.
//  3. Assert the early one stops, and the one already due is ready to vote.
func TestACancelledWaitStillVotesOnceTheFloorHasReachedTheMark(t *testing.T) {
	hosts := []*signing.Secp256k1Signer{testutil.MustGenerateKey(t), testutil.MustGenerateKey(t), testutil.MustGenerateKey(t)}
	config := testutil.DefaultConfig(len(hosts))
	config.HeightsyncTimeoutClock = true
	session, _, rig := armedSessionFor(t, testutil.MakeGroup(hosts), hosts, config, 100000, 10)
	nonce := prepareNonce(t, session)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	_, earlyReady, _, earlyErr := session.WaitTimeoutDeadline(ctx, nonce, time.Now())
	require.False(t, earlyReady)
	require.ErrorIs(t, earlyErr, context.Canceled)

	statetest.ArmRefusalDue(t, session.StateMachine(), nonce)
	// The gateway deadline reads the map at the start height; the armed claim
	// is height 1, hash 0x01, at HeightClockBlockMs.
	require.NoError(t, rig.gateway.Seed(1, []byte{0x01}, testutil.HeightClockBlockMs))
	_, dueReady, dueSkipped, dueErr := session.WaitTimeoutDeadline(ctx, nonce, time.Now())
	require.True(t, dueReady)
	require.NoError(t, dueErr)
	require.Empty(t, dueSkipped.DetailReason)
}

func executorOf(t *testing.T, session *Session, nonce uint64) int {
	t.Helper()
	rec, ok := session.StateMachine().GetInference(nonce)
	require.True(t, ok)
	return int(rec.ExecutorSlot)
}
