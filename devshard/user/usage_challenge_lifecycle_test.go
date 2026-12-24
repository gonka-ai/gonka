package user

import (
	"context"
	"errors"
	"slices"
	"testing"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	"devshard/host"
	"devshard/internal/statetest"
	"devshard/state"
	"devshard/storage"
	"devshard/stub"
	"devshard/types"
)

// Test flow:
//  1. Refuse a verifier RPC.
//  2. Check the reported event identifies the verifier.
func TestUsageChallengeRPCRefusalReportsVerifier(t *testing.T) {
	for _, tc := range []struct {
		code   connect.Code
		detail string
	}{
		{code: connect.CodeUnimplemented, detail: "rpc_unimplemented"},
		{code: connect.CodeInvalidArgument, detail: "rpc_invalid_argument"},
	} {
		t.Run(tc.detail, func(t *testing.T) {
			s, hosts := usagePollTestSession(t, 3)
			id, record := openUsagePollTest(t, s, hosts)
			address := record.UsageChallengeQueue[0]
			slot := usagePollTestSlot(t, s, address)
			s.clients[slot].(*usagePollClient).verify = func(context.Context, []types.Diff, []*types.UsageChallengeRPCFailure) (*types.UsageChallengeVote, error) {
				return nil, connect.NewError(tc.code, errors.New("check refused"))
			}
			s.PollUsageChallengeAssigned(t.Context(), id)
			require.Contains(t, usagePollTestSink(s).challengeEvents, UsageChallengeEvent{
				EscrowID: s.escrowID, Nonce: id, Reason: record.UsageChallengeReason,
				Stage: UsageChallengeRefused, Detail: UsageChallengeDetail(tc.detail), Verifier: address,
			})
		})
	}
}

type usageChallengeFinishSink struct {
	usageChallengeSink
	canceled int
}

func (s *usageChallengeFinishSink) CancelUsageChallenge(string, uint64, string) {
	s.canceled++
}

// Test flow:
//  1. Stop polling after an explicit refusal.
//  2. Verify cleanup preserves the refusal detail.
func TestUsageChallengePollCleanupUsesExplicitRefusal(t *testing.T) {
	const id = 1
	for _, tt := range []struct {
		forget        bool
		reportRefused bool
	}{
		{},
		{reportRefused: true},
		{forget: true, reportRefused: true},
	} {
		sink := &usageChallengeFinishSink{}
		ctx, cancel := context.WithCancel(t.Context())
		poll := &usageChallengePoll{cancel: cancel, votes: map[string]*types.UsageChallengeVote{"verifier": {}}}
		s := &Session{timeoutSink: sink, usageChallengeSession: usageChallengeSession{usageChallengePolls: map[uint64]*usageChallengePoll{id: poll}}}
		if tt.forget {
			s.ForgetUsageChallengePoll(id, "history_applied")
			require.Zero(t, sink.canceled)
		} else {
			s.mu.Lock()
			s.finishUsageChallengePollLocked(id, poll, "history_applied", tt.reportRefused)
			s.mu.Unlock()
			require.Equal(t, 1, sink.canceled)
		}
		if tt.reportRefused {
			require.Len(t, sink.challengeEvents, 1)
			require.Equal(t, UsageChallengeRefused, sink.challengeEvents[0].Stage)
		} else {
			require.Empty(t, sink.challengeEvents)
		}
		require.ErrorIs(t, ctx.Err(), context.Canceled)
		require.Empty(t, s.usageChallengePolls)
	}
}

// Test flow:
//  1. Record different inconclusive outcomes.
//  2. Compare the reported event with each signed result.
func TestUsageChallengeInconclusiveEventFollowsOutcome(t *testing.T) {
	sink := &usageChallengeSink{}
	s := &Session{timeoutSink: sink}
	poll := &usageChallengePoll{reason: usageUnbound}
	for _, outcome := range []types.UsageChallengeOutcome{
		types.UsageChallengeOutcome_USAGE_CHALLENGE_OUTCOME_INCONCLUSIVE_VERIFIER,
		types.UsageChallengeOutcome_USAGE_CHALLENGE_OUTCOME_INCONCLUSIVE_RECORD,
	} {
		s.reportUsageVoteLocked(3, 1, poll, &types.UsageChallengeVote{Outcome: outcome}, UsageChallengeAnswered)
	}
	s.reportUsageVoteLocked(3, 1, poll, &types.UsageChallengeVote{
		Outcome: types.UsageChallengeOutcome_USAGE_CHALLENGE_OUTCOME_VALID,
		Reason:  types.UsageChallengeInconclusiveReason_USAGE_CHALLENGE_INCONCLUSIVE_REASON_VERIFIER_FETCH,
	}, UsageChallengeAnswered)
	var stages []UsageChallengeStage
	for _, event := range sink.challengeEvents {
		stages = append(stages, event.Stage)
	}
	require.Equal(t, []UsageChallengeStage{"answered", "inconclusive", "answered", "inconclusive", "answered"}, stages)
}

// Test flow:
//  1. Accept a signed CPU vote and queue an ML validation for the same inference.
//  2. Finalize with the ML validation in the first round.
//  3. Check the next round records the exact accepted vote as ML-closed history.
func TestUsageChallengeKeepsAcceptedHistoryDuringFinalize(t *testing.T) {
	s, keys := usagePollTestSession(t, 3)
	s.SetDisableHeightSyncHeartbeat(true)
	id, rec := openUsagePollTest(t, s, keys)
	slot := usagePollTestSlot(t, s, rec.UsageChallengeQueue[0])
	vote := usagePollTestVote(t, s, keys, id, slot, types.UsageChallengeOutcome_USAGE_CHALLENGE_OUTCOME_VIOLATION)
	s.clients[slot].(*usagePollClient).verify = func(context.Context, []types.Diff, []*types.UsageChallengeRPCFailure) (*types.UsageChallengeVote, error) {
		return vote, nil
	}
	require.True(t, s.PollUsageChallengeAssigned(t.Context(), id).Applied)
	diffs := s.Diffs()
	require.NotEmpty(t, diffs)
	var accepted *types.UsageChallengeVote
	for _, tx := range diffs[len(diffs)-1].Txs {
		if answer := tx.GetUsageChallengeVote(); answer != nil && answer.InferenceId == id {
			accepted = proto.CloneOf(answer.Vote)
		}
	}
	require.NotNil(t, accepted)

	for slot, key := range keys {
		replica := statetest.MustStateMachine(t, s.escrowID, s.sm.Config(), s.group, 1_000_000, s.signer.Address(), s.verifier,
			state.WithVersion("v7"), state.WithHeaderTimes(s.sm.HeaderTimes()))
		node := inferenceHost(t, replica, key, stub.NewInferenceEngine(), s.group, host.WithGrace(100))
		t.Cleanup(node.Close)
		s.clients[slot] = &InProcessClient{Host: node}
	}
	require.NoError(t, s.CatchUpAllHosts(t.Context()))
	queueUsagePollTestML(t, s, keys, id)
	var rounds []types.Diff
	s.SetDiffObserver(func(diff types.Diff) { rounds = append(rounds, diff) })
	require.NoError(t, s.Finalize(t.Context()))
	require.GreaterOrEqual(t, len(rounds), 2)
	require.NotNil(t, findPendingFinalize(rounds[0].Txs))
	require.True(t, slices.ContainsFunc(rounds[0].Txs, func(tx *types.DevshardTx) bool {
		ml := tx.GetValidation()
		return ml != nil && ml.InferenceId == id && ml.Valid
	}))
	require.True(t, slices.ContainsFunc(rounds[1].Txs, func(tx *types.DevshardTx) bool {
		history := tx.GetUsageChallengeVotes()
		return history != nil && history.InferenceId == id && history.ClosedByMl &&
			len(history.Votes) == 1 && proto.Equal(accepted, history.Votes[0])
	}), "the round after ML closure must carry the accepted CPU answer")
}

// Test flow:
//  1. Queue more history than fits in a diff.
//  2. Check sealing proceeds without waiting for it.
func TestUsageChallengeHistoryOverBudgetDoesNotDelaySealing(t *testing.T) {
	s, keys := usagePollTestSession(t, 3)
	s.SetDisableHeightSyncHeartbeat(true)
	id, rec := openUsagePollTest(t, s, keys)
	slot := usagePollTestSlot(t, s, rec.UsageChallengeQueue[0])
	vote := usagePollTestVote(t, s, keys, id, slot, types.UsageChallengeOutcome_USAGE_CHALLENGE_OUTCOME_VIOLATION)
	s.clients[slot].(*usagePollClient).verify = func(context.Context, []types.Diff, []*types.UsageChallengeRPCFailure) (*types.UsageChallengeVote, error) {
		return vote, nil
	}
	require.True(t, s.PollUsageChallengeAssigned(t.Context(), id).Applied)
	queueUsagePollTestML(t, s, keys, id)
	composeUsageChallengeTestDiff(t, s)
	pending := s.PendingTxs()
	require.Len(t, pending, 1)
	history := pending[0]
	require.True(t, history.GetUsageChallengeVotes().GetClosedByMl())
	require.Len(t, history.GetUsageChallengeVotes().GetVotes(), 1)
	require.True(t, proto.Equal(vote, history.GetUsageChallengeVotes().GetVotes()[0]))

	for slot, key := range keys {
		replica := statetest.MustStateMachine(t, s.escrowID, s.sm.Config(), s.group, 1_000_000, s.signer.Address(), s.verifier,
			state.WithVersion("v7"), state.WithHeaderTimes(s.sm.HeaderTimes()))
		node := inferenceHost(t, replica, key, stub.NewInferenceEngine(), s.group, host.WithGrace(100))
		t.Cleanup(node.Close)
		s.clients[slot] = &InProcessClient{Host: node}
	}
	require.NoError(t, s.CatchUpAllHosts(t.Context()))
	s.diffTxByteLimit = proto.Size(history) - 1
	snapshot := s.sm.ExportState()
	roundsWithPendingHistory := 0
	s.SetDiffObserver(func(diff types.Diff) {
		if !slices.Contains(diff.Txs, history) && slices.Contains(s.pendingTxs, history) {
			roundsWithPendingHistory++
		}
	})
	require.NoError(t, s.Finalize(t.Context()))
	final := s.sm.ExportState()
	require.Equal(t, types.PhaseSettlement, final.Phase)
	require.Equal(t, snapshot.LatestNonce+1+uint64(len(keys)), final.LatestNonce)
	require.Equal(t, len(keys)+1, roundsWithPendingHistory)
	require.True(t, s.sm.InferenceSealed(id))
	require.False(t, s.usageChallengeHistoryPending())
	require.NotContains(t, s.PendingTxs(), history)
	require.Equal(t, snapshot.Balance, final.Balance)
	require.Equal(t, rec.ActualCost, final.HostStats[rec.ExecutorSlot].Cost)
}

// Test flow:
//  1. Open a challenge and persist its diffs without a snapshot.
//  2. Recover the session from the journal with exactly one opening.
//  3. Compare the open challenge, nonce and state root with the live session.
func TestRecoverSession_OpenUsageChallengeRoot(t *testing.T) {
	s, keys := usagePollTestSession(t, 3)
	id, live := openUsagePollTest(t, s, keys)
	store := storage.NewMemory()
	require.NoError(t, store.CreateSession(storage.CreateSessionParams{
		EscrowID: s.escrowID, Version: s.sm.ProtocolVersion(), CreatorAddr: s.signer.Address(),
		Config: s.sm.Config(), Group: s.group, InitialBalance: 1_000_000,
	}))
	var openings int
	for _, diff := range s.Diffs() {
		for _, tx := range diff.Txs {
			if open := tx.GetUsageChallenge(); open != nil && open.InferenceId == id {
				openings++
			}
		}
		require.NoError(t, store.AppendDiff(s.escrowID, types.DiffRecord{Diff: diff, StateHash: diff.PostStateRoot}))
	}
	require.Equal(t, 1, openings)

	session, recovered, err := RecoverSession(store, s.signer, s.verifier, s.escrowID, s.sm.ProtocolVersion(),
		s.group, s.clients, state.WithHeaderTimes(s.sm.HeaderTimes()))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, session.Close()) })
	got, present := recovered.Inference(id)
	require.True(t, present)
	require.True(t, got.UsageChallenged)
	require.Equal(t, live.UsageChallengeClosure, got.UsageChallengeClosure)
	require.Equal(t, s.sm.LatestNonce(), session.Nonce())
	liveRoot, err := s.sm.ComputeStateRoot()
	require.NoError(t, err)
	recoveredRoot, err := recovered.ComputeStateRoot()
	require.NoError(t, err)
	require.NotEmpty(t, liveRoot)
	require.Equal(t, liveRoot, recoveredRoot)
}
