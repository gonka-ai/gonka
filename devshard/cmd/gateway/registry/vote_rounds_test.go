package registry

import (
	"context"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"

	"devshard/chainoracle/blocks/headertime"
	"devshard/cmd/gateway/timeouts"
	"devshard/state"
	"devshard/types"
	"devshard/user"
)

// progressLog records what the registry reports of its scheduled votes.
type progressLog struct {
	mu    sync.Mutex
	steps []VoteProgress
}

func (l *progressLog) record(progress VoteProgress) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.steps = append(l.steps, progress)
}

func (l *progressLog) stages() []VoteStage {
	l.mu.Lock()
	defer l.mu.Unlock()
	stages := make([]VoteStage, 0, len(l.steps))
	for _, step := range l.steps {
		stages = append(stages, step.Stage)
	}
	return stages
}

func (l *progressLog) last() VoteProgress {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.steps[len(l.steps)-1]
}

func failingVoteEscrow(t *testing.T) (longResponseEscrow, *timeouts.Schedule, *progressLog) {
	t.Helper()
	escrow, schedule := scheduledVotingEscrow(t, func(voter acceptingVoter) user.HostClient {
		return erroringVoter{HostClient: voter.HostClient, slot: voter.slot}
	})
	log := &progressLog{}
	escrow.registry.SetVoteReport(log.record)
	return escrow, schedule, log
}

// Test flow:
//  1. Publish an escrow whose verifiers error on every timeout, and confirm a nonce two hours ago so its execution vote is due.
//  2. Run the execution vote voteRoundLimit times.
//  3. Assert it retries until the last round, then gives up, and reports its start and one exhausted give-up naming the failed collection; the confirm also registered the nonce with the escrow's schedule, whose own run reports a start too.
func TestAnExecutionVoteGivesUpAfterItsLastRoundAndReportsIt(t *testing.T) {
	escrow, _, log := failingVoteEscrow(t)
	nonce := startedTwoHoursAgo(t, escrow)
	run := escrow.registry.ExecutionRun(longResponseEscrowID, nonce, []byte("prompt"))

	for range voteRoundLimit - 1 {
		require.Equal(t, timeouts.Retry, run(context.Background()).Outcome, "the vote retries while rounds remain")
	}
	last := run(context.Background())

	require.Equal(t, timeouts.Done, last.Outcome, "the vote gives up after voteRoundLimit rounds")
	stages := log.stages()
	require.Contains(t, stages, VoteStarted)
	require.Equal(t, VoteGaveUp, stages[len(stages)-1])
	require.Equal(t, 1, countStage(stages, VoteGaveUp), "one give-up for the vote that ran out")
	ended := log.last()
	require.Equal(t, nonce, ended.Nonce)
	require.Equal(t, types.TimeoutReason_TIMEOUT_REASON_EXECUTION, ended.Kind)
	require.Equal(t, voteRoundLimit, ended.Rounds)
	require.True(t, ended.Exhausted)
	require.Equal(t, user.TimeoutOutcomeVoteCollectionFailed, ended.Outcome)
}

// Test flow:
//  1. Publish an escrow whose verifiers error on every timeout, and start a pending nonce whose refusal is due while the schedule floor is still below its proof-close mark.
//  2. Run the refusal vote voteRoundLimit times.
//  3. Assert the last round chains a successor at the proof-close mark and does not report a give-up. The vote is still open, so the failed rounds do not settle the book.
func TestARefusalVoteChainsTheProofCloseWhenRoundsCollectNoVotes(t *testing.T) {
	escrow, schedule, log := failingVoteEscrow(t)
	nonce := pendingNonce(t, escrow)
	raisePastRefusalMark(t, escrow)
	record, tracked := escrow.machine.GetInference(nonce)
	require.True(t, tracked)
	proofMark, err := state.RefusalProofMarkMs(&record, escrow.machine.Config())
	require.NoError(t, err)
	require.Less(t, schedule.FloorMs(longResponseEscrowID), proofMark)
	run := escrow.registry.RefusalRun(longResponseEscrowID, nonce, []byte("prompt"), false, nil)

	for range voteRoundLimit - 1 {
		require.Equal(t, timeouts.Retry, run(context.Background()).Outcome)
	}
	last := run(context.Background())

	require.Equal(t, timeouts.Done, last.Outcome)
	require.NotNil(t, last.Next, "a collection failure below the proof mark waits for the window")
	require.Equal(t, proofMark, last.Next.MarkMs)
	require.Equal(t, []VoteStage{VoteStarted}, log.stages())
}

// Test flow:
//  1. Publish an escrow whose verifiers error on every timeout, and start a pending nonce whose refusal is due.
//  2. Move the schedule floor to the proof-close mark and run the refusal vote voteRoundLimit times.
//  3. Assert the last round gives up with nothing chained, and the run reports its start and one exhausted give-up.
func TestARefusalVoteGivesUpAndReportsItWhenTheFloorIsAtTheProofCloseMark(t *testing.T) {
	escrow, schedule, log := failingVoteEscrow(t)
	nonce := pendingNonce(t, escrow)
	raisePastRefusalMark(t, escrow)
	record, tracked := escrow.machine.GetInference(nonce)
	require.True(t, tracked)
	proofMark, err := state.RefusalProofMarkMs(&record, escrow.machine.Config())
	require.NoError(t, err)
	schedule.FloorMoved(longResponseEscrowID, proofMark)
	run := escrow.registry.RefusalRun(longResponseEscrowID, nonce, []byte("prompt"), false, nil)

	for range voteRoundLimit - 1 {
		require.Equal(t, timeouts.Retry, run(context.Background()).Outcome)
	}
	last := run(context.Background())

	require.Equal(t, timeouts.Done, last.Outcome)
	require.Nil(t, last.Next, "the floor is already at the proof mark, so nothing is chained")
	require.Equal(t, []VoteStage{VoteStarted, VoteGaveUp}, log.stages())
	ended := log.last()
	require.Equal(t, nonce, ended.Nonce)
	require.Equal(t, voteRoundLimit, ended.Rounds)
	require.True(t, ended.Exhausted)
	require.Equal(t, types.TimeoutReason_TIMEOUT_REASON_REFUSED, ended.Kind)
}

// Test flow:
//  1. Publish an escrow whose verifiers error on every timeout, and start a pending nonce whose refusal is due while the schedule floor is still below its proof-close mark.
//  2. Run the refusal vote, with a counting done callback, until its last round chains a successor.
//  3. Move the schedule floor to the proof-close mark and run the successor until it gives up.
//  4. Assert done was not called before the successor gave up, and was called once when it did.
func TestAChainedRefusalIsDoneOnlyWhenItsSuccessorGivesUp(t *testing.T) {
	escrow, schedule, _ := failingVoteEscrow(t)
	nonce := pendingNonce(t, escrow)
	raisePastRefusalMark(t, escrow)
	record, tracked := escrow.machine.GetInference(nonce)
	require.True(t, tracked)
	proofMark, err := state.RefusalProofMarkMs(&record, escrow.machine.Config())
	require.NoError(t, err)
	require.Less(t, schedule.FloorMs(longResponseEscrowID), proofMark)
	doneCalls := 0
	run := escrow.registry.RefusalRun(longResponseEscrowID, nonce, []byte("prompt"), false, func() { doneCalls++ })

	for range voteRoundLimit - 1 {
		require.Equal(t, timeouts.Retry, run(context.Background()).Outcome)
	}
	chained := run(context.Background())
	require.NotNil(t, chained.Next, "the last round chains a successor below the proof-close mark")
	require.Zero(t, doneCalls, "a run that chains a successor is not done")

	schedule.FloorMoved(longResponseEscrowID, proofMark)
	successor := chained.Next.Run
	for range voteRoundLimit - 1 {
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
func TestTheDoneCallbackFiresOnlyForADoneWithoutASuccessorUnderALiveContext(t *testing.T) {
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	testCases := []struct {
		name          string
		result        timeouts.Result
		ctx           context.Context
		wantDoneCalls int
	}{
		{name: "done", result: timeouts.Result{Outcome: timeouts.Done}, ctx: context.Background(), wantDoneCalls: 1},
		{name: "applied", result: timeouts.Result{Outcome: timeouts.Done, Applied: true}, ctx: context.Background(), wantDoneCalls: 1},
		{name: "done with a successor", result: timeouts.Result{Outcome: timeouts.Done, Next: &timeouts.Action{}}, ctx: context.Background(), wantDoneCalls: 0},
		{name: "retry", result: timeouts.Result{Outcome: timeouts.Retry}, ctx: context.Background(), wantDoneCalls: 0},
		{name: "wait", result: timeouts.Result{Outcome: timeouts.Wait}, ctx: context.Background(), wantDoneCalls: 0},
		{name: "done under a cancelled context", result: timeouts.Result{Outcome: timeouts.Done}, ctx: cancelled, wantDoneCalls: 0},
	}
	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			doneCalls := 0
			run := notifyWhenDone(func(context.Context) timeouts.Result { return testCase.result }, func() { doneCalls++ })

			run(testCase.ctx)

			require.Equal(t, testCase.wantDoneCalls, doneCalls)
		})
	}
}

// Test flow:
//  1. Publish an escrow whose verifiers reject every timeout, on the wall clock and on the header clock, and start a pending nonce whose refusal is due.
//  2. Run the refusal once on the wall clock, and voteRoundLimit times on the header clock.
//  3. Assert the wall clock gives the short vote up at once, and the header clock retries it until its last round.
func TestAShortRefusalIsFinalOnTheWallClockAndRetriedOnTheHeaderClock(t *testing.T) {
	for _, header := range []bool{false, true} {
		name := "legacy"
		if header {
			name = "header"
		}
		t.Run(name, func(t *testing.T) {
			escrow, _, log := failingVoteEscrowConfigured(t, func(voter acceptingVoter) user.HostClient {
				return rejectingVoter{HostClient: voter.HostClient, slot: voter.slot}
			}, func(config *types.SessionConfig) { config.HeightsyncTimeoutClock = header })
			nonce := pendingNonce(t, escrow)
			raisePastRefusalMark(t, escrow)
			if header {
				record, tracked := escrow.machine.GetInference(nonce)
				require.True(t, tracked)
				times := headertime.New()
				require.NoError(t, times.Seed(record.StartedAtHeight, record.StartedAtBlockHash, 1_000))
				escrow.machine.SetHeaderTimes(times)
			}
			run := escrow.registry.RefusalRun(longResponseEscrowID, nonce, []byte("prompt"), false, nil)

			first := run(context.Background())
			if !header {
				require.Equal(t, timeouts.Done, first.Outcome, "a short wall-clock vote is the group's answer")
				require.Equal(t, []VoteStage{VoteStarted, VoteGaveUp}, log.stages())
				return
			}
			require.Equal(t, timeouts.Retry, first.Outcome, "a short header-clock vote can be a feed that has not caught up")
			for range voteRoundLimit - 2 {
				require.Equal(t, timeouts.Retry, run(context.Background()).Outcome)
			}
			last := run(context.Background())
			require.Equal(t, timeouts.Done, last.Outcome)
			require.Equal(t, VoteGaveUp, log.last().Stage)
			require.Equal(t, voteRoundLimit, log.last().Rounds)
		})
	}
}

func failingVoteEscrowConfigured(t *testing.T, client func(acceptingVoter) user.HostClient, configure func(*types.SessionConfig)) (longResponseEscrow, *timeouts.Schedule, *progressLog) {
	t.Helper()
	escrow, schedule := scheduledVotingEscrowConfigured(t, client, configure)
	log := &progressLog{}
	escrow.registry.SetVoteReport(log.record)
	return escrow, schedule, log
}

func countStage(stages []VoteStage, want VoteStage) int {
	count := 0
	for _, stage := range stages {
		if stage == want {
			count++
		}
	}
	return count
}
