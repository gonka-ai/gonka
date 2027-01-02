package state

import (
	"fmt"
	"math"
	"testing"

	"github.com/stretchr/testify/require"

	"devshard/internal/testutil"
	"devshard/signing"
	"devshard/storage"
	"devshard/types"
)

const balanceForReservationWithoutFee = 100 + testutil.TestMaxTokens

func newTestSM(t *testing.T, hosts []*signing.Secp256k1Signer, balance uint64) (*StateMachine, *signing.Secp256k1Signer) {
	t.Helper()
	user := testutil.MustGenerateKey(t)
	group := testutil.MakeGroup(hosts)
	config := testutil.DefaultConfig(len(hosts))
	verifier := signing.NewSecp256k1Verifier()
	store := testutil.MustMemoryStore(t, "escrow-1", user.Address(), config, group, balance)
	sm, err := NewStateMachine("escrow-1", config, group, balance, user.Address(), verifier, store,
		WithStateRootAndProtocolVersion("v6"))
	require.NoError(t, err)
	return sm, user
}

func TestNewStateMachine_NormalizesInferenceSealGraceNonces(t *testing.T) {
	hosts := []*signing.Secp256k1Signer{
		testutil.MustGenerateKey(t),
		testutil.MustGenerateKey(t),
		testutil.MustGenerateKey(t),
	}
	user := testutil.MustGenerateKey(t)
	group := testutil.MakeGroup(hosts)
	verifier := signing.NewSecp256k1Verifier()
	config := types.SessionConfig{TokenPrice: 1, VoteThreshold: 1}

	sm, err := NewStateMachine("escrow-1", config, group, 1000, user.Address(), verifier, testutil.MustMemoryStore(t, "escrow-1", user.Address(), config, group, 1000))
	require.NoError(t, err)

	st := sm.SnapshotState()
	require.Equal(t, types.DefaultInferenceSealGraceNonces(len(group)), st.Config.InferenceSealGraceNonces)
}

func txStart(msg *types.MsgStartInference) *types.DevshardTx {
	return &types.DevshardTx{Tx: &types.DevshardTx_StartInference{StartInference: msg}}
}

func txConfirm(msg *types.MsgConfirmStart) *types.DevshardTx {
	return &types.DevshardTx{Tx: &types.DevshardTx_ConfirmStart{ConfirmStart: msg}}
}

func txFinish(msg *types.MsgFinishInference) *types.DevshardTx {
	return &types.DevshardTx{Tx: &types.DevshardTx_FinishInference{FinishInference: msg}}
}

func txTimeout(msg *types.MsgTimeoutInference) *types.DevshardTx {
	return &types.DevshardTx{Tx: &types.DevshardTx_TimeoutInference{TimeoutInference: msg}}
}

func txErrorMiss(msg *types.MsgErrorMiss) *types.DevshardTx {
	return &types.DevshardTx{Tx: &types.DevshardTx_ErrorMiss{ErrorMiss: msg}}
}

func txValidation(msg *types.MsgValidation) *types.DevshardTx {
	return &types.DevshardTx{Tx: &types.DevshardTx_Validation{Validation: msg}}
}

func txVote(msg *types.MsgValidationVote) *types.DevshardTx {
	return &types.DevshardTx{Tx: &types.DevshardTx_ValidationVote{ValidationVote: msg}}
}

func txFinalize() *types.DevshardTx {
	return &types.DevshardTx{Tx: &types.DevshardTx_FinalizeRound{FinalizeRound: &types.MsgFinalizeRound{}}}
}

func TestApplyDiff_UserSigVerification(t *testing.T) {
	hosts := []*signing.Secp256k1Signer{testutil.MustGenerateKey(t), testutil.MustGenerateKey(t)}
	sm, user := newTestSM(t, hosts, 10000)
	wrongUser := testutil.MustGenerateKey(t)

	diff := testutil.SignDiff(t, wrongUser, "escrow-1", 1, nil)
	_, err := sm.ApplyDiff(diff)
	require.ErrorIs(t, err, types.ErrInvalidUserSig)

	diff = testutil.SignDiff(t, user, "escrow-1", 1, nil)
	_, err = sm.ApplyDiff(diff)
	require.NoError(t, err)
}

func TestValidateDiff_DoesNotCommit(t *testing.T) {
	hosts := []*signing.Secp256k1Signer{testutil.MustGenerateKey(t), testutil.MustGenerateKey(t)}
	sm, user := newTestSM(t, hosts, 10000)

	txs := []*types.DevshardTx{txStart(&types.MsgStartInference{
		InferenceId: 1,
		PromptHash:  []byte("prompt"),
		Model:       "llama",
		InputLength: 100,
		MaxTokens:   testutil.TestMaxTokens,
	})}
	probe, _ := newTestSM(t, hosts, 10000)
	root, err := probe.ApplyLocal(1, txs)
	require.NoError(t, err)
	diff := testutil.SignDiffWithRoot(t, user, "escrow-1", 1, txs, root)

	vd, err := sm.ValidateDiff(diff)
	require.NoError(t, err)
	require.Equal(t, root, vd.Root)
	require.Equal(t, uint64(0), sm.LatestNonce(), "ValidateDiff must not commit")

	require.True(t, sm.CommitValidated(vd))
	require.Equal(t, uint64(1), sm.LatestNonce())
	committedRoot, err := sm.ComputeStateRoot()
	require.NoError(t, err)
	require.Equal(t, root, committedRoot)

	require.False(t, sm.CommitValidated(vd))
	require.Equal(t, uint64(1), sm.LatestNonce())
}

func TestPreviewLocalBestEffort_DoesNotCommit(t *testing.T) {
	hosts := []*signing.Secp256k1Signer{testutil.MustGenerateKey(t), testutil.MustGenerateKey(t)}
	sm, _ := newTestSM(t, hosts, 10000)

	txs := []*types.DevshardTx{txStart(&types.MsgStartInference{
		InferenceId: 1,
		PromptHash:  []byte("prompt"),
		Model:       "llama",
		InputLength: 100,
		MaxTokens:   testutil.TestMaxTokens,
	})}
	vd, err := sm.PreviewLocalBestEffort(1, txs)
	require.NoError(t, err)
	require.Len(t, vd.Applied, 1)
	require.NotEmpty(t, vd.Root)
	require.Equal(t, uint64(0), sm.LatestNonce(), "PreviewLocalBestEffort must not commit")

	root2, applied2, err := sm.ApplyLocalBestEffort(1, txs)
	require.NoError(t, err)
	require.Equal(t, vd.Root, root2)
	require.Len(t, applied2, 1)
	require.Equal(t, uint64(1), sm.LatestNonce())
}

func TestApplyDiff_StartInference(t *testing.T) {
	hosts := []*signing.Secp256k1Signer{testutil.MustGenerateKey(t), testutil.MustGenerateKey(t), testutil.MustGenerateKey(t)}
	sm, user := newTestSM(t, hosts, 10000)

	diff := testutil.SignDiff(t, user, "escrow-1", 1, []*types.DevshardTx{txStart(&types.MsgStartInference{
		InferenceId: 1,
		PromptHash:  []byte("prompt"),
		Model:       "llama",
		InputLength: 100,
		MaxTokens:   testutil.TestMaxTokens,
	})})
	_, err := sm.ApplyDiff(diff)
	require.NoError(t, err)

	state := sm.SnapshotState()
	rec := state.Inferences[1]
	require.NotNil(t, rec)
	require.Equal(t, types.StatusPending, rec.Status)
	require.Equal(t, uint64(164), rec.ReservedCost)
	require.Equal(t, uint64(10000-164), state.Balance)
	require.Equal(t, uint32(1), rec.ExecutorSlot)
}

func TestApplyDiff_StartInference_ProtocolVersionMismatch(t *testing.T) {
	hosts := []*signing.Secp256k1Signer{testutil.MustGenerateKey(t), testutil.MustGenerateKey(t), testutil.MustGenerateKey(t)}
	sm, user := newTestSM(t, hosts, 10000)

	diff := testutil.SignDiff(t, user, "escrow-1", 1, []*types.DevshardTx{txStart(&types.MsgStartInference{
		InferenceId:     1,
		PromptHash:      []byte("prompt"),
		Model:           "llama",
		InputLength:     100,
		MaxTokens:       testutil.TestMaxTokens,
		ProtocolVersion: "other-version",
	})})
	_, err := sm.ApplyDiff(diff)
	require.ErrorIs(t, err, types.ErrProtocolVersionMismatch)
}

func TestApplyDiff_ConfirmStart(t *testing.T) {
	hosts := []*signing.Secp256k1Signer{testutil.MustGenerateKey(t), testutil.MustGenerateKey(t), testutil.MustGenerateKey(t)}
	sm, user := newTestSM(t, hosts, 10000)

	diff := testutil.SignDiff(t, user, "escrow-1", 1, []*types.DevshardTx{txStart(&types.MsgStartInference{
		InferenceId: 1, PromptHash: []byte("prompt"), Model: "llama",
		InputLength: 100, MaxTokens: testutil.TestMaxTokens,
	})})
	_, err := sm.ApplyDiff(diff)
	require.NoError(t, err)

	execSig := testutil.SignExecutorReceipt(t, hosts[1], "escrow-1", 1, []byte("prompt"), "llama", 100, testutil.TestMaxTokens)
	diff = testutil.SignDiff(t, user, "escrow-1", 2, []*types.DevshardTx{txConfirm(&types.MsgConfirmStart{
		InferenceId: 1, ExecutorSig: execSig,
	})})
	_, err = sm.ApplyDiff(diff)
	require.NoError(t, err)

	state := sm.SnapshotState()
	require.Equal(t, types.StatusStarted, state.Inferences[1].Status)
}

func TestApplyDiff_ConfirmStart_InvalidReceipt(t *testing.T) {
	hosts := []*signing.Secp256k1Signer{testutil.MustGenerateKey(t), testutil.MustGenerateKey(t), testutil.MustGenerateKey(t)}
	sm, user := newTestSM(t, hosts, 10000)

	diff := testutil.SignDiff(t, user, "escrow-1", 1, []*types.DevshardTx{txStart(&types.MsgStartInference{
		InferenceId: 1, PromptHash: []byte("prompt"), Model: "llama",
		InputLength: 100, MaxTokens: testutil.TestMaxTokens,
	})})
	_, err := sm.ApplyDiff(diff)
	require.NoError(t, err)

	execSig := testutil.SignExecutorReceipt(t, hosts[0], "escrow-1", 1, []byte("prompt"), "llama", 100, testutil.TestMaxTokens)
	diff = testutil.SignDiff(t, user, "escrow-1", 2, []*types.DevshardTx{txConfirm(&types.MsgConfirmStart{
		InferenceId: 1, ExecutorSig: execSig,
	})})
	_, err = sm.ApplyDiff(diff)
	require.ErrorIs(t, err, types.ErrInvalidExecutorSig)
}

func TestApplyDiff_FinishInference(t *testing.T) {
	hosts := []*signing.Secp256k1Signer{testutil.MustGenerateKey(t), testutil.MustGenerateKey(t), testutil.MustGenerateKey(t)}
	sm, user := newTestSM(t, hosts, 10000)

	diff := testutil.SignDiff(t, user, "escrow-1", 1, []*types.DevshardTx{txStart(&types.MsgStartInference{
		InferenceId: 1, PromptHash: []byte("prompt"), Model: "llama",
		InputLength: 100, MaxTokens: testutil.TestMaxTokens,
	})})
	_, err := sm.ApplyDiff(diff)
	require.NoError(t, err)

	execSig := testutil.SignExecutorReceipt(t, hosts[1], "escrow-1", 1, []byte("prompt"), "llama", 100, testutil.TestMaxTokens)
	diff = testutil.SignDiff(t, user, "escrow-1", 2, []*types.DevshardTx{txConfirm(&types.MsgConfirmStart{
		InferenceId: 1, ExecutorSig: execSig,
	})})
	_, err = sm.ApplyDiff(diff)
	require.NoError(t, err)

	finishMsg := &types.MsgFinishInference{
		InferenceId: 1, ResponseHash: testutil.TestResponseHash, ServedHash: testutil.TestServedHash,
		InputTokens: 80, OutputTokens: 40, ExecutorSlot: 1,
		EscrowId: "escrow-1",
	}
	finishMsg.ProposerSig = testutil.SignProposerTx(t, hosts[1], finishMsg)

	diff = testutil.SignDiff(t, user, "escrow-1", 3, []*types.DevshardTx{txFinish(finishMsg)})
	_, err = sm.ApplyDiff(diff)
	require.NoError(t, err)

	state := sm.SnapshotState()
	rec := state.Inferences[1]
	require.Equal(t, types.StatusFinished, rec.Status)
	require.Equal(t, uint64(120), rec.ActualCost)
	require.Equal(t, uint64(10000-164+44), state.Balance)
	require.Equal(t, uint64(120), state.HostStats[1].Cost)
}

func TestApplyDiff_FinishInference_WrongExecutorSlot(t *testing.T) {
	hosts := []*signing.Secp256k1Signer{testutil.MustGenerateKey(t), testutil.MustGenerateKey(t), testutil.MustGenerateKey(t)}
	sm, user := newTestSM(t, hosts, 10000)

	diff := testutil.SignDiff(t, user, "escrow-1", 1, []*types.DevshardTx{txStart(&types.MsgStartInference{
		InferenceId: 1, PromptHash: []byte("prompt"), Model: "llama",
		InputLength: 100, MaxTokens: testutil.TestMaxTokens,
	})})
	_, err := sm.ApplyDiff(diff)
	require.NoError(t, err)

	execSig := testutil.SignExecutorReceipt(t, hosts[1], "escrow-1", 1, []byte("prompt"), "llama", 100, testutil.TestMaxTokens)
	diff = testutil.SignDiff(t, user, "escrow-1", 2, []*types.DevshardTx{txConfirm(&types.MsgConfirmStart{
		InferenceId: 1, ExecutorSig: execSig,
	})})
	_, err = sm.ApplyDiff(diff)
	require.NoError(t, err)

	finishMsg := &types.MsgFinishInference{
		InferenceId: 1, ResponseHash: testutil.TestResponseHash, ServedHash: testutil.TestServedHash,
		InputTokens: 80, OutputTokens: 40, ExecutorSlot: 2,
		EscrowId: "escrow-1",
	}
	finishMsg.ProposerSig = testutil.SignProposerTx(t, hosts[0], finishMsg)

	diff = testutil.SignDiff(t, user, "escrow-1", 3, []*types.DevshardTx{txFinish(finishMsg)})
	_, err = sm.ApplyDiff(diff)
	require.ErrorIs(t, err, types.ErrWrongExecutorSlot)
}

func TestApplyDiff_FinishInference_InvalidProposerSig(t *testing.T) {
	hosts := []*signing.Secp256k1Signer{testutil.MustGenerateKey(t), testutil.MustGenerateKey(t), testutil.MustGenerateKey(t)}
	sm, user := newTestSM(t, hosts, 10000)

	diff := testutil.SignDiff(t, user, "escrow-1", 1, []*types.DevshardTx{txStart(&types.MsgStartInference{
		InferenceId: 1, PromptHash: []byte("prompt"), Model: "llama",
		InputLength: 100, MaxTokens: testutil.TestMaxTokens,
	})})
	_, err := sm.ApplyDiff(diff)
	require.NoError(t, err)

	execSig := testutil.SignExecutorReceipt(t, hosts[1], "escrow-1", 1, []byte("prompt"), "llama", 100, testutil.TestMaxTokens)
	diff = testutil.SignDiff(t, user, "escrow-1", 2, []*types.DevshardTx{txConfirm(&types.MsgConfirmStart{
		InferenceId: 1, ExecutorSig: execSig,
	})})
	_, err = sm.ApplyDiff(diff)
	require.NoError(t, err)

	outsider := testutil.MustGenerateKey(t)
	finishMsg := &types.MsgFinishInference{
		InferenceId: 1, ResponseHash: testutil.TestResponseHash, ServedHash: testutil.TestServedHash,
		InputTokens: 80, OutputTokens: 40, ExecutorSlot: 1,
		EscrowId: "escrow-1",
	}
	finishMsg.ProposerSig = testutil.SignProposerTx(t, outsider, finishMsg)

	diff = testutil.SignDiff(t, user, "escrow-1", 3, []*types.DevshardTx{txFinish(finishMsg)})
	_, err = sm.ApplyDiff(diff)
	require.ErrorIs(t, err, types.ErrInvalidProposerSig)
}

func TestApplyDiff_Validation_Valid(t *testing.T) {
	hosts := []*signing.Secp256k1Signer{
		testutil.MustGenerateKey(t), testutil.MustGenerateKey(t), testutil.MustGenerateKey(t),
		testutil.MustGenerateKey(t), testutil.MustGenerateKey(t),
	}
	sm, user := newTestSM(t, hosts, 10000)

	applyStartConfirmFinish(t, sm, user, hosts, 1)

	valMsg := &types.MsgValidation{InferenceId: 1, ValidatorSlot: 0, Valid: true, EscrowId: "escrow-1"}
	valMsg.ProposerSig = testutil.SignProposerTx(t, hosts[0], valMsg)

	nonce := sm.SnapshotState().LatestNonce + 1
	diff := testutil.SignDiff(t, user, "escrow-1", nonce, []*types.DevshardTx{txValidation(valMsg)})
	_, err := sm.ApplyDiff(diff)
	require.NoError(t, err)

	st := sm.SnapshotState()
	require.Equal(t, types.StatusFinished, st.Inferences[1].Status)
	require.True(t, st.Inferences[1].ValidatedBy.IsSet(0), "validator bit must be set")
	require.Equal(t, uint32(1), st.Inferences[1].VotesValid, "valid vote weight must be recorded")
}

func TestApplyDiff_Validation_SelfValidation(t *testing.T) {
	hosts := []*signing.Secp256k1Signer{testutil.MustGenerateKey(t), testutil.MustGenerateKey(t), testutil.MustGenerateKey(t)}
	sm, user := newTestSM(t, hosts, 10000)

	applyStartConfirmFinish(t, sm, user, hosts, 1)

	valMsg := &types.MsgValidation{InferenceId: 1, ValidatorSlot: 1, Valid: true, EscrowId: "escrow-1"}
	valMsg.ProposerSig = testutil.SignProposerTx(t, hosts[1], valMsg)

	nonce := sm.SnapshotState().LatestNonce + 1
	diff := testutil.SignDiff(t, user, "escrow-1", nonce, []*types.DevshardTx{txValidation(valMsg)})
	_, err := sm.ApplyDiff(diff)
	require.ErrorIs(t, err, types.ErrSelfValidation)
}

func TestApplyDiff_Validation_SelfValidation_OtherOwnedSlot(t *testing.T) {
	signers := []*signing.Secp256k1Signer{
		testutil.MustGenerateKey(t), testutil.MustGenerateKey(t), testutil.MustGenerateKey(t),
	}
	user := testutil.MustGenerateKey(t)
	group := testutil.MakeMultiSlotGroup(signers, []int{2, 1, 1})
	config := testutil.DefaultConfig(len(group))
	verifier := signing.NewSecp256k1Verifier()
	sm, err := NewStateMachine("escrow-1", config, group, 10000, user.Address(), verifier, testutil.MustMemoryStore(t, "escrow-1", user.Address(), config, group, 10000))
	require.NoError(t, err)

	applyStartConfirmFinishMultiSlot(t, sm, user, signers, group, 1)

	valMsg := &types.MsgValidation{InferenceId: 1, ValidatorSlot: 0, Valid: true, EscrowId: "escrow-1"}
	valMsg.ProposerSig = testutil.SignProposerTx(t, signers[0], valMsg)
	nonce := sm.SnapshotState().LatestNonce + 1
	diff := testutil.SignDiff(t, user, "escrow-1", nonce, []*types.DevshardTx{txValidation(valMsg)})
	_, err = sm.ApplyDiff(diff)
	require.ErrorIs(t, err, types.ErrSelfValidation)

	st := sm.SnapshotState()
	require.Equal(t, uint32(0), st.HostStats[1].Validated)
	require.Equal(t, uint32(0), st.Inferences[1].VotesValid)
}

func TestApplyDiff_Validation_Invalid_ChallengeVoting(t *testing.T) {
	hosts := []*signing.Secp256k1Signer{
		testutil.MustGenerateKey(t), testutil.MustGenerateKey(t), testutil.MustGenerateKey(t),
		testutil.MustGenerateKey(t), testutil.MustGenerateKey(t),
	}
	sm, user := newTestSM(t, hosts, 10000)

	applyStartConfirmFinish(t, sm, user, hosts, 1)

	valMsg := &types.MsgValidation{InferenceId: 1, ValidatorSlot: 0, Valid: false, EscrowId: "escrow-1"}
	valMsg.ProposerSig = testutil.SignProposerTx(t, hosts[0], valMsg)

	nonce := sm.SnapshotState().LatestNonce + 1
	diff := testutil.SignDiff(t, user, "escrow-1", nonce, []*types.DevshardTx{txValidation(valMsg)})
	_, err := sm.ApplyDiff(diff)
	require.NoError(t, err)
	st := sm.SnapshotState()
	require.Equal(t, types.StatusChallenged, st.Inferences[1].Status)
	require.Equal(t, uint32(1), st.Inferences[1].VotesInvalid, "challenger weight must be pre-counted")

	var voteTxs []*types.DevshardTx
	for _, slot := range []uint32{2, 3} {
		voteMsg := &types.MsgValidationVote{InferenceId: 1, VoterSlot: slot, VoteValid: false, EscrowId: "escrow-1"}
		voteMsg.ProposerSig = testutil.SignProposerTx(t, hosts[slot], voteMsg)
		voteTxs = append(voteTxs, txVote(voteMsg))
	}

	nonce = sm.SnapshotState().LatestNonce + 1
	diff = testutil.SignDiff(t, user, "escrow-1", nonce, voteTxs)
	_, err = sm.ApplyDiff(diff)
	require.NoError(t, err)

	state := sm.SnapshotState()
	rec := state.Inferences[1]
	require.Equal(t, types.StatusInvalidated, rec.Status)
	require.Equal(t, uint32(1), state.HostStats[1].Invalid)
	require.Equal(t, uint64(0), state.HostStats[1].Cost)
}

func TestApplyDiff_Timeout_Refused(t *testing.T) {
	hosts := []*signing.Secp256k1Signer{
		testutil.MustGenerateKey(t), testutil.MustGenerateKey(t), testutil.MustGenerateKey(t),
		testutil.MustGenerateKey(t), testutil.MustGenerateKey(t),
	}
	sm, user := newTestSM(t, hosts, 10000)

	diff := testutil.SignDiff(t, user, "escrow-1", 1, []*types.DevshardTx{txStart(&types.MsgStartInference{
		InferenceId: 1, PromptHash: []byte("prompt"), Model: "llama",
		InputLength: 100, MaxTokens: testutil.TestMaxTokens,
	})})
	_, err := sm.ApplyDiff(diff)
	require.NoError(t, err)

	var votes []*types.TimeoutVote
	for _, slot := range []uint32{0, 2, 3} {
		v := testutil.SignTimeoutVote(t, hosts[slot], "escrow-1", 1, types.TimeoutReason_TIMEOUT_REASON_REFUSED, true)
		v.VoterSlot = slot
		votes = append(votes, v)
	}

	makeTimeoutDue(t, sm, 1)
	diff = testutil.SignDiff(t, user, "escrow-1", 2, []*types.DevshardTx{txTimeout(&types.MsgTimeoutInference{
		InferenceId: 1, Reason: types.TimeoutReason_TIMEOUT_REASON_REFUSED, Votes: votes,
	})})
	_, err = sm.ApplyDiff(diff)
	require.NoError(t, err)

	state := sm.SnapshotState()
	require.Equal(t, types.StatusTimedOut, state.Inferences[1].Status)
	require.Equal(t, uint32(1), state.HostStats[1].Missed)
	require.Equal(t, uint64(10000), state.Balance)
}

func TestApplyDiff_PostTimeoutRecoveryDoesNotReviveInference(t *testing.T) {
	hosts := []*signing.Secp256k1Signer{
		testutil.MustGenerateKey(t), testutil.MustGenerateKey(t), testutil.MustGenerateKey(t),
		testutil.MustGenerateKey(t), testutil.MustGenerateKey(t),
	}

	for _, tc := range []struct {
		name string
		tx   func(t *testing.T, hosts []*signing.Secp256k1Signer) *types.DevshardTx
	}{
		{
			name: "late confirm start",
			tx: func(t *testing.T, hosts []*signing.Secp256k1Signer) *types.DevshardTx {
				execSig := testutil.SignExecutorReceipt(t, hosts[1], "escrow-1", 1, []byte("prompt"), "llama", 100, testutil.TestMaxTokens)
				return txConfirm(&types.MsgConfirmStart{InferenceId: 1, ExecutorSig: execSig})
			},
		},
		{
			name: "late finish inference",
			tx: func(t *testing.T, hosts []*signing.Secp256k1Signer) *types.DevshardTx {
				finishMsg := &types.MsgFinishInference{
					InferenceId: 1, ResponseHash: testutil.TestResponseHash, ServedHash: testutil.TestServedHash,
					InputTokens: 80, OutputTokens: 40, ExecutorSlot: 1,
					EscrowId: "escrow-1",
				}
				finishMsg.ProposerSig = testutil.SignProposerTx(t, hosts[1], finishMsg)
				return txFinish(finishMsg)
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sm, user := newTestSM(t, hosts, 10000)

			diff := testutil.SignDiff(t, user, "escrow-1", 1, []*types.DevshardTx{txStart(&types.MsgStartInference{
				InferenceId: 1, PromptHash: []byte("prompt"), Model: "llama",
				InputLength: 100, MaxTokens: testutil.TestMaxTokens,
			})})
			_, err := sm.ApplyDiff(diff)
			require.NoError(t, err)

			var votes []*types.TimeoutVote
			for _, slot := range []uint32{0, 2, 3} {
				v := testutil.SignTimeoutVote(t, hosts[slot], "escrow-1", 1, types.TimeoutReason_TIMEOUT_REASON_REFUSED, true)
				v.VoterSlot = slot
				votes = append(votes, v)
			}

			makeTimeoutDue(t, sm, 1)
			diff = testutil.SignDiff(t, user, "escrow-1", 2, []*types.DevshardTx{txTimeout(&types.MsgTimeoutInference{
				InferenceId: 1, Reason: types.TimeoutReason_TIMEOUT_REASON_REFUSED, Votes: votes,
			})})
			_, err = sm.ApplyDiff(diff)
			require.NoError(t, err)
			require.Equal(t, types.StatusTimedOut, sm.SnapshotState().Inferences[1].Status)

			diff = testutil.SignDiff(t, user, "escrow-1", 3, []*types.DevshardTx{tc.tx(t, hosts)})
			_, err = sm.ApplyDiff(diff)
			require.ErrorIs(t, err, types.ErrInvalidTransition)
			require.Equal(t, types.StatusTimedOut, sm.SnapshotState().Inferences[1].Status)
		})
	}
}

func TestApplyDiff_Timeout_Execution(t *testing.T) {
	hosts := []*signing.Secp256k1Signer{
		testutil.MustGenerateKey(t), testutil.MustGenerateKey(t), testutil.MustGenerateKey(t),
		testutil.MustGenerateKey(t), testutil.MustGenerateKey(t),
	}
	sm, user := newTestSM(t, hosts, 10000)

	diff := testutil.SignDiff(t, user, "escrow-1", 1, []*types.DevshardTx{txStart(&types.MsgStartInference{
		InferenceId: 1, PromptHash: []byte("prompt"), Model: "llama",
		InputLength: 100, MaxTokens: testutil.TestMaxTokens,
	})})
	_, err := sm.ApplyDiff(diff)
	require.NoError(t, err)

	execSig := testutil.SignExecutorReceipt(t, hosts[1], "escrow-1", 1, []byte("prompt"), "llama", 100, testutil.TestMaxTokens)
	diff = testutil.SignDiff(t, user, "escrow-1", 2, []*types.DevshardTx{txConfirm(&types.MsgConfirmStart{
		InferenceId: 1, ExecutorSig: execSig,
	})})
	_, err = sm.ApplyDiff(diff)
	require.NoError(t, err)

	var votes []*types.TimeoutVote
	for _, slot := range []uint32{0, 2, 3} {
		v := testutil.SignTimeoutVote(t, hosts[slot], "escrow-1", 1, types.TimeoutReason_TIMEOUT_REASON_EXECUTION, true)
		v.VoterSlot = slot
		votes = append(votes, v)
	}

	makeTimeoutDue(t, sm, 1)
	diff = testutil.SignDiff(t, user, "escrow-1", 3, []*types.DevshardTx{txTimeout(&types.MsgTimeoutInference{
		InferenceId: 1, Reason: types.TimeoutReason_TIMEOUT_REASON_EXECUTION, Votes: votes,
	})})
	_, err = sm.ApplyDiff(diff)
	require.NoError(t, err)

	state := sm.SnapshotState()
	require.Equal(t, types.StatusTimedOut, state.Inferences[1].Status)
	require.Equal(t, uint32(1), state.HostStats[1].Missed)
	require.Equal(t, uint64(10000), state.Balance)
}

func TestApplyDiff_Timeout_WrongReason(t *testing.T) {
	hosts := []*signing.Secp256k1Signer{
		testutil.MustGenerateKey(t), testutil.MustGenerateKey(t), testutil.MustGenerateKey(t),
		testutil.MustGenerateKey(t), testutil.MustGenerateKey(t),
	}
	sm, user := newTestSM(t, hosts, 10000)

	diff := testutil.SignDiff(t, user, "escrow-1", 1, []*types.DevshardTx{txStart(&types.MsgStartInference{
		InferenceId: 1, PromptHash: []byte("prompt"), Model: "llama",
		InputLength: 100, MaxTokens: testutil.TestMaxTokens,
	})})
	_, err := sm.ApplyDiff(diff)
	require.NoError(t, err)

	var votes []*types.TimeoutVote
	for _, slot := range []uint32{0, 2, 3} {
		v := testutil.SignTimeoutVote(t, hosts[slot], "escrow-1", 1, types.TimeoutReason_TIMEOUT_REASON_EXECUTION, true)
		v.VoterSlot = slot
		votes = append(votes, v)
	}
	makeTimeoutDue(t, sm, 1)
	diff = testutil.SignDiff(t, user, "escrow-1", 2, []*types.DevshardTx{txTimeout(&types.MsgTimeoutInference{
		InferenceId: 1, Reason: types.TimeoutReason_TIMEOUT_REASON_EXECUTION, Votes: votes,
	})})
	_, err = sm.ApplyDiff(diff)
	require.ErrorIs(t, err, types.ErrInvalidTimeoutReason)

	execSig := testutil.SignExecutorReceipt(t, hosts[1], "escrow-1", 1, []byte("prompt"), "llama", 100, testutil.TestMaxTokens)
	diff = testutil.SignDiff(t, user, "escrow-1", 2, []*types.DevshardTx{txConfirm(&types.MsgConfirmStart{
		InferenceId: 1, ExecutorSig: execSig,
	})})
	_, err = sm.ApplyDiff(diff)
	require.NoError(t, err)

	var votes2 []*types.TimeoutVote
	for _, slot := range []uint32{0, 2, 3} {
		v := testutil.SignTimeoutVote(t, hosts[slot], "escrow-1", 1, types.TimeoutReason_TIMEOUT_REASON_REFUSED, true)
		v.VoterSlot = slot
		votes2 = append(votes2, v)
	}
	makeTimeoutDue(t, sm, 1)
	diff = testutil.SignDiff(t, user, "escrow-1", 3, []*types.DevshardTx{txTimeout(&types.MsgTimeoutInference{
		InferenceId: 1, Reason: types.TimeoutReason_TIMEOUT_REASON_REFUSED, Votes: votes2,
	})})
	_, err = sm.ApplyDiff(diff)
	require.ErrorIs(t, err, types.ErrInvalidTimeoutReason)
}

func TestApplyDiff_Timeout_InsufficientVotes(t *testing.T) {
	hosts := []*signing.Secp256k1Signer{
		testutil.MustGenerateKey(t), testutil.MustGenerateKey(t), testutil.MustGenerateKey(t),
		testutil.MustGenerateKey(t), testutil.MustGenerateKey(t),
	}
	sm, user := newTestSM(t, hosts, 10000)

	diff := testutil.SignDiff(t, user, "escrow-1", 1, []*types.DevshardTx{txStart(&types.MsgStartInference{
		InferenceId: 1, PromptHash: []byte("prompt"), Model: "llama",
		InputLength: 100, MaxTokens: testutil.TestMaxTokens,
	})})
	_, err := sm.ApplyDiff(diff)
	require.NoError(t, err)

	var votes []*types.TimeoutVote
	for _, slot := range []uint32{0, 2} {
		v := testutil.SignTimeoutVote(t, hosts[slot], "escrow-1", 1, types.TimeoutReason_TIMEOUT_REASON_REFUSED, true)
		v.VoterSlot = slot
		votes = append(votes, v)
	}
	makeTimeoutDue(t, sm, 1)
	diff = testutil.SignDiff(t, user, "escrow-1", 2, []*types.DevshardTx{txTimeout(&types.MsgTimeoutInference{
		InferenceId: 1, Reason: types.TimeoutReason_TIMEOUT_REASON_REFUSED, Votes: votes,
	})})
	_, err = sm.ApplyDiff(diff)
	require.ErrorIs(t, err, types.ErrInsufficientVotes)
}

func TestApplyDiff_Timeout_AfterFinish(t *testing.T) {
	hosts := []*signing.Secp256k1Signer{
		testutil.MustGenerateKey(t), testutil.MustGenerateKey(t), testutil.MustGenerateKey(t),
		testutil.MustGenerateKey(t), testutil.MustGenerateKey(t),
	}
	sm, user := newTestSM(t, hosts, 10000)

	applyStartConfirmFinish(t, sm, user, hosts, 1)

	var votes []*types.TimeoutVote
	for _, slot := range []uint32{0, 2, 3} {
		v := testutil.SignTimeoutVote(t, hosts[slot], "escrow-1", 1, types.TimeoutReason_TIMEOUT_REASON_EXECUTION, true)
		v.VoterSlot = slot
		votes = append(votes, v)
	}

	nonce := sm.SnapshotState().LatestNonce + 1
	makeTimeoutDue(t, sm, 1)
	diff := testutil.SignDiff(t, user, "escrow-1", nonce, []*types.DevshardTx{txTimeout(&types.MsgTimeoutInference{
		InferenceId: 1, Reason: types.TimeoutReason_TIMEOUT_REASON_EXECUTION, Votes: votes,
	})})
	_, err := sm.ApplyDiff(diff)
	require.ErrorIs(t, err, types.ErrInvalidTimeoutReason)
}

func TestApplyDiff_Timeout_MultiSlotWeight(t *testing.T) {
	signers := []*signing.Secp256k1Signer{
		testutil.MustGenerateKey(t), testutil.MustGenerateKey(t), testutil.MustGenerateKey(t),
	}
	user := testutil.MustGenerateKey(t)
	group := testutil.MakeMultiSlotGroup(signers, []int{3, 1, 1})
	config := testutil.DefaultConfig(len(group))
	verifier := signing.NewSecp256k1Verifier()
	sm, err := NewStateMachine("escrow-1", config, group, 10000, user.Address(), verifier, testutil.MustMemoryStore(t, "escrow-1", user.Address(), config, group, 10000))
	require.NoError(t, err)

	diff := testutil.SignDiff(t, user, "escrow-1", 1, []*types.DevshardTx{txStart(&types.MsgStartInference{
		InferenceId: 1, PromptHash: []byte("prompt"), Model: "llama",
		InputLength: 100, MaxTokens: testutil.TestMaxTokens,
	})})
	_, err = sm.ApplyDiff(diff)
	require.NoError(t, err)

	vote := testutil.SignTimeoutVote(t, signers[2], "escrow-1", 1, types.TimeoutReason_TIMEOUT_REASON_REFUSED, true)
	vote.VoterSlot = 4

	makeTimeoutDue(t, sm, 1)
	diff = testutil.SignDiff(t, user, "escrow-1", 2, []*types.DevshardTx{txTimeout(&types.MsgTimeoutInference{
		InferenceId: 1, Reason: types.TimeoutReason_TIMEOUT_REASON_REFUSED,
		Votes: []*types.TimeoutVote{vote},
	})})
	_, err = sm.ApplyDiff(diff)
	require.ErrorIs(t, err, types.ErrInsufficientVotes)

	vote0 := testutil.SignTimeoutVote(t, signers[0], "escrow-1", 1, types.TimeoutReason_TIMEOUT_REASON_REFUSED, true)
	vote0.VoterSlot = 0

	makeTimeoutDue(t, sm, 1)
	diff = testutil.SignDiff(t, user, "escrow-1", 2, []*types.DevshardTx{txTimeout(&types.MsgTimeoutInference{
		InferenceId: 1, Reason: types.TimeoutReason_TIMEOUT_REASON_REFUSED,
		Votes: []*types.TimeoutVote{vote, vote0},
	})})
	_, err = sm.ApplyDiff(diff)
	require.NoError(t, err)

	state := sm.SnapshotState()
	require.Equal(t, types.StatusTimedOut, state.Inferences[1].Status)
}

func TestApplyDiff_NonceSequential(t *testing.T) {
	hosts := []*signing.Secp256k1Signer{testutil.MustGenerateKey(t), testutil.MustGenerateKey(t)}
	sm, user := newTestSM(t, hosts, 10000)

	diff := testutil.SignDiff(t, user, "escrow-1", 2, nil)
	_, err := sm.ApplyDiff(diff)
	require.ErrorIs(t, err, types.ErrInvalidNonce)
}

func TestApplyDiff_MultipleMsgStartInference(t *testing.T) {
	hosts := []*signing.Secp256k1Signer{testutil.MustGenerateKey(t), testutil.MustGenerateKey(t)}
	sm, user := newTestSM(t, hosts, 10000)

	txs := []*types.DevshardTx{
		txStart(&types.MsgStartInference{InferenceId: 1, InputLength: 10, MaxTokens: testutil.TestMaxTokens}),
		txStart(&types.MsgStartInference{InferenceId: 1, InputLength: 10, MaxTokens: testutil.TestMaxTokens}),
	}
	diff := testutil.SignDiff(t, user, "escrow-1", 1, txs)
	_, err := sm.ApplyDiff(diff)
	require.ErrorIs(t, err, types.ErrMultipleStartMsgs)
}

func TestApplyDiff_FinalizeRound(t *testing.T) {
	hosts := []*signing.Secp256k1Signer{testutil.MustGenerateKey(t), testutil.MustGenerateKey(t), testutil.MustGenerateKey(t)}
	sm, user := newTestSM(t, hosts, 10000)

	diff := testutil.SignDiff(t, user, "escrow-1", 1, []*types.DevshardTx{txFinalize()})
	_, err := sm.ApplyDiff(diff)
	require.NoError(t, err)
	require.True(t, sm.SnapshotState().Phase >= types.PhaseFinalizing)

	diff = testutil.SignDiff(t, user, "escrow-1", 2, []*types.DevshardTx{txStart(&types.MsgStartInference{
		InferenceId: 2, InputLength: 10, MaxTokens: testutil.TestMaxTokens,
	})})
	_, err = sm.ApplyDiff(diff)
	require.ErrorIs(t, err, types.ErrSessionFinalizing)

	diff = testutil.SignDiff(t, user, "escrow-1", 2, []*types.DevshardTx{txFinalize()})
	_, err = sm.ApplyDiff(diff)
	require.ErrorIs(t, err, types.ErrAlreadyFinalizing)
}

func TestApplyDiff_FinalizeRound_HostTxsStillAccepted(t *testing.T) {
	hosts := []*signing.Secp256k1Signer{testutil.MustGenerateKey(t), testutil.MustGenerateKey(t), testutil.MustGenerateKey(t)}
	sm, user := newTestSM(t, hosts, 10000)

	diff := testutil.SignDiff(t, user, "escrow-1", 1, []*types.DevshardTx{txStart(&types.MsgStartInference{
		InferenceId: 1, PromptHash: []byte("prompt"), Model: "llama",
		InputLength: 100, MaxTokens: testutil.TestMaxTokens,
	})})
	_, err := sm.ApplyDiff(diff)
	require.NoError(t, err)

	execSig := testutil.SignExecutorReceipt(t, hosts[1], "escrow-1", 1, []byte("prompt"), "llama", 100, testutil.TestMaxTokens)
	diff = testutil.SignDiff(t, user, "escrow-1", 2, []*types.DevshardTx{txConfirm(&types.MsgConfirmStart{
		InferenceId: 1, ExecutorSig: execSig,
	})})
	_, err = sm.ApplyDiff(diff)
	require.NoError(t, err)

	diff = testutil.SignDiff(t, user, "escrow-1", 3, []*types.DevshardTx{txFinalize()})
	_, err = sm.ApplyDiff(diff)
	require.NoError(t, err)

	finishMsg := &types.MsgFinishInference{
		InferenceId: 1, ResponseHash: testutil.TestResponseHash, ServedHash: testutil.TestServedHash,
		InputTokens: 80, OutputTokens: 40, ExecutorSlot: 1,
		EscrowId: "escrow-1",
	}
	finishMsg.ProposerSig = testutil.SignProposerTx(t, hosts[1], finishMsg)

	diff = testutil.SignDiff(t, user, "escrow-1", 4, []*types.DevshardTx{txFinish(finishMsg)})
	_, err = sm.ApplyDiff(diff)
	require.NoError(t, err)
	require.Equal(t, types.StatusFinished, sm.SnapshotState().Inferences[1].Status)
}

func TestApplyDiff_DuplicateTimeout(t *testing.T) {
	hosts := []*signing.Secp256k1Signer{
		testutil.MustGenerateKey(t), testutil.MustGenerateKey(t), testutil.MustGenerateKey(t),
		testutil.MustGenerateKey(t), testutil.MustGenerateKey(t),
	}
	sm, user := newTestSM(t, hosts, 10000)

	diff := testutil.SignDiff(t, user, "escrow-1", 1, []*types.DevshardTx{txStart(&types.MsgStartInference{
		InferenceId: 1, PromptHash: []byte("prompt"), Model: "llama",
		InputLength: 100, MaxTokens: testutil.TestMaxTokens,
	})})
	_, err := sm.ApplyDiff(diff)
	require.NoError(t, err)

	var votes []*types.TimeoutVote
	for _, slot := range []uint32{0, 2, 3} {
		v := testutil.SignTimeoutVote(t, hosts[slot], "escrow-1", 1, types.TimeoutReason_TIMEOUT_REASON_REFUSED, true)
		v.VoterSlot = slot
		votes = append(votes, v)
	}
	makeTimeoutDue(t, sm, 1)
	diff = testutil.SignDiff(t, user, "escrow-1", 2, []*types.DevshardTx{txTimeout(&types.MsgTimeoutInference{
		InferenceId: 1, Reason: types.TimeoutReason_TIMEOUT_REASON_REFUSED, Votes: votes,
	})})
	_, err = sm.ApplyDiff(diff)
	require.NoError(t, err)

	var votes2 []*types.TimeoutVote
	for _, slot := range []uint32{0, 2, 3} {
		v := testutil.SignTimeoutVote(t, hosts[slot], "escrow-1", 1, types.TimeoutReason_TIMEOUT_REASON_REFUSED, true)
		v.VoterSlot = slot
		votes2 = append(votes2, v)
	}
	makeTimeoutDue(t, sm, 1)
	diff = testutil.SignDiff(t, user, "escrow-1", 3, []*types.DevshardTx{txTimeout(&types.MsgTimeoutInference{
		InferenceId: 1, Reason: types.TimeoutReason_TIMEOUT_REASON_REFUSED, Votes: votes2,
	})})
	_, err = sm.ApplyDiff(diff)
	require.ErrorIs(t, err, types.ErrInvalidTimeoutReason)
}

func TestApplyDiff_EscrowBalanceCheck(t *testing.T) {
	hosts := []*signing.Secp256k1Signer{testutil.MustGenerateKey(t), testutil.MustGenerateKey(t)}
	sm, user := newTestSM(t, hosts, 10)

	diff := testutil.SignDiff(t, user, "escrow-1", 1, []*types.DevshardTx{txStart(&types.MsgStartInference{
		InferenceId: 1, InputLength: 100, MaxTokens: testutil.TestMaxTokens,
	})})
	_, err := sm.ApplyDiff(diff)
	require.ErrorIs(t, err, types.ErrRequestExceedsBalance, "a reservation too large for the balance is not the escrow running out of funds")
	require.ErrorIs(t, err, types.ErrInsufficientBalance)
}

func TestApplyLocalPersisted_ReplaysAStartWrittenBeforeTheFloor(t *testing.T) {
	hosts := []*signing.Secp256k1Signer{testutil.MustGenerateKey(t), testutil.MustGenerateKey(t)}
	sm, _ := newTestSM(t, hosts, 10000)
	subFloor := func(inferenceID uint64) []*types.DevshardTx {
		return []*types.DevshardTx{txStart(&types.MsgStartInference{
			InferenceId: inferenceID, PromptHash: []byte("prompt"), Model: "llama",
			InputLength: 100, MaxTokens: 0,
		})}
	}

	_, err := sm.ApplyLocal(1, subFloor(1))
	require.ErrorIs(t, err, types.ErrMaxTokensBelowFloor, "new work still has to meet the floor")

	root, err := sm.ApplyLocalPersisted(1, subFloor(1))
	require.NoError(t, err)
	require.NotEmpty(t, root)
	require.Len(t, sm.SnapshotState().Inferences, 1)

	_, err = sm.ApplyLocal(2, subFloor(2))
	require.ErrorIs(t, err, types.ErrMaxTokensBelowFloor, "the relaxation must not outlive the replay")
}

func TestApplyDiff_StartInference_RejectsMaxTokensBelowFloor(t *testing.T) {
	hosts := []*signing.Secp256k1Signer{testutil.MustGenerateKey(t), testutil.MustGenerateKey(t)}
	sm, user := newTestSM(t, hosts, 10000)

	underFloor := testutil.SignDiff(t, user, "escrow-1", 1, []*types.DevshardTx{txStart(&types.MsgStartInference{
		InferenceId: 1, PromptHash: []byte("prompt"), Model: "llama",
		InputLength: 100, MaxTokens: 0,
	})})
	_, err := sm.ApplyDiff(underFloor)
	require.ErrorIs(t, err, types.ErrMaxTokensBelowFloor)

	rejected := sm.SnapshotState()
	require.Empty(t, rejected.Inferences, "a rejected reservation must not enter state")

	poor, poorUser := newTestSM(t, hosts, 10)
	poorDiff := testutil.SignDiff(t, poorUser, "escrow-1", 1, []*types.DevshardTx{txStart(&types.MsgStartInference{
		InferenceId: 1, PromptHash: []byte("prompt"), Model: "llama",
		InputLength: 100, MaxTokens: 0,
	})})
	_, err = poor.ApplyDiff(poorDiff)
	require.ErrorIs(t, err, types.ErrMaxTokensBelowFloor)
	require.NotErrorIs(t, err, types.ErrInsufficientBalance)

	atFloor := testutil.SignDiff(t, user, "escrow-1", 1, []*types.DevshardTx{txStart(&types.MsgStartInference{
		InferenceId: 1, PromptHash: []byte("prompt"), Model: "llama",
		InputLength: 100, MaxTokens: MinReservationTokens,
	})})
	_, err = sm.ApplyDiff(atFloor)
	require.NoError(t, err, "the floor itself is a legal reservation")
	require.Len(t, sm.SnapshotState().Inferences, 1)
}

func TestApplyDiff_FullLifecycle(t *testing.T) {
	hosts := []*signing.Secp256k1Signer{
		testutil.MustGenerateKey(t), testutil.MustGenerateKey(t), testutil.MustGenerateKey(t),
		testutil.MustGenerateKey(t), testutil.MustGenerateKey(t),
	}
	sm, user := newTestSM(t, hosts, 100000)
	nonce := uint64(0)

	outcomes := []string{
		"finished", "finished", "timed_out", "finished",
		"validated", "invalidated", "finished", "timed_out",
		"finished", "finished",
	}

	for _, outcome := range outcomes {
		nonce++
		infID := nonce
		executorSlotIdx := infID % uint64(len(hosts))

		diff := testutil.SignDiff(t, user, "escrow-1", nonce, restamp(t, sm, hosts, "escrow-1", nonce, []*types.DevshardTx{txStart(&types.MsgStartInference{
			InferenceId: infID, PromptHash: []byte("prompt"), Model: "llama",
			InputLength: 100, MaxTokens: testutil.TestMaxTokens,
		})}))
		_, err := sm.ApplyDiff(diff)
		require.NoError(t, err)

		if outcome == "timed_out" {
			var votes []*types.TimeoutVote
			for _, slot := range []uint32{0, 1, 2, 3, 4} {
				if slot == uint32(executorSlotIdx) {
					continue
				}
				if len(votes) >= 3 {
					break
				}
				v := testutil.SignTimeoutVote(t, hosts[slot], "escrow-1", infID, types.TimeoutReason_TIMEOUT_REASON_REFUSED, true)
				v.VoterSlot = slot
				votes = append(votes, v)
			}
			nonce++
			makeTimeoutDue(t, sm, infID)
			diff = testutil.SignDiff(t, user, "escrow-1", nonce, restamp(t, sm, hosts, "escrow-1", nonce, []*types.DevshardTx{txTimeout(&types.MsgTimeoutInference{
				InferenceId: infID, Reason: types.TimeoutReason_TIMEOUT_REASON_REFUSED, Votes: votes,
			})}))
			_, err = sm.ApplyDiff(diff)
			require.NoError(t, err)
			continue
		}

		execSig := testutil.SignExecutorReceipt(t, hosts[executorSlotIdx], "escrow-1", infID, []byte("prompt"), "llama", 100, testutil.TestMaxTokens)
		nonce++
		diff = testutil.SignDiff(t, user, "escrow-1", nonce, restamp(t, sm, hosts, "escrow-1", nonce, []*types.DevshardTx{txConfirm(&types.MsgConfirmStart{
			InferenceId: infID, ExecutorSig: execSig,
		})}))
		_, err = sm.ApplyDiff(diff)
		require.NoError(t, err)

		finishMsg := &types.MsgFinishInference{
			InferenceId: infID, ResponseHash: testutil.TestResponseHash, ServedHash: testutil.TestServedHash,
			InputTokens: 80, OutputTokens: 40, ExecutorSlot: uint32(executorSlotIdx),
			EscrowId: "escrow-1",
		}
		finishMsg.ProposerSig = testutil.SignProposerTx(t, hosts[executorSlotIdx], finishMsg)
		nonce++
		diff = testutil.SignDiff(t, user, "escrow-1", nonce, restamp(t, sm, hosts, "escrow-1", nonce, []*types.DevshardTx{txFinish(finishMsg)}))
		_, err = sm.ApplyDiff(diff)
		require.NoError(t, err)

		if outcome == "finished" {
			continue
		}

		if outcome == "validated" {
			validatorSlot := uint32((executorSlotIdx + 1) % uint64(len(hosts)))
			valMsg := &types.MsgValidation{InferenceId: infID, ValidatorSlot: validatorSlot, Valid: false, EscrowId: "escrow-1"}
			valMsg.ProposerSig = testutil.SignProposerTx(t, hosts[validatorSlot], valMsg)
			nonce++
			diff = testutil.SignDiff(t, user, "escrow-1", nonce, restamp(t, sm, hosts, "escrow-1", nonce, []*types.DevshardTx{txValidation(valMsg)}))
			_, err = sm.ApplyDiff(diff)
			require.NoError(t, err)

			var voteTxs []*types.DevshardTx
			votedCount := 0
			for slot := uint32(0); slot < uint32(len(hosts)); slot++ {
				if slot == uint32(executorSlotIdx) || slot == validatorSlot {
					continue
				}
				if votedCount >= 3 {
					break
				}
				voteMsg := &types.MsgValidationVote{InferenceId: infID, VoterSlot: slot, VoteValid: true, EscrowId: "escrow-1"}
				voteMsg.ProposerSig = testutil.SignProposerTx(t, hosts[slot], voteMsg)
				voteTxs = append(voteTxs, txVote(voteMsg))
				votedCount++
			}
			nonce++
			diff = testutil.SignDiff(t, user, "escrow-1", nonce, restamp(t, sm, hosts, "escrow-1", nonce, voteTxs))
			_, err = sm.ApplyDiff(diff)
			require.NoError(t, err)
			continue
		}

		if outcome == "invalidated" {
			validatorSlot := uint32((executorSlotIdx + 1) % uint64(len(hosts)))
			valMsg := &types.MsgValidation{InferenceId: infID, ValidatorSlot: validatorSlot, Valid: false, EscrowId: "escrow-1"}
			valMsg.ProposerSig = testutil.SignProposerTx(t, hosts[validatorSlot], valMsg)
			nonce++
			diff = testutil.SignDiff(t, user, "escrow-1", nonce, restamp(t, sm, hosts, "escrow-1", nonce, []*types.DevshardTx{txValidation(valMsg)}))
			_, err = sm.ApplyDiff(diff)
			require.NoError(t, err)

			var voteTxs []*types.DevshardTx
			votedCount := 0
			for slot := uint32(0); slot < uint32(len(hosts)); slot++ {
				if slot == uint32(executorSlotIdx) || slot == validatorSlot {
					continue
				}
				if votedCount >= 3 {
					break
				}
				voteMsg := &types.MsgValidationVote{InferenceId: infID, VoterSlot: slot, VoteValid: false, EscrowId: "escrow-1"}
				voteMsg.ProposerSig = testutil.SignProposerTx(t, hosts[slot], voteMsg)
				voteTxs = append(voteTxs, txVote(voteMsg))
				votedCount++
			}
			nonce++
			diff = testutil.SignDiff(t, user, "escrow-1", nonce, restamp(t, sm, hosts, "escrow-1", nonce, voteTxs))
			_, err = sm.ApplyDiff(diff)
			require.NoError(t, err)
		}
	}

	state := sm.SnapshotState()
	var finished, timedOut, validated, invalidated int
	for _, rec := range sm.ExportAllInferenceRecords() {
		switch rec.Status {
		case types.StatusFinished:
			finished++
		case types.StatusTimedOut:
			timedOut++
		case types.StatusValidated:
			validated++
		case types.StatusInvalidated:
			invalidated++
		}
	}
	require.Equal(t, 6, finished)
	require.Equal(t, 2, timedOut)
	require.Equal(t, 1, validated)
	require.Equal(t, 1, invalidated)

	totalCost := uint64(0)
	for _, hs := range state.HostStats {
		totalCost += hs.Cost
	}
	require.Equal(t, uint64(100000)-totalCost, state.Balance)
}

func TestApplyDiff_InferenceIDMustMatchNonce(t *testing.T) {
	hosts := []*signing.Secp256k1Signer{testutil.MustGenerateKey(t), testutil.MustGenerateKey(t), testutil.MustGenerateKey(t)}
	sm, user := newTestSM(t, hosts, 10000)

	diff := testutil.SignDiff(t, user, "escrow-1", 1, []*types.DevshardTx{txStart(&types.MsgStartInference{
		InferenceId: 42, PromptHash: []byte("prompt"), Model: "llama",
		InputLength: 100, MaxTokens: testutil.TestMaxTokens,
	})})
	_, err := sm.ApplyDiff(diff)
	require.ErrorIs(t, err, types.ErrInvalidInferenceID)
}

func TestApplyDiff_DuplicateInferenceID(t *testing.T) {
	hosts := []*signing.Secp256k1Signer{testutil.MustGenerateKey(t), testutil.MustGenerateKey(t), testutil.MustGenerateKey(t)}
	sm, user := newTestSM(t, hosts, 10000)

	diff := testutil.SignDiff(t, user, "escrow-1", 1, []*types.DevshardTx{txStart(&types.MsgStartInference{
		InferenceId: 1, PromptHash: []byte("prompt"), Model: "llama",
		InputLength: 100, MaxTokens: testutil.TestMaxTokens,
	})})
	_, err := sm.ApplyDiff(diff)
	require.NoError(t, err)

	diff = testutil.SignDiff(t, user, "escrow-1", 2, []*types.DevshardTx{txStart(&types.MsgStartInference{
		InferenceId: 1, PromptHash: []byte("prompt2"), Model: "llama",
		InputLength: 50, MaxTokens: 25,
	})})
	_, err = sm.ApplyDiff(diff)
	require.ErrorIs(t, err, types.ErrInvalidInferenceID)
}

func TestApplyDiff_Timeout_DuplicateVoterSlot(t *testing.T) {
	hosts := []*signing.Secp256k1Signer{
		testutil.MustGenerateKey(t), testutil.MustGenerateKey(t), testutil.MustGenerateKey(t),
		testutil.MustGenerateKey(t), testutil.MustGenerateKey(t),
	}
	sm, user := newTestSM(t, hosts, 10000)

	diff := testutil.SignDiff(t, user, "escrow-1", 1, []*types.DevshardTx{txStart(&types.MsgStartInference{
		InferenceId: 1, PromptHash: []byte("prompt"), Model: "llama",
		InputLength: 100, MaxTokens: testutil.TestMaxTokens,
	})})
	_, err := sm.ApplyDiff(diff)
	require.NoError(t, err)

	v0a := testutil.SignTimeoutVote(t, hosts[0], "escrow-1", 1, types.TimeoutReason_TIMEOUT_REASON_REFUSED, true)
	v0a.VoterSlot = 0
	v0b := testutil.SignTimeoutVote(t, hosts[0], "escrow-1", 1, types.TimeoutReason_TIMEOUT_REASON_REFUSED, true)
	v0b.VoterSlot = 0
	v2 := testutil.SignTimeoutVote(t, hosts[2], "escrow-1", 1, types.TimeoutReason_TIMEOUT_REASON_REFUSED, true)
	v2.VoterSlot = 2

	makeTimeoutDue(t, sm, 1)
	diff = testutil.SignDiff(t, user, "escrow-1", 2, []*types.DevshardTx{txTimeout(&types.MsgTimeoutInference{
		InferenceId: 1, Reason: types.TimeoutReason_TIMEOUT_REASON_REFUSED, Votes: []*types.TimeoutVote{v0a, v0b, v2},
	})})
	_, err = sm.ApplyDiff(diff)
	require.ErrorIs(t, err, types.ErrDuplicateVote)
}

func TestApplyDiff_ValidationVote_AlreadyResolved(t *testing.T) {
	hosts := []*signing.Secp256k1Signer{
		testutil.MustGenerateKey(t), testutil.MustGenerateKey(t), testutil.MustGenerateKey(t),
		testutil.MustGenerateKey(t), testutil.MustGenerateKey(t),
	}
	sm, user := newTestSM(t, hosts, 10000)

	applyStartConfirmFinish(t, sm, user, hosts, 1)

	valMsg := &types.MsgValidation{InferenceId: 1, ValidatorSlot: 0, Valid: false, EscrowId: "escrow-1"}
	valMsg.ProposerSig = testutil.SignProposerTx(t, hosts[0], valMsg)
	nonce := sm.SnapshotState().LatestNonce + 1
	diff := testutil.SignDiff(t, user, "escrow-1", nonce, []*types.DevshardTx{txValidation(valMsg)})
	_, err := sm.ApplyDiff(diff)
	require.NoError(t, err)

	var voteTxs []*types.DevshardTx
	for _, slot := range []uint32{2, 3, 4} {
		voteMsg := &types.MsgValidationVote{InferenceId: 1, VoterSlot: slot, VoteValid: false, EscrowId: "escrow-1"}
		voteMsg.ProposerSig = testutil.SignProposerTx(t, hosts[slot], voteMsg)
		voteTxs = append(voteTxs, txVote(voteMsg))
	}

	nonce = sm.SnapshotState().LatestNonce + 1
	diff = testutil.SignDiff(t, user, "escrow-1", nonce, voteTxs)
	_, err = sm.ApplyDiff(diff)
	require.NoError(t, err)

	state := sm.SnapshotState()
	require.Equal(t, types.StatusInvalidated, state.Inferences[1].Status)
}

func TestSnapshotState_DeepCopy(t *testing.T) {
	hosts := []*signing.Secp256k1Signer{testutil.MustGenerateKey(t), testutil.MustGenerateKey(t), testutil.MustGenerateKey(t)}
	sm, user := newTestSM(t, hosts, 10000)

	diff := testutil.SignDiff(t, user, "escrow-1", 1, []*types.DevshardTx{txStart(&types.MsgStartInference{
		InferenceId: 1, PromptHash: []byte("prompt"), Model: "llama",
		InputLength: 100, MaxTokens: testutil.TestMaxTokens,
	})})
	_, err := sm.ApplyDiff(diff)
	require.NoError(t, err)

	stateCopy := sm.SnapshotState()
	stateCopy.Balance = 999999
	stateCopy.Inferences[1].Status = types.StatusTimedOut
	stateCopy.Inferences[1].PromptHash[0] = 0xFF
	stateCopy.HostStats[0].Cost = 999
	stateCopy.Group[0].ValidatorAddress = "mutated"

	original := sm.SnapshotState()
	require.Equal(t, uint64(10000-164), original.Balance)
	require.Equal(t, types.StatusPending, original.Inferences[1].Status)
	require.Equal(t, byte('p'), original.Inferences[1].PromptHash[0])
	require.Equal(t, uint64(0), original.HostStats[0].Cost)
	require.NotEqual(t, "mutated", original.Group[0].ValidatorAddress)
}

func applyStartConfirmFinish(t *testing.T, sm *StateMachine, user *signing.Secp256k1Signer, hosts []*signing.Secp256k1Signer, inferenceID uint64) {
	t.Helper()
	executorSlotIdx := inferenceID % uint64(len(hosts))
	nonce := sm.SnapshotState().LatestNonce + 1

	diff := testutil.SignDiff(t, user, "escrow-1", nonce, []*types.DevshardTx{txStart(&types.MsgStartInference{
		InferenceId: inferenceID, PromptHash: []byte("prompt"), Model: "llama",
		InputLength: 100, MaxTokens: testutil.TestMaxTokens,
	})})
	_, err := sm.ApplyDiff(diff)
	require.NoError(t, err)

	execSig := testutil.SignExecutorReceipt(t, hosts[executorSlotIdx], "escrow-1", inferenceID, []byte("prompt"), "llama", 100, testutil.TestMaxTokens)
	nonce++
	diff = testutil.SignDiff(t, user, "escrow-1", nonce, []*types.DevshardTx{txConfirm(&types.MsgConfirmStart{
		InferenceId: inferenceID, ExecutorSig: execSig,
	})})
	_, err = sm.ApplyDiff(diff)
	require.NoError(t, err)

	finishMsg := &types.MsgFinishInference{
		InferenceId: inferenceID, ResponseHash: testutil.TestResponseHash, ServedHash: testutil.TestServedHash,
		InputTokens: 80, OutputTokens: 40, ExecutorSlot: uint32(executorSlotIdx),
		EscrowId: "escrow-1",
	}
	finishMsg.ProposerSig = testutil.SignProposerTx(t, hosts[executorSlotIdx], finishMsg)
	nonce++
	diff = testutil.SignDiff(t, user, "escrow-1", nonce, []*types.DevshardTx{txFinish(finishMsg)})
	_, err = sm.ApplyDiff(diff)
	require.NoError(t, err)
}

func txRevealSeed(msg *types.MsgRevealSeed) *types.DevshardTx {
	return &types.DevshardTx{Tx: &types.DevshardTx_RevealSeed{RevealSeed: msg}}
}

func TestApplyDiff_FinishInference_WrongProposer(t *testing.T) {
	hosts := []*signing.Secp256k1Signer{testutil.MustGenerateKey(t), testutil.MustGenerateKey(t), testutil.MustGenerateKey(t)}
	sm, user := newTestSM(t, hosts, 10000)

	applyStartConfirmFinish_Setup(t, sm, user, hosts, 1)

	finishMsg := &types.MsgFinishInference{
		InferenceId: 1, ResponseHash: testutil.TestResponseHash, ServedHash: testutil.TestServedHash,
		InputTokens: 80, OutputTokens: 40, ExecutorSlot: 1,
		EscrowId: "escrow-1",
	}
	finishMsg.ProposerSig = testutil.SignProposerTx(t, hosts[0], finishMsg)

	nonce := sm.LatestNonce() + 1
	diff := testutil.SignDiff(t, user, "escrow-1", nonce, []*types.DevshardTx{txFinish(finishMsg)})
	_, err := sm.ApplyDiff(diff)
	require.ErrorIs(t, err, types.ErrInvalidProposerSig)
}

func TestApplyDiff_Validation_WrongProposer(t *testing.T) {
	hosts := []*signing.Secp256k1Signer{testutil.MustGenerateKey(t), testutil.MustGenerateKey(t), testutil.MustGenerateKey(t)}
	sm, user := newTestSM(t, hosts, 10000)

	applyStartConfirmFinish(t, sm, user, hosts, 1)

	valMsg := &types.MsgValidation{InferenceId: 1, ValidatorSlot: 0, Valid: true, EscrowId: "escrow-1"}
	valMsg.ProposerSig = testutil.SignProposerTx(t, hosts[2], valMsg)

	nonce := sm.LatestNonce() + 1
	diff := testutil.SignDiff(t, user, "escrow-1", nonce, []*types.DevshardTx{txValidation(valMsg)})
	_, err := sm.ApplyDiff(diff)
	require.ErrorIs(t, err, types.ErrInvalidProposerSig)
}

func TestApplyDiff_ValidationVote_WrongProposer(t *testing.T) {
	hosts := []*signing.Secp256k1Signer{
		testutil.MustGenerateKey(t), testutil.MustGenerateKey(t), testutil.MustGenerateKey(t),
		testutil.MustGenerateKey(t), testutil.MustGenerateKey(t),
	}
	sm, user := newTestSM(t, hosts, 10000)

	applyStartConfirmFinish(t, sm, user, hosts, 1)

	valMsg := &types.MsgValidation{InferenceId: 1, ValidatorSlot: 0, Valid: false, EscrowId: "escrow-1"}
	valMsg.ProposerSig = testutil.SignProposerTx(t, hosts[0], valMsg)
	nonce := sm.LatestNonce() + 1
	diff := testutil.SignDiff(t, user, "escrow-1", nonce, []*types.DevshardTx{txValidation(valMsg)})
	_, err := sm.ApplyDiff(diff)
	require.NoError(t, err)

	voteMsg := &types.MsgValidationVote{InferenceId: 1, VoterSlot: 2, VoteValid: false, EscrowId: "escrow-1"}
	voteMsg.ProposerSig = testutil.SignProposerTx(t, hosts[3], voteMsg)

	nonce = sm.LatestNonce() + 1
	diff = testutil.SignDiff(t, user, "escrow-1", nonce, []*types.DevshardTx{txVote(voteMsg)})
	_, err = sm.ApplyDiff(diff)
	require.ErrorIs(t, err, types.ErrInvalidProposerSig)
}

func TestApplyDiff_RevealSeed_WrongProposerAcceptedAsNoOp(t *testing.T) {
	hosts := []*signing.Secp256k1Signer{testutil.MustGenerateKey(t), testutil.MustGenerateKey(t), testutil.MustGenerateKey(t)}
	sm, user := newTestSM(t, hosts, 10000)

	diff := testutil.SignDiff(t, user, "escrow-1", 1, []*types.DevshardTx{
		{Tx: &types.DevshardTx_FinalizeRound{FinalizeRound: &types.MsgFinalizeRound{}}},
	})
	_, err := sm.ApplyDiff(diff)
	require.NoError(t, err)

	seedSig, _ := hosts[0].Sign([]byte("escrow-1"))
	seedMsg := &types.MsgRevealSeed{SlotId: 0, Signature: seedSig, EscrowId: "escrow-1"}
	seedMsg.ProposerSig = testutil.SignProposerTx(t, hosts[1], seedMsg)

	diff = testutil.SignDiff(t, user, "escrow-1", 2, []*types.DevshardTx{txRevealSeed(seedMsg)})
	_, err = sm.ApplyDiff(diff)
	require.NoError(t, err)
}

func TestApplyDiff_RevealSeed_InvalidSlotAcceptedAsNoOp(t *testing.T) {
	hosts := []*signing.Secp256k1Signer{testutil.MustGenerateKey(t), testutil.MustGenerateKey(t), testutil.MustGenerateKey(t)}
	sm, user := newTestSM(t, hosts, 10000)

	diff := testutil.SignDiff(t, user, "escrow-1", 1, []*types.DevshardTx{
		{Tx: &types.DevshardTx_FinalizeRound{FinalizeRound: &types.MsgFinalizeRound{}}},
	})
	_, err := sm.ApplyDiff(diff)
	require.NoError(t, err)

	seedMsg := &types.MsgRevealSeed{SlotId: 99, Signature: []byte("seed"), EscrowId: "escrow-1"}
	seedMsg.ProposerSig = testutil.SignProposerTx(t, hosts[0], seedMsg)

	diff = testutil.SignDiff(t, user, "escrow-1", 2, []*types.DevshardTx{txRevealSeed(seedMsg)})
	_, err = sm.ApplyDiff(diff)
	require.NoError(t, err)
}

func TestApplyDiff_CostOverflow_StartInference(t *testing.T) {
	hosts := []*signing.Secp256k1Signer{testutil.MustGenerateKey(t), testutil.MustGenerateKey(t)}
	sm, user := newTestSM(t, hosts, math.MaxUint64)

	diff := testutil.SignDiff(t, user, "escrow-1", 1, []*types.DevshardTx{txStart(&types.MsgStartInference{
		InferenceId: 1, PromptHash: []byte("prompt"), Model: "llama",
		InputLength: math.MaxUint64, MaxTokens: testutil.TestMaxTokens,
	})})
	_, err := sm.ApplyDiff(diff)
	require.ErrorIs(t, err, types.ErrCostOverflow)

	diff = testutil.SignDiff(t, user, "escrow-1", 1, []*types.DevshardTx{txStart(&types.MsgStartInference{
		InferenceId: 1, PromptHash: []byte("prompt"), Model: "llama",
		InputLength: math.MaxUint64 / 2, MaxTokens: testutil.TestMaxTokens,
	})})
	config := types.SessionConfig{TokenPrice: 3, VoteThreshold: 1}
	group := testutil.MakeGroup(hosts)
	verifier := signing.NewSecp256k1Verifier()
	smHigh, err := NewStateMachine("escrow-1", config, group, math.MaxUint64, user.Address(), verifier, testutil.MustMemoryStore(t, "escrow-1", user.Address(), config, group, math.MaxUint64))
	require.NoError(t, err)

	diff = testutil.SignDiff(t, user, "escrow-1", 1, []*types.DevshardTx{txStart(&types.MsgStartInference{
		InferenceId: 1, PromptHash: []byte("prompt"), Model: "llama",
		InputLength: math.MaxUint64 / 2, MaxTokens: testutil.TestMaxTokens,
	})})
	_, err = smHigh.ApplyDiff(diff)
	require.ErrorIs(t, err, types.ErrCostOverflow)
}

func TestApplyDiff_AtomicRollback(t *testing.T) {
	hosts := []*signing.Secp256k1Signer{testutil.MustGenerateKey(t), testutil.MustGenerateKey(t), testutil.MustGenerateKey(t)}
	sm, user := newTestSM(t, hosts, 10000)

	diff := testutil.SignDiff(t, user, "escrow-1", 1, []*types.DevshardTx{txStart(&types.MsgStartInference{
		InferenceId: 1, PromptHash: []byte("prompt"), Model: "llama",
		InputLength: 100, MaxTokens: testutil.TestMaxTokens,
	})})
	_, err := sm.ApplyDiff(diff)
	require.NoError(t, err)

	balanceBefore := sm.SnapshotState().Balance

	execSig := testutil.SignExecutorReceipt(t, hosts[1], "escrow-1", 1, []byte("prompt"), "llama", 100, testutil.TestMaxTokens)

	finishMsg := &types.MsgFinishInference{
		InferenceId: 1, ResponseHash: testutil.TestResponseHash, ServedHash: testutil.TestServedHash,
		InputTokens: 80, OutputTokens: 40, ExecutorSlot: 2,
		EscrowId: "escrow-1",
	}
	finishMsg.ProposerSig = testutil.SignProposerTx(t, hosts[2], finishMsg)

	diff = testutil.SignDiff(t, user, "escrow-1", 2, []*types.DevshardTx{
		txConfirm(&types.MsgConfirmStart{InferenceId: 1, ExecutorSig: execSig}),
		txFinish(finishMsg),
	})
	_, err = sm.ApplyDiff(diff)
	require.Error(t, err)

	st := sm.SnapshotState()
	require.Equal(t, balanceBefore, st.Balance)
	require.Equal(t, types.StatusPending, st.Inferences[1].Status, "should still be pending after rollback")
	require.Equal(t, uint64(1), st.LatestNonce, "nonce should not advance on failure")
}

func TestNewStateMachine_DeductsCreateDevshardFee(t *testing.T) {
	hosts := []*signing.Secp256k1Signer{testutil.MustGenerateKey(t), testutil.MustGenerateKey(t)}
	user := testutil.MustGenerateKey(t)
	group := testutil.MakeGroup(hosts)
	config := testutil.DefaultConfig(len(hosts))
	config.CreateDevshardFee = 25
	verifier := signing.NewSecp256k1Verifier()

	sm, err := NewStateMachine("escrow-1", config, group, 100, user.Address(), verifier, testutil.MustMemoryStore(t, "escrow-1", user.Address(), config, group, 100))
	require.NoError(t, err)

	st := sm.SnapshotState()
	require.Equal(t, uint64(75), st.Balance)
	require.Equal(t, uint64(25), st.Fees)
}

func TestNewStateMachine_CreateDevshardFeeInsufficientBalance(t *testing.T) {
	hosts := []*signing.Secp256k1Signer{testutil.MustGenerateKey(t), testutil.MustGenerateKey(t)}
	user := testutil.MustGenerateKey(t)
	group := testutil.MakeGroup(hosts)
	config := testutil.DefaultConfig(len(hosts))
	config.CreateDevshardFee = 101
	verifier := signing.NewSecp256k1Verifier()

	_, err := NewStateMachine("escrow-1", config, group, 100, user.Address(), verifier, testutil.MustMemoryStore(t, "escrow-1", user.Address(), config, group, 100))
	require.ErrorIs(t, err, types.ErrInsufficientBalance)
}

func TestApplyDiff_FeePerNonce_Deducted(t *testing.T) {
	hosts := []*signing.Secp256k1Signer{testutil.MustGenerateKey(t), testutil.MustGenerateKey(t), testutil.MustGenerateKey(t)}
	user := testutil.MustGenerateKey(t)
	group := testutil.MakeGroup(hosts)
	config := testutil.DefaultConfig(len(group))
	config.FeePerNonce = 7
	verifier := signing.NewSecp256k1Verifier()
	sm, err := NewStateMachine("escrow-1", config, group, 10000, user.Address(), verifier, testutil.MustMemoryStore(t, "escrow-1", user.Address(), config, group, 10000))
	require.NoError(t, err)

	diff := testutil.SignDiff(t, user, "escrow-1", 1, []*types.DevshardTx{txStart(&types.MsgStartInference{
		InferenceId: 1,
		PromptHash:  []byte("prompt"),
		Model:       "llama",
		InputLength: 100,
		MaxTokens:   testutil.TestMaxTokens,
	})})
	_, err = sm.ApplyDiff(diff)
	require.NoError(t, err)

	st := sm.SnapshotState()
	require.Equal(t, uint64(1), st.LatestNonce)
	require.Equal(t, uint64(10000-164-7), st.Balance)
}

func TestApplyDiff_FeePerNonce_InsufficientBalance_Rollback(t *testing.T) {
	hosts := []*signing.Secp256k1Signer{testutil.MustGenerateKey(t), testutil.MustGenerateKey(t)}
	user := testutil.MustGenerateKey(t)
	group := testutil.MakeGroup(hosts)
	config := testutil.DefaultConfig(len(group))
	config.FeePerNonce = 1
	verifier := signing.NewSecp256k1Verifier()

	sm, err := NewStateMachine("escrow-1", config, group, balanceForReservationWithoutFee, user.Address(), verifier, testutil.MustMemoryStore(t, "escrow-1", user.Address(), config, group, balanceForReservationWithoutFee))
	require.NoError(t, err)

	diff := testutil.SignDiff(t, user, "escrow-1", 1, []*types.DevshardTx{txStart(&types.MsgStartInference{
		InferenceId: 1,
		PromptHash:  []byte("prompt"),
		Model:       "llama",
		InputLength: 100,
		MaxTokens:   testutil.TestMaxTokens,
	})})
	_, err = sm.ApplyDiff(diff)
	require.ErrorIs(t, err, types.ErrInsufficientBalance)
	require.NotErrorIs(t, err, types.ErrRequestExceedsBalance, "the escrow refused the per-nonce fee, not the reservation")

	st := sm.SnapshotState()
	require.Equal(t, uint64(0), st.LatestNonce)
	require.Equal(t, uint64(balanceForReservationWithoutFee), st.Balance)
	require.Empty(t, st.Inferences)
}

func TestApplyDiff_FeePerNonce_NotChargedDuringFinalization(t *testing.T) {
	hosts := []*signing.Secp256k1Signer{testutil.MustGenerateKey(t), testutil.MustGenerateKey(t)}
	user := testutil.MustGenerateKey(t)
	group := testutil.MakeGroup(hosts)
	config := testutil.DefaultConfig(len(group))
	config.CreateDevshardFee = 10
	config.FeePerNonce = 7
	verifier := signing.NewSecp256k1Verifier()

	sm, err := NewStateMachine("escrow-1", config, group, 1000, user.Address(), verifier, testutil.MustMemoryStore(t, "escrow-1", user.Address(), config, group, 1000))
	require.NoError(t, err)
	stateBefore := sm.SnapshotState()

	diff := testutil.SignDiff(t, user, "escrow-1", 1, []*types.DevshardTx{txFinalize()})
	_, err = sm.ApplyDiff(diff)
	require.NoError(t, err)

	stateAfter := sm.SnapshotState()
	require.Equal(t, types.PhaseFinalizing, stateAfter.Phase)
	require.Equal(t, stateBefore.Balance, stateAfter.Balance)
	require.Equal(t, stateBefore.Fees, stateAfter.Fees)
}

func TestApplyLocalBestEffort_FeePerNonce_InsufficientBalance_Rollback(t *testing.T) {
	hosts := []*signing.Secp256k1Signer{testutil.MustGenerateKey(t), testutil.MustGenerateKey(t)}
	user := testutil.MustGenerateKey(t)
	group := testutil.MakeGroup(hosts)
	config := testutil.DefaultConfig(len(group))
	config.FeePerNonce = 1
	verifier := signing.NewSecp256k1Verifier()

	sm, err := NewStateMachine("escrow-1", config, group, balanceForReservationWithoutFee, user.Address(), verifier, testutil.MustMemoryStore(t, "escrow-1", user.Address(), config, group, balanceForReservationWithoutFee))
	require.NoError(t, err)

	_, applied, err := sm.ApplyLocalBestEffort(1, []*types.DevshardTx{txStart(&types.MsgStartInference{
		InferenceId: 1,
		PromptHash:  []byte("prompt"),
		Model:       "llama",
		InputLength: 100,
		MaxTokens:   testutil.TestMaxTokens,
	})})
	require.ErrorIs(t, err, types.ErrInsufficientBalance)
	require.NotErrorIs(t, err, types.ErrRequestExceedsBalance, "the escrow refused the per-nonce fee, not the reservation")
	require.Nil(t, applied)

	st := sm.SnapshotState()
	require.Equal(t, uint64(0), st.LatestNonce)
	require.Equal(t, uint64(balanceForReservationWithoutFee), st.Balance)
	require.Empty(t, st.Inferences)
}

func TestAttack_SybilValidationBypass(t *testing.T) {
	hosts := []*signing.Secp256k1Signer{
		testutil.MustGenerateKey(t), testutil.MustGenerateKey(t), testutil.MustGenerateKey(t),
		testutil.MustGenerateKey(t), testutil.MustGenerateKey(t),
	}
	sm, user := newTestSM(t, hosts, 10000)

	applyStartConfirmFinish(t, sm, user, hosts, 1)

	valMsg := &types.MsgValidation{InferenceId: 1, ValidatorSlot: 0, Valid: true, EscrowId: "escrow-1"}
	valMsg.ProposerSig = testutil.SignProposerTx(t, hosts[0], valMsg)

	nonce := sm.SnapshotState().LatestNonce + 1
	diff := testutil.SignDiff(t, user, "escrow-1", nonce, []*types.DevshardTx{txValidation(valMsg)})
	_, err := sm.ApplyDiff(diff)
	require.NoError(t, err)

	st := sm.SnapshotState()
	require.Equal(t, types.StatusFinished, st.Inferences[1].Status,
		"valid=true must not change status from Finished")
}

func TestApplyDiff_Validation_MultipleValidators(t *testing.T) {
	hosts := []*signing.Secp256k1Signer{
		testutil.MustGenerateKey(t), testutil.MustGenerateKey(t), testutil.MustGenerateKey(t),
		testutil.MustGenerateKey(t), testutil.MustGenerateKey(t),
	}
	sm, user := newTestSM(t, hosts, 10000)

	applyStartConfirmFinish(t, sm, user, hosts, 1)

	valMsg := &types.MsgValidation{InferenceId: 1, ValidatorSlot: 0, Valid: false, EscrowId: "escrow-1"}
	valMsg.ProposerSig = testutil.SignProposerTx(t, hosts[0], valMsg)
	nonce := sm.SnapshotState().LatestNonce + 1
	diff := testutil.SignDiff(t, user, "escrow-1", nonce, []*types.DevshardTx{txValidation(valMsg)})
	_, err := sm.ApplyDiff(diff)
	require.NoError(t, err)
	rec := sm.SnapshotState().Inferences[1]
	require.Equal(t, types.StatusChallenged, rec.Status)
	var expectedBitmap1 types.Bitmap128
	expectedBitmap1.Set(0)
	require.Equal(t, expectedBitmap1, rec.ValidatedBy, "first validator bit must be set")

	valMsg2 := &types.MsgValidation{InferenceId: 1, ValidatorSlot: 2, Valid: true, EscrowId: "escrow-1"}
	valMsg2.ProposerSig = testutil.SignProposerTx(t, hosts[2], valMsg2)
	nonce = sm.SnapshotState().LatestNonce + 1
	diff = testutil.SignDiff(t, user, "escrow-1", nonce, []*types.DevshardTx{txValidation(valMsg2)})
	_, err = sm.ApplyDiff(diff)
	require.NoError(t, err)

	rec = sm.SnapshotState().Inferences[1]
	var expectedBitmap2 types.Bitmap128
	expectedBitmap2.Set(0)
	expectedBitmap2.Set(2)
	require.Equal(t, expectedBitmap2, rec.ValidatedBy, "both validator bits must be set")
}

func TestApplyDiff_Validation_LateFalseOnChallengedInvalidates(t *testing.T) {
	hosts := []*signing.Secp256k1Signer{
		testutil.MustGenerateKey(t), testutil.MustGenerateKey(t), testutil.MustGenerateKey(t),
	}
	sm, user := newTestSM(t, hosts, 100_000)
	require.Equal(t, uint32(1), sm.Config().VoteThreshold, "3-slot group uses threshold 1")

	applyStartConfirmFinish(t, sm, user, hosts, 1)
	before := sm.Balance()

	valMsg := &types.MsgValidation{InferenceId: 1, ValidatorSlot: 0, Valid: false, EscrowId: "escrow-1"}
	valMsg.ProposerSig = testutil.SignProposerTx(t, hosts[0], valMsg)
	nonce := sm.SnapshotState().LatestNonce + 1
	diff := testutil.SignDiff(t, user, "escrow-1", nonce, []*types.DevshardTx{txValidation(valMsg)})
	_, err := sm.ApplyDiff(diff)
	require.NoError(t, err)
	require.Equal(t, types.StatusChallenged, sm.SnapshotState().Inferences[1].Status)
	require.Equal(t, uint32(1), sm.SnapshotState().Inferences[1].VotesInvalid)

	valMsg2 := &types.MsgValidation{InferenceId: 1, ValidatorSlot: 2, Valid: false, EscrowId: "escrow-1"}
	valMsg2.ProposerSig = testutil.SignProposerTx(t, hosts[2], valMsg2)
	nonce = sm.SnapshotState().LatestNonce + 1
	diff = testutil.SignDiff(t, user, "escrow-1", nonce, []*types.DevshardTx{txValidation(valMsg2)})
	_, err = sm.ApplyDiff(diff)
	require.NoError(t, err)

	rec := sm.SnapshotState().Inferences[1]
	require.Equal(t, types.StatusInvalidated, rec.Status,
		"late Phase-A false vote on Challenged must invalidate (votes_invalid=%d threshold=%d)",
		rec.VotesInvalid, sm.Config().VoteThreshold)
	require.Greater(t, sm.Balance(), before, "invalidation must refund ActualCost")
}

func TestApplyDiff_Validation_DuplicateAddress(t *testing.T) {
	signers := []*signing.Secp256k1Signer{
		testutil.MustGenerateKey(t), testutil.MustGenerateKey(t), testutil.MustGenerateKey(t),
	}
	user := testutil.MustGenerateKey(t)
	group := testutil.MakeMultiSlotGroup(signers, []int{2, 1, 1})
	config := testutil.DefaultConfig(len(group))
	verifier := signing.NewSecp256k1Verifier()
	sm, err := NewStateMachine("escrow-1", config, group, 10000, user.Address(), verifier, testutil.MustMemoryStore(t, "escrow-1", user.Address(), config, group, 10000))
	require.NoError(t, err)

	applyStartConfirmFinishMultiSlot(t, sm, user, signers, group, 1)

	valMsg := &types.MsgValidation{InferenceId: 1, ValidatorSlot: 2, Valid: true, EscrowId: "escrow-1"}
	valMsg.ProposerSig = testutil.SignProposerTx(t, signers[1], valMsg)
	nonce := sm.SnapshotState().LatestNonce + 1
	diff := testutil.SignDiff(t, user, "escrow-1", nonce, []*types.DevshardTx{txValidation(valMsg)})
	_, err = sm.ApplyDiff(diff)
	require.NoError(t, err)

	valMsg2 := &types.MsgValidation{InferenceId: 1, ValidatorSlot: 2, Valid: false, EscrowId: "escrow-1"}
	valMsg2.ProposerSig = testutil.SignProposerTx(t, signers[1], valMsg2)
	nonce = sm.SnapshotState().LatestNonce + 1
	diff = testutil.SignDiff(t, user, "escrow-1", nonce, []*types.DevshardTx{txValidation(valMsg2)})
	_, err = sm.ApplyDiff(diff)
	require.NoError(t, err)
}

func TestApplyDiff_ValidationVote_MultiSlotWeight(t *testing.T) {
	signers := []*signing.Secp256k1Signer{
		testutil.MustGenerateKey(t), testutil.MustGenerateKey(t), testutil.MustGenerateKey(t),
	}
	user := testutil.MustGenerateKey(t)
	group := testutil.MakeMultiSlotGroup(signers, []int{1, 1, 2})
	config := testutil.DefaultConfig(len(group))
	verifier := signing.NewSecp256k1Verifier()
	sm, err := NewStateMachine("escrow-1", config, group, 10000, user.Address(), verifier, testutil.MustMemoryStore(t, "escrow-1", user.Address(), config, group, 10000))
	require.NoError(t, err)

	applyStartConfirmFinishMultiSlot(t, sm, user, signers, group, 1)

	valMsg := &types.MsgValidation{InferenceId: 1, ValidatorSlot: 0, Valid: false, EscrowId: "escrow-1"}
	valMsg.ProposerSig = testutil.SignProposerTx(t, signers[0], valMsg)
	nonce := sm.SnapshotState().LatestNonce + 1
	diff := testutil.SignDiff(t, user, "escrow-1", nonce, []*types.DevshardTx{txValidation(valMsg)})
	_, err = sm.ApplyDiff(diff)
	require.NoError(t, err)

	voteMsg := &types.MsgValidationVote{InferenceId: 1, VoterSlot: 2, VoteValid: false, EscrowId: "escrow-1"}
	voteMsg.ProposerSig = testutil.SignProposerTx(t, signers[2], voteMsg)
	nonce = sm.SnapshotState().LatestNonce + 1
	diff = testutil.SignDiff(t, user, "escrow-1", nonce, []*types.DevshardTx{txVote(voteMsg)})
	_, err = sm.ApplyDiff(diff)
	require.NoError(t, err)

	st := sm.SnapshotState()
	require.Equal(t, uint32(3), st.Inferences[1].VotesInvalid, "challenger(1) + multi-slot voter(2) = 3")
}

func TestApplyDiff_ValidationVote_MultiSlotDedup(t *testing.T) {
	signers := []*signing.Secp256k1Signer{
		testutil.MustGenerateKey(t), testutil.MustGenerateKey(t), testutil.MustGenerateKey(t),
		testutil.MustGenerateKey(t), testutil.MustGenerateKey(t),
	}
	user := testutil.MustGenerateKey(t)
	group := testutil.MakeMultiSlotGroup(signers, []int{1, 1, 2, 1, 1})
	config := testutil.DefaultConfig(len(group))
	verifier := signing.NewSecp256k1Verifier()
	sm, err := NewStateMachine("escrow-1", config, group, 10000, user.Address(), verifier, testutil.MustMemoryStore(t, "escrow-1", user.Address(), config, group, 10000))
	require.NoError(t, err)

	applyStartConfirmFinishMultiSlot(t, sm, user, signers, group, 1)

	valMsg := &types.MsgValidation{InferenceId: 1, ValidatorSlot: 0, Valid: false, EscrowId: "escrow-1"}
	valMsg.ProposerSig = testutil.SignProposerTx(t, signers[0], valMsg)
	nonce := sm.SnapshotState().LatestNonce + 1
	diff := testutil.SignDiff(t, user, "escrow-1", nonce, []*types.DevshardTx{txValidation(valMsg)})
	_, err = sm.ApplyDiff(diff)
	require.NoError(t, err)

	vote1 := &types.MsgValidationVote{InferenceId: 1, VoterSlot: 2, VoteValid: false, EscrowId: "escrow-1"}
	vote1.ProposerSig = testutil.SignProposerTx(t, signers[2], vote1)

	vote2 := &types.MsgValidationVote{InferenceId: 1, VoterSlot: 3, VoteValid: false, EscrowId: "escrow-1"}
	vote2.ProposerSig = testutil.SignProposerTx(t, signers[2], vote2)

	nonce = sm.SnapshotState().LatestNonce + 1
	diff = testutil.SignDiff(t, user, "escrow-1", nonce, []*types.DevshardTx{txVote(vote1), txVote(vote2)})
	_, err = sm.ApplyDiff(diff)
	require.ErrorIs(t, err, types.ErrDuplicateVote)
}

func applyStartConfirmFinishMultiSlot(t *testing.T, sm *StateMachine, user *signing.Secp256k1Signer, signers []*signing.Secp256k1Signer, group []types.SlotAssignment, inferenceID uint64) {
	t.Helper()
	executorSlotIdx := inferenceID % uint64(len(group))
	executorSlot := group[executorSlotIdx]

	var executorSigner *signing.Secp256k1Signer
	for _, s := range signers {
		if s.Address() == executorSlot.ValidatorAddress {
			executorSigner = s
			break
		}
	}
	require.NotNil(t, executorSigner)

	nonce := sm.SnapshotState().LatestNonce + 1
	diff := testutil.SignDiff(t, user, "escrow-1", nonce, []*types.DevshardTx{txStart(&types.MsgStartInference{
		InferenceId: inferenceID, PromptHash: []byte("prompt"), Model: "llama",
		InputLength: 100, MaxTokens: testutil.TestMaxTokens,
	})})
	_, err := sm.ApplyDiff(diff)
	require.NoError(t, err)

	execSig := testutil.SignExecutorReceipt(t, executorSigner, "escrow-1", inferenceID, []byte("prompt"), "llama", 100, testutil.TestMaxTokens)
	nonce++
	diff = testutil.SignDiff(t, user, "escrow-1", nonce, []*types.DevshardTx{txConfirm(&types.MsgConfirmStart{
		InferenceId: inferenceID, ExecutorSig: execSig,
	})})
	_, err = sm.ApplyDiff(diff)
	require.NoError(t, err)

	finishMsg := &types.MsgFinishInference{
		InferenceId: inferenceID, ResponseHash: testutil.TestResponseHash, ServedHash: testutil.TestServedHash,
		InputTokens: 80, OutputTokens: 40, ExecutorSlot: executorSlot.SlotID,
		EscrowId: "escrow-1",
	}
	finishMsg.ProposerSig = testutil.SignProposerTx(t, executorSigner, finishMsg)
	nonce++
	diff = testutil.SignDiff(t, user, "escrow-1", nonce, []*types.DevshardTx{txFinish(finishMsg)})
	_, err = sm.ApplyDiff(diff)
	require.NoError(t, err)
}

func TestApplyDiff_PostStateRoot_Valid(t *testing.T) {
	hosts := []*signing.Secp256k1Signer{testutil.MustGenerateKey(t), testutil.MustGenerateKey(t), testutil.MustGenerateKey(t)}
	sm, user := newTestSM(t, hosts, 10000)

	verifier := signing.NewSecp256k1Verifier()
	group := testutil.MakeGroup(hosts)
	config := testutil.DefaultConfig(len(hosts))
	sm2, err := NewStateMachine("escrow-1", config, group, 10000, user.Address(), verifier, testutil.MustMemoryStore(t, "escrow-1", user.Address(), config, group, 10000))
	require.NoError(t, err)

	txs := []*types.DevshardTx{txStart(&types.MsgStartInference{
		InferenceId: 1, PromptHash: []byte("prompt"), Model: "llama",
		InputLength: 100, MaxTokens: testutil.TestMaxTokens,
	})}

	root, err := sm2.ApplyLocal(1, txs)
	require.NoError(t, err)

	diff := testutil.SignDiffWithRoot(t, user, "escrow-1", 1, txs, root)
	_, err = sm.ApplyDiff(diff)
	require.NoError(t, err)
}

func TestApplyDiff_PostStateRoot_Mismatch(t *testing.T) {
	hosts := []*signing.Secp256k1Signer{testutil.MustGenerateKey(t), testutil.MustGenerateKey(t), testutil.MustGenerateKey(t)}
	sm, user := newTestSM(t, hosts, 10000)

	txs := []*types.DevshardTx{txStart(&types.MsgStartInference{
		InferenceId: 1, PromptHash: []byte("prompt"), Model: "llama",
		InputLength: 100, MaxTokens: testutil.TestMaxTokens,
	})}

	diff := testutil.SignDiffWithRoot(t, user, "escrow-1", 1, txs, []byte("wrong-root"))
	_, err := sm.ApplyDiff(diff)
	require.ErrorIs(t, err, types.ErrPostStateRootMismatch)

	require.Equal(t, uint64(0), sm.LatestNonce(), "nonce must be rolled back")
	snap := sm.SnapshotState()
	require.Equal(t, uint64(10000), snap.Balance, "balance must be rolled back")

	diff2 := testutil.SignDiff(t, user, "escrow-1", 1, txs)
	_, err = sm.ApplyDiff(diff2)
	require.NoError(t, err)
}

func TestApplyDiff_PostStateRoot_Empty_Accepted(t *testing.T) {
	hosts := []*signing.Secp256k1Signer{testutil.MustGenerateKey(t), testutil.MustGenerateKey(t), testutil.MustGenerateKey(t)}
	sm, user := newTestSM(t, hosts, 10000)

	diff := testutil.SignDiff(t, user, "escrow-1", 1, nil)
	_, err := sm.ApplyDiff(diff)
	require.NoError(t, err)
}

func TestApplyDiff_RevealSeed_DeprecatedNoOp(t *testing.T) {
	hosts := []*signing.Secp256k1Signer{
		testutil.MustGenerateKey(t), testutil.MustGenerateKey(t), testutil.MustGenerateKey(t),
	}
	sm, user := newTestSM(t, hosts, 10000)

	applyStartConfirmFinish(t, sm, user, hosts, 1)

	nonce := sm.LatestNonce() + 1
	diff := testutil.SignDiff(t, user, "escrow-1", nonce, []*types.DevshardTx{txFinalize()})
	_, err := sm.ApplyDiff(diff)
	require.NoError(t, err)
	require.Equal(t, types.PhaseFinalizing, sm.Phase())

	before := sm.SnapshotState()
	seedMsg := testutil.SignRevealSeed(t, hosts[0], "escrow-1", 0)
	nonce++
	diff = testutil.SignDiff(t, user, "escrow-1", nonce, []*types.DevshardTx{txRevealSeed(seedMsg)})
	_, err = sm.ApplyDiff(diff)
	require.NoError(t, err)

	after := sm.SnapshotState()
	require.Equal(t, types.PhaseFinalizing, after.Phase)
	require.Equal(t, before.WarmKeys, after.WarmKeys)
	for slotID, hs := range after.HostStats {
		require.Zero(t, hs.RequiredValidations, "slot %d required validations must stay zero", slotID)
		require.Zero(t, hs.CompletedValidations, "slot %d completed validations must stay zero", slotID)
	}
}

func TestApplyDiff_RevealSeed_DeprecatedOutsideFinalizing(t *testing.T) {
	hosts := []*signing.Secp256k1Signer{testutil.MustGenerateKey(t), testutil.MustGenerateKey(t), testutil.MustGenerateKey(t)}
	sm, user := newTestSM(t, hosts, 10000)

	seedMsg := testutil.SignRevealSeed(t, hosts[0], "escrow-1", 0)
	diff := testutil.SignDiff(t, user, "escrow-1", 1, []*types.DevshardTx{txRevealSeed(seedMsg)})
	_, err := sm.ApplyDiff(diff)
	require.NoError(t, err)
	require.Equal(t, types.PhaseActive, sm.Phase())

	diff = testutil.SignDiff(t, user, "escrow-1", 2, []*types.DevshardTx{txFinalize()})
	_, err = sm.ApplyDiff(diff)
	require.NoError(t, err)
	for nonce := uint64(3); nonce <= 5; nonce++ {
		diff = testutil.SignDiff(t, user, "escrow-1", nonce, nil)
		_, err = sm.ApplyDiff(diff)
		require.NoError(t, err)
	}
	require.Equal(t, types.PhaseSettlement, sm.Phase())

	seedMsg = testutil.SignRevealSeed(t, hosts[1], "escrow-1", 1)
	diff = testutil.SignDiff(t, user, "escrow-1", 6, []*types.DevshardTx{txRevealSeed(seedMsg)})
	_, err = sm.ApplyDiff(diff)
	require.NoError(t, err)
	require.Equal(t, types.PhaseSettlement, sm.Phase())
}

func TestApplyDiff_HostStatsValidationCountersRemainZero(t *testing.T) {
	hosts := []*signing.Secp256k1Signer{
		testutil.MustGenerateKey(t), testutil.MustGenerateKey(t), testutil.MustGenerateKey(t),
	}
	sm, user := newTestSM(t, hosts, 100000)

	applyStartConfirmFinish(t, sm, user, hosts, 1)

	valMsg := &types.MsgValidation{InferenceId: 1, ValidatorSlot: 0, Valid: true, EscrowId: "escrow-1"}
	valMsg.ProposerSig = testutil.SignProposerTx(t, hosts[0], valMsg)
	nonce := sm.LatestNonce() + 1
	diff := testutil.SignDiff(t, user, "escrow-1", nonce, []*types.DevshardTx{txValidation(valMsg)})
	_, err := sm.ApplyDiff(diff)
	require.NoError(t, err)

	nonce++
	diff = testutil.SignDiff(t, user, "escrow-1", nonce, []*types.DevshardTx{txFinalize()})
	_, err = sm.ApplyDiff(diff)
	require.NoError(t, err)

	seedMsg := testutil.SignRevealSeed(t, hosts[0], "escrow-1", 0)
	nonce++
	diff = testutil.SignDiff(t, user, "escrow-1", nonce, []*types.DevshardTx{txRevealSeed(seedMsg)})
	_, err = sm.ApplyDiff(diff)
	require.NoError(t, err)

	for ; nonce <= sm.SnapshotState().FinalizeNonce+uint64(len(hosts)); nonce++ {
		if nonce == sm.LatestNonce() {
			continue
		}
		diff = testutil.SignDiff(t, user, "escrow-1", nonce, nil)
		_, err = sm.ApplyDiff(diff)
		require.NoError(t, err)
	}

	st := sm.SnapshotState()
	require.Equal(t, types.PhaseSettlement, st.Phase)
	for slotID, hs := range st.HostStats {
		require.Zero(t, hs.RequiredValidations, "slot %d required validations must stay zero", slotID)
		require.Zero(t, hs.CompletedValidations, "slot %d completed validations must stay zero", slotID)
	}
}

func applyStartConfirmFinish_Setup(t *testing.T, sm *StateMachine, user *signing.Secp256k1Signer, hosts []*signing.Secp256k1Signer, inferenceID uint64) {
	t.Helper()
	executorSlotIdx := inferenceID % uint64(len(hosts))
	nonce := sm.LatestNonce() + 1

	diff := testutil.SignDiff(t, user, "escrow-1", nonce, []*types.DevshardTx{txStart(&types.MsgStartInference{
		InferenceId: inferenceID, PromptHash: []byte("prompt"), Model: "llama",
		InputLength: 100, MaxTokens: testutil.TestMaxTokens,
	})})
	_, err := sm.ApplyDiff(diff)
	require.NoError(t, err)

	execSig := testutil.SignExecutorReceipt(t, hosts[executorSlotIdx], "escrow-1", inferenceID, []byte("prompt"), "llama", 100, testutil.TestMaxTokens)
	nonce++
	diff = testutil.SignDiff(t, user, "escrow-1", nonce, []*types.DevshardTx{txConfirm(&types.MsgConfirmStart{
		InferenceId: inferenceID, ExecutorSig: execSig,
	})})
	_, err = sm.ApplyDiff(diff)
	require.NoError(t, err)
}

func TestPhase_ActiveToFinalizing(t *testing.T) {
	hosts := []*signing.Secp256k1Signer{testutil.MustGenerateKey(t), testutil.MustGenerateKey(t), testutil.MustGenerateKey(t)}
	sm, user := newTestSM(t, hosts, 10000)

	require.Equal(t, types.PhaseActive, sm.Phase())

	diff := testutil.SignDiff(t, user, "escrow-1", 1, []*types.DevshardTx{txFinalize()})
	_, err := sm.ApplyDiff(diff)
	require.NoError(t, err)
	require.Equal(t, types.PhaseFinalizing, sm.Phase())
}

func TestPhase_FinalizingToSettlement_DeadlineOnlyEvenWithRevealTxs(t *testing.T) {
	hosts := []*signing.Secp256k1Signer{testutil.MustGenerateKey(t), testutil.MustGenerateKey(t), testutil.MustGenerateKey(t)}
	sm, user := newTestSM(t, hosts, 10000)

	diff := testutil.SignDiff(t, user, "escrow-1", 1, []*types.DevshardTx{txFinalize()})
	_, err := sm.ApplyDiff(diff)
	require.NoError(t, err)
	require.Equal(t, types.PhaseFinalizing, sm.Phase())

	for i, h := range hosts[:2] {
		seedMsg := testutil.SignRevealSeed(t, h, "escrow-1", uint32(i))
		nonce := uint64(2 + i)
		diff = testutil.SignDiff(t, user, "escrow-1", nonce, []*types.DevshardTx{txRevealSeed(seedMsg)})
		_, err = sm.ApplyDiff(diff)
		require.NoError(t, err)
		require.Equal(t, types.PhaseFinalizing, sm.Phase())
	}

	diff = testutil.SignDiff(t, user, "escrow-1", 4, nil)
	_, err = sm.ApplyDiff(diff)
	require.NoError(t, err)
	require.Equal(t, types.PhaseSettlement, sm.Phase())
}

func TestPhase_FinalizingToSettlement_Deadline(t *testing.T) {
	hosts := []*signing.Secp256k1Signer{testutil.MustGenerateKey(t), testutil.MustGenerateKey(t), testutil.MustGenerateKey(t)}
	sm, user := newTestSM(t, hosts, 10000)

	diff := testutil.SignDiff(t, user, "escrow-1", 1, []*types.DevshardTx{txFinalize()})
	_, err := sm.ApplyDiff(diff)
	require.NoError(t, err)
	require.Equal(t, types.PhaseFinalizing, sm.Phase())

	for nonce := uint64(2); nonce <= 4; nonce++ {
		diff = testutil.SignDiff(t, user, "escrow-1", nonce, []*types.DevshardTx{})
		_, err = sm.ApplyDiff(diff)
		require.NoError(t, err)
	}

	require.Equal(t, types.PhaseSettlement, sm.Phase())
}

func TestPhase_RevealSeed_AcceptedAsNoOpInSettlement(t *testing.T) {
	hosts := []*signing.Secp256k1Signer{testutil.MustGenerateKey(t), testutil.MustGenerateKey(t), testutil.MustGenerateKey(t)}
	sm, user := newTestSM(t, hosts, 10000)

	diff := testutil.SignDiff(t, user, "escrow-1", 1, []*types.DevshardTx{txFinalize()})
	_, err := sm.ApplyDiff(diff)
	require.NoError(t, err)
	for nonce := uint64(2); nonce <= 4; nonce++ {
		diff = testutil.SignDiff(t, user, "escrow-1", nonce, []*types.DevshardTx{})
		_, err = sm.ApplyDiff(diff)
		require.NoError(t, err)
	}
	require.Equal(t, types.PhaseSettlement, sm.Phase())

	seedMsg := testutil.SignRevealSeed(t, hosts[0], "escrow-1", 0)
	diff = testutil.SignDiff(t, user, "escrow-1", 5, []*types.DevshardTx{txRevealSeed(seedMsg)})
	_, err = sm.ApplyDiff(diff)
	require.NoError(t, err)
	require.Equal(t, types.PhaseSettlement, sm.Phase())
}

func TestPhase_StartInference_RejectedInBothFinalizingAndSettlement(t *testing.T) {
	hosts := []*signing.Secp256k1Signer{testutil.MustGenerateKey(t), testutil.MustGenerateKey(t), testutil.MustGenerateKey(t)}
	sm, user := newTestSM(t, hosts, 10000)

	diff := testutil.SignDiff(t, user, "escrow-1", 1, []*types.DevshardTx{txFinalize()})
	_, err := sm.ApplyDiff(diff)
	require.NoError(t, err)

	diff = testutil.SignDiff(t, user, "escrow-1", 2, []*types.DevshardTx{txStart(&types.MsgStartInference{
		InferenceId: 2, InputLength: 10, MaxTokens: testutil.TestMaxTokens,
	})})
	_, err = sm.ApplyDiff(diff)
	require.ErrorIs(t, err, types.ErrSessionFinalizing)

	for nonce := uint64(2); nonce <= 4; nonce++ {
		diff = testutil.SignDiff(t, user, "escrow-1", nonce, []*types.DevshardTx{})
		_, err = sm.ApplyDiff(diff)
		require.NoError(t, err)
	}
	require.Equal(t, types.PhaseSettlement, sm.Phase())

	diff = testutil.SignDiff(t, user, "escrow-1", 5, []*types.DevshardTx{txStart(&types.MsgStartInference{
		InferenceId: 5, InputLength: 10, MaxTokens: testutil.TestMaxTokens,
	})})
	_, err = sm.ApplyDiff(diff)
	require.ErrorIs(t, err, types.ErrSessionFinalizing)
}

func TestPhase_StateRootDiffersPerPhase(t *testing.T) {
	hostStats := map[uint32]*types.HostStats{
		0: {Cost: 100},
	}
	inferences := map[uint64]*types.InferenceRecord{
		1: {Status: types.StatusFinished, ExecutorSlot: 0, ActualCost: 100},
	}

	rootActive, err := ComputeStateRoot(500, hostStats, inferences, types.PhaseActive, nil, 0, types.DevshardStateRootAndProtocolVersion)
	require.NoError(t, err)
	rootFinalizing, err := ComputeStateRoot(500, hostStats, inferences, types.PhaseFinalizing, nil, 0, types.DevshardStateRootAndProtocolVersion)
	require.NoError(t, err)
	rootSettlement, err := ComputeStateRoot(500, hostStats, inferences, types.PhaseSettlement, nil, 0, types.DevshardStateRootAndProtocolVersion)
	require.NoError(t, err)

	require.NotEqual(t, rootActive, rootFinalizing, "Active and Finalizing roots must differ")
	require.NotEqual(t, rootFinalizing, rootSettlement, "Finalizing and Settlement roots must differ")
	require.NotEqual(t, rootActive, rootSettlement, "Active and Settlement roots must differ")
}

func TestPhase_FinalizationLeavesValidationCountersZero(t *testing.T) {
	hosts := []*signing.Secp256k1Signer{testutil.MustGenerateKey(t), testutil.MustGenerateKey(t), testutil.MustGenerateKey(t)}
	sm, user := newTestSM(t, hosts, 100000)

	diff := testutil.SignDiff(t, user, "escrow-1", 1, []*types.DevshardTx{txStart(&types.MsgStartInference{
		InferenceId: 1, PromptHash: []byte("prompt"), Model: "llama",
		InputLength: 100, MaxTokens: testutil.TestMaxTokens,
	})})
	_, err := sm.ApplyDiff(diff)
	require.NoError(t, err)

	execSig := testutil.SignExecutorReceipt(t, hosts[1], "escrow-1", 1, []byte("prompt"), "llama", 100, testutil.TestMaxTokens)
	diff = testutil.SignDiff(t, user, "escrow-1", 2, []*types.DevshardTx{txConfirm(&types.MsgConfirmStart{
		InferenceId: 1, ExecutorSig: execSig,
	})})
	_, err = sm.ApplyDiff(diff)
	require.NoError(t, err)

	finishMsg := &types.MsgFinishInference{
		InferenceId: 1, ResponseHash: testutil.TestResponseHash, ServedHash: testutil.TestServedHash,
		InputTokens: 80, OutputTokens: 40, ExecutorSlot: 1,
		EscrowId: "escrow-1",
	}
	finishMsg.ProposerSig = testutil.SignProposerTx(t, hosts[1], finishMsg)
	diff = testutil.SignDiff(t, user, "escrow-1", 3, []*types.DevshardTx{txFinish(finishMsg)})
	_, err = sm.ApplyDiff(diff)
	require.NoError(t, err)

	diff = testutil.SignDiff(t, user, "escrow-1", 4, []*types.DevshardTx{txFinalize()})
	_, err = sm.ApplyDiff(diff)
	require.NoError(t, err)

	for nonce := uint64(5); nonce <= 7; nonce++ {
		diff = testutil.SignDiff(t, user, "escrow-1", nonce, []*types.DevshardTx{})
		_, err = sm.ApplyDiff(diff)
		require.NoError(t, err)
	}
	require.Equal(t, types.PhaseSettlement, sm.Phase())

	st := sm.SnapshotState()
	for slotID, hs := range st.HostStats {
		require.Zero(t, hs.RequiredValidations, "slot %d required validations must stay zero", slotID)
		require.Zero(t, hs.CompletedValidations, "slot %d completed validations must stay zero", slotID)
	}
}

func TestReplayAttack_CrossEscrow(t *testing.T) {
	hosts := []*signing.Secp256k1Signer{testutil.MustGenerateKey(t), testutil.MustGenerateKey(t), testutil.MustGenerateKey(t)}
	user := testutil.MustGenerateKey(t)
	group := testutil.MakeGroup(hosts)
	config := testutil.DefaultConfig(len(hosts))
	verifier := signing.NewSecp256k1Verifier()

	smA, err := NewStateMachine("escrow-A", config, group, 10000, user.Address(), verifier, testutil.MustMemoryStore(t, "escrow-A", user.Address(), config, group, 10000))
	require.NoError(t, err)

	diff := testutil.SignDiff(t, user, "escrow-A", 1, []*types.DevshardTx{txStart(&types.MsgStartInference{
		InferenceId: 1, PromptHash: []byte("prompt"), Model: "llama",
		InputLength: 100, MaxTokens: testutil.TestMaxTokens,
	})})
	_, err = smA.ApplyDiff(diff)
	require.NoError(t, err)

	execSig := testutil.SignExecutorReceipt(t, hosts[1], "escrow-A", 1, []byte("prompt"), "llama", 100, testutil.TestMaxTokens)
	diff = testutil.SignDiff(t, user, "escrow-A", 2, []*types.DevshardTx{txConfirm(&types.MsgConfirmStart{
		InferenceId: 1, ExecutorSig: execSig,
	})})
	_, err = smA.ApplyDiff(diff)
	require.NoError(t, err)

	finishMsgA := &types.MsgFinishInference{
		InferenceId: 1, ResponseHash: testutil.TestResponseHash, ServedHash: testutil.TestServedHash,
		InputTokens: 80, OutputTokens: 40, ExecutorSlot: 1, EscrowId: "escrow-A",
	}
	finishMsgA.ProposerSig = testutil.SignProposerTx(t, hosts[1], finishMsgA)

	diff = testutil.SignDiff(t, user, "escrow-A", 3, []*types.DevshardTx{txFinish(finishMsgA)})
	_, err = smA.ApplyDiff(diff)
	require.NoError(t, err)

	smB, err := NewStateMachine("escrow-B", config, group, 10000, user.Address(), verifier, testutil.MustMemoryStore(t, "escrow-B", user.Address(), config, group, 10000))
	require.NoError(t, err)

	diff = testutil.SignDiff(t, user, "escrow-B", 1, []*types.DevshardTx{txStart(&types.MsgStartInference{
		InferenceId: 1, PromptHash: []byte("prompt"), Model: "llama",
		InputLength: 100, MaxTokens: testutil.TestMaxTokens,
	})})
	_, err = smB.ApplyDiff(diff)
	require.NoError(t, err)

	execSigB := testutil.SignExecutorReceipt(t, hosts[1], "escrow-B", 1, []byte("prompt"), "llama", 100, testutil.TestMaxTokens)
	diff = testutil.SignDiff(t, user, "escrow-B", 2, []*types.DevshardTx{txConfirm(&types.MsgConfirmStart{
		InferenceId: 1, ExecutorSig: execSigB,
	})})
	_, err = smB.ApplyDiff(diff)
	require.NoError(t, err)

	diff = testutil.SignDiff(t, user, "escrow-B", 3, []*types.DevshardTx{txFinish(finishMsgA)})
	_, err = smB.ApplyDiff(diff)
	require.ErrorIs(t, err, types.ErrEscrowIDMismatch)
}

func TestFinishInference_CostCapped(t *testing.T) {
	hosts := []*signing.Secp256k1Signer{testutil.MustGenerateKey(t), testutil.MustGenerateKey(t), testutil.MustGenerateKey(t)}
	sm, user := newTestSM(t, hosts, 10000)

	diff := testutil.SignDiff(t, user, "escrow-1", 1, []*types.DevshardTx{txStart(&types.MsgStartInference{
		InferenceId: 1, PromptHash: []byte("prompt"), Model: "llama",
		InputLength: 100, MaxTokens: testutil.TestMaxTokens,
	})})
	_, err := sm.ApplyDiff(diff)
	require.NoError(t, err)

	execSig := testutil.SignExecutorReceipt(t, hosts[1], "escrow-1", 1, []byte("prompt"), "llama", 100, testutil.TestMaxTokens)
	diff = testutil.SignDiff(t, user, "escrow-1", 2, []*types.DevshardTx{txConfirm(&types.MsgConfirmStart{
		InferenceId: 1, ExecutorSig: execSig,
	})})
	_, err = sm.ApplyDiff(diff)
	require.NoError(t, err)

	finishMsg := &types.MsgFinishInference{
		InferenceId: 1, ResponseHash: testutil.TestResponseHash, ServedHash: testutil.TestServedHash,
		InputTokens: 200, OutputTokens: 100, ExecutorSlot: 1, EscrowId: "escrow-1",
	}
	finishMsg.ProposerSig = testutil.SignProposerTx(t, hosts[1], finishMsg)

	diff = testutil.SignDiff(t, user, "escrow-1", 3, []*types.DevshardTx{txFinish(finishMsg)})
	_, err = sm.ApplyDiff(diff)
	require.NoError(t, err, "cost exceeding reserved should be capped, not rejected")

	st := sm.SnapshotState()
	rec := st.Inferences[1]
	require.Equal(t, types.StatusFinished, rec.Status)
	require.Equal(t, uint64(164), rec.ActualCost, "actual cost should be capped to reserved")
	require.Equal(t, uint64(10000-164), st.Balance)
}

func TestLateValidation_TerminalStateCredit(t *testing.T) {
	hosts := []*signing.Secp256k1Signer{
		testutil.MustGenerateKey(t), testutil.MustGenerateKey(t), testutil.MustGenerateKey(t),
		testutil.MustGenerateKey(t), testutil.MustGenerateKey(t),
	}
	sm, user := newTestSM(t, hosts, 10000)

	applyStartConfirmFinish(t, sm, user, hosts, 1)

	valMsg := &types.MsgValidation{InferenceId: 1, ValidatorSlot: 0, Valid: false, EscrowId: "escrow-1"}
	valMsg.ProposerSig = testutil.SignProposerTx(t, hosts[0], valMsg)
	nonce := sm.SnapshotState().LatestNonce + 1
	diff := testutil.SignDiff(t, user, "escrow-1", nonce, []*types.DevshardTx{txValidation(valMsg)})
	_, err := sm.ApplyDiff(diff)
	require.NoError(t, err)

	var voteTxs []*types.DevshardTx
	for _, slot := range []uint32{2, 3, 4} {
		voteMsg := &types.MsgValidationVote{InferenceId: 1, VoterSlot: slot, VoteValid: true, EscrowId: "escrow-1"}
		voteMsg.ProposerSig = testutil.SignProposerTx(t, hosts[slot], voteMsg)
		voteTxs = append(voteTxs, txVote(voteMsg))
	}
	nonce = sm.SnapshotState().LatestNonce + 1
	diff = testutil.SignDiff(t, user, "escrow-1", nonce, voteTxs)
	_, err = sm.ApplyDiff(diff)
	require.NoError(t, err)
	require.Equal(t, types.StatusValidated, sm.SnapshotState().Inferences[1].Status)

	lateVal := &types.MsgValidation{InferenceId: 1, ValidatorSlot: 4, Valid: true, EscrowId: "escrow-1"}
	lateVal.ProposerSig = testutil.SignProposerTx(t, hosts[4], lateVal)
	nonce = sm.SnapshotState().LatestNonce + 1
	diff = testutil.SignDiff(t, user, "escrow-1", nonce, []*types.DevshardTx{txValidation(lateVal)})
	_, err = sm.ApplyDiff(diff)
	require.NoError(t, err)

	st := sm.SnapshotState()
	require.Equal(t, types.StatusValidated, st.Inferences[1].Status, "status must not change")
	require.True(t, st.Inferences[1].ValidatedBy.IsSet(4), "late validator bit must be set")
}

func TestLateValidation_DeduplicateTerminal(t *testing.T) {
	hosts := []*signing.Secp256k1Signer{
		testutil.MustGenerateKey(t), testutil.MustGenerateKey(t), testutil.MustGenerateKey(t),
		testutil.MustGenerateKey(t), testutil.MustGenerateKey(t),
	}
	sm, user := newTestSM(t, hosts, 10000)

	applyStartConfirmFinish(t, sm, user, hosts, 1)

	valMsg := &types.MsgValidation{InferenceId: 1, ValidatorSlot: 0, Valid: false, EscrowId: "escrow-1"}
	valMsg.ProposerSig = testutil.SignProposerTx(t, hosts[0], valMsg)
	nonce := sm.SnapshotState().LatestNonce + 1
	diff := testutil.SignDiff(t, user, "escrow-1", nonce, []*types.DevshardTx{txValidation(valMsg)})
	_, err := sm.ApplyDiff(diff)
	require.NoError(t, err)

	var voteTxs []*types.DevshardTx
	for _, slot := range []uint32{2, 3, 4} {
		voteMsg := &types.MsgValidationVote{InferenceId: 1, VoterSlot: slot, VoteValid: true, EscrowId: "escrow-1"}
		voteMsg.ProposerSig = testutil.SignProposerTx(t, hosts[slot], voteMsg)
		voteTxs = append(voteTxs, txVote(voteMsg))
	}
	nonce = sm.SnapshotState().LatestNonce + 1
	diff = testutil.SignDiff(t, user, "escrow-1", nonce, voteTxs)
	_, err = sm.ApplyDiff(diff)
	require.NoError(t, err)

	dupeVal := &types.MsgValidation{InferenceId: 1, ValidatorSlot: 0, Valid: true, EscrowId: "escrow-1"}
	dupeVal.ProposerSig = testutil.SignProposerTx(t, hosts[0], dupeVal)
	nonce = sm.SnapshotState().LatestNonce + 1
	diff = testutil.SignDiff(t, user, "escrow-1", nonce, []*types.DevshardTx{txValidation(dupeVal)})
	_, err = sm.ApplyDiff(diff)
	require.NoError(t, err, "duplicate late validation must be a silent no-op")
}

func TestLateValidation_RejectedAfterSeal(t *testing.T) {
	hosts := []*signing.Secp256k1Signer{
		testutil.MustGenerateKey(t), testutil.MustGenerateKey(t), testutil.MustGenerateKey(t),
		testutil.MustGenerateKey(t), testutil.MustGenerateKey(t),
	}
	sm, user := newTestSM(t, hosts, 10000)

	applyStartConfirmFinish(t, sm, user, hosts, 1)
	require.NoError(t, sm.SealInference(1))

	valMsg := &types.MsgValidation{InferenceId: 1, ValidatorSlot: 0, Valid: true, EscrowId: "escrow-1"}
	valMsg.ProposerSig = testutil.SignProposerTx(t, hosts[0], valMsg)
	nonce := sm.SnapshotState().LatestNonce + 1
	diff := testutil.SignDiff(t, user, "escrow-1", nonce, []*types.DevshardTx{txValidation(valMsg)})
	_, err := sm.ApplyDiff(diff)
	require.Error(t, err)
	require.ErrorIs(t, err, types.ErrInferenceSealed)
}

func TestLateValidationVote_RejectedAfterSeal(t *testing.T) {
	hosts := []*signing.Secp256k1Signer{
		testutil.MustGenerateKey(t), testutil.MustGenerateKey(t), testutil.MustGenerateKey(t),
		testutil.MustGenerateKey(t), testutil.MustGenerateKey(t),
	}
	sm, user := newTestSM(t, hosts, 10000)

	applyStartConfirmFinish(t, sm, user, hosts, 1)

	valMsg := &types.MsgValidation{InferenceId: 1, ValidatorSlot: 0, Valid: false, EscrowId: "escrow-1"}
	valMsg.ProposerSig = testutil.SignProposerTx(t, hosts[0], valMsg)
	nonce := sm.SnapshotState().LatestNonce + 1
	diff := testutil.SignDiff(t, user, "escrow-1", nonce, []*types.DevshardTx{txValidation(valMsg)})
	_, err := sm.ApplyDiff(diff)
	require.NoError(t, err)
	require.Equal(t, types.StatusChallenged, sm.SnapshotState().Inferences[1].Status)

	require.NoError(t, sm.SealInference(1))

	voteMsg := &types.MsgValidationVote{InferenceId: 1, VoterSlot: 2, VoteValid: true, EscrowId: "escrow-1"}
	voteMsg.ProposerSig = testutil.SignProposerTx(t, hosts[2], voteMsg)
	nonce = sm.SnapshotState().LatestNonce + 1
	diff = testutil.SignDiff(t, user, "escrow-1", nonce, []*types.DevshardTx{txVote(voteMsg)})
	_, err = sm.ApplyDiff(diff)
	require.Error(t, err)
	require.ErrorIs(t, err, types.ErrInferenceSealed)
}

func TestFinalizeDeadlineDrainsLiveIntoSealedAcc(t *testing.T) {
	hosts := []*signing.Secp256k1Signer{
		testutil.MustGenerateKey(t), testutil.MustGenerateKey(t), testutil.MustGenerateKey(t),
	}
	sm, user := newTestSM(t, hosts, 10000)

	applyStartConfirmFinish(t, sm, user, hosts, 1)

	require.NotEmpty(t, sm.SnapshotState().Inferences, "inference must be live before finalize")

	nonce := sm.LatestNonce() + 1
	diff := testutil.SignDiff(t, user, "escrow-1", nonce, []*types.DevshardTx{txFinalize()})
	_, err := sm.ApplyDiff(diff)
	require.NoError(t, err)
	require.Equal(t, types.PhaseFinalizing, sm.Phase())

	st := sm.SnapshotState()
	for n := st.LatestNonce + 1; n <= st.FinalizeNonce+uint64(len(hosts)); n++ {
		diff = testutil.SignDiff(t, user, "escrow-1", n, nil)
		_, err = sm.ApplyDiff(diff)
		require.NoError(t, err)
	}

	final := sm.SnapshotState()
	require.Equal(t, types.PhaseSettlement, final.Phase)
	require.Empty(t, final.Inferences, "v2 deadline transition must drain live inferences")
	require.Len(t, final.SealedAcc, 32, "v2 deadline transition must produce a 32-byte sealed_acc")

	var zero [32]byte
	require.NotEqual(t, zero[:], final.SealedAcc, "sealed_acc must change after draining live records")
}

func TestV2_FinalizeDrainDeterministicOrder(t *testing.T) {
	hosts := []*signing.Secp256k1Signer{
		testutil.MustGenerateKey(t), testutil.MustGenerateKey(t), testutil.MustGenerateKey(t),
		testutil.MustGenerateKey(t), testutil.MustGenerateKey(t),
	}

	startAt := func(t *testing.T, sm *StateMachine, user *signing.Secp256k1Signer, inferenceID uint64) {
		t.Helper()
		executorSlotIdx := inferenceID % uint64(len(hosts))

		nonce := inferenceID
		diff := testutil.SignDiff(t, user, "escrow-1", nonce, []*types.DevshardTx{txStart(&types.MsgStartInference{
			InferenceId: inferenceID, PromptHash: []byte("prompt"), Model: "llama",
			InputLength: 100, MaxTokens: testutil.TestMaxTokens,
		})})
		_, err := sm.ApplyDiff(diff)
		require.NoError(t, err)

		execSig := testutil.SignExecutorReceipt(t, hosts[executorSlotIdx], "escrow-1", inferenceID, []byte("prompt"), "llama", 100, testutil.TestMaxTokens)
		nonce++
		diff = testutil.SignDiff(t, user, "escrow-1", nonce, []*types.DevshardTx{txConfirm(&types.MsgConfirmStart{
			InferenceId: inferenceID, ExecutorSig: execSig,
		})})
		_, err = sm.ApplyDiff(diff)
		require.NoError(t, err)

		finishMsg := &types.MsgFinishInference{
			InferenceId: inferenceID, ResponseHash: testutil.TestResponseHash, ServedHash: testutil.TestServedHash,
			InputTokens: 80, OutputTokens: 40, ExecutorSlot: uint32(executorSlotIdx),
			EscrowId: "escrow-1",
		}
		finishMsg.ProposerSig = testutil.SignProposerTx(t, hosts[executorSlotIdx], finishMsg)
		nonce++
		diff = testutil.SignDiff(t, user, "escrow-1", nonce, []*types.DevshardTx{txFinish(finishMsg)})
		_, err = sm.ApplyDiff(diff)
		require.NoError(t, err)
	}

	driveTwoInferences := func(t *testing.T) *StateMachine {
		t.Helper()
		sm, user := newTestSM(t, hosts, 20000)
		startAt(t, sm, user, 1)
		startAt(t, sm, user, 4)

		nonce := sm.LatestNonce() + 1
		diff := testutil.SignDiff(t, user, "escrow-1", nonce, []*types.DevshardTx{txFinalize()})
		_, err := sm.ApplyDiff(diff)
		require.NoError(t, err)

		st := sm.SnapshotState()
		for n := st.LatestNonce + 1; n <= st.FinalizeNonce+uint64(len(hosts)); n++ {
			diff = testutil.SignDiff(t, user, "escrow-1", n, nil)
			_, err = sm.ApplyDiff(diff)
			require.NoError(t, err)
		}
		return sm
	}

	a := driveTwoInferences(t)
	b := driveTwoInferences(t)

	require.Equal(t, types.PhaseSettlement, a.Phase())
	require.Equal(t, types.PhaseSettlement, b.Phase())
	require.Equal(t, a.SnapshotState().SealedAcc, b.SnapshotState().SealedAcc,
		"deterministic drain must yield identical sealed_acc across runs")
	require.Empty(t, a.SnapshotState().Inferences)
	require.Empty(t, b.SnapshotState().Inferences)

	rootA, err := a.ComputeStateRoot()
	require.NoError(t, err)
	rootB, err := b.ComputeStateRoot()
	require.NoError(t, err)
	require.Equal(t, rootA, rootB)
}

func advanceToSettlement(t *testing.T, sm *StateMachine, user *signing.Secp256k1Signer, groupSize int) {
	t.Helper()
	nonce := sm.LatestNonce() + 1
	diff := testutil.SignDiff(t, user, "escrow-1", nonce, []*types.DevshardTx{txFinalize()})
	_, err := sm.ApplyDiff(diff)
	require.NoError(t, err)
	require.Equal(t, types.PhaseFinalizing, sm.Phase())

	st := sm.SnapshotState()
	for n := st.LatestNonce + 1; n <= st.FinalizeNonce+uint64(groupSize); n++ {
		diff = testutil.SignDiff(t, user, "escrow-1", n, nil)
		_, err = sm.ApplyDiff(diff)
		require.NoError(t, err)
	}
	require.Equal(t, types.PhaseSettlement, sm.Phase())
}

func TestDrainSettle_UndueStartedRefundsUser(t *testing.T) {
	hosts := []*signing.Secp256k1Signer{
		testutil.MustGenerateKey(t), testutil.MustGenerateKey(t), testutil.MustGenerateKey(t),
	}
	sm, user := newTestSM(t, hosts, 10000)
	applyStartConfirmFinish_Setup(t, sm, user, hosts, 1)

	before := sm.SnapshotState()
	require.Equal(t, uint64(0), before.HostStats[1].Cost)

	advanceToSettlement(t, sm, user, len(hosts))

	after := sm.SnapshotState()
	require.Zero(t, after.HostStats[1].Cost)
	require.Zero(t, after.HostStats[1].Missed)
	require.Equal(t, before.Balance+164, after.Balance)

	sealed, ok := sm.LookupSealedInference(1)
	require.True(t, ok)
	require.Equal(t, types.StatusTimedOut, sealed.Status)
	require.Zero(t, sealed.ActualCost)
}

func TestDrainSettle_UnduePendingRefundsUser(t *testing.T) {
	hosts := []*signing.Secp256k1Signer{
		testutil.MustGenerateKey(t), testutil.MustGenerateKey(t), testutil.MustGenerateKey(t),
	}
	sm, user := newTestSM(t, hosts, 10000)

	diff := testutil.SignDiff(t, user, "escrow-1", 1, []*types.DevshardTx{txStart(&types.MsgStartInference{
		InferenceId: 1, PromptHash: []byte("prompt"), Model: "llama",
		InputLength: 100, MaxTokens: testutil.TestMaxTokens,
	})})
	_, err := sm.ApplyDiff(diff)
	require.NoError(t, err)

	before := sm.SnapshotState()
	require.Equal(t, types.StatusPending, before.Inferences[1].Status)

	advanceToSettlement(t, sm, user, len(hosts))

	after := sm.SnapshotState()
	require.Equal(t, before.Balance+164, after.Balance)
	require.Zero(t, after.HostStats[1].Cost)
	require.Equal(t, uint32(0), after.HostStats[1].Missed)

	sealed, ok := sm.LookupSealedInference(1)
	require.True(t, ok)
	require.Equal(t, types.StatusTimedOut, sealed.Status)
	require.Zero(t, sealed.ActualCost)
}

func TestDrainSettle_ChallengedUnchanged(t *testing.T) {
	hosts := []*signing.Secp256k1Signer{
		testutil.MustGenerateKey(t), testutil.MustGenerateKey(t), testutil.MustGenerateKey(t),
		testutil.MustGenerateKey(t), testutil.MustGenerateKey(t),
	}
	sm, user := newTestSM(t, hosts, 10000)
	applyStartConfirmFinish(t, sm, user, hosts, 1)

	valMsg := &types.MsgValidation{InferenceId: 1, ValidatorSlot: 0, Valid: false, EscrowId: "escrow-1"}
	valMsg.ProposerSig = testutil.SignProposerTx(t, hosts[0], valMsg)
	nonce := sm.SnapshotState().LatestNonce + 1
	diff := testutil.SignDiff(t, user, "escrow-1", nonce, []*types.DevshardTx{txValidation(valMsg)})
	_, err := sm.ApplyDiff(diff)
	require.NoError(t, err)

	before := sm.SnapshotState()
	require.Equal(t, types.StatusChallenged, before.Inferences[1].Status)
	require.Equal(t, uint64(120), before.HostStats[1].Cost)

	advanceToSettlement(t, sm, user, len(hosts))

	after := sm.SnapshotState()
	require.Equal(t, before.Balance, after.Balance)
	require.Equal(t, uint64(120), after.HostStats[1].Cost)

	sealed, ok := sm.LookupSealedInference(1)
	require.True(t, ok)
	require.Equal(t, types.StatusChallenged, sealed.Status)
	require.Equal(t, uint32(1), sealed.VotesInvalid)
}

func TestDrainSettle_CensoredFinishUndueRefundsUser(t *testing.T) {
	hosts := []*signing.Secp256k1Signer{
		testutil.MustGenerateKey(t), testutil.MustGenerateKey(t), testutil.MustGenerateKey(t),
	}
	sm, user := newTestSM(t, hosts, 10000)
	applyStartConfirmFinish_Setup(t, sm, user, hosts, 1)

	before := sm.SnapshotState()
	require.Equal(t, types.StatusStarted, before.Inferences[1].Status)
	require.Equal(t, uint64(0), before.HostStats[1].Cost)

	advanceToSettlement(t, sm, user, len(hosts))

	after := sm.SnapshotState()
	require.Zero(t, after.HostStats[1].Cost)
	require.Equal(t, before.Balance+164, after.Balance)
}

func TestDrainSettle_MixedDeterministic(t *testing.T) {
	hosts := []*signing.Secp256k1Signer{
		testutil.MustGenerateKey(t), testutil.MustGenerateKey(t), testutil.MustGenerateKey(t),
		testutil.MustGenerateKey(t), testutil.MustGenerateKey(t),
	}

	driveMixed := func(t *testing.T) *StateMachine {
		t.Helper()
		sm, user := newTestSM(t, hosts, 20000)

		diff := testutil.SignDiff(t, user, "escrow-1", 1, []*types.DevshardTx{txStart(&types.MsgStartInference{
			InferenceId: 1, PromptHash: []byte("prompt"), Model: "llama",
			InputLength: 100, MaxTokens: testutil.TestMaxTokens,
		})})
		_, err := sm.ApplyDiff(diff)
		require.NoError(t, err)

		for nonce := uint64(2); nonce <= 3; nonce++ {
			diff = testutil.SignDiff(t, user, "escrow-1", nonce, nil)
			_, err = sm.ApplyDiff(diff)
			require.NoError(t, err)
		}

		diff = testutil.SignDiff(t, user, "escrow-1", 4, []*types.DevshardTx{txStart(&types.MsgStartInference{
			InferenceId: 4, PromptHash: []byte("prompt"), Model: "llama",
			InputLength: 100, MaxTokens: testutil.TestMaxTokens,
		})})
		_, err = sm.ApplyDiff(diff)
		require.NoError(t, err)

		execSig := testutil.SignExecutorReceipt(t, hosts[4], "escrow-1", 4, []byte("prompt"), "llama", 100, testutil.TestMaxTokens)
		diff = testutil.SignDiff(t, user, "escrow-1", 5, []*types.DevshardTx{txConfirm(&types.MsgConfirmStart{
			InferenceId: 4, ExecutorSig: execSig,
		})})
		_, err = sm.ApplyDiff(diff)
		require.NoError(t, err)

		diff = testutil.SignDiff(t, user, "escrow-1", 6, nil)
		_, err = sm.ApplyDiff(diff)
		require.NoError(t, err)

		diff = testutil.SignDiff(t, user, "escrow-1", 7, []*types.DevshardTx{txStart(&types.MsgStartInference{
			InferenceId: 7, PromptHash: []byte("prompt"), Model: "llama",
			InputLength: 100, MaxTokens: testutil.TestMaxTokens,
		})})
		_, err = sm.ApplyDiff(diff)
		require.NoError(t, err)

		execSig = testutil.SignExecutorReceipt(t, hosts[2], "escrow-1", 7, []byte("prompt"), "llama", 100, testutil.TestMaxTokens)
		diff = testutil.SignDiff(t, user, "escrow-1", 8, []*types.DevshardTx{txConfirm(&types.MsgConfirmStart{
			InferenceId: 7, ExecutorSig: execSig,
		})})
		_, err = sm.ApplyDiff(diff)
		require.NoError(t, err)

		finishMsg := &types.MsgFinishInference{
			InferenceId: 7, ResponseHash: testutil.TestResponseHash, ServedHash: testutil.TestServedHash,
			InputTokens: 80, OutputTokens: 40, ExecutorSlot: 2,
			EscrowId: "escrow-1",
		}
		finishMsg.ProposerSig = testutil.SignProposerTx(t, hosts[2], finishMsg)
		diff = testutil.SignDiff(t, user, "escrow-1", 9, []*types.DevshardTx{txFinish(finishMsg)})
		_, err = sm.ApplyDiff(diff)
		require.NoError(t, err)

		advanceToSettlement(t, sm, user, len(hosts))
		return sm
	}

	a := driveMixed(t)
	b := driveMixed(t)

	stA := a.SnapshotState()
	stB := b.SnapshotState()
	require.Equal(t, stA.SealedAcc, stB.SealedAcc)
	require.Equal(t, stA.HostStats, stB.HostStats)
	require.Equal(t, stA.Balance, stB.Balance)

	require.Zero(t, stA.HostStats[1].Cost)
	require.Zero(t, stA.HostStats[4].Cost)
	require.Equal(t, uint64(120), stA.HostStats[2].Cost)

	var totalCost uint64
	for _, hs := range stA.HostStats {
		totalCost += hs.Cost
	}
	require.LessOrEqual(t, totalCost+stA.Fees, uint64(20000))
}

func newTestSMWithWarmKey(t *testing.T, hosts []*signing.Secp256k1Signer, balance uint64, resolver WarmKeyResolver) (*StateMachine, *signing.Secp256k1Signer) {
	t.Helper()
	user := testutil.MustGenerateKey(t)
	group := testutil.MakeGroup(hosts)
	config := testutil.DefaultConfig(len(hosts))
	verifier := signing.NewSecp256k1Verifier()
	sm, err := NewStateMachine("escrow-1", config, group, balance, user.Address(), verifier, testutil.MustMemoryStore(t, "escrow-1", user.Address(), config, group, balance), WithWarmKeyResolver(resolver))
	require.NoError(t, err)
	return sm, user
}

func applyStartConfirmWithWarmKey(t *testing.T, sm *StateMachine, user *signing.Secp256k1Signer, hosts []*signing.Secp256k1Signer, warmSigner *signing.Secp256k1Signer, inferenceID uint64, executorIdx int) {
	t.Helper()
	nonce := sm.LatestNonce() + 1

	diff := testutil.SignDiff(t, user, "escrow-1", nonce, []*types.DevshardTx{txStart(&types.MsgStartInference{
		InferenceId: inferenceID, PromptHash: []byte("prompt"), Model: "llama",
		InputLength: 100, MaxTokens: testutil.TestMaxTokens,
	})})
	_, err := sm.ApplyDiff(diff)
	require.NoError(t, err)

	execSig := testutil.SignExecutorReceipt(t, warmSigner, "escrow-1", inferenceID, []byte("prompt"), "llama", 100, testutil.TestMaxTokens)
	nonce++
	diff = testutil.SignDiff(t, user, "escrow-1", nonce, []*types.DevshardTx{txConfirm(&types.MsgConfirmStart{
		InferenceId: inferenceID, ExecutorSig: execSig,
	})})
	_, err = sm.ApplyDiff(diff)
	require.NoError(t, err)
}

func TestWarmKey_VerifyConfirmStartDoesNotStoreTheBinding(t *testing.T) {
	hosts := []*signing.Secp256k1Signer{testutil.MustGenerateKey(t), testutil.MustGenerateKey(t), testutil.MustGenerateKey(t)}
	warmSigner := testutil.MustGenerateKey(t)
	executorIdx := 1

	resolver := func(warmAddr, coldAddr string) (bool, error) {
		return warmAddr == warmSigner.Address() && coldAddr == hosts[executorIdx].Address(), nil
	}
	sm, user := newTestSMWithWarmKey(t, hosts, 10000, resolver)

	nonce := sm.LatestNonce() + 1
	diff := testutil.SignDiff(t, user, "escrow-1", nonce, []*types.DevshardTx{txStart(&types.MsgStartInference{
		InferenceId: 1, PromptHash: []byte("prompt"), Model: "llama",
		InputLength: 100, MaxTokens: testutil.TestMaxTokens,
	})})
	_, err := sm.ApplyDiff(diff)
	require.NoError(t, err)

	execSig := testutil.SignExecutorReceipt(t, warmSigner, "escrow-1", 1, []byte("prompt"), "llama", 100, testutil.TestMaxTokens)
	require.NoError(t, sm.VerifyConfirmStart(&types.MsgConfirmStart{InferenceId: 1, ExecutorSig: execSig}))
	require.Empty(t, sm.WarmKeys(), "a receipt check must not write a warm key before the diff")
	rec, ok := sm.GetInference(1)
	require.True(t, ok)
	require.Equal(t, types.StatusPending, rec.Status)

	nonce++
	diff = testutil.SignDiff(t, user, "escrow-1", nonce, []*types.DevshardTx{txConfirm(&types.MsgConfirmStart{
		InferenceId: 1, ExecutorSig: execSig,
	})})
	_, err = sm.ApplyDiff(diff)
	require.NoError(t, err)
	require.Equal(t, warmSigner.Address(), sm.WarmKeys()[uint32(executorIdx)])
}

func TestWarmKey_ConfirmStartWithWarmKey(t *testing.T) {
	hosts := []*signing.Secp256k1Signer{testutil.MustGenerateKey(t), testutil.MustGenerateKey(t), testutil.MustGenerateKey(t)}
	warmSigner := testutil.MustGenerateKey(t)
	executorIdx := 1

	resolver := func(warmAddr, coldAddr string) (bool, error) {
		return warmAddr == warmSigner.Address() && coldAddr == hosts[executorIdx].Address(), nil
	}
	sm, user := newTestSMWithWarmKey(t, hosts, 10000, resolver)

	applyStartConfirmWithWarmKey(t, sm, user, hosts, warmSigner, 1, executorIdx)

	st := sm.SnapshotState()
	require.Equal(t, types.StatusStarted, st.Inferences[1].Status)
	require.Equal(t, warmSigner.Address(), st.WarmKeys[uint32(executorIdx)])
	require.True(t, sm.IsWarmKeyAddress(warmSigner.Address()))
}

func TestRejectFinishProposerSigLocal(t *testing.T) {
	hosts := []*signing.Secp256k1Signer{testutil.MustGenerateKey(t), testutil.MustGenerateKey(t), testutil.MustGenerateKey(t)}
	warmSigner := testutil.MustGenerateKey(t)
	stranger := testutil.MustGenerateKey(t)
	executorIdx := 1

	finishFrom := func(t *testing.T, signer *signing.Secp256k1Signer, slot uint32) *types.MsgFinishInference {
		t.Helper()
		msg := &types.MsgFinishInference{
			InferenceId: 1, ResponseHash: testutil.TestResponseHash, ServedHash: testutil.TestServedHash,
			InputTokens: 80, OutputTokens: 40, ExecutorSlot: slot, EscrowId: "escrow-1",
		}
		msg.ProposerSig = testutil.SignProposerTx(t, signer, msg)
		return msg
	}

	t.Run("executor cold key accepted", func(t *testing.T) {
		sm, _ := newTestSM(t, hosts, 10000)
		require.NoError(t, sm.RejectFinishProposerSigLocal(finishFrom(t, hosts[executorIdx], uint32(executorIdx))))
	})

	t.Run("stranger rejected when no resolver is configured", func(t *testing.T) {
		sm, _ := newTestSM(t, hosts, 10000)
		require.ErrorIs(t, sm.RejectFinishProposerSigLocal(finishFrom(t, stranger, uint32(executorIdx))),
			types.ErrInvalidProposerSig)
	})

	t.Run("unknown slot rejected", func(t *testing.T) {
		sm, _ := newTestSM(t, hosts, 10000)
		require.ErrorIs(t, sm.RejectFinishProposerSigLocal(finishFrom(t, hosts[executorIdx], 99)),
			types.ErrSlotNotInGroup)
	})

	t.Run("stranger allowed through when a warm key could still resolve", func(t *testing.T) {
		var calls int
		sm, _ := newTestSMWithWarmKey(t, hosts, 10000, func(string, string) (bool, error) {
			calls++
			return false, nil
		})
		require.NoError(t, sm.RejectFinishProposerSigLocal(finishFrom(t, stranger, uint32(executorIdx))),
			"undecidable without the bridge, so apply-time verification owns it")
		require.Zero(t, calls, "admission check must never call the warm key resolver")
	})

	t.Run("cached warm key decides both ways", func(t *testing.T) {
		sm, user := newTestSMWithWarmKey(t, hosts, 10000, func(warmAddr, coldAddr string) (bool, error) {
			return warmAddr == warmSigner.Address() && coldAddr == hosts[executorIdx].Address(), nil
		})
		applyStartConfirmWithWarmKey(t, sm, user, hosts, warmSigner, 1, executorIdx)
		require.Equal(t, warmSigner.Address(), sm.SnapshotState().WarmKeys[uint32(executorIdx)])

		require.NoError(t, sm.RejectFinishProposerSigLocal(finishFrom(t, warmSigner, uint32(executorIdx))))
		require.ErrorIs(t, sm.RejectFinishProposerSigLocal(finishFrom(t, stranger, uint32(executorIdx))),
			types.ErrInvalidProposerSig)
	})
}

func TestWarmKey_ConfirmStartRejectsUnauthorizedKey(t *testing.T) {
	hosts := []*signing.Secp256k1Signer{testutil.MustGenerateKey(t), testutil.MustGenerateKey(t), testutil.MustGenerateKey(t)}
	randomKey := testutil.MustGenerateKey(t)

	resolver := func(warmAddr, coldAddr string) (bool, error) {
		return false, nil
	}
	sm, user := newTestSMWithWarmKey(t, hosts, 10000, resolver)

	nonce := sm.LatestNonce() + 1
	diff := testutil.SignDiff(t, user, "escrow-1", nonce, []*types.DevshardTx{txStart(&types.MsgStartInference{
		InferenceId: 1, PromptHash: []byte("prompt"), Model: "llama",
		InputLength: 100, MaxTokens: testutil.TestMaxTokens,
	})})
	_, err := sm.ApplyDiff(diff)
	require.NoError(t, err)

	execSig := testutil.SignExecutorReceipt(t, randomKey, "escrow-1", 1, []byte("prompt"), "llama", 100, testutil.TestMaxTokens)
	nonce++
	diff = testutil.SignDiff(t, user, "escrow-1", nonce, []*types.DevshardTx{txConfirm(&types.MsgConfirmStart{
		InferenceId: 1, ExecutorSig: execSig,
	})})
	_, err = sm.ApplyDiff(diff)
	require.ErrorIs(t, err, types.ErrInvalidExecutorSig)
}

func TestWarmKey_ConfirmStartNoResolver(t *testing.T) {
	hosts := []*signing.Secp256k1Signer{testutil.MustGenerateKey(t), testutil.MustGenerateKey(t), testutil.MustGenerateKey(t)}
	randomKey := testutil.MustGenerateKey(t)

	sm, user := newTestSM(t, hosts, 10000)

	nonce := sm.LatestNonce() + 1
	diff := testutil.SignDiff(t, user, "escrow-1", nonce, []*types.DevshardTx{txStart(&types.MsgStartInference{
		InferenceId: 1, PromptHash: []byte("prompt"), Model: "llama",
		InputLength: 100, MaxTokens: testutil.TestMaxTokens,
	})})
	_, err := sm.ApplyDiff(diff)
	require.NoError(t, err)

	execSig := testutil.SignExecutorReceipt(t, randomKey, "escrow-1", 1, []byte("prompt"), "llama", 100, testutil.TestMaxTokens)
	nonce++
	diff = testutil.SignDiff(t, user, "escrow-1", nonce, []*types.DevshardTx{txConfirm(&types.MsgConfirmStart{
		InferenceId: 1, ExecutorSig: execSig,
	})})
	_, err = sm.ApplyDiff(diff)
	require.ErrorIs(t, err, types.ErrInvalidExecutorSig)
}

func TestWarmKey_BindingCached(t *testing.T) {
	hosts := []*signing.Secp256k1Signer{testutil.MustGenerateKey(t), testutil.MustGenerateKey(t), testutil.MustGenerateKey(t)}
	warmSigner := testutil.MustGenerateKey(t)
	executorIdx := 1

	callCount := 0
	resolver := func(warmAddr, coldAddr string) (bool, error) {
		callCount++
		return warmAddr == warmSigner.Address() && coldAddr == hosts[executorIdx].Address(), nil
	}
	sm, user := newTestSMWithWarmKey(t, hosts, 100000, resolver)

	applyStartConfirmWithWarmKey(t, sm, user, hosts, warmSigner, 1, executorIdx)
	require.Equal(t, 1, callCount, "resolver should be called once for first warm key use")

	nonce := sm.LatestNonce() + 1
	diff := testutil.SignDiff(t, user, "escrow-1", nonce, nil)
	_, err := sm.ApplyDiff(diff)
	require.NoError(t, err)

	applyStartConfirmWithWarmKey(t, sm, user, hosts, warmSigner, 4, executorIdx)
	require.Equal(t, 1, callCount, "resolver should NOT be called again -- binding is cached")
}

func TestWarmKey_FinishInferenceWithWarmKey(t *testing.T) {
	hosts := []*signing.Secp256k1Signer{testutil.MustGenerateKey(t), testutil.MustGenerateKey(t), testutil.MustGenerateKey(t)}
	warmSigner := testutil.MustGenerateKey(t)
	executorIdx := 1

	resolver := func(warmAddr, coldAddr string) (bool, error) {
		return warmAddr == warmSigner.Address() && coldAddr == hosts[executorIdx].Address(), nil
	}
	sm, user := newTestSMWithWarmKey(t, hosts, 10000, resolver)

	applyStartConfirmWithWarmKey(t, sm, user, hosts, warmSigner, 1, executorIdx)

	finishMsg := &types.MsgFinishInference{
		InferenceId: 1, ResponseHash: testutil.TestResponseHash, ServedHash: testutil.TestServedHash,
		InputTokens: 80, OutputTokens: 40, ExecutorSlot: 1,
		EscrowId: "escrow-1",
	}
	finishMsg.ProposerSig = testutil.SignProposerTx(t, warmSigner, finishMsg)

	nonce := sm.LatestNonce() + 1
	diff := testutil.SignDiff(t, user, "escrow-1", nonce, []*types.DevshardTx{txFinish(finishMsg)})
	_, err := sm.ApplyDiff(diff)
	require.NoError(t, err)

	st := sm.SnapshotState()
	require.Equal(t, types.StatusFinished, st.Inferences[1].Status)
}

func TestWarmKey_ValidationWithWarmKey(t *testing.T) {
	hosts := []*signing.Secp256k1Signer{
		testutil.MustGenerateKey(t), testutil.MustGenerateKey(t), testutil.MustGenerateKey(t),
		testutil.MustGenerateKey(t), testutil.MustGenerateKey(t),
	}
	warmSigner := testutil.MustGenerateKey(t)
	validatorIdx := 0

	resolver := func(warmAddr, coldAddr string) (bool, error) {
		return warmAddr == warmSigner.Address() && coldAddr == hosts[validatorIdx].Address(), nil
	}
	sm, user := newTestSMWithWarmKey(t, hosts, 10000, resolver)

	applyStartConfirmFinish(t, sm, user, hosts, 1)

	valMsg := &types.MsgValidation{InferenceId: 1, ValidatorSlot: 0, Valid: true, EscrowId: "escrow-1"}
	valMsg.ProposerSig = testutil.SignProposerTx(t, warmSigner, valMsg)

	nonce := sm.LatestNonce() + 1
	diff := testutil.SignDiff(t, user, "escrow-1", nonce, []*types.DevshardTx{txValidation(valMsg)})
	_, err := sm.ApplyDiff(diff)
	require.NoError(t, err)

	st := sm.SnapshotState()
	require.True(t, st.Inferences[1].ValidatedBy.IsSet(0))
}

func TestWarmKey_SeedRevealWithWarmKeyIsIgnored(t *testing.T) {
	hosts := []*signing.Secp256k1Signer{testutil.MustGenerateKey(t), testutil.MustGenerateKey(t), testutil.MustGenerateKey(t)}
	warmSigner := testutil.MustGenerateKey(t)
	revealerIdx := 0

	resolver := func(warmAddr, coldAddr string) (bool, error) {
		return warmAddr == warmSigner.Address() && coldAddr == hosts[revealerIdx].Address(), nil
	}
	sm, user := newTestSMWithWarmKey(t, hosts, 10000, resolver)

	nonce := sm.LatestNonce() + 1
	diff := testutil.SignDiff(t, user, "escrow-1", nonce, []*types.DevshardTx{txFinalize()})
	_, err := sm.ApplyDiff(diff)
	require.NoError(t, err)
	require.Equal(t, types.PhaseFinalizing, sm.Phase())

	seedSig, err := warmSigner.Sign([]byte("escrow-1"))
	require.NoError(t, err)
	seedMsg := &types.MsgRevealSeed{
		SlotId:    0,
		Signature: seedSig,
		EscrowId:  "escrow-1",
	}
	seedMsg.ProposerSig = testutil.SignProposerTx(t, warmSigner, seedMsg)

	nonce++
	diff = testutil.SignDiff(t, user, "escrow-1", nonce, []*types.DevshardTx{txRevealSeed(seedMsg)})
	_, err = sm.ApplyDiff(diff)
	require.NoError(t, err)

	st := sm.SnapshotState()
	require.Empty(t, st.WarmKeys, "reveal-seed must not create a warm key binding")
}

func TestWarmKey_TimeoutVoteWithWarmKey(t *testing.T) {
	hosts := []*signing.Secp256k1Signer{
		testutil.MustGenerateKey(t), testutil.MustGenerateKey(t), testutil.MustGenerateKey(t),
		testutil.MustGenerateKey(t), testutil.MustGenerateKey(t),
	}
	warmSigners := make([]*signing.Secp256k1Signer, len(hosts))
	for i := range warmSigners {
		warmSigners[i] = testutil.MustGenerateKey(t)
	}

	resolver := func(warmAddr, coldAddr string) (bool, error) {
		for i, ws := range warmSigners {
			if warmAddr == ws.Address() && coldAddr == hosts[i].Address() {
				return true, nil
			}
		}
		return false, nil
	}
	sm, user := newTestSMWithWarmKey(t, hosts, 10000, resolver)

	nonce := sm.LatestNonce() + 1
	diff := testutil.SignDiff(t, user, "escrow-1", nonce, []*types.DevshardTx{txStart(&types.MsgStartInference{
		InferenceId: 1, PromptHash: []byte("prompt"), Model: "llama",
		InputLength: 100, MaxTokens: testutil.TestMaxTokens,
	})})
	_, err := sm.ApplyDiff(diff)
	require.NoError(t, err)

	var votes []*types.TimeoutVote
	for _, slot := range []uint32{0, 2, 3} {
		v := testutil.SignTimeoutVote(t, warmSigners[slot], "escrow-1", 1, types.TimeoutReason_TIMEOUT_REASON_REFUSED, true)
		v.VoterSlot = slot
		votes = append(votes, v)
	}

	nonce++
	makeTimeoutDue(t, sm, 1)
	diff = testutil.SignDiff(t, user, "escrow-1", nonce, []*types.DevshardTx{txTimeout(&types.MsgTimeoutInference{
		InferenceId: 1, Reason: types.TimeoutReason_TIMEOUT_REASON_REFUSED, Votes: votes,
	})})
	_, err = sm.ApplyDiff(diff)
	require.NoError(t, err)

	st := sm.SnapshotState()
	require.Equal(t, types.StatusTimedOut, st.Inferences[1].Status)
}

func TestWarmKey_StateRootChangesWithWarmKeys(t *testing.T) {
	hosts := []*signing.Secp256k1Signer{testutil.MustGenerateKey(t), testutil.MustGenerateKey(t), testutil.MustGenerateKey(t)}
	hostStats := make(map[uint32]*types.HostStats)
	for i := range hosts {
		hostStats[uint32(i)] = &types.HostStats{}
	}
	inferences := make(map[uint64]*types.InferenceRecord)

	rootNil, err := ComputeStateRoot(10000, hostStats, inferences, types.PhaseActive, nil, 0, types.DevshardStateRootAndProtocolVersion)
	require.NoError(t, err)

	rootEmpty, err := ComputeStateRoot(10000, hostStats, inferences, types.PhaseActive, map[uint32]string{}, 0, types.DevshardStateRootAndProtocolVersion)
	require.NoError(t, err)

	rootWithWarm, err := ComputeStateRoot(10000, hostStats, inferences, types.PhaseActive, map[uint32]string{1: "0xwarmaddr"}, 0, types.DevshardStateRootAndProtocolVersion)
	require.NoError(t, err)

	require.Equal(t, rootNil, rootEmpty, "nil and empty warm keys should produce same root")
	require.NotEqual(t, rootEmpty, rootWithWarm, "warm keys must change state root")
}

func TestWarmKey_IsWarmKeyAddress(t *testing.T) {
	hosts := []*signing.Secp256k1Signer{testutil.MustGenerateKey(t), testutil.MustGenerateKey(t), testutil.MustGenerateKey(t)}
	warmSigner := testutil.MustGenerateKey(t)
	executorIdx := 1

	resolver := func(warmAddr, coldAddr string) (bool, error) {
		return warmAddr == warmSigner.Address() && coldAddr == hosts[executorIdx].Address(), nil
	}
	sm, user := newTestSMWithWarmKey(t, hosts, 10000, resolver)

	require.False(t, sm.IsWarmKeyAddress(warmSigner.Address()))
	require.False(t, sm.IsWarmKeyAddress(hosts[0].Address()))

	applyStartConfirmWithWarmKey(t, sm, user, hosts, warmSigner, 1, executorIdx)

	require.True(t, sm.IsWarmKeyAddress(warmSigner.Address()))
	require.False(t, sm.IsWarmKeyAddress(testutil.MustGenerateKey(t).Address()), "unrelated address should be false")
}

func TestInjectWarmKeys(t *testing.T) {
	hosts := []*signing.Secp256k1Signer{testutil.MustGenerateKey(t), testutil.MustGenerateKey(t), testutil.MustGenerateKey(t)}
	sm, _ := newTestSM(t, hosts, 10000)

	sm.InjectWarmKeys(map[uint32]string{0: "warm-0", 1: "warm-1"})
	wk := sm.WarmKeys()
	require.Equal(t, "warm-0", wk[0])
	require.Equal(t, "warm-1", wk[1])

	sm.InjectWarmKeys(map[uint32]string{0: "warm-0-different"})
	wk = sm.WarmKeys()
	require.Equal(t, "warm-0", wk[0], "original binding should be preserved")

	sm.InjectWarmKeys(map[uint32]string{2: "warm-2"})
	wk = sm.WarmKeys()
	require.Equal(t, "warm-2", wk[2])
}

func TestApplyLocal_WithInjectedWarmKeys(t *testing.T) {
	hosts := []*signing.Secp256k1Signer{testutil.MustGenerateKey(t), testutil.MustGenerateKey(t), testutil.MustGenerateKey(t)}
	warmSigner := testutil.MustGenerateKey(t)
	executorIdx := 1

	resolver := func(warmAddr, coldAddr string) (bool, error) {
		return warmAddr == warmSigner.Address() && coldAddr == hosts[executorIdx].Address(), nil
	}

	sm1, user := newTestSMWithWarmKey(t, hosts, 10000, resolver)
	applyStartConfirmWithWarmKey(t, sm1, user, hosts, warmSigner, 1, executorIdx)

	warmBefore := sm1.WarmKeys()
	root1, err := sm1.ComputeStateRoot()
	require.NoError(t, err)
	require.NotNil(t, warmBefore)
	require.Equal(t, warmSigner.Address(), warmBefore[uint32(executorIdx)])

	group := testutil.MakeGroup(hosts)
	config := testutil.DefaultConfig(len(hosts))
	verifier := signing.NewSecp256k1Verifier()
	sm2, err := NewStateMachine("escrow-1", config, group, 10000, user.Address(), verifier, testutil.MustMemoryStore(t, "escrow-1", user.Address(), config, group, 10000))
	require.NoError(t, err)

	sm2.InjectWarmKeys(warmBefore)

	startTx := txStart(&types.MsgStartInference{
		InferenceId: 1, PromptHash: []byte("prompt"), Model: "llama",
		InputLength: 100, MaxTokens: testutil.TestMaxTokens,
	})
	_, err = sm2.ApplyLocal(1, []*types.DevshardTx{startTx})
	require.NoError(t, err)

	execSig := testutil.SignExecutorReceipt(t, warmSigner, "escrow-1", 1, []byte("prompt"), "llama", 100, testutil.TestMaxTokens)
	confirmTx := txConfirm(&types.MsgConfirmStart{InferenceId: 1, ExecutorSig: execSig})
	_, err = sm2.ApplyLocal(2, []*types.DevshardTx{confirmTx})
	require.NoError(t, err)

	root2, err := sm2.ComputeStateRoot()
	require.NoError(t, err)

	require.Equal(t, root1, root2, "state roots must match after replay with injected warm keys")
}

func TestApplyDiff_RevealSeed_NoNewWarmKeyBinding(t *testing.T) {
	hosts := []*signing.Secp256k1Signer{testutil.MustGenerateKey(t), testutil.MustGenerateKey(t), testutil.MustGenerateKey(t)}
	warmSigner := testutil.MustGenerateKey(t)
	revealerIdx := 0

	resolver := func(warmAddr, coldAddr string) (bool, error) {
		return warmAddr == warmSigner.Address() && coldAddr == hosts[revealerIdx].Address(), nil
	}
	sm, user := newTestSMWithWarmKey(t, hosts, 10000, resolver)

	nonce := sm.LatestNonce() + 1
	diff := testutil.SignDiff(t, user, "escrow-1", nonce, []*types.DevshardTx{txFinalize()})
	_, err := sm.ApplyDiff(diff)
	require.NoError(t, err)

	seedSig, err := warmSigner.Sign([]byte("escrow-1"))
	require.NoError(t, err)
	seedMsg := &types.MsgRevealSeed{
		SlotId:    0,
		Signature: seedSig,
		EscrowId:  "escrow-1",
	}
	seedMsg.ProposerSig = testutil.SignProposerTx(t, hosts[revealerIdx], seedMsg)

	nonce++
	diff = testutil.SignDiff(t, user, "escrow-1", nonce, []*types.DevshardTx{txRevealSeed(seedMsg)})
	_, err = sm.ApplyDiff(diff)
	require.NoError(t, err)

	wk := sm.WarmKeys()
	require.Nil(t, wk, "no warm key binding should exist")
}

func TestApplyDiff_RevealSeed_PreservesExistingBinding(t *testing.T) {
	hosts := []*signing.Secp256k1Signer{testutil.MustGenerateKey(t), testutil.MustGenerateKey(t), testutil.MustGenerateKey(t)}
	warmSigner := testutil.MustGenerateKey(t)
	revealerIdx := 0

	resolver := func(warmAddr, coldAddr string) (bool, error) {
		return warmAddr == warmSigner.Address() && coldAddr == hosts[revealerIdx].Address(), nil
	}
	sm, user := newTestSMWithWarmKey(t, hosts, 100000, resolver)

	nonce := sm.LatestNonce() + 1
	diff := testutil.SignDiff(t, user, "escrow-1", nonce, nil)
	_, err := sm.ApplyDiff(diff)
	require.NoError(t, err)
	nonce++
	diff = testutil.SignDiff(t, user, "escrow-1", nonce, nil)
	_, err = sm.ApplyDiff(diff)
	require.NoError(t, err)

	nonce++
	diff = testutil.SignDiff(t, user, "escrow-1", nonce, []*types.DevshardTx{txStart(&types.MsgStartInference{
		InferenceId: 3, PromptHash: []byte("prompt"), Model: "llama",
		InputLength: 100, MaxTokens: testutil.TestMaxTokens,
	})})
	_, err = sm.ApplyDiff(diff)
	require.NoError(t, err)

	execSig := testutil.SignExecutorReceipt(t, warmSigner, "escrow-1", 3, []byte("prompt"), "llama", 100, testutil.TestMaxTokens)
	nonce++
	diff = testutil.SignDiff(t, user, "escrow-1", nonce, []*types.DevshardTx{txConfirm(&types.MsgConfirmStart{
		InferenceId: 3, ExecutorSig: execSig,
	})})
	_, err = sm.ApplyDiff(diff)
	require.NoError(t, err)

	wkBefore := sm.WarmKeys()
	require.Equal(t, warmSigner.Address(), wkBefore[uint32(revealerIdx)])

	finishMsg := &types.MsgFinishInference{
		InferenceId: 3, ResponseHash: testutil.TestResponseHash, ServedHash: testutil.TestServedHash, InputTokens: 80,
		OutputTokens: 40, ExecutorSlot: 0, EscrowId: "escrow-1",
	}
	finishMsg.ProposerSig = testutil.SignProposerTx(t, warmSigner, finishMsg)
	nonce++
	diff = testutil.SignDiff(t, user, "escrow-1", nonce, []*types.DevshardTx{txFinish(finishMsg)})
	_, err = sm.ApplyDiff(diff)
	require.NoError(t, err)

	nonce++
	diff = testutil.SignDiff(t, user, "escrow-1", nonce, []*types.DevshardTx{txFinalize()})
	_, err = sm.ApplyDiff(diff)
	require.NoError(t, err)

	seedSig, err := warmSigner.Sign([]byte("escrow-1"))
	require.NoError(t, err)
	seedMsg := &types.MsgRevealSeed{
		SlotId:    0,
		Signature: seedSig,
		EscrowId:  "escrow-1",
	}
	seedMsg.ProposerSig = testutil.SignProposerTx(t, warmSigner, seedMsg)

	nonce++
	diff = testutil.SignDiff(t, user, "escrow-1", nonce, []*types.DevshardTx{txRevealSeed(seedMsg)})
	_, err = sm.ApplyDiff(diff)
	require.NoError(t, err)

	wkAfter := sm.WarmKeys()
	require.Equal(t, wkBefore, wkAfter, "warm keys should not change during seed reveal")
}

func TestApplyDiff_Validation_Invalid_CostUnderflowGuard(t *testing.T) {
	hosts := []*signing.Secp256k1Signer{
		testutil.MustGenerateKey(t), testutil.MustGenerateKey(t), testutil.MustGenerateKey(t),
		testutil.MustGenerateKey(t), testutil.MustGenerateKey(t),
	}
	sm, user := newTestSM(t, hosts, 10000)

	applyStartConfirmFinish(t, sm, user, hosts, 1)
	st := sm.SnapshotState()
	require.True(t, st.HostStats[1].Cost > 0)

	applyStartConfirmFinish(t, sm, user, hosts, 4)

	valMsg := &types.MsgValidation{InferenceId: 1, ValidatorSlot: 0, Valid: false, EscrowId: "escrow-1"}
	valMsg.ProposerSig = testutil.SignProposerTx(t, hosts[0], valMsg)
	nonce := sm.SnapshotState().LatestNonce + 1
	diff := testutil.SignDiff(t, user, "escrow-1", nonce, []*types.DevshardTx{txValidation(valMsg)})
	_, err := sm.ApplyDiff(diff)
	require.NoError(t, err)

	var voteTxs []*types.DevshardTx
	for _, slot := range []uint32{2, 3} {
		voteMsg := &types.MsgValidationVote{InferenceId: 1, VoterSlot: slot, VoteValid: false, EscrowId: "escrow-1"}
		voteMsg.ProposerSig = testutil.SignProposerTx(t, hosts[slot], voteMsg)
		voteTxs = append(voteTxs, txVote(voteMsg))
	}
	nonce = sm.SnapshotState().LatestNonce + 1
	diff = testutil.SignDiff(t, user, "escrow-1", nonce, voteTxs)
	_, err = sm.ApplyDiff(diff)
	require.NoError(t, err)

	st = sm.SnapshotState()
	require.Equal(t, types.StatusInvalidated, st.Inferences[1].Status)
	require.Equal(t, uint64(0), st.HostStats[1].Cost)
}

type recordObsTrackingStore struct {
	*storage.Memory
	recordCalls int
}

func (s *recordObsTrackingStore) RecordValidationsAppliedOnce(escrowID string, entries []storage.ValidationObsEntry) error {
	s.recordCalls++
	return s.Memory.RecordValidationsAppliedOnce(escrowID, entries)
}

func TestApplyDiff_DoesNotIncrementValidationObs(t *testing.T) {
	hosts := []*signing.Secp256k1Signer{
		testutil.MustGenerateKey(t), testutil.MustGenerateKey(t), testutil.MustGenerateKey(t),
	}
	user := testutil.MustGenerateKey(t)
	group := testutil.MakeGroup(hosts)
	config := testutil.DefaultConfig(len(hosts))
	verifier := signing.NewSecp256k1Verifier()
	mem := testutil.MustMemoryStore(t, "escrow-1", user.Address(), config, group, 10000)
	track := &recordObsTrackingStore{Memory: mem}
	sm, err := NewStateMachine("escrow-1", config, group, 10000, user.Address(), verifier, track)
	require.NoError(t, err)

	applyStartConfirmFinish(t, sm, user, hosts, 1)

	valMsg := &types.MsgValidation{InferenceId: 1, ValidatorSlot: 0, Valid: true, EscrowId: "escrow-1"}
	valMsg.ProposerSig = testutil.SignProposerTx(t, hosts[0], valMsg)
	nonce := sm.SnapshotState().LatestNonce + 1
	diff := testutil.SignDiff(t, user, "escrow-1", nonce, []*types.DevshardTx{txValidation(valMsg)})
	_, err = sm.ApplyDiff(diff)
	require.NoError(t, err)
	require.Equal(t, 0, track.recordCalls, "SM must not record validation obs; host records via RecordValidationsAppliedOnce")
}

type failingObsInsertStore struct {
	*storage.Memory
}

func (s *failingObsInsertStore) InsertSealedInference(escrowID string, row storage.InferenceRow) error {
	return fmt.Errorf("injected obs insert failure")
}

type countingObsInsertStore struct {
	*storage.Memory
	inserts int
}

func (s *countingObsInsertStore) InsertSealedInference(escrowID string, row storage.InferenceRow) error {
	s.inserts++
	return s.Memory.InsertSealedInference(escrowID, row)
}

func TestPersistFirst_ObsDeferredUntilCommit(t *testing.T) {
	hosts := []*signing.Secp256k1Signer{
		testutil.MustGenerateKey(t), testutil.MustGenerateKey(t), testutil.MustGenerateKey(t),
	}
	user := testutil.MustGenerateKey(t)
	group := testutil.MakeGroup(hosts)
	config := testutil.DefaultConfig(len(hosts))
	verifier := signing.NewSecp256k1Verifier()

	userSM, err := NewStateMachine("escrow-1", config, group, 10000, user.Address(), verifier,
		testutil.MustMemoryStore(t, "escrow-1", user.Address(), config, group, 10000))
	require.NoError(t, err)
	applyStartConfirmFinish(t, userSM, user, hosts, 1)
	valMsg := &types.MsgValidation{InferenceId: 1, ValidatorSlot: 0, Valid: false, EscrowId: "escrow-1"}
	valMsg.ProposerSig = testutil.SignProposerTx(t, hosts[0], valMsg)
	nonce := userSM.SnapshotState().LatestNonce + 1
	root, applied, err := userSM.ApplyLocalBestEffort(nonce, []*types.DevshardTx{txValidation(valMsg)})
	require.NoError(t, err)
	diff := testutil.SignDiffWithRoot(t, user, "escrow-1", nonce, applied, root)

	countStore := &countingObsInsertStore{Memory: testutil.MustMemoryStore(t, "escrow-1", user.Address(), config, group, 10000)}
	hostSM, err := NewStateMachine("escrow-1", config, group, 10000, user.Address(), verifier, countStore)
	require.NoError(t, err)
	applyStartConfirmFinish(t, hostSM, user, hosts, 1)

	insertsAfterSetup := countStore.inserts
	vd, err := hostSM.ValidateDiff(diff)
	require.NoError(t, err)
	require.Equal(t, nonce-1, hostSM.LatestNonce(), "ValidateDiff must not commit")
	require.Equal(t, insertsAfterSetup, countStore.inserts, "ValidateDiff must not write obs (deferred)")

	require.True(t, hostSM.CommitValidated(vd))
	require.Equal(t, nonce, hostSM.LatestNonce())
	require.Greater(t, countStore.inserts, insertsAfterSetup, "CommitValidated must flush the deferred obs write")
	require.Equal(t, types.StatusChallenged, hostSM.SnapshotState().Inferences[1].Status)
}

func TestApplyLocalBestEffort_ChallengeObsInsertFailure_StillApplied(t *testing.T) {
	hosts := []*signing.Secp256k1Signer{
		testutil.MustGenerateKey(t), testutil.MustGenerateKey(t), testutil.MustGenerateKey(t),
	}
	user := testutil.MustGenerateKey(t)
	group := testutil.MakeGroup(hosts)
	config := testutil.DefaultConfig(len(hosts))
	verifier := signing.NewSecp256k1Verifier()
	mem := testutil.MustMemoryStore(t, "escrow-1", user.Address(), config, group, 10000)
	failStore := &failingObsInsertStore{Memory: mem}

	sm, err := NewStateMachine("escrow-1", config, group, 10000, user.Address(), verifier, failStore)
	require.NoError(t, err)
	applyStartConfirmFinish(t, sm, user, hosts, 1)

	valMsg := &types.MsgValidation{InferenceId: 1, ValidatorSlot: 0, Valid: false, EscrowId: "escrow-1"}
	valMsg.ProposerSig = testutil.SignProposerTx(t, hosts[0], valMsg)
	valTx := txValidation(valMsg)

	nonce := sm.SnapshotState().LatestNonce + 1
	root, applied, err := sm.ApplyLocalBestEffort(nonce, []*types.DevshardTx{valTx})
	require.NoError(t, err)
	require.Len(t, applied, 1)
	require.Equal(t, types.StatusChallenged, sm.SnapshotState().Inferences[1].Status)

	hostSM, err := NewStateMachine("escrow-1", config, group, 10000, user.Address(), verifier, testutil.MustMemoryStore(t, "escrow-1", user.Address(), config, group, 10000))
	require.NoError(t, err)
	applyStartConfirmFinish(t, hostSM, user, hosts, 1)

	diff := testutil.SignDiffWithRoot(t, user, "escrow-1", nonce, applied, root)

	hostRoot, err := hostSM.ApplyDiff(diff)
	require.NoError(t, err)
	require.Equal(t, root, hostRoot)
	require.Equal(t, types.StatusChallenged, hostSM.SnapshotState().Inferences[1].Status)
}

func callSettleLiveRecordLocked(t *testing.T, sm *StateMachine, rec *types.InferenceRecord) {
	t.Helper()
	sm.mu.Lock()
	defer sm.mu.Unlock()
	due, err := sm.liveTimeoutDueAtDrainLocked(rec, sm.state.LatestNonce+1)
	require.NoError(t, err)
	sm.settleLiveRecordLocked(rec, due)
}

func TestSettleLiveRecordLocked_UndueStartedRefunds(t *testing.T) {
	hosts := []*signing.Secp256k1Signer{testutil.MustGenerateKey(t), testutil.MustGenerateKey(t), testutil.MustGenerateKey(t)}
	sm, user := newTestSM(t, hosts, 10000)
	applyStartConfirmFinish_Setup(t, sm, user, hosts, 1)

	before := sm.SnapshotState()
	rec := before.Inferences[1]
	require.Equal(t, types.StatusStarted, rec.Status)
	require.Equal(t, uint64(164), rec.ReservedCost)
	require.Equal(t, uint64(0), before.HostStats[1].Cost)

	callSettleLiveRecordLocked(t, sm, sm.state.Inferences[1])

	after := sm.SnapshotState()
	require.Equal(t, types.StatusTimedOut, after.Inferences[1].Status)
	require.Zero(t, after.Inferences[1].ActualCost)
	require.Zero(t, after.HostStats[1].Cost)
	require.Equal(t, before.Balance+164, after.Balance)
}

func TestSettleLiveRecordLocked_UnduePendingRefunds(t *testing.T) {
	hosts := []*signing.Secp256k1Signer{testutil.MustGenerateKey(t), testutil.MustGenerateKey(t), testutil.MustGenerateKey(t)}
	sm, user := newTestSM(t, hosts, 10000)

	diff := testutil.SignDiff(t, user, "escrow-1", 1, []*types.DevshardTx{txStart(&types.MsgStartInference{
		InferenceId: 1, PromptHash: []byte("prompt"), Model: "llama",
		InputLength: 100, MaxTokens: testutil.TestMaxTokens,
	})})
	_, err := sm.ApplyDiff(diff)
	require.NoError(t, err)

	before := sm.SnapshotState()
	rec := before.Inferences[1]
	require.Equal(t, types.StatusPending, rec.Status)
	require.Equal(t, uint64(164), rec.ReservedCost)
	require.Equal(t, uint32(0), before.HostStats[1].Missed)

	callSettleLiveRecordLocked(t, sm, sm.state.Inferences[1])

	after := sm.SnapshotState()
	require.Equal(t, types.StatusTimedOut, after.Inferences[1].Status)
	require.Zero(t, after.Inferences[1].ActualCost)
	require.Equal(t, before.Balance+164, after.Balance)
	require.Zero(t, after.HostStats[1].Cost)
	require.Equal(t, uint32(0), after.HostStats[1].Missed)
}

func TestSettleLiveRecordLocked_ChallengedUnchanged(t *testing.T) {
	hosts := []*signing.Secp256k1Signer{
		testutil.MustGenerateKey(t), testutil.MustGenerateKey(t), testutil.MustGenerateKey(t),
		testutil.MustGenerateKey(t), testutil.MustGenerateKey(t),
	}
	sm, user := newTestSM(t, hosts, 10000)
	applyStartConfirmFinish(t, sm, user, hosts, 1)

	valMsg := &types.MsgValidation{InferenceId: 1, ValidatorSlot: 0, Valid: false, EscrowId: "escrow-1"}
	valMsg.ProposerSig = testutil.SignProposerTx(t, hosts[0], valMsg)
	nonce := sm.SnapshotState().LatestNonce + 1
	diff := testutil.SignDiff(t, user, "escrow-1", nonce, []*types.DevshardTx{txValidation(valMsg)})
	_, err := sm.ApplyDiff(diff)
	require.NoError(t, err)

	before := sm.SnapshotState()
	require.Equal(t, types.StatusChallenged, before.Inferences[1].Status)

	callSettleLiveRecordLocked(t, sm, sm.state.Inferences[1])

	after := sm.SnapshotState()
	require.Equal(t, types.StatusChallenged, after.Inferences[1].Status)
	require.Equal(t, before.Balance, after.Balance)
	require.Equal(t, before.HostStats[1].Cost, after.HostStats[1].Cost)
	require.Equal(t, before.Inferences[1].VotesInvalid, after.Inferences[1].VotesInvalid)
}

func TestSettleLiveRecordLocked_TerminalUnchanged(t *testing.T) {
	hosts := []*signing.Secp256k1Signer{testutil.MustGenerateKey(t), testutil.MustGenerateKey(t), testutil.MustGenerateKey(t)}
	sm, user := newTestSM(t, hosts, 10000)
	applyStartConfirmFinish(t, sm, user, hosts, 1)

	before := sm.SnapshotState()
	require.Equal(t, types.StatusFinished, before.Inferences[1].Status)
	require.Equal(t, uint64(120), before.Inferences[1].ActualCost)
	require.Equal(t, uint64(120), before.HostStats[1].Cost)

	callSettleLiveRecordLocked(t, sm, sm.state.Inferences[1])

	after := sm.SnapshotState()
	require.Equal(t, types.StatusFinished, after.Inferences[1].Status)
	require.Equal(t, uint64(120), after.Inferences[1].ActualCost)
	require.Equal(t, uint64(120), after.HostStats[1].Cost)
	require.Equal(t, before.Balance, after.Balance)
}

func TestApplyPersisted_ReplaysAnInferenceWrittenBeforeTheFloor(t *testing.T) {
	hosts := []*signing.Secp256k1Signer{testutil.MustGenerateKey(t), testutil.MustGenerateKey(t)}
	sm, _ := newTestSM(t, hosts, 10000)
	belowFloor := []*types.DevshardTx{txStart(&types.MsgStartInference{
		InferenceId: 1, PromptHash: []byte("prompt"), Model: "llama",
		InputLength: 100, MaxTokens: 0,
	})}

	root, err := sm.ApplyLocalPersisted(1, belowFloor)

	require.NoError(t, err, "a diff this node already accepted must replay")
	require.NotEmpty(t, root)
	require.Equal(t, types.StatusPending, sm.SnapshotState().Inferences[1].Status)
}

func TestApplyPersisted_DoesNotRelaxTheFloorForNewWork(t *testing.T) {
	hosts := []*signing.Secp256k1Signer{testutil.MustGenerateKey(t), testutil.MustGenerateKey(t)}
	sm, user := newTestSM(t, hosts, 10000)

	replayed, err := sm.ApplyLocalPersisted(1, []*types.DevshardTx{txStart(&types.MsgStartInference{
		InferenceId: 1, PromptHash: []byte("prompt"), Model: "llama",
		InputLength: 100, MaxTokens: 0,
	})})
	require.NoError(t, err)
	require.NotEmpty(t, replayed)

	fromPeer := testutil.SignDiff(t, user, "escrow-1", 2, []*types.DevshardTx{txStart(&types.MsgStartInference{
		InferenceId: 2, PromptHash: []byte("prompt"), Model: "llama",
		InputLength: 100, MaxTokens: 0,
	})})
	_, err = sm.ApplyDiff(fromPeer)
	require.ErrorIs(t, err, types.ErrMaxTokensBelowFloor, "the exemption leaked past the replay that set it")

	_, _, err = sm.ApplyLocalBestEffort(2, []*types.DevshardTx{txStart(&types.MsgStartInference{
		InferenceId: 2, PromptHash: []byte("prompt"), Model: "llama",
		InputLength: 100, MaxTokens: 0,
	})})
	require.ErrorIs(t, err, types.ErrMaxTokensBelowFloor, "a sub-floor reservation must not be composed")
}

func TestHostStats_Validated_CountsSampledPassesOnly(t *testing.T) {
	signers := []*signing.Secp256k1Signer{
		testutil.MustGenerateKey(t), testutil.MustGenerateKey(t), testutil.MustGenerateKey(t),
		testutil.MustGenerateKey(t), testutil.MustGenerateKey(t),
	}
	user := testutil.MustGenerateKey(t)
	group := testutil.MakeMultiSlotGroup(signers, []int{1, 1, 1, 1, 1})
	config := testutil.DefaultConfig(len(group))
	verifier := signing.NewSecp256k1Verifier()
	sm, err := NewStateMachine("escrow-1", config, group, 10000, user.Address(), verifier, testutil.MustMemoryStore(t, "escrow-1", user.Address(), config, group, 10000))
	require.NoError(t, err)

	apply := func(txs ...*types.DevshardTx) error {
		nonce := sm.SnapshotState().LatestNonce + 1
		_, err := sm.ApplyDiff(testutil.SignDiff(t, user, "escrow-1", nonce, txs))
		return err
	}
	validation := func(id uint64, slot uint32, valid bool) *types.DevshardTx {
		msg := &types.MsgValidation{InferenceId: id, ValidatorSlot: slot, Valid: valid, EscrowId: "escrow-1"}
		msg.ProposerSig = testutil.SignProposerTx(t, signers[slot], msg)
		return txValidation(msg)
	}
	vote := func(id uint64, slot uint32, valid bool) *types.DevshardTx {
		msg := &types.MsgValidationVote{InferenceId: id, VoterSlot: slot, VoteValid: valid, EscrowId: "escrow-1"}
		msg.ProposerSig = testutil.SignProposerTx(t, signers[slot], msg)
		return txVote(msg)
	}
	status := func(id uint64) types.InferenceStatus { return sm.SnapshotState().Inferences[id].Status }

	type inf struct {
		id                                       uint64
		executor                                 uint32
		others                                   []uint32
		baseValidated, baseInvalid, baseFinished uint32
	}
	start := func() inf {
		id := sm.SnapshotState().LatestNonce + 1
		executor := group[id%uint64(len(group))].SlotID
		var others []uint32
		for _, sa := range group {
			if sa.SlotID != executor {
				others = append(others, sa.SlotID)
			}
		}
		hs := *sm.SnapshotState().HostStats[executor]
		applyStartConfirmFinishMultiSlot(t, sm, user, signers, group, id)
		return inf{id: id, executor: executor, others: others, baseValidated: hs.Validated, baseInvalid: hs.Invalid, baseFinished: hs.Finished}
	}
	validated := func(i inf) uint32 { return sm.SnapshotState().HostStats[i.executor].Validated - i.baseValidated }
	invalid := func(i inf) uint32 { return sm.SnapshotState().HostStats[i.executor].Invalid - i.baseInvalid }
	finished := func(i inf) uint32 { return sm.SnapshotState().HostStats[i.executor].Finished - i.baseFinished }

	a := start()
	require.Equal(t, uint32(1), finished(a))
	require.Equal(t, uint32(0), validated(a), "unsampled Finished work must not count as a pass")
	require.NoError(t, apply(validation(a.id, a.others[0], true)))
	require.Equal(t, uint32(1), validated(a))
	require.NoError(t, apply(validation(a.id, a.others[0], true)))
	require.Equal(t, uint32(1), validated(a))
	require.NoError(t, apply(validation(a.id, a.others[1], true)))
	require.Equal(t, uint32(2), validated(a))
	require.Equal(t, types.StatusFinished, status(a.id))

	b := start()
	require.NoError(t, apply(validation(b.id, b.others[0], true)))
	require.Equal(t, uint32(1), validated(b))
	require.NoError(t, apply(validation(b.id, b.others[1], false)))
	require.Equal(t, types.StatusChallenged, status(b.id))
	require.Equal(t, uint32(0), validated(b), "a challenge suspends the phase-1 pass")
	require.NoError(t, apply(vote(b.id, b.others[2], true), vote(b.id, b.others[3], true)))
	require.Equal(t, types.StatusValidated, status(b.id))
	require.Equal(t, uint32(1), validated(b), "Challenged -> Validated is one pass")
	require.Equal(t, uint32(0), invalid(b))

	c := start()
	require.NoError(t, apply(validation(c.id, c.others[0], true)))
	require.NoError(t, apply(validation(c.id, c.others[1], true)))
	require.Equal(t, uint32(2), validated(c))
	require.NoError(t, apply(validation(c.id, c.others[2], false)))
	require.Equal(t, uint32(0), validated(c), "a challenge suspends every phase-1 pass")
	require.NoError(t, apply(vote(c.id, c.others[3], false)))
	require.Equal(t, types.StatusChallenged, status(c.id))
	require.Equal(t, uint32(0), validated(c))
	require.Equal(t, uint32(0), invalid(c))

	d := start()
	require.NoError(t, apply(validation(d.id, d.others[0], false)))
	require.NoError(t, apply(vote(d.id, d.others[1], false), vote(d.id, d.others[2], false), vote(d.id, d.others[3], false)))
	require.Equal(t, types.StatusInvalidated, status(d.id))
	require.Equal(t, uint32(0), validated(d))
	require.Equal(t, uint32(1), invalid(d))

	e := start()
	require.NoError(t, apply(validation(e.id, e.others[0], true)))
	require.NoError(t, apply(validation(e.id, e.others[1], false)))
	require.NoError(t, apply(vote(e.id, e.others[2], false), vote(e.id, e.others[3], false)))
	require.Equal(t, types.StatusInvalidated, status(e.id))
	require.Equal(t, uint32(0), validated(e), "a pass credited before invalidation must not survive it")
	require.Equal(t, uint32(1), invalid(e))
	require.Equal(t, uint32(1), finished(e), "invalidation does not undo the finish count")
}

func TestHostStats_Validated_ChallengeSubtractsOnlyThatInference(t *testing.T) {
	hosts := []*signing.Secp256k1Signer{
		testutil.MustGenerateKey(t), testutil.MustGenerateKey(t), testutil.MustGenerateKey(t),
		testutil.MustGenerateKey(t), testutil.MustGenerateKey(t),
	}
	sm, user := newTestSM(t, hosts, 100000)
	apply := func(txs ...*types.DevshardTx) {
		nonce := sm.SnapshotState().LatestNonce + 1
		_, err := sm.ApplyDiff(testutil.SignDiff(t, user, "escrow-1", nonce, txs))
		require.NoError(t, err)
	}
	validation := func(id uint64, slot uint32, valid bool) *types.DevshardTx {
		msg := &types.MsgValidation{InferenceId: id, ValidatorSlot: slot, Valid: valid, EscrowId: "escrow-1"}
		msg.ProposerSig = testutil.SignProposerTx(t, hosts[slot], msg)
		return txValidation(msg)
	}

	applyStartConfirmFinish(t, sm, user, hosts, 1)
	for sm.SnapshotState().LatestNonce < 5 {
		apply()
	}
	applyStartConfirmFinish(t, sm, user, hosts, 6)
	require.Equal(t, uint32(1), sm.SnapshotState().Inferences[6].ExecutorSlot)

	apply(validation(1, 2, true), validation(1, 3, true))
	apply(validation(6, 2, true))
	require.Equal(t, uint32(3), sm.SnapshotState().HostStats[1].Validated)

	apply(validation(6, 4, false))
	require.Equal(t, types.StatusChallenged, sm.SnapshotState().Inferences[6].Status)
	require.Equal(t, uint32(2), sm.SnapshotState().HostStats[1].Validated, "only the challenged inference's pass is withdrawn")
}

func TestHostStats_Validated_MultiSlotValidatorCountsOnce(t *testing.T) {
	signers := []*signing.Secp256k1Signer{
		testutil.MustGenerateKey(t), testutil.MustGenerateKey(t), testutil.MustGenerateKey(t),
	}
	user := testutil.MustGenerateKey(t)
	group := testutil.MakeMultiSlotGroup(signers, []int{1, 1, 2})
	config := testutil.DefaultConfig(len(group))
	verifier := signing.NewSecp256k1Verifier()
	sm, err := NewStateMachine("escrow-1", config, group, 10000, user.Address(), verifier, testutil.MustMemoryStore(t, "escrow-1", user.Address(), config, group, 10000))
	require.NoError(t, err)

	applyStartConfirmFinishMultiSlot(t, sm, user, signers, group, 1)
	valMsg := &types.MsgValidation{InferenceId: 1, ValidatorSlot: 2, Valid: true, EscrowId: "escrow-1"}
	valMsg.ProposerSig = testutil.SignProposerTx(t, signers[2], valMsg)
	nonce := sm.SnapshotState().LatestNonce + 1
	_, err = sm.ApplyDiff(testutil.SignDiff(t, user, "escrow-1", nonce, []*types.DevshardTx{txValidation(valMsg)}))
	require.NoError(t, err)

	st := sm.SnapshotState()
	require.Equal(t, uint32(2), st.Inferences[1].VotesValid, "vote weight follows slot count")
	require.Equal(t, uint32(1), st.HostStats[1].Validated, "a pass is one replay, not one per slot")
}

func TestApplyDiff_ValidationVote_ExecutorAddressCannotVote(t *testing.T) {
	signers := []*signing.Secp256k1Signer{
		testutil.MustGenerateKey(t), testutil.MustGenerateKey(t), testutil.MustGenerateKey(t),
	}
	user := testutil.MustGenerateKey(t)
	group := testutil.MakeMultiSlotGroup(signers, []int{2, 1, 1})
	config := testutil.DefaultConfig(len(group))
	verifier := signing.NewSecp256k1Verifier()
	sm, err := NewStateMachine("escrow-1", config, group, 10000, user.Address(), verifier, testutil.MustMemoryStore(t, "escrow-1", user.Address(), config, group, 10000))
	require.NoError(t, err)

	applyStartConfirmFinishMultiSlot(t, sm, user, signers, group, 1)
	valMsg := &types.MsgValidation{InferenceId: 1, ValidatorSlot: 2, Valid: false, EscrowId: "escrow-1"}
	valMsg.ProposerSig = testutil.SignProposerTx(t, signers[1], valMsg)
	nonce := sm.SnapshotState().LatestNonce + 1
	_, err = sm.ApplyDiff(testutil.SignDiff(t, user, "escrow-1", nonce, []*types.DevshardTx{txValidation(valMsg)}))
	require.NoError(t, err)

	for _, slot := range []uint32{0, 1} {
		vote := &types.MsgValidationVote{InferenceId: 1, VoterSlot: slot, VoteValid: true, EscrowId: "escrow-1"}
		vote.ProposerSig = testutil.SignProposerTx(t, signers[0], vote)
		nonce = sm.SnapshotState().LatestNonce + 1
		_, err = sm.ApplyDiff(testutil.SignDiff(t, user, "escrow-1", nonce, []*types.DevshardTx{txVote(vote)}))
		require.ErrorIs(t, err, types.ErrSelfValidation)
	}
	st := sm.SnapshotState()
	require.Equal(t, types.StatusChallenged, st.Inferences[1].Status)
	require.Equal(t, uint32(0), st.HostStats[1].Validated)
}
