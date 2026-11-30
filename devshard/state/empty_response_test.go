package state

import (
	"bytes"
	"crypto/sha256"
	"testing"

	"github.com/stretchr/testify/require"

	"devshard/internal/testutil"
	"devshard/types"
)

func TestApplyEmptyResponse_Cancels(t *testing.T) {
	hosts := errorTimeoutHosts(t)
	sm, user := newTestSM(t, hosts, 10000)
	slot := applyStartConfirm(t, sm, user, hosts, 1)
	payload := []byte("data: {\"error\":{\"message\":\"boom\"}}\n\n")
	sum := sha256.Sum256(payload)
	finish := signedFinish(t, hosts, 1, slot, 80, 0, sum[:])
	nonce := sm.SnapshotState().LatestNonce + 1
	_, err := sm.ApplyDiff(testutil.SignDiff(t, user, "escrow-1", nonce, []*types.DevshardTx{txFinish(finish)}))
	require.NoError(t, err)
	pre := sm.SnapshotState()

	nonce++
	_, err = sm.ApplyDiff(testutil.SignDiff(t, user, "escrow-1", nonce, []*types.DevshardTx{{
		Tx: &types.DevshardTx_EmptyResponse{EmptyResponse: &types.MsgEmptyResponse{
			InferenceId: 1, EscrowId: "escrow-1", Payload: payload,
		}},
	}}))
	require.NoError(t, err)

	st := sm.SnapshotState()
	require.Equal(t, types.StatusCancelled, st.Inferences[1].Status)
	require.Equal(t, pre.HostStats[slot].Cancelled+1, st.HostStats[slot].Cancelled)
	require.Equal(t, pre.HostStats[slot].Failed, st.HostStats[slot].Failed)
	require.Equal(t, pre.HostStats[slot].Invalid, st.HostStats[slot].Invalid)
	require.Equal(t, uint32(0), st.Inferences[1].VotesValid)
	require.Equal(t, pre.HostStats[slot].Validated, st.HostStats[slot].Validated)
}

func TestApplyEmptyResponse_HashMismatchStops(t *testing.T) {
	hosts := errorTimeoutHosts(t)
	sm, user := newTestSM(t, hosts, 10000)
	slot := applyStartConfirm(t, sm, user, hosts, 1)
	payload := []byte("data: [DONE]\n\n")
	sum := sha256.Sum256(payload)
	finish := signedFinish(t, hosts, 1, slot, 80, 0, sum[:])
	nonce := sm.SnapshotState().LatestNonce + 1
	_, err := sm.ApplyDiff(testutil.SignDiff(t, user, "escrow-1", nonce, []*types.DevshardTx{txFinish(finish)}))
	require.NoError(t, err)

	nonce++
	_, err = sm.ApplyDiff(testutil.SignDiff(t, user, "escrow-1", nonce, []*types.DevshardTx{{
		Tx: &types.DevshardTx_EmptyResponse{EmptyResponse: &types.MsgEmptyResponse{
			InferenceId: 1, EscrowId: "escrow-1", Payload: []byte("other"),
		}},
	}}))
	require.Error(t, err)
	require.Equal(t, types.StatusFinished, sm.SnapshotState().Inferences[1].Status)
	require.Equal(t, uint32(0), sm.SnapshotState().HostStats[slot].Cancelled)
}

func TestApplyEmptyResponse_ContentTokensRefused(t *testing.T) {
	hosts := errorTimeoutHosts(t)
	sm, user := newTestSM(t, hosts, 10000)
	slot := applyStartConfirm(t, sm, user, hosts, 1)
	payload := []byte("data: {\"choices\":[{\"delta\":{\"content\":\"hi\"}}]}\n\n")
	sum := sha256.Sum256(payload)
	finish := signedFinish(t, hosts, 1, slot, 80, 1, sum[:])
	nonce := sm.SnapshotState().LatestNonce + 1
	_, err := sm.ApplyDiff(testutil.SignDiff(t, user, "escrow-1", nonce, []*types.DevshardTx{txFinish(finish)}))
	require.NoError(t, err)

	nonce++
	_, err = sm.ApplyDiff(testutil.SignDiff(t, user, "escrow-1", nonce, []*types.DevshardTx{{
		Tx: &types.DevshardTx_EmptyResponse{EmptyResponse: &types.MsgEmptyResponse{
			InferenceId: 1, EscrowId: "escrow-1", Payload: payload,
		}},
	}}))
	require.Error(t, err)
	require.Equal(t, types.StatusFinished, sm.SnapshotState().Inferences[1].Status)
}

func TestApplyEmptyResponse_OverCapRefused(t *testing.T) {
	hosts := errorTimeoutHosts(t)
	sm, user := newTestSM(t, hosts, 10000)
	slot := applyStartConfirm(t, sm, user, hosts, 1)
	payload := bytes.Repeat([]byte("a"), types.MaxRequestEvidenceBytes+1)
	sum := sha256.Sum256(payload)
	finish := signedFinish(t, hosts, 1, slot, 80, 0, sum[:])
	nonce := sm.SnapshotState().LatestNonce + 1
	_, err := sm.ApplyDiff(testutil.SignDiff(t, user, "escrow-1", nonce, []*types.DevshardTx{txFinish(finish)}))
	require.NoError(t, err)

	nonce++
	_, err = sm.ApplyDiff(testutil.SignDiff(t, user, "escrow-1", nonce, []*types.DevshardTx{{
		Tx: &types.DevshardTx_EmptyResponse{EmptyResponse: &types.MsgEmptyResponse{
			InferenceId: 1, EscrowId: "escrow-1", Payload: payload,
		}},
	}}))
	require.Error(t, err)
	require.Equal(t, types.StatusFinished, sm.SnapshotState().Inferences[1].Status)
	require.Equal(t, uint32(0), sm.SnapshotState().HostStats[slot].Cancelled)
}

func TestApplyEmptyResponse_AtCapCancels(t *testing.T) {
	hosts := errorTimeoutHosts(t)
	sm, user := newTestSM(t, hosts, 10000)
	slot := applyStartConfirm(t, sm, user, hosts, 1)
	payload := bytes.Repeat([]byte("a"), types.MaxRequestEvidenceBytes)
	sum := sha256.Sum256(payload)
	finish := signedFinish(t, hosts, 1, slot, 80, 0, sum[:])
	nonce := sm.SnapshotState().LatestNonce + 1
	_, err := sm.ApplyDiff(testutil.SignDiff(t, user, "escrow-1", nonce, []*types.DevshardTx{txFinish(finish)}))
	require.NoError(t, err)

	nonce++
	_, err = sm.ApplyDiff(testutil.SignDiff(t, user, "escrow-1", nonce, []*types.DevshardTx{{
		Tx: &types.DevshardTx_EmptyResponse{EmptyResponse: &types.MsgEmptyResponse{
			InferenceId: 1, EscrowId: "escrow-1", Payload: payload,
		}},
	}}))
	require.NoError(t, err)
	require.Equal(t, types.StatusCancelled, sm.SnapshotState().Inferences[1].Status)
	require.Equal(t, uint32(1), sm.SnapshotState().HostStats[slot].Cancelled)
}

func TestVerifyChallenge_Empty200_Cancels(t *testing.T) {
	TestApplyEmptyResponse_Cancels(t)
}

func TestVerifyChallenge_Empty200_HashMismatchStops(t *testing.T) {
	TestApplyEmptyResponse_HashMismatchStops(t)
}

func TestVerifyChallenge_ValidationKind_InvalidOpensChallenged(t *testing.T) {
	hosts := errorTimeoutHosts(t)
	sm, user := newTestSM(t, hosts, 10000)
	applyStartConfirmFinish(t, sm, user, hosts, 1)
	valMsg := &types.MsgValidation{InferenceId: 1, ValidatorSlot: 0, Valid: false, EscrowId: "escrow-1"}
	valMsg.ProposerSig = testutil.SignProposerTx(t, hosts[0], valMsg)
	nonce := sm.SnapshotState().LatestNonce + 1
	_, err := sm.ApplyDiff(testutil.SignDiff(t, user, "escrow-1", nonce, []*types.DevshardTx{txValidation(valMsg)}))
	require.NoError(t, err)
	st := sm.SnapshotState()
	require.Equal(t, types.StatusChallenged, st.Inferences[1].Status)
	require.Equal(t, uint32(1), st.Inferences[1].VotesInvalid)
}

func TestVerifyChallenge_ValidationKind_ValidCreditsPass(t *testing.T) {
	hosts := errorTimeoutHosts(t)
	sm, user := newTestSM(t, hosts, 10000)
	applyStartConfirmFinish(t, sm, user, hosts, 1)
	valMsg := &types.MsgValidation{InferenceId: 1, ValidatorSlot: 0, Valid: true, EscrowId: "escrow-1"}
	valMsg.ProposerSig = testutil.SignProposerTx(t, hosts[0], valMsg)
	nonce := sm.SnapshotState().LatestNonce + 1
	_, err := sm.ApplyDiff(testutil.SignDiff(t, user, "escrow-1", nonce, []*types.DevshardTx{txValidation(valMsg)}))
	require.NoError(t, err)
	st := sm.SnapshotState()
	require.Equal(t, types.StatusFinished, st.Inferences[1].Status)
	require.Equal(t, uint32(1), st.HostStats[st.Inferences[1].ExecutorSlot].Validated)
	require.Equal(t, uint32(1), st.Inferences[1].VotesValid)
}

func TestChallenge_StructuralNone_NoValidationPass(t *testing.T) {
	hosts := errorTimeoutHosts(t)
	sm, user := newTestSM(t, hosts, 10000)
	slot := applyStartConfirm(t, sm, user, hosts, 1)
	payload := []byte("data: [DONE]\n\n")
	sum := sha256.Sum256(payload)
	finish := signedFinish(t, hosts, 1, slot, 80, 0, sum[:])
	nonce := sm.SnapshotState().LatestNonce + 1
	_, err := sm.ApplyDiff(testutil.SignDiff(t, user, "escrow-1", nonce, []*types.DevshardTx{txFinish(finish)}))
	require.NoError(t, err)
	nonce++
	_, err = sm.ApplyDiff(testutil.SignDiff(t, user, "escrow-1", nonce, []*types.DevshardTx{{
		Tx: &types.DevshardTx_EmptyResponse{EmptyResponse: &types.MsgEmptyResponse{
			InferenceId: 1, EscrowId: "escrow-1", Payload: payload,
		}},
	}}))
	require.NoError(t, err)
	st := sm.SnapshotState()
	require.Equal(t, types.StatusCancelled, st.Inferences[1].Status)
	require.Equal(t, uint32(0), st.HostStats[slot].Validated)
	require.Equal(t, uint32(0), st.Inferences[1].VotesValid)
}

func TestApplyChallenge_ValidationVoteRefused(t *testing.T) {
	hosts := errorTimeoutHosts(t)
	sm, user := newTestSM(t, hosts, 10000)
	_, hash := applyFinishForChallenge(t, sm, user, hosts, 1)
	votes := challengeVotes(t, hosts, 1, types.ChallengeKind_CHALLENGE_KIND_VALIDATION, hash, []uint32{0, 2, 3})
	nonce := sm.SnapshotState().LatestNonce + 1
	_, err := sm.ApplyDiff(testutil.SignDiff(t, user, "escrow-1", nonce, []*types.DevshardTx{txChallenge(&types.MsgChallenge{
		InferenceId: 1,
		Kind:        types.ChallengeKind_CHALLENGE_KIND_VALIDATION,
		Votes:       votes,
	})}))
	require.ErrorIs(t, err, types.ErrUnsupportedChallengeKind)
	require.Equal(t, types.StatusFinished, sm.SnapshotState().Inferences[1].Status)
}
