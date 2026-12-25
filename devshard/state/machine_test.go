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

// --- Test helpers (package-specific) ---

// balanceForReservationWithoutFee covers a 100-token input reserved at the max_tokens floor, and
// nothing beyond it, so the per-nonce fee is what the escrow cannot pay.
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

// txStart wraps MsgStartInference in a DevshardTx.
func txStart(msg *types.MsgStartInference) *types.DevshardTx {
	return &types.DevshardTx{Tx: &types.DevshardTx_StartInference{StartInference: msg}}
}

// txConfirm wraps MsgConfirmStart in a DevshardTx.
func txConfirm(msg *types.MsgConfirmStart) *types.DevshardTx {
	return &types.DevshardTx{Tx: &types.DevshardTx_ConfirmStart{ConfirmStart: msg}}
}

// txFinish wraps MsgFinishInference in a DevshardTx.
func txFinish(msg *types.MsgFinishInference) *types.DevshardTx {
	return &types.DevshardTx{Tx: &types.DevshardTx_FinishInference{FinishInference: msg}}
}

// txTimeout wraps MsgTimeoutInference in a DevshardTx.
func txTimeout(msg *types.MsgTimeoutInference) *types.DevshardTx {
	return &types.DevshardTx{Tx: &types.DevshardTx_TimeoutInference{TimeoutInference: msg}}
}

func txErrorMiss(msg *types.MsgErrorMiss) *types.DevshardTx {
	return &types.DevshardTx{Tx: &types.DevshardTx_ErrorMiss{ErrorMiss: msg}}
}

// txValidation wraps MsgValidation in a DevshardTx.
func txValidation(msg *types.MsgValidation) *types.DevshardTx {
	return &types.DevshardTx{Tx: &types.DevshardTx_Validation{Validation: msg}}
}

// txVote wraps MsgValidationVote in a DevshardTx.
func txVote(msg *types.MsgValidationVote) *types.DevshardTx {
	return &types.DevshardTx{Tx: &types.DevshardTx_ValidationVote{ValidationVote: msg}}
}

// txFinalize wraps MsgFinalizeRound in a DevshardTx.
func txFinalize() *types.DevshardTx {
	return &types.DevshardTx{Tx: &types.DevshardTx_FinalizeRound{FinalizeRound: &types.MsgFinalizeRound{}}}
}

// --- Tests ---

func TestApplyDiff_UserSigVerification(t *testing.T) {
	hosts := []*signing.Secp256k1Signer{testutil.MustGenerateKey(t), testutil.MustGenerateKey(t)}
	sm, user := newTestSM(t, hosts, 10000)
	wrongUser := testutil.MustGenerateKey(t)

	// Invalid user sig.
	diff := testutil.SignDiff(t, wrongUser, "escrow-1", 1, nil)
	_, err := sm.ApplyDiff(diff)
	require.ErrorIs(t, err, types.ErrInvalidUserSig)

	// Valid user sig.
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
	// Build a correctly signed diff via a throwaway SM so PostStateRoot matches.
	probe, _ := newTestSM(t, hosts, 10000)
	root, err := probe.ApplyLocal(1, txs)
	require.NoError(t, err)
	diff := testutil.SignDiffWithRoot(t, user, "escrow-1", 1, txs, root)

	vd, err := sm.ValidateDiff(diff)
	require.NoError(t, err)
	require.Equal(t, root, vd.Root)
	require.Equal(t, uint64(0), sm.LatestNonce(), "ValidateDiff must not commit")

	// CommitValidated installs the precomputed post-state without recompute.
	require.True(t, sm.CommitValidated(vd))
	require.Equal(t, uint64(1), sm.LatestNonce())
	committedRoot, err := sm.ComputeStateRoot()
	require.NoError(t, err)
	require.Equal(t, root, committedRoot)

	// A second commit of the same handle is a no-op (nonce already advanced).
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
	require.Equal(t, uint64(164), rec.ReservedCost) // (100+64)*1
	require.Equal(t, uint64(10000-164), state.Balance)
	// Executor slot: 1 % 3 = 1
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

	// Start inference. Executor slot: 1 % 3 = 1
	diff := testutil.SignDiff(t, user, "escrow-1", 1, []*types.DevshardTx{txStart(&types.MsgStartInference{
		InferenceId: 1, PromptHash: []byte("prompt"), Model: "llama",
		InputLength: 100, MaxTokens: testutil.TestMaxTokens,
	})})
	_, err := sm.ApplyDiff(diff)
	require.NoError(t, err)

	// Confirm start with valid executor receipt.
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

	// ConfirmStart with wrong signer (host[0] instead of host[1]).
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

	// Start + confirm.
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

	// Finish inference. Executor is slot 1 (hosts[1]).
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
	require.Equal(t, uint64(120), rec.ActualCost) // (80+40)*1
	// Reserved was 164, actual 120 -> surplus 44 returned.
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
		InputTokens: 80, OutputTokens: 40, ExecutorSlot: 2, // Wrong! Should be 1.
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

	// valid=true on Finished stays Finished (compliance credit only, no state transition).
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

	// Inference 1: executor = group[1%4].SlotID = 1, owned by signers[0] who also owns slot 0.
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

	// Validate (valid=false) -> challenged.
	valMsg := &types.MsgValidation{InferenceId: 1, ValidatorSlot: 0, Valid: false, EscrowId: "escrow-1"}
	valMsg.ProposerSig = testutil.SignProposerTx(t, hosts[0], valMsg)

	nonce := sm.SnapshotState().LatestNonce + 1
	diff := testutil.SignDiff(t, user, "escrow-1", nonce, []*types.DevshardTx{txValidation(valMsg)})
	_, err := sm.ApplyDiff(diff)
	require.NoError(t, err)
	st := sm.SnapshotState()
	require.Equal(t, types.StatusChallenged, st.Inferences[1].Status)
	require.Equal(t, uint32(1), st.Inferences[1].VotesInvalid, "challenger weight must be pre-counted")

	// Vote invalid from slots 2,3 (not 0 -- challenger already participated via ValidatedBy).
	// Challenger weight=1 + 2 voters = 3 > threshold 2 -> invalidated.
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

	// reason=execution on pending -> fail.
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

	// Confirm start, then reason=refused on started -> fail.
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

	// Only 2 accept votes (need >2 for 5 total slots).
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
	// 3 signers: signer0 owns 3 slots (0,1,2), signer1 owns 1 slot (3), signer2 owns 1 slot (4).
	// Total 5 slots. VoteThreshold = 5/2 = 2. Need >2 accept weight.
	// One vote from signer0 (slot 0) should count as weight=3.
	signers := []*signing.Secp256k1Signer{
		testutil.MustGenerateKey(t), testutil.MustGenerateKey(t), testutil.MustGenerateKey(t),
	}
	user := testutil.MustGenerateKey(t)
	group := testutil.MakeMultiSlotGroup(signers, []int{3, 1, 1})
	config := testutil.DefaultConfig(len(group)) // VoteThreshold = 5/2 = 2
	verifier := signing.NewSecp256k1Verifier()
	sm, err := NewStateMachine("escrow-1", config, group, 10000, user.Address(), verifier, testutil.MustMemoryStore(t, "escrow-1", user.Address(), config, group, 10000))
	require.NoError(t, err)

	// Start inference. Executor slot = group[1%5].SlotID = 1 (owned by signer0).
	diff := testutil.SignDiff(t, user, "escrow-1", 1, []*types.DevshardTx{txStart(&types.MsgStartInference{
		InferenceId: 1, PromptHash: []byte("prompt"), Model: "llama",
		InputLength: 100, MaxTokens: testutil.TestMaxTokens,
	})})
	_, err = sm.ApplyDiff(diff)
	require.NoError(t, err)

	// One accept vote from signer2 (slot 4, weight=1) -- not enough alone.
	// But signer1 (slot 3, weight=1) also votes accept -> total weight=2, still not >2.
	// Need signer0 to vote (weight=3) for >2.
	vote := testutil.SignTimeoutVote(t, signers[2], "escrow-1", 1, types.TimeoutReason_TIMEOUT_REASON_REFUSED, true)
	vote.VoterSlot = 4 // signer2's slot

	// Single vote with weight=1 should fail (need >2).
	makeTimeoutDue(t, sm, 1)
	diff = testutil.SignDiff(t, user, "escrow-1", 2, []*types.DevshardTx{txTimeout(&types.MsgTimeoutInference{
		InferenceId: 1, Reason: types.TimeoutReason_TIMEOUT_REASON_REFUSED,
		Votes: []*types.TimeoutVote{vote},
	})})
	_, err = sm.ApplyDiff(diff)
	require.ErrorIs(t, err, types.ErrInsufficientVotes)

	// Now add signer0's vote (slot 0, weight=3). Total = 1+3 = 4 > 2.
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

	// MsgStartInference after finalize -> rejected.
	diff = testutil.SignDiff(t, user, "escrow-1", 2, []*types.DevshardTx{txStart(&types.MsgStartInference{
		InferenceId: 2, InputLength: 10, MaxTokens: testutil.TestMaxTokens,
	})})
	_, err = sm.ApplyDiff(diff)
	require.ErrorIs(t, err, types.ErrSessionFinalizing)

	// Second finalize -> rejected.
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

// A diff written before the floor existed is already part of a recorded state root. Refusing it on
// replay cannot undo it, only keep the node from starting.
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

	// The floor holds whatever the balance is, so a poor escrow must still name the real fault.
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
		// inference_id == nonce of the start diff.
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
			// Challenge with valid=false to trigger Challenged, then vote valid.
			validatorSlot := uint32((executorSlotIdx + 1) % uint64(len(hosts)))
			valMsg := &types.MsgValidation{InferenceId: infID, ValidatorSlot: validatorSlot, Valid: false, EscrowId: "escrow-1"}
			valMsg.ProposerSig = testutil.SignProposerTx(t, hosts[validatorSlot], valMsg)
			nonce++
			diff = testutil.SignDiff(t, user, "escrow-1", nonce, restamp(t, sm, hosts, "escrow-1", nonce, []*types.DevshardTx{txValidation(valMsg)}))
			_, err = sm.ApplyDiff(diff)
			require.NoError(t, err)

			// Vote valid to reach Validated. Skip executor and challenger (already in ValidatedBy).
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

	// inference_id=42 at nonce=1 -> rejected.
	diff := testutil.SignDiff(t, user, "escrow-1", 1, []*types.DevshardTx{txStart(&types.MsgStartInference{
		InferenceId: 42, PromptHash: []byte("prompt"), Model: "llama",
		InputLength: 100, MaxTokens: testutil.TestMaxTokens,
	})})
	_, err := sm.ApplyDiff(diff)
	require.ErrorIs(t, err, types.ErrInvalidInferenceID)
}

// --- 4 new tests ---

func TestApplyDiff_DuplicateInferenceID(t *testing.T) {
	hosts := []*signing.Secp256k1Signer{testutil.MustGenerateKey(t), testutil.MustGenerateKey(t), testutil.MustGenerateKey(t)}
	sm, user := newTestSM(t, hosts, 10000)

	// First start succeeds.
	diff := testutil.SignDiff(t, user, "escrow-1", 1, []*types.DevshardTx{txStart(&types.MsgStartInference{
		InferenceId: 1, PromptHash: []byte("prompt"), Model: "llama",
		InputLength: 100, MaxTokens: testutil.TestMaxTokens,
	})})
	_, err := sm.ApplyDiff(diff)
	require.NoError(t, err)

	// Second start with same ID rejected (inference_id=1 != nonce=2).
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

	// Slot 0 votes twice.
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

	// Challenge.
	valMsg := &types.MsgValidation{InferenceId: 1, ValidatorSlot: 0, Valid: false, EscrowId: "escrow-1"}
	valMsg.ProposerSig = testutil.SignProposerTx(t, hosts[0], valMsg)
	nonce := sm.SnapshotState().LatestNonce + 1
	diff := testutil.SignDiff(t, user, "escrow-1", nonce, []*types.DevshardTx{txValidation(valMsg)})
	_, err := sm.ApplyDiff(diff)
	require.NoError(t, err)

	// 3 votes batched (skip slot 0 -- challenger already in ValidatedBy).
	// Challenger weight=1 + 3 voters = 4 > threshold 2 -> invalidated.
	// 4th vote (slot 4) arrives after resolution -> silently succeeds.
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

	// Start an inference to populate state.
	diff := testutil.SignDiff(t, user, "escrow-1", 1, []*types.DevshardTx{txStart(&types.MsgStartInference{
		InferenceId: 1, PromptHash: []byte("prompt"), Model: "llama",
		InputLength: 100, MaxTokens: testutil.TestMaxTokens,
	})})
	_, err := sm.ApplyDiff(diff)
	require.NoError(t, err)

	// Get state and mutate the copy.
	stateCopy := sm.SnapshotState()
	stateCopy.Balance = 999999
	stateCopy.Inferences[1].Status = types.StatusTimedOut
	stateCopy.Inferences[1].PromptHash[0] = 0xFF
	stateCopy.HostStats[0].Cost = 999
	stateCopy.Group[0].ValidatorAddress = "mutated"

	// Verify original state is unaffected.
	original := sm.SnapshotState()
	require.Equal(t, uint64(10000-164), original.Balance)
	require.Equal(t, types.StatusPending, original.Inferences[1].Status)
	require.Equal(t, byte('p'), original.Inferences[1].PromptHash[0])
	require.Equal(t, uint64(0), original.HostStats[0].Cost)
	require.NotEqual(t, "mutated", original.Group[0].ValidatorAddress)
}

// --- Helper for common start + confirm + finish flow ---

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

// txRevealSeed wraps MsgRevealSeed in a DevshardTx.
func txRevealSeed(msg *types.MsgRevealSeed) *types.DevshardTx {
	return &types.DevshardTx{Tx: &types.DevshardTx_RevealSeed{RevealSeed: msg}}
}

// --- Wrong-proposer tests ---

func TestApplyDiff_FinishInference_WrongProposer(t *testing.T) {
	hosts := []*signing.Secp256k1Signer{testutil.MustGenerateKey(t), testutil.MustGenerateKey(t), testutil.MustGenerateKey(t)}
	sm, user := newTestSM(t, hosts, 10000)

	// Start + confirm. Executor for inference 1 is slot 1 (hosts[1]).
	applyStartConfirmFinish_Setup(t, sm, user, hosts, 1)

	// Sign finish with hosts[0] (in group, but not the executor).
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

	// Validator is slot 0, but sign with hosts[2] (in group, wrong slot).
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

	// Challenge.
	valMsg := &types.MsgValidation{InferenceId: 1, ValidatorSlot: 0, Valid: false, EscrowId: "escrow-1"}
	valMsg.ProposerSig = testutil.SignProposerTx(t, hosts[0], valMsg)
	nonce := sm.LatestNonce() + 1
	diff := testutil.SignDiff(t, user, "escrow-1", nonce, []*types.DevshardTx{txValidation(valMsg)})
	_, err := sm.ApplyDiff(diff)
	require.NoError(t, err)

	// Vote from slot 2, but sign with hosts[3] (in group, wrong slot).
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

	// Finalize first.
	diff := testutil.SignDiff(t, user, "escrow-1", 1, []*types.DevshardTx{
		{Tx: &types.DevshardTx_FinalizeRound{FinalizeRound: &types.MsgFinalizeRound{}}},
	})
	_, err := sm.ApplyDiff(diff)
	require.NoError(t, err)

	// RevealSeed from slot 0, signed by hosts[1] (in group, wrong slot).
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

	// Finalize first.
	diff := testutil.SignDiff(t, user, "escrow-1", 1, []*types.DevshardTx{
		{Tx: &types.DevshardTx_FinalizeRound{FinalizeRound: &types.MsgFinalizeRound{}}},
	})
	_, err := sm.ApplyDiff(diff)
	require.NoError(t, err)

	// RevealSeed with slot 99 (not in group).
	seedMsg := &types.MsgRevealSeed{SlotId: 99, Signature: []byte("seed"), EscrowId: "escrow-1"}
	seedMsg.ProposerSig = testutil.SignProposerTx(t, hosts[0], seedMsg)

	diff = testutil.SignDiff(t, user, "escrow-1", 2, []*types.DevshardTx{txRevealSeed(seedMsg)})
	_, err = sm.ApplyDiff(diff)
	require.NoError(t, err)
}

func TestApplyDiff_CostOverflow_StartInference(t *testing.T) {
	hosts := []*signing.Secp256k1Signer{testutil.MustGenerateKey(t), testutil.MustGenerateKey(t)}
	sm, user := newTestSM(t, hosts, math.MaxUint64)

	// InputLength + MaxTokens overflows uint64.
	diff := testutil.SignDiff(t, user, "escrow-1", 1, []*types.DevshardTx{txStart(&types.MsgStartInference{
		InferenceId: 1, PromptHash: []byte("prompt"), Model: "llama",
		InputLength: math.MaxUint64, MaxTokens: testutil.TestMaxTokens,
	})})
	_, err := sm.ApplyDiff(diff)
	require.ErrorIs(t, err, types.ErrCostOverflow)

	// Multiplication overflows: large input * price.
	diff = testutil.SignDiff(t, user, "escrow-1", 1, []*types.DevshardTx{txStart(&types.MsgStartInference{
		InferenceId: 1, PromptHash: []byte("prompt"), Model: "llama",
		InputLength: math.MaxUint64 / 2, MaxTokens: testutil.TestMaxTokens,
	})})
	// With TokenPrice=1, the mul won't overflow. Use a custom SM with higher price.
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

	// First: apply a valid start.
	diff := testutil.SignDiff(t, user, "escrow-1", 1, []*types.DevshardTx{txStart(&types.MsgStartInference{
		InferenceId: 1, PromptHash: []byte("prompt"), Model: "llama",
		InputLength: 100, MaxTokens: testutil.TestMaxTokens,
	})})
	_, err := sm.ApplyDiff(diff)
	require.NoError(t, err)

	balanceBefore := sm.SnapshotState().Balance

	// Diff with two txs: a valid confirm, then an invalid finish (wrong executor slot).
	// The confirm would succeed, modifying state, but the finish fails.
	// With atomic rollback, the state should be unchanged.
	execSig := testutil.SignExecutorReceipt(t, hosts[1], "escrow-1", 1, []byte("prompt"), "llama", 100, testutil.TestMaxTokens)

	finishMsg := &types.MsgFinishInference{
		InferenceId: 1, ResponseHash: testutil.TestResponseHash, ServedHash: testutil.TestServedHash,
		InputTokens: 80, OutputTokens: 40, ExecutorSlot: 2, // Wrong executor slot.
		EscrowId: "escrow-1",
	}
	finishMsg.ProposerSig = testutil.SignProposerTx(t, hosts[2], finishMsg)

	diff = testutil.SignDiff(t, user, "escrow-1", 2, []*types.DevshardTx{
		txConfirm(&types.MsgConfirmStart{InferenceId: 1, ExecutorSig: execSig}),
		txFinish(finishMsg),
	})
	_, err = sm.ApplyDiff(diff)
	require.Error(t, err)

	// State should be unchanged (atomic rollback).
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

// Verifies finalization rounds are free.
func TestApplyDiff_FeePerNonce_NotChargedDuringFinalization(t *testing.T) {
	// Build a session with a non-zero fee per nonce.
	hosts := []*signing.Secp256k1Signer{testutil.MustGenerateKey(t), testutil.MustGenerateKey(t)}
	user := testutil.MustGenerateKey(t)
	group := testutil.MakeGroup(hosts)
	config := testutil.DefaultConfig(len(group))
	config.CreateDevshardFee = 10
	config.FeePerNonce = 7
	verifier := signing.NewSecp256k1Verifier()

	// Initialize the state machine and capture the pre-finalization balances.
	sm, err := NewStateMachine("escrow-1", config, group, 1000, user.Address(), verifier, testutil.MustMemoryStore(t, "escrow-1", user.Address(), config, group, 1000))
	require.NoError(t, err)
	stateBefore := sm.SnapshotState()

	// Apply a finalize round diff and ensure no fee is charged.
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

// --- Attack / bug regression tests ---

func TestAttack_SybilValidationBypass(t *testing.T) {
	// Attack: attacker with 2 slots executes on slot A, submits MsgValidation(Valid=true)
	// from slot B. With the new model, valid=true stays Finished -- sybil bypass is
	// prevented by design since only valid=false triggers Challenged.
	hosts := []*signing.Secp256k1Signer{
		testutil.MustGenerateKey(t), testutil.MustGenerateKey(t), testutil.MustGenerateKey(t),
		testutil.MustGenerateKey(t), testutil.MustGenerateKey(t),
	}
	sm, user := newTestSM(t, hosts, 10000)

	applyStartConfirmFinish(t, sm, user, hosts, 1)

	// Slot 0 submits MsgValidation(Valid=true). Must stay Finished (no state transition).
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
	// Second MsgValidation for the same inference records in bitmap.
	hosts := []*signing.Secp256k1Signer{
		testutil.MustGenerateKey(t), testutil.MustGenerateKey(t), testutil.MustGenerateKey(t),
		testutil.MustGenerateKey(t), testutil.MustGenerateKey(t),
	}
	sm, user := newTestSM(t, hosts, 10000)

	applyStartConfirmFinish(t, sm, user, hosts, 1)

	// First validation -> Challenged.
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

	// Second validation from different host -> bitmap updated.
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

// TestApplyDiff_Validation_LateFalseOnChallengedInvalidates covers the
// concurrent Phase-A race: a second MsgValidation{Valid:false} that lands
// after Finished→Challenged must count toward VoteThreshold so the inference
// reaches Invalidated instead of burning the voter without weight.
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
	// Multi-slot validator tries to validate twice via different slots -> ErrDuplicateValidation.
	signers := []*signing.Secp256k1Signer{
		testutil.MustGenerateKey(t), testutil.MustGenerateKey(t), testutil.MustGenerateKey(t),
	}
	user := testutil.MustGenerateKey(t)
	group := testutil.MakeMultiSlotGroup(signers, []int{2, 1, 1})
	config := testutil.DefaultConfig(len(group))
	verifier := signing.NewSecp256k1Verifier()
	sm, err := NewStateMachine("escrow-1", config, group, 10000, user.Address(), verifier, testutil.MustMemoryStore(t, "escrow-1", user.Address(), config, group, 10000))
	require.NoError(t, err)

	// Inference 1: executor = group[1%4].SlotID = 1 (owned by signer[0]).
	applyStartConfirmFinishMultiSlot(t, sm, user, signers, group, 1)

	// First validation from signer[1] (slot 2), valid=true -> stays Finished.
	valMsg := &types.MsgValidation{InferenceId: 1, ValidatorSlot: 2, Valid: true, EscrowId: "escrow-1"}
	valMsg.ProposerSig = testutil.SignProposerTx(t, signers[1], valMsg)
	nonce := sm.SnapshotState().LatestNonce + 1
	diff := testutil.SignDiff(t, user, "escrow-1", nonce, []*types.DevshardTx{txValidation(valMsg)})
	_, err = sm.ApplyDiff(diff)
	require.NoError(t, err)

	// Same address (signer[1]) tries again from slot 2 -> idempotent no-op.
	valMsg2 := &types.MsgValidation{InferenceId: 1, ValidatorSlot: 2, Valid: false, EscrowId: "escrow-1"}
	valMsg2.ProposerSig = testutil.SignProposerTx(t, signers[1], valMsg2)
	nonce = sm.SnapshotState().LatestNonce + 1
	diff = testutil.SignDiff(t, user, "escrow-1", nonce, []*types.DevshardTx{txValidation(valMsg2)})
	_, err = sm.ApplyDiff(diff)
	require.NoError(t, err)
}

func TestApplyDiff_ValidationVote_MultiSlotWeight(t *testing.T) {
	// 3 signers: signer[0] owns 1 slot (0), signer[1] owns 1 slot (1), signer[2] owns 2 slots (2,3).
	// Total 4 slots. VoteThreshold = 4/2 = 2. Need >2 weighted votes to resolve.
	signers := []*signing.Secp256k1Signer{
		testutil.MustGenerateKey(t), testutil.MustGenerateKey(t), testutil.MustGenerateKey(t),
	}
	user := testutil.MustGenerateKey(t)
	group := testutil.MakeMultiSlotGroup(signers, []int{1, 1, 2})
	config := testutil.DefaultConfig(len(group)) // VoteThreshold = 4/2 = 2
	verifier := signing.NewSecp256k1Verifier()
	sm, err := NewStateMachine("escrow-1", config, group, 10000, user.Address(), verifier, testutil.MustMemoryStore(t, "escrow-1", user.Address(), config, group, 10000))
	require.NoError(t, err)

	// Inference 1: executor = group[1%4].SlotID = 1 (owned by signer[1]).
	applyStartConfirmFinishMultiSlot(t, sm, user, signers, group, 1)

	// Challenge.
	valMsg := &types.MsgValidation{InferenceId: 1, ValidatorSlot: 0, Valid: false, EscrowId: "escrow-1"}
	valMsg.ProposerSig = testutil.SignProposerTx(t, signers[0], valMsg)
	nonce := sm.SnapshotState().LatestNonce + 1
	diff := testutil.SignDiff(t, user, "escrow-1", nonce, []*types.DevshardTx{txValidation(valMsg)})
	_, err = sm.ApplyDiff(diff)
	require.NoError(t, err)

	// Signer[2] votes invalid from slot 2. Weight = 2 (owns slots 2 and 3).
	voteMsg := &types.MsgValidationVote{InferenceId: 1, VoterSlot: 2, VoteValid: false, EscrowId: "escrow-1"}
	voteMsg.ProposerSig = testutil.SignProposerTx(t, signers[2], voteMsg)
	nonce = sm.SnapshotState().LatestNonce + 1
	diff = testutil.SignDiff(t, user, "escrow-1", nonce, []*types.DevshardTx{txVote(voteMsg)})
	_, err = sm.ApplyDiff(diff)
	require.NoError(t, err)

	st := sm.SnapshotState()
	// VotesInvalid = challenger weight (1) + voter weight (2) = 3.
	require.Equal(t, uint32(3), st.Inferences[1].VotesInvalid, "challenger(1) + multi-slot voter(2) = 3")
}

func TestApplyDiff_ValidationVote_MultiSlotDedup(t *testing.T) {
	// Same signer voting from two different owned slots must be rejected as duplicate.
	// Use enough slots that the first vote alone doesn't resolve the challenge.
	// 4 signers: signer[0] owns 2 slots (0,1), others own 1 each (2,3,4).
	// Total 5 slots. VoteThreshold = 5/2 = 2. Need >2 weighted votes.
	// Signer[0] weight=2, so one vote reaches threshold -- use more signers.
	// 5 signers: signer[2] owns 2 slots (2,3), others own 1 each (0,1,4,5).
	// Total 6 slots. VoteThreshold = 6/2 = 3. Signer[2] weight=2, won't resolve alone.
	signers := []*signing.Secp256k1Signer{
		testutil.MustGenerateKey(t), testutil.MustGenerateKey(t), testutil.MustGenerateKey(t),
		testutil.MustGenerateKey(t), testutil.MustGenerateKey(t),
	}
	user := testutil.MustGenerateKey(t)
	group := testutil.MakeMultiSlotGroup(signers, []int{1, 1, 2, 1, 1})
	config := testutil.DefaultConfig(len(group)) // VoteThreshold = 6/2 = 3
	verifier := signing.NewSecp256k1Verifier()
	sm, err := NewStateMachine("escrow-1", config, group, 10000, user.Address(), verifier, testutil.MustMemoryStore(t, "escrow-1", user.Address(), config, group, 10000))
	require.NoError(t, err)

	// Inference 1: executor = group[1%6].SlotID = 1 (owned by signer[1]).
	applyStartConfirmFinishMultiSlot(t, sm, user, signers, group, 1)

	// Challenge from signer[0] (slot 0).
	valMsg := &types.MsgValidation{InferenceId: 1, ValidatorSlot: 0, Valid: false, EscrowId: "escrow-1"}
	valMsg.ProposerSig = testutil.SignProposerTx(t, signers[0], valMsg)
	nonce := sm.SnapshotState().LatestNonce + 1
	diff := testutil.SignDiff(t, user, "escrow-1", nonce, []*types.DevshardTx{txValidation(valMsg)})
	_, err = sm.ApplyDiff(diff)
	require.NoError(t, err)

	// Signer[2] votes from slot 2 (weight=2). VotesInvalid = 1+2 = 3, not > 3. Still Challenged.
	vote1 := &types.MsgValidationVote{InferenceId: 1, VoterSlot: 2, VoteValid: false, EscrowId: "escrow-1"}
	vote1.ProposerSig = testutil.SignProposerTx(t, signers[2], vote1)

	// Signer[2] votes again from slot 3 (other owned slot) -> must be rejected.
	vote2 := &types.MsgValidationVote{InferenceId: 1, VoterSlot: 3, VoteValid: false, EscrowId: "escrow-1"}
	vote2.ProposerSig = testutil.SignProposerTx(t, signers[2], vote2)

	nonce = sm.SnapshotState().LatestNonce + 1
	diff = testutil.SignDiff(t, user, "escrow-1", nonce, []*types.DevshardTx{txVote(vote1), txVote(vote2)})
	_, err = sm.ApplyDiff(diff)
	require.ErrorIs(t, err, types.ErrDuplicateVote)
}

// applyStartConfirmFinishMultiSlot works with multi-slot groups.
func applyStartConfirmFinishMultiSlot(t *testing.T, sm *StateMachine, user *signing.Secp256k1Signer, signers []*signing.Secp256k1Signer, group []types.SlotAssignment, inferenceID uint64) {
	t.Helper()
	executorSlotIdx := inferenceID % uint64(len(group))
	executorSlot := group[executorSlotIdx]

	// Find the signer that owns the executor slot.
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

	// Use a second SM to compute the correct post_state_root.
	verifier := signing.NewSecp256k1Verifier()
	group := testutil.MakeGroup(hosts)
	config := testutil.DefaultConfig(len(hosts))
	sm2, err := NewStateMachine("escrow-1", config, group, 10000, user.Address(), verifier, testutil.MustMemoryStore(t, "escrow-1", user.Address(), config, group, 10000))
	require.NoError(t, err)

	txs := []*types.DevshardTx{txStart(&types.MsgStartInference{
		InferenceId: 1, PromptHash: []byte("prompt"), Model: "llama",
		InputLength: 100, MaxTokens: testutil.TestMaxTokens,
	})}

	// Compute root from the replica.
	root, err := sm2.ApplyLocal(1, txs)
	require.NoError(t, err)

	// Sign diff with correct post_state_root.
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

	// Sign diff with wrong post_state_root.
	diff := testutil.SignDiffWithRoot(t, user, "escrow-1", 1, txs, []byte("wrong-root"))
	_, err := sm.ApplyDiff(diff)
	require.ErrorIs(t, err, types.ErrPostStateRootMismatch)

	// Verify state was fully rolled back: nonce unchanged, balance unchanged.
	require.Equal(t, uint64(0), sm.LatestNonce(), "nonce must be rolled back")
	snap := sm.SnapshotState()
	require.Equal(t, uint64(10000), snap.Balance, "balance must be rolled back")

	// A subsequent diff with nonce=1 must succeed (proves nonce was restored).
	diff2 := testutil.SignDiff(t, user, "escrow-1", 1, txs)
	_, err = sm.ApplyDiff(diff2)
	require.NoError(t, err)
}

func TestApplyDiff_PostStateRoot_Empty_Accepted(t *testing.T) {
	hosts := []*signing.Secp256k1Signer{testutil.MustGenerateKey(t), testutil.MustGenerateKey(t), testutil.MustGenerateKey(t)}
	sm, user := newTestSM(t, hosts, 10000)

	// Diff without post_state_root (backwards-compatible).
	diff := testutil.SignDiff(t, user, "escrow-1", 1, nil)
	_, err := sm.ApplyDiff(diff)
	require.NoError(t, err)
}

// --- Phase 4: Deprecated RevealSeed handling ---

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
	require.Equal(t, before.WarmKeyHistory, after.WarmKeyHistory)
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

// applyStartConfirmFinish_Setup applies start + confirm only (no finish).
// Used when we need to test finish with specific proposer.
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

// --- SessionPhase transition tests ---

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

	// Finalize at nonce 1.
	diff := testutil.SignDiff(t, user, "escrow-1", 1, []*types.DevshardTx{txFinalize()})
	_, err := sm.ApplyDiff(diff)
	require.NoError(t, err)
	require.Equal(t, types.PhaseFinalizing, sm.Phase())

	// FinalizeNonce is set to 1 (the nonce where finalization started).
	// Deadline = FinalizeNonce + len(Group) = 1 + 3 = 4.
	// Send empty diffs until LatestNonce >= 4.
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

	// Finalize + empty diffs to reach Settlement via deadline.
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

	// Finalize.
	diff := testutil.SignDiff(t, user, "escrow-1", 1, []*types.DevshardTx{txFinalize()})
	_, err := sm.ApplyDiff(diff)
	require.NoError(t, err)

	// StartInference in Finalizing -> rejected.
	diff = testutil.SignDiff(t, user, "escrow-1", 2, []*types.DevshardTx{txStart(&types.MsgStartInference{
		InferenceId: 2, InputLength: 10, MaxTokens: testutil.TestMaxTokens,
	})})
	_, err = sm.ApplyDiff(diff)
	require.ErrorIs(t, err, types.ErrSessionFinalizing)

	// Advance to Settlement via deadline.
	for nonce := uint64(2); nonce <= 4; nonce++ {
		diff = testutil.SignDiff(t, user, "escrow-1", nonce, []*types.DevshardTx{})
		_, err = sm.ApplyDiff(diff)
		require.NoError(t, err)
	}
	require.Equal(t, types.PhaseSettlement, sm.Phase())

	// StartInference in Settlement -> rejected.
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

	// Create a finished inference so finalization has existing session data.
	diff := testutil.SignDiff(t, user, "escrow-1", 1, []*types.DevshardTx{txStart(&types.MsgStartInference{
		InferenceId: 1, PromptHash: []byte("prompt"), Model: "llama",
		InputLength: 100, MaxTokens: testutil.TestMaxTokens,
	})})
	_, err := sm.ApplyDiff(diff)
	require.NoError(t, err)

	// Confirm + finish so the inference reaches StatusFinished.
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

	// Finalize.
	diff = testutil.SignDiff(t, user, "escrow-1", 4, []*types.DevshardTx{txFinalize()})
	_, err = sm.ApplyDiff(diff)
	require.NoError(t, err)

	// Advance to Settlement via deadline.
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

// --- Security fix tests ---

func TestReplayAttack_CrossEscrow(t *testing.T) {
	// A valid proposer sig from session A must be rejected in session B.
	hosts := []*signing.Secp256k1Signer{testutil.MustGenerateKey(t), testutil.MustGenerateKey(t), testutil.MustGenerateKey(t)}
	user := testutil.MustGenerateKey(t)
	group := testutil.MakeGroup(hosts)
	config := testutil.DefaultConfig(len(hosts))
	verifier := signing.NewSecp256k1Verifier()

	// Session A: escrow-A.
	smA, err := NewStateMachine("escrow-A", config, group, 10000, user.Address(), verifier, testutil.MustMemoryStore(t, "escrow-A", user.Address(), config, group, 10000))
	require.NoError(t, err)

	// Start + confirm + finish in session A.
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

	// Build a valid MsgFinishInference for escrow-A.
	finishMsgA := &types.MsgFinishInference{
		InferenceId: 1, ResponseHash: testutil.TestResponseHash, ServedHash: testutil.TestServedHash,
		InputTokens: 80, OutputTokens: 40, ExecutorSlot: 1, EscrowId: "escrow-A",
	}
	finishMsgA.ProposerSig = testutil.SignProposerTx(t, hosts[1], finishMsgA)

	// Verify it works in session A.
	diff = testutil.SignDiff(t, user, "escrow-A", 3, []*types.DevshardTx{txFinish(finishMsgA)})
	_, err = smA.ApplyDiff(diff)
	require.NoError(t, err)

	// Session B: escrow-B, same hosts.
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

	// Replay the msg from session A into session B. Must fail.
	diff = testutil.SignDiff(t, user, "escrow-B", 3, []*types.DevshardTx{txFinish(finishMsgA)})
	_, err = smB.ApplyDiff(diff)
	require.ErrorIs(t, err, types.ErrEscrowIDMismatch)
}

func TestFinishInference_CostCapped(t *testing.T) {
	hosts := []*signing.Secp256k1Signer{testutil.MustGenerateKey(t), testutil.MustGenerateKey(t), testutil.MustGenerateKey(t)}
	sm, user := newTestSM(t, hosts, 10000)

	// Start: reserved = (100+64)*1 = 164.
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

	// Finish with actualCost = (200+100)*1 = 300 > reserved 164. Should cap.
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
	// No surplus returned: reserved - capped = 0.
	require.Equal(t, uint64(10000-164), st.Balance)
}

func TestLateValidation_TerminalStateCredit(t *testing.T) {
	hosts := []*signing.Secp256k1Signer{
		testutil.MustGenerateKey(t), testutil.MustGenerateKey(t), testutil.MustGenerateKey(t),
		testutil.MustGenerateKey(t), testutil.MustGenerateKey(t),
	}
	sm, user := newTestSM(t, hosts, 10000)

	applyStartConfirmFinish(t, sm, user, hosts, 1)

	// Challenge from host[0] (valid=false -> Challenged).
	valMsg := &types.MsgValidation{InferenceId: 1, ValidatorSlot: 0, Valid: false, EscrowId: "escrow-1"}
	valMsg.ProposerSig = testutil.SignProposerTx(t, hosts[0], valMsg)
	nonce := sm.SnapshotState().LatestNonce + 1
	diff := testutil.SignDiff(t, user, "escrow-1", nonce, []*types.DevshardTx{txValidation(valMsg)})
	_, err := sm.ApplyDiff(diff)
	require.NoError(t, err)

	// Vote valid to reach StatusValidated. Skip slot 0 (challenger) and slot 1 (executor).
	// Challenger weight=1 (invalid) + 3 valid voters -> VotesValid=3 > threshold=2.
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

	// Late validation from host[4] on terminal inference. Already voted -> silent no-op.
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

	// Challenge (valid=false) + vote valid to reach StatusValidated.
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

	// host[0] already participated as challenger. Late re-validation is silent no-op.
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

// TestFinalizeDeadlineDrainsLiveIntoSealedAcc verifies that the Finalizing ->
// composition the Finalizing -> Settlement deadline transition seals every
// live record into sealed_acc, leaving an empty live map and a non-zero
// accumulator. This is the chain-side simplification: the settlement
// payload then never has to carry per-inference records.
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

// TestV2_FinalizeDrainDeterministicOrder verifies that two state machines
// applying the same finalize-deadline sequence end with identical sealed_acc
// values, even if their internal map iteration order differed. This is the
// safety net for the deterministic seal contract.
//
// We use two inferences (id=1 starts at nonce 1, id=4 starts at nonce 4) so
// the drain must sort by id, not by iteration order. The two state machines
// share the same host keys and user, so they are bit-identical inputs and
// must produce bit-identical outputs.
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

// TestDrainSettle_CensoredFinishCreditsHost is the settlement-drain regression
// for the "free compute" exploit: user sequences start+confirm, censors finish,
// and finalizes — the host must be credited ReservedCost without WithGrace.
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

		// inf 1: pending (executor slot 1).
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

		// inf 4: started (executor slot 4).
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

		// inf 7: finished (executor slot 2).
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

// --- Warm Key Tests ---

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

// applyWarmKeyBind applies a diff that carries only a MsgWarmKeyBind.
func applyWarmKeyBind(t *testing.T, sm *StateMachine, user *signing.Secp256k1Signer, slot uint32, addr string, grantID uint64) {
	t.Helper()
	nonce := sm.LatestNonce() + 1
	diff := testutil.SignDiff(t, user, "escrow-1", nonce, []*types.DevshardTx{testutil.WarmKeyBindTx(slot, addr, grantID)})
	_, err := sm.ApplyDiff(diff)
	require.NoError(t, err)
}

// applyStartConfirmWithWarmKey starts an inference and confirms it with a warm
// key signer. executorIdx is the index in hosts that is the executor (cold key).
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

// Test flow:
//  1. Bind a warm key to the executor slot through a diff, then start and confirm an inference signed by it.
//  2. Assert the confirm applies, the history records the binding from the bind nonce, and the key counts as a
//     warm key of the escrow.
func TestWarmKey_ConfirmStartWithBoundWarmKey(t *testing.T) {
	hosts := []*signing.Secp256k1Signer{testutil.MustGenerateKey(t), testutil.MustGenerateKey(t), testutil.MustGenerateKey(t)}
	warmSigner := testutil.MustGenerateKey(t)
	sm, user := newTestSM(t, hosts, 10000)

	applyWarmKeyBind(t, sm, user, 2, warmSigner.Address(), 1)
	// Nonce 2: inference 2 -> executor slot 2.
	applyStartConfirmWithWarmKey(t, sm, user, hosts, warmSigner, 2, 2)

	st := sm.SnapshotState()
	require.Equal(t, types.StatusStarted, st.Inferences[2].Status)
	require.Equal(t, []signing.WarmKeyBinding{{Addr: warmSigner.Address(), FromNonce: 1, GrantID: 1}}, st.WarmKeyHistory[2])
	require.True(t, sm.IsWarmKeyAddress(warmSigner.Address()))
	require.False(t, sm.IsWarmKeyAddress(hosts[0].Address()))
}

// Test flow:
//  1. Configure a grant source that accepts the warm key, but apply no bind.
//  2. Assert a confirm signed by the key is refused on the apply path: the grant source is a local-admission
//     fallback, never a consensus input.
func TestWarmKey_ApplyNeverAsksTheGrantSource(t *testing.T) {
	hosts := []*signing.Secp256k1Signer{testutil.MustGenerateKey(t), testutil.MustGenerateKey(t), testutil.MustGenerateKey(t)}
	warmSigner := testutil.MustGenerateKey(t)
	var calls int
	resolver := func(warmAddr, coldAddr string) (bool, error) {
		calls++
		return true, nil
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
	require.NoError(t, sm.VerifyConfirmStart(&types.MsgConfirmStart{InferenceId: 1, ExecutorSig: execSig}), "the read-only check may ask the grant source")
	require.Equal(t, 1, calls)
	require.Empty(t, sm.WarmKeyHistory(), "a check never binds")

	nonce++
	diff = testutil.SignDiff(t, user, "escrow-1", nonce, []*types.DevshardTx{txConfirm(&types.MsgConfirmStart{
		InferenceId: 1, ExecutorSig: execSig,
	})})
	_, err = sm.ApplyDiff(diff)
	require.ErrorIs(t, err, types.ErrInvalidExecutorSig)
	require.Equal(t, 1, calls, "apply decided from the history alone")
	require.Equal(t, uint64(1), sm.LatestNonce())
}

// Test flow:
//  1. Give the machine a confirmer that knows one chain-log entry, then apply binds naming a wrong grantee, a
//     missing id and the right entry; replay the right bind through ApplyLocalPersisted.
//  2. Assert the wrong ones refuse the diff with ErrWarmKeyUnconfirmed and leave the nonce, the right one
//     applies, and the persisted replay never calls the confirmer.
func TestWarmKey_BindConfirmedAgainstChainLog(t *testing.T) {
	hosts := []*signing.Secp256k1Signer{testutil.MustGenerateKey(t), testutil.MustGenerateKey(t), testutil.MustGenerateKey(t)}
	warm := testutil.MustGenerateKey(t)
	grants := testutil.NewWarmKeyGrants()
	id := grants.Grant(hosts[1].Address(), warm.Address())
	var calls int
	confirm := func(cold, warmAddr string, grantID uint64) error {
		calls++
		return grants.Confirmer(cold, warmAddr, grantID)
	}
	user := testutil.MustGenerateKey(t)
	group := testutil.MakeGroup(hosts)
	config := testutil.DefaultConfig(len(hosts))
	verifier := signing.NewSecp256k1Verifier()
	sm, err := NewStateMachine("escrow-1", config, group, 10000, user.Address(), verifier,
		testutil.MustMemoryStore(t, "escrow-1", user.Address(), config, group, 10000), WithWarmKeyConfirmer(confirm))
	require.NoError(t, err)

	stranger := testutil.MustGenerateKey(t)
	_, err = sm.ApplyDiff(testutil.SignDiff(t, user, "escrow-1", 1, []*types.DevshardTx{testutil.WarmKeyBindTx(1, stranger.Address(), id)}))
	require.ErrorIs(t, err, types.ErrWarmKeyUnconfirmed, "the entry names another grantee")
	_, err = sm.ApplyDiff(testutil.SignDiff(t, user, "escrow-1", 1, []*types.DevshardTx{testutil.WarmKeyBindTx(1, warm.Address(), id+5)}))
	require.ErrorIs(t, err, types.ErrWarmKeyUnconfirmed, "no such entry")
	require.Equal(t, uint64(0), sm.LatestNonce())
	require.Empty(t, sm.WarmKeyHistory())

	bind := testutil.WarmKeyBindTx(1, warm.Address(), id)
	_, err = sm.ApplyDiff(testutil.SignDiff(t, user, "escrow-1", 1, []*types.DevshardTx{bind}))
	require.NoError(t, err)
	require.Equal(t, []string{warm.Address()}, sm.WarmKeyHistory().Live(1))
	require.Equal(t, 3, calls)

	replay, err := NewStateMachine("escrow-1", config, group, 10000, user.Address(), verifier,
		testutil.MustMemoryStore(t, "escrow-1", user.Address(), config, group, 10000), WithWarmKeyConfirmer(confirm))
	require.NoError(t, err)
	_, err = replay.ApplyLocalPersisted(1, []*types.DevshardTx{bind})
	require.NoError(t, err)
	require.Equal(t, 3, calls, "a diff this node already accepted is not confirmed again")
	replayRoot, err := replay.ComputeStateRoot()
	require.NoError(t, err)
	root, err := sm.ComputeStateRoot()
	require.NoError(t, err)
	require.Equal(t, root, replayRoot)
}

// Test flow:
//  1. Put a confirm signed by a warm key ahead of the bind that introduces it, in one diff, and validate it
//     the way a host does (ValidateDiff then CommitValidated).
//  2. Assert the diff applies: entries apply before the other transactions whatever their position.
func TestWarmKey_EntriesApplyBeforeOtherTransactions(t *testing.T) {
	hosts := []*signing.Secp256k1Signer{testutil.MustGenerateKey(t), testutil.MustGenerateKey(t), testutil.MustGenerateKey(t)}
	warm := testutil.MustGenerateKey(t)
	sm, user := newTestSM(t, hosts, 10000)
	_, err := sm.ApplyDiff(testutil.SignDiff(t, user, "escrow-1", 1, []*types.DevshardTx{txStart(&types.MsgStartInference{
		InferenceId: 1, PromptHash: []byte("prompt"), Model: "llama",
		InputLength: 100, MaxTokens: testutil.TestMaxTokens})}))
	require.NoError(t, err)

	execSig := testutil.SignExecutorReceipt(t, warm, "escrow-1", 1, []byte("prompt"), "llama", 100, testutil.TestMaxTokens)
	diff := testutil.SignDiff(t, user, "escrow-1", 2, []*types.DevshardTx{
		txConfirm(&types.MsgConfirmStart{InferenceId: 1, ExecutorSig: execSig}),
		testutil.WarmKeyBindTx(1, warm.Address(), 1),
	})
	vd, err := sm.ValidateDiff(diff)
	require.NoError(t, err)
	require.Empty(t, sm.WarmKeyHistory(), "a trial apply leaves the live state alone")
	require.True(t, sm.CommitValidated(vd))
	require.Equal(t, []string{warm.Address()}, sm.WarmKeyHistory().Live(1))
	rec, ok := sm.GetInference(1)
	require.True(t, ok)
	require.Equal(t, types.StatusStarted, rec.Status)
}

// Test flow:
//  1. Bind an old key, then a new key on the same slot; finish an inference with the old key inside the window;
//     revoke the old key; try the old key again.
//  2. Assert both keys work inside the window, the old key is refused from the revoke nonce on, a fresh machine
//     replaying the same diffs reaches the same root and history, and a bind through the old grant is refused.
func TestWarmKey_RotationKeepsOldKeyUntilRevokeAndReplaysAlike(t *testing.T) {
	hosts := []*signing.Secp256k1Signer{testutil.MustGenerateKey(t), testutil.MustGenerateKey(t), testutil.MustGenerateKey(t)}
	oldKey, newKey := testutil.MustGenerateKey(t), testutil.MustGenerateKey(t)
	sm, user := newTestSM(t, hosts, 100000)
	var diffs []types.Diff
	apply := func(txs ...*types.DevshardTx) error {
		diff := testutil.SignDiff(t, user, "escrow-1", sm.LatestNonce()+1, txs)
		_, err := sm.ApplyDiff(diff)
		if err == nil {
			diffs = append(diffs, diff)
		}
		return err
	}
	finishBy := func(signer *signing.Secp256k1Signer, id uint64) *types.DevshardTx {
		msg := &types.MsgFinishInference{
			InferenceId: id, ResponseHash: testutil.TestResponseHash, ServedHash: testutil.TestServedHash,
			InputTokens: 80, OutputTokens: 40, ExecutorSlot: 1, EscrowId: "escrow-1",
		}
		msg.ProposerSig = testutil.SignProposerTx(t, signer, msg)
		return txFinish(msg)
	}
	startConfirm := func(id uint64, signer *signing.Secp256k1Signer) {
		require.NoError(t, apply(txStart(&types.MsgStartInference{
			InferenceId: id, PromptHash: []byte("prompt"), Model: "llama",
			InputLength: 100, MaxTokens: testutil.TestMaxTokens})))
		execSig := testutil.SignExecutorReceipt(t, signer, "escrow-1", id, []byte("prompt"), "llama", 100, testutil.TestMaxTokens)
		require.NoError(t, apply(txConfirm(&types.MsgConfirmStart{InferenceId: id, ExecutorSig: execSig})))
	}

	require.NoError(t, apply(testutil.WarmKeyBindTx(1, oldKey.Address(), 1))) // nonce 1
	require.NoError(t, apply(testutil.WarmKeyBindTx(1, newKey.Address(), 2))) // nonce 2
	require.Equal(t, []string{oldKey.Address(), newKey.Address()}, sm.WarmKeyHistory().Live(1))
	// Inference 4 -> slot 1: confirmed by the new key, finished by the old one.
	require.NoError(t, apply())                                                                 // nonce 3
	startConfirm(4, newKey)                                                                     // nonces 4, 5
	require.NoError(t, apply(finishBy(oldKey, 4)), "both keys sign inside the rotation window") // nonce 6

	require.ErrorIs(t, apply(testutil.WarmKeyRevokeTx(1, oldKey.Address(), 2)), types.ErrInvalidWarmKeyEntry, "a revoke must name the live binding's grant")
	require.NoError(t, apply(testutil.WarmKeyRevokeTx(1, oldKey.Address(), 1))) // nonce 7
	require.Equal(t, []string{newKey.Address()}, sm.WarmKeyHistory().Live(1))
	require.Equal(t, uint64(7), sm.LatestNonce())

	// Inference 10 -> slot 1 at nonces 10, 11; the old key is refused now.
	require.NoError(t, apply()) // 8
	require.NoError(t, apply()) // 9
	require.NoError(t, apply(txStart(&types.MsgStartInference{
		InferenceId: 10, PromptHash: []byte("prompt"), Model: "llama",
		InputLength: 100, MaxTokens: testutil.TestMaxTokens}))) // 10
	oldSig := testutil.SignExecutorReceipt(t, oldKey, "escrow-1", 10, []byte("prompt"), "llama", 100, testutil.TestMaxTokens)
	require.ErrorIs(t, apply(txConfirm(&types.MsgConfirmStart{InferenceId: 10, ExecutorSig: oldSig})), types.ErrInvalidExecutorSig)
	require.ErrorIs(t, apply(testutil.WarmKeyBindTx(1, oldKey.Address(), 1)), types.ErrInvalidWarmKeyEntry, "the revoked grant cannot bring the key back")
	require.NoError(t, apply(testutil.WarmKeyBindTx(1, oldKey.Address(), 3)), "a later grant can") // 11
	newSig := testutil.SignExecutorReceipt(t, oldKey, "escrow-1", 10, []byte("prompt"), "llama", 100, testutil.TestMaxTokens)
	require.NoError(t, apply(txConfirm(&types.MsgConfirmStart{InferenceId: 10, ExecutorSig: newSig}))) // 12

	// A lagging host replays the same diffs, old-key signatures included,
	// with no grant source at all.
	fresh, err := NewStateMachine("escrow-1", sm.Config(), testutil.MakeGroup(hosts), 100000, user.Address(), signing.NewSecp256k1Verifier(),
		testutil.MustMemoryStore(t, "escrow-1", user.Address(), sm.Config(), testutil.MakeGroup(hosts), 100000))
	require.NoError(t, err)
	for _, d := range diffs {
		_, err := fresh.ApplyDiff(d)
		require.NoError(t, err, "replay nonce %d", d.Nonce)
	}
	want, err := sm.ComputeStateRoot()
	require.NoError(t, err)
	got, err := fresh.ComputeStateRoot()
	require.NoError(t, err)
	require.Equal(t, want, got)
	require.Equal(t, sm.WarmKeyHistory(), fresh.WarmKeyHistory())
}

// Test flow:
//  1. Apply a diff that carries a bind together with a transaction that fails.
//  2. Assert the bind is undone with the rest of the diff, and the next valid bind applies at the same nonce.
func TestWarmKey_FailedDiffUndoesItsBind(t *testing.T) {
	hosts := []*signing.Secp256k1Signer{testutil.MustGenerateKey(t), testutil.MustGenerateKey(t), testutil.MustGenerateKey(t)}
	warm := testutil.MustGenerateKey(t)
	sm, user := newTestSM(t, hosts, 10000)

	bad := testutil.SignDiff(t, user, "escrow-1", 1, []*types.DevshardTx{
		testutil.WarmKeyBindTx(0, warm.Address(), 1),
		txConfirm(&types.MsgConfirmStart{InferenceId: 99}),
	})
	_, err := sm.ApplyDiff(bad)
	require.ErrorIs(t, err, types.ErrInferenceNotFound)
	require.Empty(t, sm.WarmKeyHistory())
	require.Equal(t, uint64(0), sm.LatestNonce())

	applyWarmKeyBind(t, sm, user, 0, warm.Address(), 1)
	require.Equal(t, []signing.WarmKeyBinding{{Addr: warm.Address(), FromNonce: 1, GrantID: 1}}, sm.WarmKeyHistory()[0])
}

// Test flow:
//  1. Try the entries the state machine refuses outright: a slot outside the group, an empty address, the cold
//     key itself, a zero grant id, a bind of a key already live, and a revoke of a key never bound.
//  2. Assert each is refused with its error and nothing is written.
func TestWarmKey_InvalidEntriesRefused(t *testing.T) {
	hosts := []*signing.Secp256k1Signer{testutil.MustGenerateKey(t), testutil.MustGenerateKey(t), testutil.MustGenerateKey(t)}
	warm := testutil.MustGenerateKey(t)
	sm, user := newTestSM(t, hosts, 10000)
	try := func(tx *types.DevshardTx) error {
		_, err := sm.ApplyDiff(testutil.SignDiff(t, user, "escrow-1", sm.LatestNonce()+1, []*types.DevshardTx{tx}))
		return err
	}
	require.ErrorIs(t, try(testutil.WarmKeyBindTx(9, warm.Address(), 1)), types.ErrSlotNotInGroup)
	require.ErrorIs(t, try(testutil.WarmKeyBindTx(0, "", 1)), types.ErrInvalidWarmKeyEntry)
	require.ErrorIs(t, try(testutil.WarmKeyBindTx(0, hosts[0].Address(), 1)), types.ErrInvalidWarmKeyEntry)
	require.ErrorIs(t, try(testutil.WarmKeyBindTx(0, warm.Address(), 0)), types.ErrInvalidWarmKeyEntry)
	require.ErrorIs(t, try(testutil.WarmKeyRevokeTx(0, warm.Address(), 1)), types.ErrInvalidWarmKeyEntry)
	require.Empty(t, sm.WarmKeyHistory())
	require.Equal(t, uint64(0), sm.LatestNonce())

	applyWarmKeyBind(t, sm, user, 0, warm.Address(), 1)
	require.ErrorIs(t, try(testutil.WarmKeyBindTx(0, warm.Address(), 2)), types.ErrInvalidWarmKeyEntry, "already live")
	require.Len(t, sm.WarmKeyHistory()[0], 1)
}

// TestRejectFinishProposerSigLocal covers the admission-time check the user
// session runs on every host mempool Finish. It must decide from local state
// only: the escrow stalls if a host response can block on a bridge query.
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

	t.Run("stranger rejected when no grant source is configured", func(t *testing.T) {
		sm, _ := newTestSM(t, hosts, 10000)
		require.ErrorIs(t, sm.RejectFinishProposerSigLocal(finishFrom(t, stranger, uint32(executorIdx))),
			types.ErrInvalidProposerSig)
	})

	t.Run("unknown slot rejected", func(t *testing.T) {
		sm, _ := newTestSM(t, hosts, 10000)
		require.ErrorIs(t, sm.RejectFinishProposerSigLocal(finishFrom(t, hosts[executorIdx], 99)),
			types.ErrSlotNotInGroup)
	})

	t.Run("stranger allowed through when a grant source could still accept it", func(t *testing.T) {
		var calls int
		sm, _ := newTestSMWithWarmKey(t, hosts, 10000, func(string, string) (bool, error) {
			calls++
			return false, nil
		})
		require.NoError(t, sm.RejectFinishProposerSigLocal(finishFrom(t, stranger, uint32(executorIdx))),
			"undecidable without the grant source, so apply-time verification owns it")
		require.Zero(t, calls, "admission check must never call the grant source")
	})

	t.Run("bound warm key accepted, revoked warm key rejected from state", func(t *testing.T) {
		var calls int
		sm, user := newTestSMWithWarmKey(t, hosts, 10000, func(string, string) (bool, error) {
			calls++
			return true, nil
		})
		applyWarmKeyBind(t, sm, user, uint32(executorIdx), warmSigner.Address(), 1)
		require.NoError(t, sm.RejectFinishProposerSigLocal(finishFrom(t, warmSigner, uint32(executorIdx))))

		nonce := sm.LatestNonce() + 1
		_, err := sm.ApplyDiff(testutil.SignDiff(t, user, "escrow-1", nonce, []*types.DevshardTx{testutil.WarmKeyRevokeTx(uint32(executorIdx), warmSigner.Address(), 1)}))
		require.NoError(t, err)
		require.ErrorIs(t, sm.RejectFinishProposerSigLocal(finishFrom(t, warmSigner, uint32(executorIdx))),
			types.ErrInvalidProposerSig, "a revoke in the history is final, whatever the grant source would say")
		require.Zero(t, calls)
	})
}

func TestWarmKey_StateRootChangesWithHistory(t *testing.T) {
	hosts := []*signing.Secp256k1Signer{testutil.MustGenerateKey(t), testutil.MustGenerateKey(t), testutil.MustGenerateKey(t)}
	hostStats := make(map[uint32]*types.HostStats)
	for i := range hosts {
		hostStats[uint32(i)] = &types.HostStats{}
	}
	inferences := make(map[uint64]*types.InferenceRecord)

	rootNil, err := ComputeStateRoot(10000, hostStats, inferences, types.PhaseActive, nil, 0, types.DevshardStateRootAndProtocolVersion)
	require.NoError(t, err)
	rootEmpty, err := ComputeStateRoot(10000, hostStats, inferences, types.PhaseActive, signing.WarmKeyHistory{1: nil}, 0, types.DevshardStateRootAndProtocolVersion)
	require.NoError(t, err)
	bound := signing.WarmKeyHistory{1: {{Addr: "0xwarmaddr", FromNonce: 3, GrantID: 1}}}
	rootBound, err := ComputeStateRoot(10000, hostStats, inferences, types.PhaseActive, bound, 0, types.DevshardStateRootAndProtocolVersion)
	require.NoError(t, err)
	revoked := signing.WarmKeyHistory{1: {{Addr: "0xwarmaddr", FromNonce: 3, GrantID: 1, RevokedAtNonce: 9}}}
	rootRevoked, err := ComputeStateRoot(10000, hostStats, inferences, types.PhaseActive, revoked, 0, types.DevshardStateRootAndProtocolVersion)
	require.NoError(t, err)

	require.Equal(t, rootNil, rootEmpty, "nil and empty histories hash alike")
	require.NotEqual(t, rootEmpty, rootBound, "a binding changes the state root")
	require.NotEqual(t, rootBound, rootRevoked, "a revoke changes the state root")
}

func TestWarmKey_FinishInferenceWithWarmKey(t *testing.T) {
	hosts := []*signing.Secp256k1Signer{testutil.MustGenerateKey(t), testutil.MustGenerateKey(t), testutil.MustGenerateKey(t)}
	warmSigner := testutil.MustGenerateKey(t)
	sm, user := newTestSM(t, hosts, 10000)

	applyWarmKeyBind(t, sm, user, 2, warmSigner.Address(), 1)
	applyStartConfirmWithWarmKey(t, sm, user, hosts, warmSigner, 2, 2)

	finishMsg := &types.MsgFinishInference{
		InferenceId: 2, ResponseHash: testutil.TestResponseHash, ServedHash: testutil.TestServedHash,
		InputTokens: 80, OutputTokens: 40, ExecutorSlot: 2,
		EscrowId: "escrow-1",
	}
	finishMsg.ProposerSig = testutil.SignProposerTx(t, warmSigner, finishMsg)

	nonce := sm.LatestNonce() + 1
	diff := testutil.SignDiff(t, user, "escrow-1", nonce, []*types.DevshardTx{txFinish(finishMsg)})
	_, err := sm.ApplyDiff(diff)
	require.NoError(t, err)

	st := sm.SnapshotState()
	require.Equal(t, types.StatusFinished, st.Inferences[2].Status)
}

func TestWarmKey_ValidationWithWarmKey(t *testing.T) {
	hosts := []*signing.Secp256k1Signer{
		testutil.MustGenerateKey(t), testutil.MustGenerateKey(t), testutil.MustGenerateKey(t),
		testutil.MustGenerateKey(t), testutil.MustGenerateKey(t),
	}
	warmSigner := testutil.MustGenerateKey(t)
	sm, user := newTestSM(t, hosts, 10000)

	// Start, confirm, finish with cold keys (executor = slot 1), then bind a
	// warm key for the validator slot 0 and validate with it.
	applyStartConfirmFinish(t, sm, user, hosts, 1)
	applyWarmKeyBind(t, sm, user, 0, warmSigner.Address(), 1)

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
	sm, user := newTestSM(t, hosts, 10000)
	applyWarmKeyBind(t, sm, user, 0, warmSigner.Address(), 1)
	before := sm.WarmKeyHistory()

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
	require.Equal(t, before, sm.WarmKeyHistory(), "reveal-seed must not touch the history")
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
	sm, user := newTestSM(t, hosts, 10000)

	var binds []*types.DevshardTx
	for i, ws := range warmSigners {
		binds = append(binds, testutil.WarmKeyBindTx(uint32(i), ws.Address(), 1))
	}
	nonce := sm.LatestNonce() + 1
	diff := testutil.SignDiff(t, user, "escrow-1", nonce, append(binds, txStart(&types.MsgStartInference{
		InferenceId: 1, PromptHash: []byte("prompt"), Model: "llama",
		InputLength: 100, MaxTokens: testutil.TestMaxTokens})))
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

func TestApplyLocal_ReplayOfBindsMatchesRoot(t *testing.T) {
	hosts := []*signing.Secp256k1Signer{testutil.MustGenerateKey(t), testutil.MustGenerateKey(t), testutil.MustGenerateKey(t)}
	warmSigner := testutil.MustGenerateKey(t)
	sm1, user := newTestSM(t, hosts, 10000)
	applyWarmKeyBind(t, sm1, user, 2, warmSigner.Address(), 1)
	applyStartConfirmWithWarmKey(t, sm1, user, hosts, warmSigner, 2, 2)
	root1, err := sm1.ComputeStateRoot()
	require.NoError(t, err)

	group := testutil.MakeGroup(hosts)
	config := testutil.DefaultConfig(len(hosts))
	verifier := signing.NewSecp256k1Verifier()
	sm2, err := NewStateMachine("escrow-1", config, group, 10000, user.Address(), verifier, testutil.MustMemoryStore(t, "escrow-1", user.Address(), config, group, 10000))
	require.NoError(t, err)
	_, err = sm2.ApplyLocal(1, []*types.DevshardTx{testutil.WarmKeyBindTx(2, warmSigner.Address(), 1)})
	require.NoError(t, err)
	_, err = sm2.ApplyLocal(2, []*types.DevshardTx{txStart(&types.MsgStartInference{
		InferenceId: 2, PromptHash: []byte("prompt"), Model: "llama",
		InputLength: 100, MaxTokens: testutil.TestMaxTokens})})
	require.NoError(t, err)
	execSig := testutil.SignExecutorReceipt(t, warmSigner, "escrow-1", 2, []byte("prompt"), "llama", 100, testutil.TestMaxTokens)
	_, err = sm2.ApplyLocal(3, []*types.DevshardTx{txConfirm(&types.MsgConfirmStart{InferenceId: 2, ExecutorSig: execSig})})
	require.NoError(t, err)

	root2, err := sm2.ComputeStateRoot()
	require.NoError(t, err)
	require.Equal(t, root1, root2, "state roots must match after replaying the binds")
}

func TestApplyDiff_Validation_Invalid_CostUnderflowGuard(t *testing.T) {
	// Set up a scenario where HostStats.Cost is 0 but ActualCost > 0.
	// The underflow guard should prevent unsigned subtraction wraparound.
	hosts := []*signing.Secp256k1Signer{
		testutil.MustGenerateKey(t), testutil.MustGenerateKey(t), testutil.MustGenerateKey(t),
		testutil.MustGenerateKey(t), testutil.MustGenerateKey(t),
	}
	sm, user := newTestSM(t, hosts, 10000)

	// Start, confirm, finish inference 1 (executor = slot 1).
	applyStartConfirmFinish(t, sm, user, hosts, 1)
	st := sm.SnapshotState()
	require.True(t, st.HostStats[1].Cost > 0)

	// Start, confirm, finish inference 4 (executor = slot 4).
	// This gives slot 4 some cost. We'll later invalidate inference 1 (slot 1)
	// but first manually zero slot 1's cost via a second invalidation cycle.
	// Instead, test directly: finish two inferences on same slot, invalidate
	// the second one that has cost > slot's remaining cost after first invalidation.

	// Inference 4 -> executor slot 4%5=4
	applyStartConfirmFinish(t, sm, user, hosts, 4)

	// Challenge inference 1 (executor slot 1).
	valMsg := &types.MsgValidation{InferenceId: 1, ValidatorSlot: 0, Valid: false, EscrowId: "escrow-1"}
	valMsg.ProposerSig = testutil.SignProposerTx(t, hosts[0], valMsg)
	nonce := sm.SnapshotState().LatestNonce + 1
	diff := testutil.SignDiff(t, user, "escrow-1", nonce, []*types.DevshardTx{txValidation(valMsg)})
	_, err := sm.ApplyDiff(diff)
	require.NoError(t, err)

	// Vote invalid to reach threshold (need >2 for 5 slots).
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

	// Inference 1 is now invalidated, cost was refunded from slot 1.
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

// TestPersistFirst_ObsDeferredUntilCommit pins the persist-first obs contract:
// a trial apply (ValidateDiff) writes no observability rows, and CommitValidated
// flushes them. Without deferral, obs would be written during validate (before
// persist) and again on apply.
func TestPersistFirst_ObsDeferredUntilCommit(t *testing.T) {
	hosts := []*signing.Secp256k1Signer{
		testutil.MustGenerateKey(t), testutil.MustGenerateKey(t), testutil.MustGenerateKey(t),
	}
	user := testutil.MustGenerateKey(t)
	group := testutil.MakeGroup(hosts)
	config := testutil.DefaultConfig(len(hosts))
	verifier := signing.NewSecp256k1Verifier()

	// User-side SM produces a correctly signed challenge diff (Valid:false vote
	// drives StatusChallenged, which triggers an obs write).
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

	// Host-side SM with a counting obs store.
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

// Builds before the floor created inferences below it, and those diffs are already in the recorded
// state root. Refusing them on replay cannot reproduce that root, only fail to start: production hit
// exactly this, with "replay nonce 1003: max_tokens below min_tokens floor: max_tokens 1, floor 64".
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

// The relaxation is for history alone. Creating new work below the floor stays refused, and the
// exemption must not survive the call that used it.
func TestApplyPersisted_DoesNotRelaxTheFloorForNewWork(t *testing.T) {
	hosts := []*signing.Secp256k1Signer{testutil.MustGenerateKey(t), testutil.MustGenerateKey(t)}
	sm, user := newTestSM(t, hosts, 10000)

	replayed, err := sm.ApplyLocalPersisted(1, []*types.DevshardTx{txStart(&types.MsgStartInference{
		InferenceId: 1, PromptHash: []byte("prompt"), Model: "llama",
		InputLength: 100, MaxTokens: 0,
	})})
	require.NoError(t, err)
	require.NotEmpty(t, replayed)

	// A peer's diff, arriving after the replay that relaxed the check.
	fromPeer := testutil.SignDiff(t, user, "escrow-1", 2, []*types.DevshardTx{txStart(&types.MsgStartInference{
		InferenceId: 2, PromptHash: []byte("prompt"), Model: "llama",
		InputLength: 100, MaxTokens: 0,
	})})
	_, err = sm.ApplyDiff(fromPeer)
	require.ErrorIs(t, err, types.ErrMaxTokensBelowFloor, "the exemption leaked past the replay that set it")

	// And composing our own new inference is refused the same way: the start is mandatory, so the
	// compose fails outright rather than dropping it and signing a diff without the work in it.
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
