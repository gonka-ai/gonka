package registry

import (
	"context"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"

	"devshard/chainoracle/blocks/headertime"
	"devshard/cmd/gateway/timeouts"
	"devshard/host"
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
	run := escrow.registry.RefusalRun(longResponseEscrowID, nonce, []byte("prompt"), false)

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
	run := escrow.registry.RefusalRun(longResponseEscrowID, nonce, []byte("prompt"), false)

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

type interruptedVoter struct {
	erroringVoter
	interrupt func()
}

func (v interruptedVoter) VerifyTimeout(ctx context.Context, nonce uint64, reason types.TimeoutReason, payload *host.InferencePayload, diffs []types.Diff, artifacts host.TimeoutArtifacts) (bool, []byte, uint32, []*types.DevshardTx, string, error) {
	v.interrupt()
	return v.erroringVoter.VerifyTimeout(ctx, nonce, reason, payload, diffs, artifacts)
}

// Test flow:
//  1. Publish an escrow whose verifiers' answers are cut off by the caller's context, and start a pending nonce whose refusal is due.
//  2. Run the refusal more times than it has rounds, for an escrow the hosts hold and for one they report missing.
//  3. Assert every run asks to wait and none gives up: a round the caller cut short is not the group's answer, so the vote is still owed.
func TestARefusalCutOffByItsCallerIsStillOwed(t *testing.T) {
	for name, escrowMissing := range map[string]bool{"escrow held": false, "escrow missing": true} {
		t.Run(name, func(t *testing.T) {
			interrupt := func() {}
			escrow, _ := scheduledVotingEscrow(t, func(voter acceptingVoter) user.HostClient {
				return interruptedVoter{erroringVoter: erroringVoter{HostClient: voter.HostClient, slot: voter.slot}, interrupt: func() { interrupt() }}
			})
			log := &progressLog{}
			escrow.registry.SetVoteReport(log.record)
			nonce := pendingNonce(t, escrow)
			raisePastRefusalMark(t, escrow)
			run := escrow.registry.RefusalRun(longResponseEscrowID, nonce, []byte("prompt"), escrowMissing)

			for range voteRoundLimit + 1 {
				ctx, cancel := context.WithCancel(context.Background())
				interrupt = cancel
				require.Equal(t, timeouts.Wait, run(ctx).Outcome)
			}

			require.Equal(t, []VoteStage{VoteStarted}, log.stages())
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
			run := escrow.registry.RefusalRun(longResponseEscrowID, nonce, []byte("prompt"), false)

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
