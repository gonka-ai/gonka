package registry

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"devshard/cmd/gateway/quorum"
	"devshard/cmd/gateway/timeouts"
	"devshard/host"
	"devshard/internal/testutil"
	"devshard/state"
	"devshard/types"
	"devshard/user"
)

// rejectingVoter serves requests and refuses every timeout it is asked to sign.
type rejectingVoter struct {
	user.HostClient
	slot uint32
}

func (v rejectingVoter) VerifyTimeout(context.Context, uint64, types.TimeoutReason, *host.InferencePayload, []types.Diff, host.TimeoutArtifacts) (bool, []byte, uint32, []*types.DevshardTx, string, error) {
	return false, nil, v.slot, nil, "refused", nil
}

// erroringVoter serves requests but returns an error from every VerifyTimeout call, so the
// vote collection fails and the refusal ladder accumulates failures.
type erroringVoter struct {
	user.HostClient
	slot uint32
}

func (v erroringVoter) VerifyTimeout(context.Context, uint64, types.TimeoutReason, *host.InferencePayload, []types.Diff, host.TimeoutArtifacts) (bool, []byte, uint32, []*types.DevshardTx, string, error) {
	return false, nil, v.slot, nil, "", fmt.Errorf("verifier unavailable")
}

func (v erroringVoter) VerifyErrorMiss(context.Context, uint64, []types.Diff, host.TimeoutArtifacts) (bool, []byte, uint32, []*types.DevshardTx, string, error) {
	return false, nil, 0, nil, "not asked", nil
}

func (v rejectingVoter) VerifyErrorMiss(context.Context, uint64, []types.Diff, host.TimeoutArtifacts) (bool, []byte, uint32, []*types.DevshardTx, string, error) {
	return false, nil, 0, nil, "not asked", nil
}

func scheduledVotingEscrow(t *testing.T, client func(acceptingVoter) user.HostClient) (longResponseEscrow, *timeouts.Schedule) {
	t.Helper()
	escrow := newVotingEscrow(t, client)
	clock := fixedClock()
	schedule := timeouts.New(timeouts.Config{Limit: func() int { return 4 }, DriveEvery: time.Second, Now: clock})
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		schedule.Stop(ctx)
	})
	escrow.registry = New(Deps{
		ServingSessions: func(context.Context, string) (EscrowSession, error) { return escrow.handle, nil },
		Now:             clock,
		Timeouts:        schedule,
		DriveEvery:      time.Second,
	})
	escrow.registry.ShareChainMaxNonce(1_700)
	require.NoError(t, escrow.registry.Add(context.Background(), longResponseEscrowID, "llama"))
	return escrow, schedule
}

func raisePastExecutionMark(t *testing.T, escrow longResponseEscrow) {
	t.Helper()
	height, _, known := escrow.machine.HeightSyncFloorAsOf(escrow.machine.LatestNonce() + 1)
	require.True(t, known)
	raiseFloor(t, escrow, height+uint64(escrow.machine.Config().ExecutionTimeout)+60)
}

func inferenceStatus(t *testing.T, escrow longResponseEscrow, nonce uint64) types.InferenceStatus {
	t.Helper()
	record, tracked := escrow.machine.GetInference(nonce)
	require.True(t, tracked)
	return record.Status
}

// Test flow:
//  1. Confirm a nonce on a session whose sink is the schedule, while the floor is still inside the execution mark.
//  2. Assert the record stays started.
//  3. Raise the floor past the mark and assert the schedule posts the vote.
func TestAConfirmedNonceWaitsForItsMarkThenPosts(t *testing.T) {
	escrow, _ := scheduledVotingEscrow(t, func(voter acceptingVoter) user.HostClient { return voter })
	nonce := startedConfirmedAt(t, escrow, time.Now().Unix(), false)

	require.Equal(t, types.StatusStarted, inferenceStatus(t, escrow, nonce))
	check := escrow.session.TimeoutReady(context.Background(), nonce, types.TimeoutReason_TIMEOUT_REASON_EXECUTION)
	require.True(t, check.AwaitFloor, "a vote inside its mark is not posted")
	require.Equal(t, types.StatusStarted, inferenceStatus(t, escrow, nonce))

	raisePastExecutionMark(t, escrow)
	require.Eventually(t, func() bool {
		return inferenceStatus(t, escrow, nonce) == types.StatusTimedOut
	}, 20*time.Second, 10*time.Millisecond, "the vote posts when the floor reaches its mark")
}

// Test flow:
//  1. Confirm a nonce past its mark on hosts that refuse every timeout.
//  2. Run the execution vote twice.
//  3. Assert the first retry waits one tick and the second waits two, and the record stays started.
func TestARefusedVerifierRetriesWithTheBackoff(t *testing.T) {
	escrow, _ := scheduledVotingEscrow(t, func(voter acceptingVoter) user.HostClient {
		return rejectingVoter{HostClient: voter.HostClient, slot: voter.slot}
	})
	nonce := startedTwoHoursAgo(t, escrow)
	run := escrow.registry.ExecutionRun(longResponseEscrowID, nonce, nil)
	now := fixedClock()()

	first := run(context.Background())
	require.Equal(t, timeouts.Retry, first.Outcome)
	require.Equal(t, now.Add(executionRetryTick), first.RetryAt)
	second := run(context.Background())
	require.Equal(t, timeouts.Retry, second.Outcome)
	require.Equal(t, now.Add(2*executionRetryTick), second.RetryAt)
	require.Equal(t, types.StatusStarted, inferenceStatus(t, escrow, nonce), "an undecided nonce is retried, not closed")
}

// Test flow:
//  1. Start a nonce no round can vote.
//  2. Run the execution vote twice.
//  3. Assert both runs are finished, neither asks for a retry, and the record stays started.
func TestAnUnvoteableNonceIsNotRetried(t *testing.T) {
	escrow := newUnvoteableEscrow(t)
	_, unvoteable := startMixedNonces(t, escrow)
	nonce := unvoteable[0]
	run := escrow.registry.ExecutionRun(longResponseEscrowID, nonce, nil)

	first := run(context.Background())
	second := run(context.Background())

	require.Equal(t, timeouts.Done, first.Outcome)
	require.False(t, first.Applied)
	require.Equal(t, timeouts.Done, second.Outcome)
	require.False(t, second.Applied)
	require.Equal(t, types.StatusStarted, inferenceStatus(t, escrow, nonce))
}

// Test flow:
//  1. Confirm a nonce past its mark before the session has a sink, then open the lane by publishing the escrow.
//  2. Assert the open registers the nonce and the schedule posts it at the mark the floor has already reached.
func TestSessionOpenRegistersARecoveredNonceAndPostsItAtItsMark(t *testing.T) {
	escrow := newVotingEscrow(t, func(voter acceptingVoter) user.HostClient { return voter })
	nonce := startedTwoHoursAgo(t, escrow)
	schedule := timeouts.New(timeouts.Config{Limit: func() int { return 4 }, DriveEvery: time.Second})
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		schedule.Stop(ctx)
	})
	escrow.registry = New(Deps{
		ServingSessions: func(context.Context, string) (EscrowSession, error) { return escrow.handle, nil },
		Now:             fixedClock(),
		Timeouts:        schedule,
		DriveEvery:      time.Second,
	})
	escrow.registry.ShareChainMaxNonce(1_700)

	require.NoError(t, escrow.registry.Add(context.Background(), longResponseEscrowID, "llama"))

	require.Eventually(t, func() bool {
		return inferenceStatus(t, escrow, nonce) == types.StatusTimedOut
	}, 20*time.Second, 10*time.Millisecond, "session open registers the recovered nonce and it posts at its mark")
}

// Test flow:
//  1. Confirm a voteable nonce whose mark is still ahead, then publish the escrow on a registry whose schedule is open.
//  2. Assert the escrow is busy when Add returns, so retirement cannot close the session ahead of the vote.
func TestARecoveredStartedRecordHoldsTheEscrow(t *testing.T) {
	escrow := newVotingEscrow(t, func(voter acceptingVoter) user.HostClient { return voter })
	nonce := startedConfirmedAt(t, escrow, time.Now().Unix(), false)
	schedule := timeouts.New(timeouts.Config{Limit: func() int { return 4 }, DriveEvery: time.Second})
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		schedule.Stop(ctx)
	})
	escrow.registry = New(Deps{
		ServingSessions: func(context.Context, string) (EscrowSession, error) { return escrow.handle, nil },
		Now:             fixedClock(),
		Timeouts:        schedule,
		DriveEvery:      time.Second,
	})
	escrow.registry.ShareChainMaxNonce(1_700)

	require.NoError(t, escrow.registry.Add(context.Background(), longResponseEscrowID, "llama"))

	require.True(t, escrow.registry.IsBusy(longResponseEscrowID), "a recovered vote holds the escrow before Add returns")
	require.NoError(t, escrow.registry.Retire(longResponseEscrowID))
	require.True(t, escrow.registry.IsBusy(longResponseEscrowID), "retirement waits while the recovered vote is untried")
	require.Equal(t, types.StatusStarted, inferenceStatus(t, escrow, nonce))
}

// Test flow:
//  1. Claim a nonce, then confirm it and raise the floor past its mark.
//  2. Assert the vote is not posted while the claim is held.
//  3. Release the claim and assert the vote posts.
func TestAClaimedNonceIsNotPostedUntilItsRaceReleasesIt(t *testing.T) {
	escrow, schedule := scheduledVotingEscrow(t, func(voter acceptingVoter) user.HostClient { return voter })
	baseHeight, _, known := escrow.machine.HeightSyncFloorAsOf(escrow.machine.LatestNonce() + 1)
	require.True(t, known)
	prepared, err := escrow.session.PrepareInferenceFn(func(user.HostBinding) (user.InferenceParams, bool, context.Context, error) {
		return user.InferenceParams{Model: "llama", Prompt: testutil.TestPrompt, InputLength: 100, MaxTokens: testutil.TestMaxTokens, StartedAt: 1000}, false, nil, nil
	})
	require.NoError(t, err)
	nonce := prepared.Nonce()
	release := schedule.Claim(longResponseEscrowID, nonce)
	record, tracked := escrow.machine.GetInference(nonce)
	require.True(t, tracked)
	confirmedAt := time.Now().Add(-2 * time.Hour).Unix()
	stamp := testutil.ReceiptStamp{Height: record.StartedAtHeight, Hash: []byte{0xaa}}
	signature := testutil.SignExecutorReceipt(t, escrow.signers[record.ExecutorSlot], longResponseEscrowID, nonce, record.PromptHash, record.Model, record.InputLength, record.MaxTokens, stamp)
	require.NoError(t, escrow.session.ProcessResponse(prepared.HostIdx(), &host.HostResponse{
		Nonce: nonce, Receipt: signature, ConfirmedAt: confirmedAt, ObservedHeight: stamp.Height, ObservedBlockHash: stamp.Hash,
	}, nonce))
	require.NoError(t, escrow.session.SendPendingDiff(context.Background()))
	raiseFloor(t, escrow, baseHeight+uint64(time.Now().Unix()-confirmedAt))

	require.Equal(t, types.StatusStarted, inferenceStatus(t, escrow, nonce))
	require.Never(t, func() bool {
		return inferenceStatus(t, escrow, nonce) == types.StatusTimedOut
	}, 50*time.Millisecond, 5*time.Millisecond, "a claimed nonce is not posted")
	release()
	require.Eventually(t, func() bool {
		return inferenceStatus(t, escrow, nonce) == types.StatusTimedOut
	}, 20*time.Second, 10*time.Millisecond, "the vote posts once the race releases its claim")
}

// Test flow:
//  1. Register an execution vote the floor has not reached, so the lane holds the escrow before the vote is tried.
//  2. Assert the escrow is busy and that hold is not a request.
//  3. Retire it and assert the session stays open, then let the vote run and assert the session closes.
func TestAnUntriedVoteHoldsTheEscrowUntilItIsTried(t *testing.T) {
	session := newFakeSession("participant-a")
	session.setPhase(types.PhaseActive)
	schedule := timeouts.New(timeouts.Config{Limit: func() int { return 4 }})
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		schedule.Stop(ctx)
	})
	registry := New(Deps{
		ServingSessions: newSessions(map[string]*fakeSession{"1": session}).open,
		Membership:      newRecordingMembership(),
		Now:             fixedClock(),
		Timeouts:        schedule,
	})
	registry.ShareChainMaxNonce(1_700)
	require.NoError(t, registry.Add(context.Background(), "1", "qwen"))
	schedule.Open("1", timeouts.Lane{Hold: func() (func(), bool) {
		_, release, ok := registry.holdForSweep("1")
		return release, ok
	}})
	require.True(t, schedule.Register(timeouts.Action{
		EscrowID: "1",
		Nonce:    7,
		Kind:     types.TimeoutReason_TIMEOUT_REASON_EXECUTION,
		MarkMs:   1_000_000,
		Run: func(context.Context) timeouts.Result {
			return timeouts.Result{Outcome: timeouts.Done, Applied: true}
		},
	}))

	require.Eventually(t, func() bool { return registry.IsBusy("1") }, 2*time.Second, time.Millisecond, "an untried vote makes the escrow busy")
	routable, ok := registry.Routable("1")
	require.True(t, ok)
	require.Zero(t, routable.ActiveUsers, "the hold is not a request")
	require.NoError(t, registry.Retire("1"))
	require.Zero(t, session.closeCalls.Load(), "retirement waits until the vote is tried")

	schedule.FloorMoved("1", 1_000_000)
	require.Eventually(t, func() bool { return session.closeCalls.Load() == 1 }, 2*time.Second, time.Millisecond, "the session closes once the vote is tried")
}

// Test flow:
//  1. Confirm an unvoteable nonce, then publish the escrow on a registry whose schedule is open.
//  2. Assert the escrow stays idle and the record stays started, so the nonce was not queued for its mark.
func TestAnUnvoteableStartedRecordIsNotScheduled(t *testing.T) {
	escrow := newUnvoteableEscrow(t)
	group := escrow.machine.SnapshotStateNoInferences().Group
	threshold := escrow.machine.VoteThreshold()
	var nonce uint64
	for range group {
		next := escrow.machine.LatestNonce() + 1
		if quorum.Voteable(group, threshold, next) {
			_, err := escrow.session.SendInference(context.Background(), user.InferenceParams{
				Model: "llama", Prompt: testutil.TestPrompt, InputLength: 100, MaxTokens: testutil.TestMaxTokens, StartedAt: 1000,
			})
			require.NoError(t, err)
			require.NoError(t, escrow.session.SendPendingDiff(context.Background()))
			continue
		}
		nonce = startedConfirmedAt(t, escrow, time.Now().Unix(), false)
		break
	}
	require.NotZero(t, nonce)
	require.False(t, quorum.Voteable(group, threshold, nonce))
	schedule := timeouts.New(timeouts.Config{Limit: func() int { return 4 }, DriveEvery: time.Second})
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		schedule.Stop(ctx)
	})
	escrow.registry = New(Deps{
		ServingSessions: func(context.Context, string) (EscrowSession, error) { return escrow.handle, nil },
		Now:             fixedClock(),
		Timeouts:        schedule,
		DriveEvery:      time.Second,
	})
	escrow.registry.ShareChainMaxNonce(1_700)

	require.NoError(t, escrow.registry.Add(context.Background(), longResponseEscrowID, "llama"))

	require.Never(t, func() bool { return escrow.registry.IsBusy(longResponseEscrowID) }, 300*time.Millisecond, 5*time.Millisecond, "an unvoteable nonce does not hold the escrow")
	require.Equal(t, types.StatusStarted, inferenceStatus(t, escrow, nonce))
}

// Test flow:
//  1. Confirm a nonce past its mark on a session that is not published.
//  2. Sweep before finalize, which rehydrates the session onto the schedule and flushes it.
//  3. Assert the vote was posted before finalize returned.
func TestARehydratedSessionsStartedRecordIsFlushedBeforeFinalize(t *testing.T) {
	escrow := newVotingEscrow(t, func(voter acceptingVoter) user.HostClient { return voter })
	nonce := startedTwoHoursAgo(t, escrow)
	schedule := timeouts.New(timeouts.Config{Limit: func() int { return 4 }, DriveEvery: time.Second})
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		schedule.Stop(ctx)
	})
	escrow.registry = New(Deps{
		ServingSessions: func(context.Context, string) (EscrowSession, error) { return escrow.handle, nil },
		Now:             fixedClock(),
		Timeouts:        schedule,
		DriveEvery:      time.Second,
	})
	escrow.registry.ShareChainMaxNonce(1_700)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	_, _, _, err := escrow.registry.SweepBeforeFinalize(ctx, longResponseEscrowID, 4)

	require.NoError(t, err)
	require.Equal(t, types.StatusTimedOut, inferenceStatus(t, escrow, nonce), "the rehydrated session's started record is flushed before finalize")
}

// Test flow:
//  1. Ask an execution run and a refusal run for an escrow that has no published session.
//  2. Cancel the context and ask again.
//  3. Assert both wait, so the vote stays registered until the session is published or the check is run again.
func TestAVoteWaitsWhileItsSessionIsNotPublished(t *testing.T) {
	registry := New(Deps{Now: fixedClock(), DriveEvery: time.Second})
	execution := registry.ExecutionRun("not-published", 7, nil)
	refusal := registry.RefusalRun("not-published", 7, []byte("prompt"), false, unknownMarkMs, nil)

	for _, run := range []func(context.Context) timeouts.Result{execution, refusal} {
		result := run(context.Background())
		require.Equal(t, timeouts.Wait, result.Outcome)
		require.Equal(t, fixedClock()().Add(time.Second), result.RetryAt)

		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		cancelled := run(ctx)
		require.Equal(t, timeouts.Wait, cancelled.Outcome)
	}
}

// pendingNonce sends an inference the host never confirms, leaving a StatusPending record
// the refusal vote can challenge.
func pendingNonce(t *testing.T, escrow longResponseEscrow) uint64 {
	t.Helper()
	prepared, err := escrow.session.PrepareInferenceFn(func(user.HostBinding) (user.InferenceParams, bool, context.Context, error) {
		return user.InferenceParams{Model: "llama", Prompt: testutil.TestPrompt, InputLength: 100, MaxTokens: testutil.TestMaxTokens, StartedAt: 1000}, false, nil, nil
	})
	require.NoError(t, err)
	nonce := prepared.Nonce()
	require.NoError(t, escrow.session.SendPendingDiff(context.Background()))
	record, tracked := escrow.machine.GetInference(nonce)
	require.True(t, tracked)
	require.Equal(t, types.StatusPending, record.Status, "the fixture must leave the nonce pending")
	return nonce
}

// raisePastRefusalMark lifts the floor past the pending nonce's refusal deadline so the vote is due.
func raisePastRefusalMark(t *testing.T, escrow longResponseEscrow) {
	t.Helper()
	height, _, known := escrow.machine.HeightSyncFloorAsOf(escrow.machine.LatestNonce() + 1)
	require.True(t, known)
	raiseFloor(t, escrow, height+uint64(escrow.machine.Config().RefusalTimeout)+60)
}

// Test flow:
//  1. Publish an escrow whose verifiers error on every timeout, and start a pending nonce.
//  2. Raise the floor past the refusal deadline so the vote is due, and run the refusal vote
//     refusalGiveUpAfter times so the ladder exhausts below the proof mark.
//  3. Assert the last run chains a successor at the proof-close mark instead of giving up.
func TestARefusalChainsAProofCloseSuccessorWhenTheLadderRunsOutBeforeTheFloor(t *testing.T) {
	escrow, schedule := scheduledVotingEscrow(t, func(voter acceptingVoter) user.HostClient {
		return erroringVoter{HostClient: voter.HostClient, slot: voter.slot}
	})
	nonce := pendingNonce(t, escrow)
	raisePastRefusalMark(t, escrow)
	record, tracked := escrow.machine.GetInference(nonce)
	require.True(t, tracked)
	proofMark, err := state.RefusalProofMarkMs(&record, escrow.machine.Config())
	require.NoError(t, err)
	require.Greater(t, proofMark, unknownMarkMs)

	run := escrow.registry.RefusalRun(longResponseEscrowID, nonce, []byte("prompt"), false, proofMark, nil)
	for range refusalGiveUpAfter - 1 {
		result := run(context.Background())
		require.Equal(t, timeouts.Retry, result.Outcome, "the ladder retries while failures accumulate")
	}
	last := run(context.Background())
	require.Equal(t, timeouts.Done, last.Outcome, "the ladder gives up after refusalGiveUpAfter failures")
	require.NotNil(t, last.Next, "the run chains a successor at the proof-close mark")
	require.Equal(t, proofMark, last.Next.MarkMs, "the successor waits at the proof-close mark")
	require.Equal(t, types.TimeoutReason_TIMEOUT_REASON_REFUSED, last.Next.Kind)
	require.True(t, last.Next.HoldRetries, "the successor keeps the hold")
	require.Less(t, schedule.FloorMs(longResponseEscrowID), proofMark, "the floor is still below the proof-close mark")
}

// Test flow:
//  1. Publish an escrow whose verifiers error on every timeout, and start a pending nonce.
//  2. Raise the floor past the refusal deadline, and move the schedule floor past the proof-close mark.
//  3. Run the refusal vote refusalGiveUpAfter times.
//  4. Assert the last run gives up without chaining, because the floor is already past the proof mark.
func TestARefusalGivesUpWhenTheFloorIsAlreadyPastTheProofCloseMark(t *testing.T) {
	escrow, schedule := scheduledVotingEscrow(t, func(voter acceptingVoter) user.HostClient {
		return erroringVoter{HostClient: voter.HostClient, slot: voter.slot}
	})
	nonce := pendingNonce(t, escrow)
	raisePastRefusalMark(t, escrow)
	record, tracked := escrow.machine.GetInference(nonce)
	require.True(t, tracked)
	proofMark, err := state.RefusalProofMarkMs(&record, escrow.machine.Config())
	require.NoError(t, err)
	schedule.FloorMoved(longResponseEscrowID, proofMark)

	run := escrow.registry.RefusalRun(longResponseEscrowID, nonce, []byte("prompt"), false, proofMark, nil)
	for range refusalGiveUpAfter - 1 {
		result := run(context.Background())
		require.Equal(t, timeouts.Retry, result.Outcome)
	}
	last := run(context.Background())
	require.Equal(t, timeouts.Done, last.Outcome)
	require.Nil(t, last.Next, "the run gives up when the floor is already past the proof-close mark")
}

// Test flow:
//  1. Publish an escrow whose verifiers error on every timeout, start a pending nonce, and raise the floor past its refusal deadline.
//  2. Run the refusal vote until the ladder runs out below the proof-close mark and chains a successor, counting the calls of its done callback.
//  3. Move the schedule floor to the proof-close mark and run the successor until it gives up.
//  4. Assert done was not called before the successor gave up, and was called once when it did.
func TestAChainedRefusalIsDoneOnlyWhenItsSuccessorGivesUp(t *testing.T) {
	escrow, schedule := scheduledVotingEscrow(t, func(voter acceptingVoter) user.HostClient {
		return erroringVoter{HostClient: voter.HostClient, slot: voter.slot}
	})
	nonce := pendingNonce(t, escrow)
	raisePastRefusalMark(t, escrow)
	record, tracked := escrow.machine.GetInference(nonce)
	require.True(t, tracked)
	proofMark, err := state.RefusalProofMarkMs(&record, escrow.machine.Config())
	require.NoError(t, err)
	doneCalls := 0
	run := escrow.registry.RefusalRun(longResponseEscrowID, nonce, []byte("prompt"), false, proofMark, func() { doneCalls++ })

	for range refusalGiveUpAfter - 1 {
		require.Equal(t, timeouts.Retry, run(context.Background()).Outcome)
	}
	chained := run(context.Background())
	require.NotNil(t, chained.Next, "the ladder chains a successor below the proof-close mark")
	require.Zero(t, doneCalls, "a run that chains a successor is not done")

	schedule.FloorMoved(longResponseEscrowID, proofMark)
	successor := chained.Next.Run
	for range refusalGiveUpAfter - 1 {
		require.Equal(t, timeouts.Retry, successor(context.Background()).Outcome)
		require.Zero(t, doneCalls, "a successor still retrying is not done")
	}
	last := successor(context.Background())
	require.Equal(t, timeouts.Done, last.Outcome, "the successor gives up at the proof-close mark")
	require.Nil(t, last.Next, "the successor does not chain again once the floor is at the proof-close mark")
	require.Equal(t, 1, doneCalls, "the chain is done once, when its successor gives up")
}

// Test flow:
//  1. Wrap a run that returns each outcome in notifyWhenDone with a counting done callback.
//  2. Call it under a live context, and the plain Done also under a cancelled one.
//  3. Assert done is called only for a Done without a successor under a live context.
func TestARefusalRunIsDoneOnlyOnADoneWithoutASuccessorUnderALiveContext(t *testing.T) {
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	testCases := []struct {
		name      string
		result    timeouts.Result
		ctx       context.Context
		doneCalls int
	}{
		{name: "done", result: timeouts.Result{Outcome: timeouts.Done}, ctx: context.Background(), doneCalls: 1},
		{name: "applied", result: timeouts.Result{Outcome: timeouts.Done, Applied: true}, ctx: context.Background(), doneCalls: 1},
		{name: "done with a successor", result: timeouts.Result{Outcome: timeouts.Done, Next: &timeouts.Action{}}, ctx: context.Background(), doneCalls: 0},
		{name: "retry", result: timeouts.Result{Outcome: timeouts.Retry}, ctx: context.Background(), doneCalls: 0},
		{name: "wait", result: timeouts.Result{Outcome: timeouts.Wait}, ctx: context.Background(), doneCalls: 0},
		{name: "done under a cancelled context", result: timeouts.Result{Outcome: timeouts.Done}, ctx: cancelled, doneCalls: 0},
	}
	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			doneCalls := 0
			run := notifyWhenDone(func(context.Context) timeouts.Result { return testCase.result }, func() { doneCalls++ })

			run(testCase.ctx)

			require.Equal(t, testCase.doneCalls, doneCalls)
		})
	}
}
