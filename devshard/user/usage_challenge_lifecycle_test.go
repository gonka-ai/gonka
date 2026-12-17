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
	"devshard/stub"
	"devshard/types"
)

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
			require.Contains(t, usagePollTestSink(s).challenge, UsageChallengeEvent{
				EscrowID: s.escrowID, Nonce: id, Reason: record.UsageChallengeReason,
				Stage: UsageChallengeRefused, Detail: tc.detail, Verifier: address,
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
		s := &Session{timeoutSink: sink, usageChallengePolls: map[uint64]*usageChallengePoll{id: poll}}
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
			require.Len(t, sink.challenge, 1)
			require.Equal(t, UsageChallengeRefused, sink.challenge[0].Stage)
		} else {
			require.Empty(t, sink.challenge)
		}
		require.ErrorIs(t, ctx.Err(), context.Canceled)
		require.Empty(t, s.usageChallengePolls)
	}
}

func TestUsageChallengeTargetsExcludeAllExecutorSlots(t *testing.T) {
	s, keys := multiSlotUsagePollSession(t, 2)
	targets := s.sm.UsageChallengeTargets(1)
	require.Equal(t, []state.UsageChallengeTarget{
		{Address: keys[3].Address(), Index: 3},
		{Address: keys[4].Address(), Index: 4},
	}, targets)
}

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
	for _, event := range sink.challenge {
		stages = append(stages, event.Stage)
	}
	require.Equal(t, []UsageChallengeStage{"answered", "inconclusive", "answered", "inconclusive", "answered"}, stages)
}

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
