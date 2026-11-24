package state

import (
	"testing"

	promtest "github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	"devshard/internal/testutil"
	"devshard/observability"
	"devshard/signing"
	"devshard/types"
)

func txChallenge(msg *types.MsgChallenge) *types.DevshardTx {
	return &types.DevshardTx{Tx: &types.DevshardTx_Challenge{Challenge: msg}}
}

func challengeVotes(t *testing.T, hosts []*signing.Secp256k1Signer, inferenceID uint64, kind types.ChallengeKind, responseHash []byte, slots []uint32) []*types.ChallengeVote {
	t.Helper()
	votes := make([]*types.ChallengeVote, 0, len(slots))
	for _, slot := range slots {
		v := testutil.SignChallengeVote(t, hosts[slot], "escrow-1", inferenceID, kind,
			types.ChallengeFault_CHALLENGE_FAULT_STRIKE, responseHash)
		v.VoterSlot = slot
		votes = append(votes, v)
	}
	return votes
}

func applyFinishForChallenge(t *testing.T, sm *StateMachine, user *signing.Secp256k1Signer, hosts []*signing.Secp256k1Signer, inferenceID uint64) (uint32, []byte) {
	t.Helper()
	slot := applyStartConfirm(t, sm, user, hosts, inferenceID)
	hash := []byte(errorTimeoutResponseHash)
	finish := signedFinish(t, hosts, inferenceID, slot, 80, 40, hash)
	nonce := sm.SnapshotState().LatestNonce + 1
	_, err := sm.ApplyDiff(testutil.SignDiff(t, user, "escrow-1", nonce, []*types.DevshardTx{txFinish(finish)}))
	require.NoError(t, err)
	return slot, hash
}

func TestApplyChallenge_AboveThresholdInvalidates(t *testing.T) {
	hosts := errorTimeoutHosts(t)
	sm, user := newTestSM(t, hosts, 10000)
	slot, hash := applyFinishForChallenge(t, sm, user, hosts, 1)
	pre := sm.SnapshotState()
	preBal := pre.Balance
	preInvalid := pre.HostStats[slot].Invalid
	actual := pre.Inferences[1].ActualCost

	votes := challengeVotes(t, hosts, 1, types.ChallengeKind_CHALLENGE_KIND_EMPTY_CHUNK, hash, []uint32{0, 2, 3})
	nonce := sm.SnapshotState().LatestNonce + 1
	_, err := sm.ApplyDiff(testutil.SignDiff(t, user, "escrow-1", nonce, []*types.DevshardTx{txChallenge(&types.MsgChallenge{
		InferenceId: 1,
		Kind:        types.ChallengeKind_CHALLENGE_KIND_EMPTY_CHUNK,
		Votes:       votes,
	})}))
	require.NoError(t, err)

	st := sm.SnapshotState()
	require.Equal(t, types.StatusInvalidated, st.Inferences[1].Status)
	require.Equal(t, preInvalid+1, st.HostStats[slot].Invalid)
	require.Equal(t, preBal+actual, st.Balance)
}

func TestApplyChallenge_FromStartedWhenFinishWithheld(t *testing.T) {
	hosts := errorTimeoutHosts(t)
	sm, user := newTestSM(t, hosts, 10000)
	slot := applyStartConfirm(t, sm, user, hosts, 1)
	pre := sm.SnapshotState()
	reserved := pre.Inferences[1].ReservedCost
	preBal := pre.Balance

	require.Equal(t, types.StatusStarted, pre.Inferences[1].Status)
	require.Empty(t, pre.Inferences[1].ResponseHash)

	votes := challengeVotes(t, hosts, 1, types.ChallengeKind_CHALLENGE_KIND_SIGNED_COUNT_MISMATCH, nil, []uint32{0, 2, 3})
	nonce := sm.SnapshotState().LatestNonce + 1
	diff := testutil.SignDiff(t, user, "escrow-1", nonce, []*types.DevshardTx{txChallenge(&types.MsgChallenge{
		InferenceId: 1,
		Kind:        types.ChallengeKind_CHALLENGE_KIND_SIGNED_COUNT_MISMATCH,
		Votes:       votes,
	})})
	for _, tx := range diff.Txs {
		require.Nil(t, tx.GetFinishInference(), "withheld Finish must not be in the invalidating diff")
	}
	_, err := sm.ApplyDiff(diff)
	require.NoError(t, err)

	st := sm.SnapshotState()
	require.Equal(t, types.StatusInvalidated, st.Inferences[1].Status)
	require.Empty(t, st.Inferences[1].ResponseHash)
	require.Equal(t, preBal+reserved, st.Balance)
	require.Equal(t, uint32(1), st.HostStats[slot].Invalid)
	require.Equal(t, uint32(0), st.HostStats[slot].Finished)
}

func TestApplyChallenge_AccountingMatchesRule(t *testing.T) {
	t.Run("finished", func(t *testing.T) {
		hosts := errorTimeoutHosts(t)
		sm, user := newTestSM(t, hosts, 10000)
		slot, hash := applyFinishForChallenge(t, sm, user, hosts, 1)
		pre := sm.SnapshotState()
		hs := pre.HostStats[slot]
		actual := pre.Inferences[1].ActualCost
		passes := pre.Inferences[1].ValidatedBy.Count()
		require.GreaterOrEqual(t, hs.Cost, actual)
		require.Greater(t, hs.Finished, uint32(0))

		votes := challengeVotes(t, hosts, 1, types.ChallengeKind_CHALLENGE_KIND_EMPTY_CHUNK, hash, []uint32{0, 2, 3})
		nonce := sm.SnapshotState().LatestNonce + 1
		_, err := sm.ApplyDiff(testutil.SignDiff(t, user, "escrow-1", nonce, []*types.DevshardTx{txChallenge(&types.MsgChallenge{
			InferenceId: 1,
			Kind:        types.ChallengeKind_CHALLENGE_KIND_EMPTY_CHUNK,
			Votes:       votes,
		})}))
		require.NoError(t, err)

		got := sm.SnapshotState().HostStats[slot]
		require.Equal(t, hs.Cost-actual, got.Cost)
		require.Equal(t, hs.Finished-1, got.Finished)
		require.Equal(t, hs.Invalid+1, got.Invalid)
		require.Equal(t, hs.Validated-passes, got.Validated)
	})

	t.Run("finished clamp", func(t *testing.T) {
		hosts := errorTimeoutHosts(t)
		sm, user := newTestSM(t, hosts, 10000)
		slot, hash := applyFinishForChallenge(t, sm, user, hosts, 1)
		sm.mu.Lock()
		sm.state.HostStats[slot].Finished = 0
		sm.state.HostStats[slot].Validated = 0
		sm.mu.Unlock()
		pre := sm.SnapshotState()
		hs := pre.HostStats[slot]
		actual := pre.Inferences[1].ActualCost
		require.GreaterOrEqual(t, hs.Cost, actual)

		votes := challengeVotes(t, hosts, 1, types.ChallengeKind_CHALLENGE_KIND_EMPTY_CHUNK, hash, []uint32{0, 2, 3})
		nonce := sm.SnapshotState().LatestNonce + 1
		_, err := sm.ApplyDiff(testutil.SignDiff(t, user, "escrow-1", nonce, []*types.DevshardTx{txChallenge(&types.MsgChallenge{
			InferenceId: 1,
			Kind:        types.ChallengeKind_CHALLENGE_KIND_EMPTY_CHUNK,
			Votes:       votes,
		})}))
		require.NoError(t, err)

		got := sm.SnapshotState().HostStats[slot]
		require.Equal(t, hs.Cost-actual, got.Cost)
		require.Equal(t, uint32(0), got.Finished)
		require.Equal(t, hs.Invalid+1, got.Invalid)
		require.Equal(t, uint32(0), got.Validated)
	})

	t.Run("started", func(t *testing.T) {
		hosts := errorTimeoutHosts(t)
		sm, user := newTestSM(t, hosts, 10000)
		slot := applyStartConfirm(t, sm, user, hosts, 1)
		pre := sm.SnapshotState()
		hs := pre.HostStats[slot]
		require.Equal(t, uint64(0), hs.Cost)
		require.Equal(t, uint32(0), hs.Finished)
		require.Equal(t, uint32(0), hs.Validated)

		votes := challengeVotes(t, hosts, 1, types.ChallengeKind_CHALLENGE_KIND_SIGNED_COUNT_MISMATCH, nil, []uint32{0, 2, 3})
		nonce := sm.SnapshotState().LatestNonce + 1
		_, err := sm.ApplyDiff(testutil.SignDiff(t, user, "escrow-1", nonce, []*types.DevshardTx{txChallenge(&types.MsgChallenge{
			InferenceId: 1,
			Kind:        types.ChallengeKind_CHALLENGE_KIND_SIGNED_COUNT_MISMATCH,
			Votes:       votes,
		})}))
		require.NoError(t, err)

		got := sm.SnapshotState().HostStats[slot]
		require.Equal(t, hs.Cost, got.Cost)
		require.Equal(t, hs.Finished, got.Finished)
		require.Equal(t, hs.Invalid+1, got.Invalid)
		require.Equal(t, hs.Validated, got.Validated)
	})
}

func TestApplyChallenge_BelowThresholdRefusedAndRetriable(t *testing.T) {
	hosts := errorTimeoutHosts(t)
	sm, user := newTestSM(t, hosts, 10000)
	_, hash := applyFinishForChallenge(t, sm, user, hosts, 1)
	rootBefore, err := sm.ComputeStateRoot()
	require.NoError(t, err)

	one := challengeVotes(t, hosts, 1, types.ChallengeKind_CHALLENGE_KIND_TOKEN_COUNT, hash, []uint32{0})
	nonce := sm.SnapshotState().LatestNonce + 1
	_, err = sm.ApplyDiff(testutil.SignDiff(t, user, "escrow-1", nonce, []*types.DevshardTx{txChallenge(&types.MsgChallenge{
		InferenceId: 1,
		Kind:        types.ChallengeKind_CHALLENGE_KIND_TOKEN_COUNT,
		Votes:       one,
	})}))
	require.ErrorIs(t, err, types.ErrInsufficientVotes)
	require.Equal(t, types.StatusFinished, sm.SnapshotState().Inferences[1].Status)
	rootAfter, err := sm.ComputeStateRoot()
	require.NoError(t, err)
	require.Equal(t, rootBefore, rootAfter)

	enough := challengeVotes(t, hosts, 1, types.ChallengeKind_CHALLENGE_KIND_TOKEN_COUNT, hash, []uint32{0, 2, 3})
	nonce = sm.SnapshotState().LatestNonce + 1
	_, err = sm.ApplyDiff(testutil.SignDiff(t, user, "escrow-1", nonce, []*types.DevshardTx{txChallenge(&types.MsgChallenge{
		InferenceId: 1,
		Kind:        types.ChallengeKind_CHALLENGE_KIND_TOKEN_COUNT,
		Votes:       enough,
	})}))
	require.NoError(t, err)
	require.Equal(t, types.StatusInvalidated, sm.SnapshotState().Inferences[1].Status)
}

func TestApplyChallenge_NoneVoteRejected(t *testing.T) {
	faults := []types.ChallengeFault{
		types.ChallengeFault_CHALLENGE_FAULT_NONE,
		types.ChallengeFault_CHALLENGE_FAULT_OBSERVED,
	}
	for _, fault := range faults {
		t.Run(fault.String(), func(t *testing.T) {
			hosts := errorTimeoutHosts(t)
			sm, user := newTestSM(t, hosts, 10000)
			_, hash := applyFinishForChallenge(t, sm, user, hosts, 1)
			votes := challengeVotes(t, hosts, 1, types.ChallengeKind_CHALLENGE_KIND_EMPTY_CHUNK, hash, []uint32{0, 2})
			soft := testutil.SignChallengeVote(t, hosts[3], "escrow-1", 1, types.ChallengeKind_CHALLENGE_KIND_EMPTY_CHUNK, fault, hash)
			soft.VoterSlot = 3
			votes = append(votes, soft)

			nonce := sm.SnapshotState().LatestNonce + 1
			_, err := sm.ApplyDiff(testutil.SignDiff(t, user, "escrow-1", nonce, []*types.DevshardTx{txChallenge(&types.MsgChallenge{
				InferenceId: 1,
				Kind:        types.ChallengeKind_CHALLENGE_KIND_EMPTY_CHUNK,
				Votes:       votes,
			})}))
			require.ErrorIs(t, err, types.ErrInvalidVoteSig)
			require.Equal(t, types.StatusFinished, sm.SnapshotState().Inferences[1].Status)
		})
	}
}

func TestApplyChallenge_RejectsExecutorVote(t *testing.T) {
	hosts := errorTimeoutHosts(t)
	sm, user := newTestSM(t, hosts, 10000)
	slot, hash := applyFinishForChallenge(t, sm, user, hosts, 1)
	votes := challengeVotes(t, hosts, 1, types.ChallengeKind_CHALLENGE_KIND_EMPTY_CHUNK, hash, []uint32{slot, 0, 2})
	nonce := sm.SnapshotState().LatestNonce + 1
	_, err := sm.ApplyDiff(testutil.SignDiff(t, user, "escrow-1", nonce, []*types.DevshardTx{txChallenge(&types.MsgChallenge{
		InferenceId: 1,
		Kind:        types.ChallengeKind_CHALLENGE_KIND_EMPTY_CHUNK,
		Votes:       votes,
	})}))
	require.ErrorIs(t, err, types.ErrSelfValidation)
}

func TestApplyChallenge_RejectsBadSigOrDuplicate(t *testing.T) {
	hosts := errorTimeoutHosts(t)
	sm, user := newTestSM(t, hosts, 10000)
	_, hash := applyFinishForChallenge(t, sm, user, hosts, 1)

	t.Run("bad sig", func(t *testing.T) {
		votes := challengeVotes(t, hosts, 1, types.ChallengeKind_CHALLENGE_KIND_EMPTY_CHUNK, hash, []uint32{0, 2, 3})
		votes[0].Signature = []byte("not-a-sig")
		nonce := sm.SnapshotState().LatestNonce + 1
		_, err := sm.ApplyDiff(testutil.SignDiff(t, user, "escrow-1", nonce, []*types.DevshardTx{txChallenge(&types.MsgChallenge{
			InferenceId: 1, Kind: types.ChallengeKind_CHALLENGE_KIND_EMPTY_CHUNK, Votes: votes,
		})}))
		require.ErrorIs(t, err, types.ErrInvalidVoteSig)
	})

	t.Run("duplicate address", func(t *testing.T) {
		v0 := testutil.SignChallengeVote(t, hosts[0], "escrow-1", 1, types.ChallengeKind_CHALLENGE_KIND_EMPTY_CHUNK,
			types.ChallengeFault_CHALLENGE_FAULT_STRIKE, hash)
		v0.VoterSlot = 0
		dup := proto.Clone(v0).(*types.ChallengeVote)
		dup.VoterSlot = 0
		nonce := sm.SnapshotState().LatestNonce + 1
		_, err := sm.ApplyDiff(testutil.SignDiff(t, user, "escrow-1", nonce, []*types.DevshardTx{txChallenge(&types.MsgChallenge{
			InferenceId: 1, Kind: types.ChallengeKind_CHALLENGE_KIND_EMPTY_CHUNK, Votes: []*types.ChallengeVote{v0, dup, challengeVotes(t, hosts, 1, types.ChallengeKind_CHALLENGE_KIND_EMPTY_CHUNK, hash, []uint32{2})[0]},
		})}))
		require.ErrorIs(t, err, types.ErrDuplicateVote)
	})
}

func TestApplyChallenge_ValidatedChallengedRefused(t *testing.T) {
	statuses := []struct {
		name   string
		status types.InferenceStatus
	}{
		{"challenged", types.StatusChallenged},
		{"validated", types.StatusValidated},
	}
	for _, tc := range statuses {
		t.Run(tc.name, func(t *testing.T) {
			hosts := errorTimeoutHosts(t)
			sm, user := newTestSM(t, hosts, 10000)
			slot, hash := applyFinishForChallenge(t, sm, user, hosts, 1)
			preInvalid := sm.SnapshotState().HostStats[slot].Invalid

			sm.mu.Lock()
			sm.state.Inferences[1].Status = tc.status
			sm.mu.Unlock()

			votes := challengeVotes(t, hosts, 1, types.ChallengeKind_CHALLENGE_KIND_EMPTY_CHUNK, hash, []uint32{0, 2, 3})
			nonce := sm.SnapshotState().LatestNonce + 1
			_, err := sm.ApplyDiff(testutil.SignDiff(t, user, "escrow-1", nonce, []*types.DevshardTx{txChallenge(&types.MsgChallenge{
				InferenceId: 1, Kind: types.ChallengeKind_CHALLENGE_KIND_EMPTY_CHUNK, Votes: votes,
			})}))
			require.ErrorIs(t, err, types.ErrInvalidTransition)
			st := sm.SnapshotState()
			require.Equal(t, tc.status, st.Inferences[1].Status)
			require.Equal(t, preInvalid, st.HostStats[slot].Invalid)
		})
	}
}

func TestApplyChallenge_SealedRefused(t *testing.T) {
	hosts := errorTimeoutHosts(t)
	sm, user := newTestSM(t, hosts, 10000)
	_, hash := applyFinishForChallenge(t, sm, user, hosts, 1)
	sm.mu.Lock()
	delete(sm.state.Inferences, 1)
	sm.sealedNonces[1] = sm.state.LatestNonce
	sm.mu.Unlock()

	votes := challengeVotes(t, hosts, 1, types.ChallengeKind_CHALLENGE_KIND_EMPTY_CHUNK, hash, []uint32{0, 2, 3})
	nonce := sm.SnapshotState().LatestNonce + 1
	_, err := sm.ApplyDiff(testutil.SignDiff(t, user, "escrow-1", nonce, []*types.DevshardTx{txChallenge(&types.MsgChallenge{
		InferenceId: 1, Kind: types.ChallengeKind_CHALLENGE_KIND_EMPTY_CHUNK, Votes: votes,
	})}))
	require.ErrorIs(t, err, types.ErrInvalidTransition)
}

func TestApplyChallenge_RefusesNonStructuralKind(t *testing.T) {
	kinds := []types.ChallengeKind{
		types.ChallengeKind_CHALLENGE_KIND_UNSPECIFIED,
		types.ChallengeKind_CHALLENGE_KIND_VALIDATION,
		types.ChallengeKind(99),
	}
	for _, kind := range kinds {
		t.Run(kind.String(), func(t *testing.T) {
			hosts := errorTimeoutHosts(t)
			sm, user := newTestSM(t, hosts, 10000)
			slot, hash := applyFinishForChallenge(t, sm, user, hosts, 1)
			rootBefore, err := sm.ComputeStateRoot()
			require.NoError(t, err)
			preInvalid := sm.SnapshotState().HostStats[slot].Invalid

			votes := challengeVotes(t, hosts, 1, kind, hash, []uint32{0, 2, 3})
			nonce := sm.SnapshotState().LatestNonce + 1
			_, err = sm.ApplyDiff(testutil.SignDiff(t, user, "escrow-1", nonce, []*types.DevshardTx{txChallenge(&types.MsgChallenge{
				InferenceId: 1,
				Kind:        kind,
				Votes:       votes,
			})}))
			require.ErrorIs(t, err, types.ErrUnsupportedChallengeKind)

			st := sm.SnapshotState()
			require.Equal(t, types.StatusFinished, st.Inferences[1].Status)
			require.Equal(t, preInvalid, st.HostStats[slot].Invalid)
			rootAfter, err := sm.ComputeStateRoot()
			require.NoError(t, err)
			require.Equal(t, rootBefore, rootAfter)
		})
	}
}

func TestApplyChallenge_ContextLimitAboveThresholdInvalidates(t *testing.T) {
	hosts := errorTimeoutHosts(t)
	sm, user := newTestSM(t, hosts, 10000)
	slot, hash := applyFinishForChallenge(t, sm, user, hosts, 1)
	preInvalid := sm.SnapshotState().HostStats[slot].Invalid

	votes := challengeVotes(t, hosts, 1, types.ChallengeKind_CHALLENGE_KIND_CONTEXT_LIMIT, hash, []uint32{0, 2, 3})
	nonce := sm.SnapshotState().LatestNonce + 1
	_, err := sm.ApplyDiff(testutil.SignDiff(t, user, "escrow-1", nonce, []*types.DevshardTx{txChallenge(&types.MsgChallenge{
		InferenceId: 1,
		Kind:        types.ChallengeKind_CHALLENGE_KIND_CONTEXT_LIMIT,
		Votes:       votes,
	})}))
	require.NoError(t, err)
	st := sm.SnapshotState()
	require.Equal(t, types.StatusInvalidated, st.Inferences[1].Status)
	require.Equal(t, preInvalid+1, st.HostStats[slot].Invalid)
}

func TestApplyChallenge_StateRootUnchangedOnRefuse(t *testing.T) {
	hosts := errorTimeoutHosts(t)
	sm, user := newTestSM(t, hosts, 10000)
	_, hash := applyFinishForChallenge(t, sm, user, hosts, 1)
	rootBefore, err := sm.ComputeStateRoot()
	require.NoError(t, err)

	votes := challengeVotes(t, hosts, 1, types.ChallengeKind_CHALLENGE_KIND_EMPTY_CHUNK, hash, []uint32{0})
	nonce := sm.SnapshotState().LatestNonce + 1
	_, err = sm.ApplyDiff(testutil.SignDiff(t, user, "escrow-1", nonce, []*types.DevshardTx{txChallenge(&types.MsgChallenge{
		InferenceId: 1, Kind: types.ChallengeKind_CHALLENGE_KIND_EMPTY_CHUNK, Votes: votes,
	})}))
	require.Error(t, err)
	rootAfter, err := sm.ComputeStateRoot()
	require.NoError(t, err)
	require.Equal(t, rootBefore, rootAfter)
}

func TestApplyChallenge_StructuralStrikeLogsAndBumpsInvalid(t *testing.T) {
	hosts := errorTimeoutHosts(t)
	sm, user := newTestSM(t, hosts, 10000)
	slot, hash := applyFinishForChallenge(t, sm, user, hosts, 1)
	before := promtest.ToFloat64(observability.StructuralStrikeCounter("empty_chunk"))
	preInvalid := sm.SnapshotState().HostStats[slot].Invalid

	votes := challengeVotes(t, hosts, 1, types.ChallengeKind_CHALLENGE_KIND_EMPTY_CHUNK, hash, []uint32{0, 2, 3})
	nonce := sm.SnapshotState().LatestNonce + 1
	_, err := sm.ApplyDiff(testutil.SignDiff(t, user, "escrow-1", nonce, []*types.DevshardTx{txChallenge(&types.MsgChallenge{
		InferenceId: 1, Kind: types.ChallengeKind_CHALLENGE_KIND_EMPTY_CHUNK, Votes: votes,
	})}))
	require.NoError(t, err)
	require.Equal(t, preInvalid+1, sm.SnapshotState().HostStats[slot].Invalid)
	require.Equal(t, before+1, promtest.ToFloat64(observability.StructuralStrikeCounter("empty_chunk")))
	// No new settlement fields in this step — HostStats only gains Invalid.
	require.Equal(t, uint32(0), sm.SnapshotState().HostStats[slot].Missed)
}

func challengeDiff(t *testing.T, sm *StateMachine, user *signing.Secp256k1Signer, hosts []*signing.Secp256k1Signer, inferenceID uint64, hash []byte) types.Diff {
	t.Helper()
	votes := challengeVotes(t, hosts, inferenceID, types.ChallengeKind_CHALLENGE_KIND_EMPTY_CHUNK, hash, []uint32{0, 2, 3})
	nonce := sm.SnapshotState().LatestNonce + 1
	return testutil.SignDiff(t, user, "escrow-1", nonce, []*types.DevshardTx{txChallenge(&types.MsgChallenge{
		InferenceId: inferenceID,
		Kind:        types.ChallengeKind_CHALLENGE_KIND_EMPTY_CHUNK,
		Votes:       votes,
	})})
}

func TestApplyChallenge_StrikeMetricOnCommitOnly(t *testing.T) {
	hosts := errorTimeoutHosts(t)
	sm, user := newTestSM(t, hosts, 10000)
	_, hash := applyFinishForChallenge(t, sm, user, hosts, 1)
	diff := challengeDiff(t, sm, user, hosts, 1, hash)
	nonce := diff.Nonce
	before := promtest.ToFloat64(observability.StructuralStrikeCounter("empty_chunk"))

	vd, err := sm.PreviewLocalBestEffort(nonce, diff.Txs)
	require.NoError(t, err)
	require.Equal(t, before, promtest.ToFloat64(observability.StructuralStrikeCounter("empty_chunk")))
	require.Equal(t, types.StatusFinished, sm.SnapshotState().Inferences[1].Status)

	require.True(t, sm.CommitValidated(vd))
	require.Equal(t, before+1, promtest.ToFloat64(observability.StructuralStrikeCounter("empty_chunk")))
	require.Equal(t, types.StatusInvalidated, sm.SnapshotState().Inferences[1].Status)
}

func TestApplyChallenge_SkippedCommitDoesNotCountStrike(t *testing.T) {
	hosts := errorTimeoutHosts(t)
	sm, user := newTestSM(t, hosts, 10000)
	_, hash := applyFinishForChallenge(t, sm, user, hosts, 1)
	diff := challengeDiff(t, sm, user, hosts, 1, hash)
	before := promtest.ToFloat64(observability.StructuralStrikeCounter("empty_chunk"))

	vd, err := sm.PreviewLocalBestEffort(diff.Nonce, diff.Txs)
	require.NoError(t, err)
	_, err = sm.ApplyLocal(diff.Nonce, nil)
	require.NoError(t, err)
	require.False(t, sm.CommitValidated(vd))
	require.Equal(t, before, promtest.ToFloat64(observability.StructuralStrikeCounter("empty_chunk")))
	require.Equal(t, types.StatusFinished, sm.SnapshotState().Inferences[1].Status)
}

func TestApplyChallenge_ReplayDoesNotCountStrike(t *testing.T) {
	hosts := errorTimeoutHosts(t)
	sm, user := newTestSM(t, hosts, 10000)
	slot, hash := applyFinishForChallenge(t, sm, user, hosts, 1)
	diff := challengeDiff(t, sm, user, hosts, 1, hash)
	before := promtest.ToFloat64(observability.StructuralStrikeCounter("empty_chunk"))

	_, err := sm.ApplyLocalPersisted(diff.Nonce, diff.Txs)
	require.NoError(t, err)
	require.Equal(t, before, promtest.ToFloat64(observability.StructuralStrikeCounter("empty_chunk")))
	require.Equal(t, types.StatusInvalidated, sm.SnapshotState().Inferences[1].Status)
	require.Equal(t, uint32(1), sm.SnapshotState().HostStats[slot].Invalid)
}
