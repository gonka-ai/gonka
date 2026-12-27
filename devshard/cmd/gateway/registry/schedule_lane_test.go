package registry

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"testing/synctest"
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
	return scheduledVotingEscrowConfigured(t, client, nil)
}

func scheduledVotingEscrowConfigured(t *testing.T, client func(acceptingVoter) user.HostClient, configure func(*types.SessionConfig)) (longResponseEscrow, *timeouts.Schedule) {
	t.Helper()
	escrow := buildVotingEscrow(t, client, configure)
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

type gatedVoter struct {
	acceptingVoter
	recordRequest func(nonce uint64)
	gate          <-chan struct{}
}

func (v gatedVoter) VerifyTimeout(ctx context.Context, inferenceID uint64, reason types.TimeoutReason, payload *host.InferencePayload, diffs []types.Diff, artifacts host.TimeoutArtifacts) (bool, []byte, uint32, []*types.DevshardTx, string, error) {
	v.recordRequest(inferenceID)
	select {
	case <-v.gate:
	case <-ctx.Done():
		return false, nil, v.slot, nil, ctx.Err().Error(), ctx.Err()
	}
	return v.acceptingVoter.VerifyTimeout(ctx, inferenceID, reason, payload, diffs, artifacts)
}

// Test flow:
//  1. On a schedule whose clock stands still and whose limit of four gives one escrow two votes, confirm two nonces of one escrow past their marks, with hosts that do not answer yet.
//  2. Assert the hosts are asked about both, though neither vote has ended.
//  3. Let the hosts answer and assert both are posted.
func TestVotesOfOneEscrowRunSideBySide(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const concurrentVotes = 2
		var askedNonces sync.Map
		gate := newVoteGate()
		defer gate.open()
		escrow, _ := scheduledVotingEscrow(t, func(voter acceptingVoter) user.HostClient {
			return gatedVoter{acceptingVoter: voter, gate: gate.released, recordRequest: func(nonce uint64) {
				askedNonces.Store(nonce, true)
			}}
		})
		nonces := make([]uint64, 0, concurrentVotes)
		for range concurrentVotes {
			nonces = append(nonces, startedTwoHoursAgo(t, escrow))
		}

		synctest.Wait()
		for _, nonce := range nonces {
			_, asked := askedNonces.Load(nonce)
			require.True(t, asked, "the vote on nonce %d waits for another vote to end", nonce)
			require.Equal(t, types.StatusStarted, inferenceStatus(t, escrow, nonce))
		}
		gate.open()
		synctest.Wait()
		for _, nonce := range nonces {
			require.Equal(t, types.StatusTimedOut, inferenceStatus(t, escrow, nonce), "the vote on nonce %d is not posted", nonce)
		}
	})
}

// Test flow:
//  1. On the wall clock, confirm a nonce now and raise the floor past its execution mark.
//  2. Assert the schedule posts nothing while the wall deadline is ahead.
func TestAFloorPastTheMarkDoesNotPostAVoteInsideItsWallDeadline(t *testing.T) {
	escrow, _ := scheduledVotingEscrow(t, func(voter acceptingVoter) user.HostClient { return voter })
	nonce := startedConfirmedAt(t, escrow, time.Now().Unix(), false)

	raisePastExecutionMark(t, escrow)

	require.Never(t, func() bool {
		return inferenceStatus(t, escrow, nonce) == types.StatusTimedOut
	}, 2*time.Second, 50*time.Millisecond, "the wall deadline is ahead")
}

// Test flow:
//  1. On the wall clock, confirm a nonce two hours ago and leave the floor inside its execution mark.
//  2. Assert the schedule posts the vote without waiting for the floor.
func TestAVotePastItsWallDeadlineIsPostedWithoutWaitingForTheFloor(t *testing.T) {
	escrow, _ := scheduledVotingEscrow(t, func(voter acceptingVoter) user.HostClient { return voter })

	nonce := confirmOnTheCurrentFloor(t, escrow, time.Now().Add(-2*time.Hour).Unix(), false)
	require.Error(t, escrow.machine.TimeoutDue(nonce, types.TimeoutReason_TIMEOUT_REASON_EXECUTION), "the floor is inside the mark")

	require.Eventually(t, func() bool {
		return inferenceStatus(t, escrow, nonce) == types.StatusTimedOut
	}, 20*time.Second, 10*time.Millisecond, "the vote posts on the wall deadline")
}

// Test flow:
//  1. Claim a nonce, then confirm it past its mark on hosts that refuse every timeout, so the schedule does not post the vote.
//  2. Run the execution vote twice.
//  3. Assert the first retry waits one tick and the second waits two, and the record stays started.
func TestARefusedVerifierRetriesWithTheBackoff(t *testing.T) {
	escrow, schedule := scheduledVotingEscrow(t, func(voter acceptingVoter) user.HostClient {
		return rejectingVoter{HostClient: voter.HostClient, slot: voter.slot}
	})
	nonce := startedTwoHoursAgoClaimed(t, escrow, schedule)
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
	stamp := testutil.ReceiptStamp{Height: record.StartedAtHeight, Hash: []byte{0xaa}, TimeMs: int64(record.StartedAtHeight) * testutil.HeightClockBlockMs, StartedAt: record.StartedAt, ConfirmedAt: confirmedAt}
	signature := testutil.SignExecutorReceipt(t, escrow.signers[record.ExecutorSlot], longResponseEscrowID, nonce, record.PromptHash, record.Model, record.InputLength, record.MaxTokens, stamp)
	require.NoError(t, escrow.session.ProcessResponse(prepared.HostIdx(), &host.HostResponse{
		Nonce: nonce, Receipt: signature, ConfirmedAt: confirmedAt, ObservedHeight: stamp.Height, ObservedBlockHash: stamp.Hash, ObservedTimeMs: stamp.TimeMs,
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
	refusal := registry.RefusalRun("not-published", 7, []byte("prompt"), false, nil)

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
//  1. Publish an escrow whose verifiers error on every timeout, and start a pending nonce. A SessionHead that accepts the connection and never answers is one of these rounds: the verifier returns its query deadline and collects no vote.
//  2. Raise the floor past the refusal deadline so the vote is due, leave the schedule floor below the proof-close mark, and run the refusal vote voteRoundLimit times.
//  3. Assert the last run chains a successor at the proof-close mark. Past that mark the verifier votes yes without contacting the executor.
func TestARefusalChainsAProofCloseSuccessorWhenRoundsCollectNoVotes(t *testing.T) {
	escrow, schedule := scheduledVotingEscrow(t, func(voter acceptingVoter) user.HostClient {
		return erroringVoter{HostClient: voter.HostClient, slot: voter.slot}
	})
	nonce := pendingNonce(t, escrow)
	raisePastRefusalMark(t, escrow)
	record, tracked := escrow.machine.GetInference(nonce)
	require.True(t, tracked)
	proofMark, err := state.RefusalProofMarkMs(&record, escrow.machine.Config())
	require.NoError(t, err)
	require.Less(t, schedule.FloorMs(longResponseEscrowID), proofMark, "the floor is still below the proof-close mark")

	run := escrow.registry.RefusalRun(longResponseEscrowID, nonce, []byte("prompt"), false, nil)
	for range voteRoundLimit - 1 {
		result := run(context.Background())
		require.Equal(t, timeouts.Retry, result.Outcome, "the ladder retries while failures accumulate")
	}
	last := run(context.Background())

	require.Equal(t, timeouts.Done, last.Outcome, "the ladder stops after voteRoundLimit failures")
	require.NotNil(t, last.Next, "the run chains a successor at the proof-close mark")
	require.Equal(t, proofMark, last.Next.MarkMs)
	require.Equal(t, types.TimeoutReason_TIMEOUT_REASON_REFUSED, last.Next.Kind)
	require.True(t, last.Next.HoldRetries, "the successor keeps the hold")
}

// Test flow:
//  1. Publish an escrow whose verifiers error on every timeout, and start a pending nonce.
//  2. Raise the floor past the refusal deadline, and move the schedule floor to the proof-close mark.
//  3. Run the refusal vote voteRoundLimit times.
//  4. Assert the last run gives up without chaining, because the floor is already at the proof mark.
func TestARefusalGivesUpWhenTheFloorIsAlreadyAtTheProofCloseMark(t *testing.T) {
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

	run := escrow.registry.RefusalRun(longResponseEscrowID, nonce, []byte("prompt"), false, nil)
	for range voteRoundLimit - 1 {
		result := run(context.Background())
		require.Equal(t, timeouts.Retry, result.Outcome)
	}
	last := run(context.Background())

	require.Equal(t, timeouts.Done, last.Outcome)
	require.Nil(t, last.Next, "the run gives up when the floor is already at the proof-close mark")
}
