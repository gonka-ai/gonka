package registry

import (
	"context"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"

	"devshard/cmd/gateway/timeouts"
	"devshard/internal/testutil"
	"devshard/types"
	"devshard/user"
)

type blockedCompletionJournal struct {
	memoryCompletions
	entered  atomic.Bool
	released <-chan struct{}
}

func (j *blockedCompletionJournal) HasInferenceCompletion(_ string, nonce uint64) (bool, error) {
	j.mu.Lock()
	defer j.mu.Unlock()
	_, present := j.entries[nonce]
	return present, nil
}

func (j *blockedCompletionJournal) ListInferenceCompletions(escrowID string) ([]user.InferenceCompletion, error) {
	j.entered.Store(true)
	<-j.released
	return j.memoryCompletions.ListInferenceCompletions(escrowID)
}

func requireSettlement(t *testing.T, escrow longResponseEscrow, result <-chan error) {
	t.Helper()
	synctest.Wait()
	require.Len(t, result, oneResult, "finalize must return after the last vote releases its share")
	require.NoError(t, <-result)
	require.Equal(t, types.PhaseSettlement, escrow.handle.Phase())
}

// Test flow:
//  1. Hold a scheduled execution vote at the verifiers and exercise a second execution before its deadline.
//  2. Queue finalize and assert that it cannot reach the journal and a due refusal must wait.
//  3. Let the execution post and pause finalize inside the journal while the session is still active.
//  4. Assert that the same refusal still waits without reporting a start, then let finalize settle.
func TestVotesWaitForQueuedAndActiveFinalize(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		execution := newVoteGate()
		execution.accept = true
		defer execution.open()
		escrow := controlledEscrow(t, func(_ uint32, _ uint64, kind types.TimeoutReason) *voteGate {
			if kind == types.TimeoutReason_TIMEOUT_REASON_EXECUTION {
				return execution
			}
			return nil
		})
		registry := newVoteRegistry(t, serving(escrow.handle), nil)
		reports := &progressLog{}
		registry.SetVoteReport(reports.record)
		require.NoError(t, registry.Add(t.Context(), longResponseEscrowID, votingModel))
		pending := pendingNonce(t, escrow)
		refusal := registry.RefusalRun(longResponseEscrowID, pending, testutil.TestPrompt, false)
		running := startedConfirmedAt(t, escrow, time.Now().Add(-receiptAge).Unix(), true)
		early := startedConfirmedAt(t, escrow, time.Now().Unix(), true)
		synctest.Wait()
		require.Positive(t, execution.active.Load())
		require.True(t, startedNonces(reports.steps, longResponseEscrowID)[running])
		require.Equal(t, timeouts.Wait, registry.ExecutionRun(longResponseEscrowID, early, nil)(t.Context()).Outcome)

		hold := newVoteGate()
		defer hold.open()
		journal := &blockedCompletionJournal{released: hold.released}
		escrow.session.SetInferenceCompletionStore(journal)
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		result := startFinalize(ctx, registry)
		require.False(t, journal.entered.Load())
		require.Empty(t, result)
		require.Equal(t, timeouts.Wait, refusal(t.Context()).Outcome)
		require.Equal(t, []VoteStage{VoteStarted}, reports.stages())

		execution.open()
		synctest.Wait()
		require.Equal(t, types.StatusTimedOut, inferenceStatus(t, escrow, running))
		require.True(t, journal.entered.Load())
		require.Equal(t, types.PhaseActive, escrow.handle.Phase())
		require.Empty(t, result)
		require.Equal(t, timeouts.Wait, refusal(t.Context()).Outcome)
		require.Equal(t, []VoteStage{VoteStarted}, reports.stages())
		hold.open()
		requireSettlement(t, escrow, result)
	})
}

func startTwoRefusals(t *testing.T, first, second *voteGate, reports *progressLog) (longResponseEscrow, uint64) {
	t.Helper()
	gates := make(map[uint64]*voteGate)
	escrow := controlledEscrow(t, func(_ uint32, nonce uint64, _ types.TimeoutReason) *voteGate { return gates[nonce] })
	escrow.registry = newVoteRegistry(t, serving(escrow.handle), nil)
	escrow.registry.SetVoteReport(reports.record)
	require.NoError(t, escrow.registry.Add(t.Context(), longResponseEscrowID, votingModel))
	for _, gate := range []*voteGate{first, second} {
		gates[pendingNonce(t, escrow)] = gate
	}
	pending := pendingNonce(t, escrow)
	raisePastRefusalMark(t, escrow)
	for nonce := range gates {
		registerRefusal(t, escrow.registry, longResponseEscrowID, nonce)
	}
	synctest.Wait()
	require.Positive(t, first.active.Load())
	require.Positive(t, second.active.Load())
	return escrow, pending
}

// Test flow:
//  1. Hold two scheduled refusals at their verifiers and queue finalize behind them.
//  2. Reject the first refusal and assert that the journal remains untouched while the second vote runs.
//  3. Reject the last refusal and verify that finalize reaches the journal and settles.
func TestFinalizeWaitsForTheLastOfTwoVotes(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		first, second := newVoteGate(), newVoteGate()
		defer first.open()
		defer second.open()
		reports := &progressLog{}
		escrow, _ := startTwoRefusals(t, first, second, reports)
		hold := newVoteGate()
		defer hold.open()
		journal := &blockedCompletionJournal{released: hold.released}
		escrow.session.SetInferenceCompletionStore(journal)
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		result := startFinalize(ctx, escrow.registry)
		require.False(t, journal.entered.Load())
		require.Empty(t, result)

		first.open()
		synctest.Wait()
		require.Zero(t, first.active.Load())
		require.Positive(t, second.active.Load())
		require.Equal(t, []VoteStage{VoteStarted, VoteStarted, VoteGaveUp}, reports.stages())
		require.False(t, journal.entered.Load())
		require.Empty(t, result)

		second.open()
		synctest.Wait()
		require.True(t, journal.entered.Load())
		hold.open()
		requireSettlement(t, escrow, result)
	})
}

// Test flow:
//  1. Queue finalize behind two running refusals and verify that a third refusal waits.
//  2. Cancel the queued finalize and retry the third refusal with both original votes still blocked.
//  3. Check that the retry reaches a verdict and another finalize settles after both votes finish.
func TestCancellingQueuedFinalizeReadmitsVotes(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		first, second := newVoteGate(), newVoteGate()
		defer first.open()
		defer second.open()
		reports := &progressLog{}
		escrow, pending := startTwoRefusals(t, first, second, reports)
		refusal := escrow.registry.RefusalRun(longResponseEscrowID, pending, testutil.TestPrompt, false)
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		result := startFinalize(ctx, escrow.registry)
		require.Empty(t, result)
		require.Equal(t, timeouts.Wait, refusal(t.Context()).Outcome)
		require.False(t, startedNonces(reports.steps, longResponseEscrowID)[pending])

		cancel()
		synctest.Wait()
		require.Len(t, result, oneResult)
		require.ErrorIs(t, <-result, context.Canceled)
		require.Equal(t, timeouts.Done, refusal(t.Context()).Outcome)
		require.True(t, startedNonces(reports.steps, longResponseEscrowID)[pending])
		require.Equal(t, VoteGaveUp, reports.last().Stage)
		require.Positive(t, first.active.Load())
		require.Positive(t, second.active.Load())

		next, withdraw := context.WithCancel(t.Context())
		defer withdraw()
		retry := startFinalize(next, escrow.registry)
		require.Empty(t, retry)
		first.open()
		second.open()
		requireSettlement(t, escrow, retry)
	})
}
