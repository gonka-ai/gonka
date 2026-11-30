package state

import (
	"testing"

	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/encoding/protowire"

	"devshard/internal/testutil"
	"devshard/signing"
	"devshard/types"
)

func txPay(id uint64) *types.DevshardTx {
	return &types.DevshardTx{Tx: &types.DevshardTx_PayValidation{PayValidation: &types.MsgPayValidation{
		InferenceId: id,
		EscrowId:    "escrow-1",
	}}}
}

func finishTokens(t *testing.T, sm *StateMachine, user *signing.Secp256k1Signer, hosts []*signing.Secp256k1Signer, id, in, out uint64) uint32 {
	t.Helper()
	slot := applyStartConfirm(t, sm, user, hosts, id)
	finish := signedFinish(t, hosts, id, slot, in, out, testutil.TestResponseHash)
	nonce := sm.SnapshotState().LatestNonce + 1
	_, err := sm.ApplyDiff(testutil.SignDiff(t, user, "escrow-1", nonce, []*types.DevshardTx{txFinish(finish)}))
	require.NoError(t, err)
	return slot
}

func applyPay(t *testing.T, sm *StateMachine, user *signing.Secp256k1Signer, id uint64) error {
	t.Helper()
	nonce := sm.SnapshotState().LatestNonce + 1
	_, err := sm.ApplyDiff(testutil.SignDiff(t, user, "escrow-1", nonce, []*types.DevshardTx{txPay(id)}))
	return err
}

func applySignedValidation(t *testing.T, sm *StateMachine, user *signing.Secp256k1Signer, hosts []*signing.Secp256k1Signer, id uint64, slot uint32, valid bool) error {
	t.Helper()
	msg := &types.MsgValidation{InferenceId: id, ValidatorSlot: slot, Valid: valid, EscrowId: "escrow-1"}
	msg.ProposerSig = testutil.SignProposerTx(t, hosts[slot], msg)
	nonce := sm.SnapshotState().LatestNonce + 1
	_, err := sm.ApplyDiff(testutil.SignDiff(t, user, "escrow-1", nonce, []*types.DevshardTx{txValidation(msg)}))
	return err
}

func applySignedVote(t *testing.T, sm *StateMachine, user *signing.Secp256k1Signer, hosts []*signing.Secp256k1Signer, id uint64, slot uint32, valid bool) error {
	t.Helper()
	msg := &types.MsgValidationVote{InferenceId: id, VoterSlot: slot, VoteValid: valid, EscrowId: "escrow-1"}
	msg.ProposerSig = testutil.SignProposerTx(t, hosts[slot], msg)
	nonce := sm.SnapshotState().LatestNonce + 1
	_, err := sm.ApplyDiff(testutil.SignDiff(t, user, "escrow-1", nonce, []*types.DevshardTx{txVote(msg)}))
	return err
}

func settleActive(t *testing.T, sm *StateMachine, user *signing.Secp256k1Signer) {
	t.Helper()
	nonce := sm.SnapshotState().LatestNonce + 1
	_, err := sm.ApplyDiff(testutil.SignDiff(t, user, "escrow-1", nonce, []*types.DevshardTx{txFinalize()}))
	require.NoError(t, err)
	deadline := nonce + uint64(len(sm.SnapshotState().Group))
	for n := nonce + 1; n <= deadline; n++ {
		_, err = sm.ApplyDiff(testutil.SignDiff(t, user, "escrow-1", n, nil))
		require.NoError(t, err)
	}
	require.Equal(t, types.PhaseSettlement, sm.Phase())
}

func protoWireHasField(data []byte, want protowire.Number) bool {
	for len(data) > 0 {
		num, typ, n := protowire.ConsumeTag(data)
		if n < 0 {
			return false
		}
		data = data[n:]
		n = protowire.ConsumeFieldValue(num, typ, data)
		if n < 0 {
			return false
		}
		if num == want {
			return true
		}
		data = data[n:]
	}
	return false
}

func TestPayValidation_FreezesEighth(t *testing.T) {
	hosts := errorTimeoutHosts(t)
	sm, user := newTestSM(t, hosts, 10000)
	const in, out = 80, 41
	finishTokens(t, sm, user, hosts, 1, in, out)
	price := sm.Config().TokenPrice
	want := (in + out) * price / ValidationPrefillDivisor
	require.Equal(t, uint64(15), want)

	before := sm.Balance()
	require.NoError(t, applyPay(t, sm, user, 1))
	rec := sm.SnapshotState().Inferences[1]
	require.Equal(t, want, rec.ValidationReserved)
	require.True(t, rec.ValidationAccounted)
	require.Equal(t, before-want, sm.Balance())
}

func TestPayValidation_InsufficientBalance(t *testing.T) {
	hosts := errorTimeoutHosts(t)
	const reserved = 100 + testutil.TestMaxTokens
	sm, user := newTestSM(t, hosts, reserved)
	finishTokens(t, sm, user, hosts, 1, 100, testutil.TestMaxTokens)
	require.Equal(t, uint64(0), sm.Balance())
	rec := sm.SnapshotState().Inferences[1]
	require.NotZero(t, (rec.InputTokens+rec.OutputTokens)/ValidationPrefillDivisor)

	err := applyPay(t, sm, user, 1)
	require.ErrorIs(t, err, types.ErrInsufficientBalance)
	rec = sm.SnapshotState().Inferences[1]
	require.Zero(t, rec.ValidationReserved)
	require.False(t, rec.ValidationAccounted)
	require.Equal(t, uint64(0), sm.Balance())
}

func TestPayValidation_SecondTxRefused(t *testing.T) {
	hosts := errorTimeoutHosts(t)
	sm, user := newTestSM(t, hosts, 10000)
	finishTokens(t, sm, user, hosts, 1, 80, 40)
	require.NoError(t, applyPay(t, sm, user, 1))
	balance := sm.Balance()
	reserved := sm.SnapshotState().Inferences[1].ValidationReserved

	err := applyPay(t, sm, user, 1)
	require.Error(t, err)
	require.Equal(t, balance, sm.Balance())
	require.Equal(t, reserved, sm.SnapshotState().Inferences[1].ValidationReserved)
}

func TestPayValidation_ZeroTokensRefused(t *testing.T) {
	hosts := errorTimeoutHosts(t)
	sm, user := newTestSM(t, hosts, 10000)
	finishTokens(t, sm, user, hosts, 1, 0, 0)
	balance := sm.Balance()

	err := applyPay(t, sm, user, 1)
	require.Error(t, err)
	rec := sm.SnapshotState().Inferences[1]
	require.Zero(t, rec.ValidationReserved)
	require.False(t, rec.ValidationAccounted)
	require.Equal(t, balance, sm.Balance())
}

func TestPayValidation_SettleBarrier(t *testing.T) {
	hosts := []*signing.Secp256k1Signer{
		testutil.MustGenerateKey(t), testutil.MustGenerateKey(t), testutil.MustGenerateKey(t),
	}
	sm, user := newTestSM(t, hosts, 10000)
	finishTokens(t, sm, user, hosts, 1, 80, 40)
	nonce := sm.SnapshotState().LatestNonce + 1
	_, err := sm.ApplyDiff(testutil.SignDiff(t, user, "escrow-1", nonce, []*types.DevshardTx{txFinalize()}))
	require.NoError(t, err)
	require.Equal(t, types.PhaseFinalizing, sm.Phase())
	balance := sm.Balance()

	err = applyPay(t, sm, user, 1)
	require.ErrorIs(t, err, types.ErrSessionFinalizing)
	rec := sm.SnapshotState().Inferences[1]
	require.Zero(t, rec.ValidationReserved)
	require.False(t, rec.ValidationAccounted)
	require.Equal(t, balance, sm.Balance())
}

func TestPayValidation_CleanPassPaysOneHost(t *testing.T) {
	hosts := errorTimeoutHosts(t)
	sm, user := newTestSM(t, hosts, 10000)
	executor := finishTokens(t, sm, user, hosts, 1, 80, 40)
	require.NoError(t, applyPay(t, sm, user, 1))
	v := sm.SnapshotState().Inferences[1].ValidationReserved
	executorCost := sm.SnapshotState().HostStats[executor].Cost
	const validator uint32 = 0
	require.NotEqual(t, executor, validator)

	require.NoError(t, applySignedValidation(t, sm, user, hosts, 1, validator, true))
	st := sm.SnapshotState()
	require.Equal(t, types.StatusFinished, st.Inferences[1].Status)
	require.Zero(t, st.Inferences[1].ValidationReserved)
	require.True(t, st.Inferences[1].ValidationAccounted)
	require.Equal(t, executorCost, st.HostStats[executor].Cost)
	require.Equal(t, v, st.HostStats[validator].Cost)
}

func TestPayValidation_InvalidationRefundsInferenceAndSplitsFee(t *testing.T) {
	hosts := []*signing.Secp256k1Signer{
		testutil.MustGenerateKey(t), testutil.MustGenerateKey(t), testutil.MustGenerateKey(t),
	}
	sm, user := newTestSM(t, hosts, 10000)
	require.Equal(t, uint32(1), sm.Config().VoteThreshold)
	executor := finishTokens(t, sm, user, hosts, 1, 80, 40)
	require.NoError(t, applyPay(t, sm, user, 1))
	v := sm.SnapshotState().Inferences[1].ValidationReserved
	actual := sm.SnapshotState().Inferences[1].ActualCost
	require.NoError(t, applySignedValidation(t, sm, user, hosts, 1, 0, false))
	require.Equal(t, types.StatusChallenged, sm.SnapshotState().Inferences[1].Status)
	require.Equal(t, v, sm.SnapshotState().Inferences[1].ValidationReserved)
	before := sm.Balance()
	executorCost := sm.SnapshotState().HostStats[executor].Cost

	require.NoError(t, applySignedValidation(t, sm, user, hosts, 1, 2, false))
	st := sm.SnapshotState()
	require.Equal(t, types.StatusInvalidated, st.Inferences[1].Status)
	require.Zero(t, st.Inferences[1].ValidationReserved)
	const n = 2
	share := v / n
	require.Equal(t, share, st.HostStats[0].Cost)
	require.Equal(t, share, st.HostStats[2].Cost)
	require.Equal(t, executorCost-actual, st.HostStats[executor].Cost)
	require.Equal(t, before+actual+(v%n), sm.Balance())
}

func TestPayValidation_ChallengeValidatedSplitsFee(t *testing.T) {
	hosts := errorTimeoutHosts(t)
	sm, user := newTestSM(t, hosts, 10000)
	require.Equal(t, uint32(2), sm.Config().VoteThreshold)
	executor := finishTokens(t, sm, user, hosts, 1, 80, 40)
	require.NoError(t, applyPay(t, sm, user, 1))
	v := sm.SnapshotState().Inferences[1].ValidationReserved
	executorCost := sm.SnapshotState().HostStats[executor].Cost
	require.NoError(t, applySignedValidation(t, sm, user, hosts, 1, 0, false))
	require.NoError(t, applySignedVote(t, sm, user, hosts, 1, 2, true))
	require.NoError(t, applySignedVote(t, sm, user, hosts, 1, 3, true))
	require.Equal(t, types.StatusChallenged, sm.SnapshotState().Inferences[1].Status)
	before := sm.Balance()

	require.NoError(t, applySignedVote(t, sm, user, hosts, 1, 4, true))
	st := sm.SnapshotState()
	require.Equal(t, types.StatusValidated, st.Inferences[1].Status)
	require.Zero(t, st.Inferences[1].ValidationReserved)
	require.Equal(t, executorCost, st.HostStats[executor].Cost)
	const n = 4
	share := v / n
	for _, slot := range []uint32{0, 2, 3, 4} {
		require.Equal(t, share, st.HostStats[slot].Cost, "slot %d", slot)
	}
	require.Equal(t, before+(v%n), sm.Balance())
}

func TestPayValidation_ShareIsPerAddress(t *testing.T) {
	signers := []*signing.Secp256k1Signer{
		testutil.MustGenerateKey(t), testutil.MustGenerateKey(t), testutil.MustGenerateKey(t),
	}
	user := testutil.MustGenerateKey(t)
	group := testutil.MakeMultiSlotGroup(signers, []int{1, 1, 2})
	config := testutil.DefaultConfig(len(group))
	verifier := signing.NewSecp256k1Verifier()
	sm, err := NewStateMachine("escrow-1", config, group, 10000, user.Address(), verifier, testutil.MustMemoryStore(t, "escrow-1", user.Address(), config, group, 10000))
	require.NoError(t, err)
	require.Equal(t, uint32(2), sm.Config().VoteThreshold)

	applyStartConfirmFinishMultiSlot(t, sm, user, signers, group, 1)
	require.Equal(t, uint32(1), sm.SnapshotState().Inferences[1].ExecutorSlot)
	require.NoError(t, applyPay(t, sm, user, 1))
	v := sm.SnapshotState().Inferences[1].ValidationReserved

	val := &types.MsgValidation{InferenceId: 1, ValidatorSlot: 0, Valid: false, EscrowId: "escrow-1"}
	val.ProposerSig = testutil.SignProposerTx(t, signers[0], val)
	nonce := sm.SnapshotState().LatestNonce + 1
	_, err = sm.ApplyDiff(testutil.SignDiff(t, user, "escrow-1", nonce, []*types.DevshardTx{txValidation(val)}))
	require.NoError(t, err)

	before := sm.Balance()
	actual := sm.SnapshotState().Inferences[1].ActualCost
	vote := &types.MsgValidationVote{InferenceId: 1, VoterSlot: 3, VoteValid: false, EscrowId: "escrow-1"}
	vote.ProposerSig = testutil.SignProposerTx(t, signers[2], vote)
	nonce = sm.SnapshotState().LatestNonce + 1
	_, err = sm.ApplyDiff(testutil.SignDiff(t, user, "escrow-1", nonce, []*types.DevshardTx{txVote(vote)}))
	require.NoError(t, err)

	st := sm.SnapshotState()
	require.Equal(t, types.StatusInvalidated, st.Inferences[1].Status)
	require.Equal(t, uint32(3), st.Inferences[1].VotesInvalid)
	share := v / 2
	require.Equal(t, share, st.HostStats[0].Cost)
	require.Equal(t, share, st.HostStats[2].Cost)
	require.Zero(t, st.HostStats[3].Cost)
	require.Zero(t, st.Inferences[1].ValidationReserved)
	require.Equal(t, before+actual+(v%2), sm.Balance())
}

func TestPayValidation_UnresolvedReturnsFreeze(t *testing.T) {
	t.Run("settle finished", func(t *testing.T) {
		hosts := []*signing.Secp256k1Signer{
			testutil.MustGenerateKey(t), testutil.MustGenerateKey(t), testutil.MustGenerateKey(t),
		}
		sm, user := newTestSM(t, hosts, 10000)
		finishTokens(t, sm, user, hosts, 1, 80, 40)
		require.NoError(t, applyPay(t, sm, user, 1))
		v := sm.SnapshotState().Inferences[1].ValidationReserved
		before := sm.Balance()
		settleActive(t, sm, user)
		require.Equal(t, before+v, sm.Balance())
		_, live := sm.SnapshotState().Inferences[1]
		require.False(t, live)
	})

	t.Run("settle challenged", func(t *testing.T) {
		hosts := []*signing.Secp256k1Signer{
			testutil.MustGenerateKey(t), testutil.MustGenerateKey(t), testutil.MustGenerateKey(t),
		}
		sm, user := newTestSM(t, hosts, 10000)
		finishTokens(t, sm, user, hosts, 1, 80, 40)
		require.NoError(t, applyPay(t, sm, user, 1))
		require.NoError(t, applySignedValidation(t, sm, user, hosts, 1, 0, false))
		require.Equal(t, types.StatusChallenged, sm.SnapshotState().Inferences[1].Status)
		v := sm.SnapshotState().Inferences[1].ValidationReserved
		before := sm.Balance()
		executorCost := sm.SnapshotState().HostStats[1].Cost
		settleActive(t, sm, user)
		require.Equal(t, before+v, sm.Balance())
		require.Equal(t, executorCost, sm.SnapshotState().HostStats[1].Cost)
		_, live := sm.SnapshotState().Inferences[1]
		require.False(t, live)
	})

	t.Run("seal finished", func(t *testing.T) {
		hosts := errorTimeoutHosts(t)
		sm, user := newTestSM(t, hosts, 10000)
		finishTokens(t, sm, user, hosts, 1, 80, 40)
		require.NoError(t, applyPay(t, sm, user, 1))
		v := sm.SnapshotState().Inferences[1].ValidationReserved
		before := sm.Balance()
		require.NoError(t, sm.SealInference(1))
		require.Equal(t, before+v, sm.Balance())
		_, live := sm.SnapshotState().Inferences[1]
		require.False(t, live)
	})
}

func TestPayValidation_ZeroFieldHashUnchanged(t *testing.T) {
	hosts := errorTimeoutHosts(t)
	sm, user := newTestSM(t, hosts, 10000)
	finishTokens(t, sm, user, hosts, 1, 80, 40)
	rec := sm.SnapshotState().Inferences[1]
	require.Zero(t, rec.ValidationReserved)
	require.False(t, rec.ValidationAccounted)

	unpaid, err := marshalInferenceEntry(1, rec)
	require.NoError(t, err)
	require.False(t, protoWireHasField(unpaid, 24))
	require.False(t, protoWireHasField(unpaid, 25))

	again, err := marshalInferenceEntry(1, rec)
	require.NoError(t, err)
	require.Equal(t, unpaid, again)

	rec.ValidationReserved = 1
	paid, err := marshalInferenceEntry(1, rec)
	require.NoError(t, err)
	require.NotEqual(t, unpaid, paid)
	require.True(t, protoWireHasField(paid, 24))
}

func TestPayValidation_NoPayTxMovesNoBalance(t *testing.T) {
	hosts := errorTimeoutHosts(t)
	sm, user := newTestSM(t, hosts, 10000)
	finishTokens(t, sm, user, hosts, 1, 80, 40)
	before := sm.SnapshotState()
	require.NoError(t, applySignedValidation(t, sm, user, hosts, 1, 0, true))
	after := sm.SnapshotState()
	require.Equal(t, before.Balance, after.Balance)
	require.Zero(t, after.Inferences[1].ValidationReserved)
	require.False(t, after.Inferences[1].ValidationAccounted)
	for slot, hs := range after.HostStats {
		require.Equal(t, before.HostStats[slot].Cost, hs.Cost, "slot %d", slot)
	}
}
