package user

import (
	"context"
	"testing"
	"testing/synctest"

	"github.com/stretchr/testify/require"

	"devshard/state"
	"devshard/storage"
	"devshard/types"
)

// Test flow:
//  1. Open a challenge and commit a signed assigned violation in its own diff.
//  2. Keep the live poll or reopen its lane and let a group round recover the assigned vote.
//  3. Lower the active nonce cap before the group closes and prune the poll.
//  4. Check that the already committed violation is never reported as refused at the new cap.
func TestUsageChallengeKeepsACommittedAnswerWhenTheNonceCapDrops(t *testing.T) {
	t.Parallel()
	const (
		hostCount     = 3
		assignedIndex = 0
		violation     = types.UsageChallengeOutcome_USAGE_CHALLENGE_OUTCOME_VIOLATION
	)
	for _, testCase := range []struct {
		name         string
		shouldReopen bool
	}{
		{name: "live poll"},
		{name: "restored from committed diffs", shouldReopen: true},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				session, hosts := usagePollTestSession(t, hostCount)
				nonce, record := openUsagePollTest(t, session, hosts)
				slot := usagePollTestSlot(t, session, record.UsageChallengeQueue[assignedIndex])
				vote := usagePollTestVote(t, session, hosts, nonce, slot, violation)
				var calls int
				session.clients[slot].(*usagePollClient).verify = func(context.Context, []types.Diff, []*types.UsageChallengeRPCFailure) (*types.UsageChallengeVote, error) {
					calls++
					return vote, nil
				}
				result := session.PollUsageChallengeAssigned(t.Context(), nonce)
				require.True(t, result.Applied)
				require.Equal(t, UsageChallengePollNext, result.Outcome)
				sink := usagePollTestSink(session)
				committed := session.Nonce()
				require.Contains(t, sink.challengeEvents, UsageChallengeEvent{
					EscrowID: session.escrowID, Nonce: nonce, Reason: record.UsageChallengeReason,
					Stage: UsageChallengeAnswered, Outcome: violation, DiffNonce: committed,
				})
				if testCase.shouldReopen {
					session.mu.Lock()
					session.closeTimeoutLaneLocked()
					session.mu.Unlock()
					session.openTimeoutLane()
					group := session.PollUsageChallengeGroup(t.Context(), nonce, false)
					require.Equal(t, UsageChallengePollRepeat, group.Outcome)
					require.Equal(t, 1, calls)
				}
				eventStart := len(sink.challengeEvents)
				session.SetChainMaxNonce(uint32(committed + types.FinalizeNonceReserve(hostCount)))
				session.PruneUsageChallengePolls()
				_, blocked := session.UsageChallengePollStep(nonce)
				require.Equal(t, UsageChallengeDetailNonceCapReached, blocked.Detail)
				require.Equal(t, committed, session.Nonce())
				for _, event := range sink.challengeEvents[eventStart:] {
					if event.Nonce == nonce && event.Outcome == violation {
						require.NotEqual(t, UsageChallengeRefused, event.Stage, "%+v", event)
					}
				}
			})
		})
	}
}

// Test flow:
//  1. Commit an assigned violation and persist its journal and snapshot with every host caught up.
//  2. Reject a mismatched session tag and recover a fresh session with no retained diffs.
//  3. Run a group round without asking the committed verifier, then exhaust the cap.
//  4. Require the recovered vote to remain exempt from refusal.
func TestUsageChallengeKeepsACommittedAnswerAfterSnapshotRecovery(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		const (
			initialBalance = 1_000_000
			otherTag       = "different-session-tag"
		)
		session, hosts := usagePollTestSession(t, pollGroupSize)
		nonce, record := openUsagePollTest(t, session, hosts)
		assigned := usagePollTestSlot(t, session, record.UsageChallengeQueue[0])
		vote := usagePollTestVote(t, session, hosts, nonce, assigned, types.UsageChallengeOutcome_USAGE_CHALLENGE_OUTCOME_VIOLATION)
		var calls int
		session.clients[assigned].(*usagePollClient).verify = func(context.Context, []types.Diff, []*types.UsageChallengeRPCFailure) (*types.UsageChallengeVote, error) {
			calls++
			return vote, nil
		}
		require.True(t, session.PollUsageChallengeAssigned(t.Context(), nonce).Applied)
		store := storage.NewMemory()
		machine := session.sm
		version := machine.ProtocolVersion()
		require.NoError(t, store.CreateSession(storage.CreateSessionParams{
			EscrowID: session.escrowID, Version: version, CreatorAddr: session.signer.Address(),
			Config: machine.Config(), Group: session.group, InitialBalance: initialBalance,
		}))
		for _, diff := range session.Diffs() {
			require.NoError(t, store.AppendDiff(session.escrowID, types.DiffRecord{Diff: diff, StateHash: diff.PostStateRoot}))
		}
		committed := session.Nonce()
		cursors := make(map[int]uint64)
		for index := range hosts {
			cursors[index] = committed
		}
		require.NoError(t, writeSnapshotErr(store, session.escrowID, committed, machine.ExportState(), cursors,
			machine.ExportCommittedEntries(), machine.ExportSealedNonces(), machine.ExportHeightSyncFloor()))
		_, _, err := RecoverSession(store, session.signer, session.verifier, session.escrowID, otherTag, session.group, session.clients)
		require.ErrorContains(t, err, "session version mismatch")
		recovered, _, err := RecoverSession(store, session.signer, session.verifier, session.escrowID, version,
			session.group, session.clients, state.WithHeaderTimes(machine.HeaderTimes()))
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, recovered.Close()) })
		require.Equal(t, committed, recovered.Nonce())
		require.Empty(t, recovered.Diffs())
		sink := &usageChallengeSink{accept: true}
		recovered.verifierQueue = newVerifierHostQueue()
		recovered.SetChainMaxNonce(session.chainMaxNonce.Load())
		recovered.AttachTimeoutSink(sink)
		require.Equal(t, UsageChallengePollRepeat, recovered.PollUsageChallengeGroup(t.Context(), nonce, false).Outcome)
		require.Equal(t, pollFirstAnswer, calls)
		recovered.SetChainMaxNonce(uint32(committed + types.FinalizeNonceReserve(len(hosts))))
		recovered.PruneUsageChallengePolls()
		_, blocked := recovered.UsageChallengePollStep(nonce)
		require.Equal(t, UsageChallengeDetailNonceCapReached, blocked.Detail)
		for _, event := range sink.challengeEvents {
			if event.Nonce == nonce && event.Outcome == vote.Outcome {
				require.NotEqual(t, UsageChallengeRefused, event.Stage)
			}
		}
	})
}
