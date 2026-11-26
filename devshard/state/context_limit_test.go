package state

import (
	"testing"

	"github.com/stretchr/testify/require"

	"devshard/internal/testutil"
	"devshard/signing"
	"devshard/types"
)

func TestGateway_TriggersContextLimitRecount(t *testing.T) {
	branch, ok := SelectContextLimitBranch(true, 80, 64, 100, true)
	require.True(t, ok)
	require.Equal(t, types.ContextLimitBranch_CONTEXT_LIMIT_BRANCH_RECOUNT, branch)
	branch, ok = SelectContextLimitBranch(false, 80, 64, 100, true)
	require.True(t, ok)
	require.Equal(t, types.ContextLimitBranch_CONTEXT_LIMIT_BRANCH_RECOUNT, branch)
}

func TestGateway_TriggersContextErrorChallenge(t *testing.T) {
	branch, ok := SelectContextLimitBranch(true, 80, 64, 200, true)
	require.True(t, ok)
	require.Equal(t, types.ContextLimitBranch_CONTEXT_LIMIT_BRANCH_CONTEXT_ERROR, branch)
	_, ok = SelectContextLimitBranch(true, 80, 64, 0, false)
	require.False(t, ok)
}

func TestContextLimit_InputSpread(t *testing.T) {
	model := types.DeepSeekV4FlashModelID
	fault, err := ContextLimitFault(types.ContextLimitBranch_CONTEXT_LIMIT_BRANCH_RECOUNT, 10, 80, 64, 1000, model)
	require.NoError(t, err)
	require.Equal(t, types.ChallengeFault_CHALLENGE_FAULT_NONE, fault)
	fault, err = ContextLimitFault(types.ContextLimitBranch_CONTEXT_LIMIT_BRANCH_RECOUNT, 10, 200, 64, 1000, model)
	require.NoError(t, err)
	require.Equal(t, types.ChallengeFault_CHALLENGE_FAULT_STRIKE, fault)

	fault, err = ContextLimitFault(types.ContextLimitBranch_CONTEXT_LIMIT_BRANCH_CONTEXT_ERROR, 120, 80, 64, 200, model)
	require.NoError(t, err)
	require.Equal(t, types.ChallengeFault_CHALLENGE_FAULT_NONE, fault)
	fault, err = ContextLimitFault(types.ContextLimitBranch_CONTEXT_LIMIT_BRANCH_CONTEXT_ERROR, 10, 80, 64, 200, model)
	require.NoError(t, err)
	require.Equal(t, types.ChallengeFault_CHALLENGE_FAULT_STRIKE, fault)

	_, err = ContextLimitFault(types.ContextLimitBranch_CONTEXT_LIMIT_BRANCH_CONTEXT_ERROR, 120, 80, 64, 200, "llama")
	require.ErrorIs(t, err, ErrContextLimitAbstain)
	fault, err = ContextLimitFault(types.ContextLimitBranch_CONTEXT_LIMIT_BRANCH_CONTEXT_ERROR, 10, 80, 64, 200, "llama")
	require.NoError(t, err)
	require.Equal(t, types.ChallengeFault_CHALLENGE_FAULT_STRIKE, fault)
}

func TestApplyContextLimit_WithinSpreadDoesNotCancel(t *testing.T) {
	hosts := errorTimeoutHosts(t)
	sm, user := newTestSM(t, hosts, 10000)
	model := types.DeepSeekV4FlashModelID
	slot := applyStartModel(t, sm, user, hosts, 1, model)
	hash := []byte(errorTimeoutResponseHash)
	finish := signedFinish(t, hosts, 1, slot, 80, 40, hash)
	nonce := sm.SnapshotState().LatestNonce + 1
	_, err := sm.ApplyDiff(testutil.SignDiff(t, user, "escrow-1", nonce, []*types.DevshardTx{txFinish(finish)}))
	require.NoError(t, err)
	rec := sm.SnapshotState().Inferences[1]
	msg := contextLimitMsg(t, hosts, rec, 10, types.ContextLimitBranch_CONTEXT_LIMIT_BRANCH_RECOUNT, []uint32{0, 2, 3})
	nonce = sm.SnapshotState().LatestNonce + 1
	_, err = sm.ApplyDiff(testutil.SignDiff(t, user, "escrow-1", nonce, []*types.DevshardTx{{
		Tx: &types.DevshardTx_ContextLimit{ContextLimit: msg},
	}}))
	require.Error(t, err)
	require.Equal(t, types.StatusFinished, sm.SnapshotState().Inferences[1].Status)
	require.Zero(t, sm.SnapshotState().HostStats[slot].Cancelled)
}

func applyStartModel(t *testing.T, sm *StateMachine, user *signing.Secp256k1Signer, hosts []*signing.Secp256k1Signer, inferenceID uint64, model string) uint32 {
	t.Helper()
	executorSlot := uint32(inferenceID % uint64(len(hosts)))
	nonce := sm.SnapshotState().LatestNonce + 1
	_, err := sm.ApplyDiff(testutil.SignDiff(t, user, "escrow-1", nonce, []*types.DevshardTx{txStart(&types.MsgStartInference{
		InferenceId: inferenceID, PromptHash: []byte("prompt"), Model: model,
		InputLength: 100, MaxTokens: testutil.TestMaxTokens,
	})}))
	require.NoError(t, err)
	execSig := testutil.SignExecutorReceipt(t, hosts[executorSlot], "escrow-1", inferenceID, []byte("prompt"), model, 100, testutil.TestMaxTokens)
	nonce++
	_, err = sm.ApplyDiff(testutil.SignDiff(t, user, "escrow-1", nonce, []*types.DevshardTx{txConfirm(&types.MsgConfirmStart{
		InferenceId: inferenceID, ExecutorSig: execSig,
	})}))
	require.NoError(t, err)
	return executorSlot
}

func TestApplyContextLimit_CancelsFromGradedTuple(t *testing.T) {
	hosts := errorTimeoutHosts(t)
	sm, user := newTestSM(t, hosts, 10000)
	slot, _ := applyFinishForChallenge(t, sm, user, hosts, 1)
	rec := sm.SnapshotState().Inferences[1]
	preBal := sm.SnapshotState().Balance
	msg := contextLimitMsg(t, hosts, rec, 10, types.ContextLimitBranch_CONTEXT_LIMIT_BRANCH_RECOUNT, []uint32{0, 2, 3})

	nonce := sm.SnapshotState().LatestNonce + 1
	_, err := sm.ApplyDiff(testutil.SignDiff(t, user, "escrow-1", nonce, []*types.DevshardTx{{
		Tx: &types.DevshardTx_ContextLimit{ContextLimit: msg},
	}}))
	require.NoError(t, err)
	st := sm.SnapshotState()
	require.Equal(t, types.StatusCancelled, st.Inferences[1].Status)
	require.Equal(t, preBal+rec.ActualCost, st.Balance)
	require.Equal(t, uint32(1), st.HostStats[slot].Cancelled)
	require.Zero(t, st.HostStats[slot].Invalid)

	bare := challengeVotes(t, hosts, 1, types.ChallengeKind_CHALLENGE_KIND_CONTEXT_LIMIT, rec.ResponseHash, []uint32{0, 2, 3})
	nonce = sm.SnapshotState().LatestNonce + 1
	_, err = sm.ApplyDiff(testutil.SignDiff(t, user, "escrow-1", nonce, []*types.DevshardTx{txChallenge(&types.MsgChallenge{
		InferenceId: 1,
		Kind:        types.ChallengeKind_CHALLENGE_KIND_CONTEXT_LIMIT,
		Votes:       bare,
	})}))
	require.ErrorIs(t, err, types.ErrUnsupportedChallengeKind)
}

func contextLimitMsg(t *testing.T, hosts []*signing.Secp256k1Signer, rec *types.InferenceRecord, rendered uint64, branch types.ContextLimitBranch, slots []uint32) *types.MsgContextLimit {
	t.Helper()
	content := &types.ContextLimitGradeContent{
		EscrowId:    "escrow-1",
		InferenceId: 1,
		Branch:      branch,
		Rendered:    rendered,
		MaxModelLen: 1000,
		MaxTokens:   rec.MaxTokens,
		PromptHash:  rec.PromptHash,
	}
	msg := &types.MsgContextLimit{
		InferenceId: 1,
		EscrowId:    "escrow-1",
		Branch:      branch,
		Rendered:    rendered,
		MaxModelLen: 1000,
		MaxTokens:   rec.MaxTokens,
		PromptHash:  append([]byte(nil), rec.PromptHash...),
	}
	data, err := types.CanonicalSignedBytes(content)
	require.NoError(t, err)
	for _, slot := range slots {
		sig, err := hosts[slot].Sign(data)
		require.NoError(t, err)
		msg.Sigs = append(msg.Sigs, &types.ContextLimitSig{VoterSlot: slot, Signature: sig})
	}
	return msg
}
