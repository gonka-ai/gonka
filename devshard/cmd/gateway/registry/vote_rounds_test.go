package registry

import (
	"context"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"

	"devshard/cmd/gateway/timeouts"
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
//  1. Publish an escrow whose verifiers error on every timeout, and start a pending nonce whose refusal is due while the floor is still below its proof-close mark.
//  2. Run the refusal vote voteRoundLimit times.
//  3. Assert the last round gives up with nothing chained, and the run reports its start and one exhausted give-up, so the failed rounds reach the ledger and the log.
func TestARefusalVoteGivesUpAfterItsLastRoundAndReportsIt(t *testing.T) {
	escrow, _, log := failingVoteEscrow(t)
	nonce := pendingNonce(t, escrow)
	raisePastRefusalMark(t, escrow)
	run := escrow.registry.RefusalRun(longResponseEscrowID, nonce, []byte("prompt"), false)

	for range voteRoundLimit - 1 {
		require.Equal(t, timeouts.Retry, run(context.Background()).Outcome)
	}
	last := run(context.Background())

	require.Equal(t, timeouts.Done, last.Outcome)
	require.Nil(t, last.Next, "no successor waits for the proof window")
	require.Equal(t, []VoteStage{VoteStarted, VoteGaveUp}, log.stages())
	ended := log.last()
	require.Equal(t, nonce, ended.Nonce)
	require.Equal(t, voteRoundLimit, ended.Rounds)
	require.True(t, ended.Exhausted)
	require.Equal(t, types.TimeoutReason_TIMEOUT_REASON_REFUSED, ended.Kind)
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
