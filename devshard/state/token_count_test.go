package state

import (
	"testing"

	"github.com/stretchr/testify/require"

	"devshard/internal/testutil"
	"devshard/signing"
	"devshard/types"
)

func TestVerifyTokenCount_EqualIsNone(t *testing.T) {
	signer := testSigner(t)
	tail := signedTail(t, signer, "escrow-1", 1, 10)
	fault, err := TokenCountFault(10, tail, "escrow-1", 1, allowSigner(signer), nil)
	require.NoError(t, err)
	require.Equal(t, types.ChallengeFault_CHALLENGE_FAULT_NONE, fault)
}

func TestVerifyTokenCount_MismatchBelow12IsNone(t *testing.T) {
	signer := testSigner(t)
	tail := signedTail(t, signer, "escrow-1", 1, 10)
	fault, err := TokenCountFault(11, tail, "escrow-1", 1, allowSigner(signer), nil)
	require.NoError(t, err)
	require.Equal(t, types.ChallengeFault_CHALLENGE_FAULT_NONE, fault)

	low := signedTail(t, signer, "escrow-1", 1, 10)
	fault, err = TokenCountFault(8, low, "escrow-1", 1, allowSigner(signer), nil)
	require.NoError(t, err)
	require.Equal(t, types.ChallengeFault_CHALLENGE_FAULT_NONE, fault)
}

func TestVerifyTokenCount_Ratio12IsStrike(t *testing.T) {
	signer := testSigner(t)
	tail := signedTail(t, signer, "escrow-1", 1, 10)
	fault, err := TokenCountFault(12, tail, "escrow-1", 1, allowSigner(signer), nil)
	require.NoError(t, err)
	require.Equal(t, types.ChallengeFault_CHALLENGE_FAULT_STRIKE, fault)

	below := signedTail(t, signer, "escrow-1", 1, 10)
	fault, err = TokenCountFault(11, below, "escrow-1", 1, allowSigner(signer), nil)
	require.NoError(t, err)
	require.Equal(t, types.ChallengeFault_CHALLENGE_FAULT_NONE, fault)

	exact := signedTail(t, signer, "escrow-1", 1, 5)
	fault, err = TokenCountFault(6, exact, "escrow-1", 1, allowSigner(signer), nil)
	require.NoError(t, err)
	require.Equal(t, types.ChallengeFault_CHALLENGE_FAULT_STRIKE, fault)
	require.True(t, types.TokenCountStrikes(^uint64(0), 1))
	require.False(t, types.TokenCountStrikes(1, ^uint64(0)))
	require.False(t, types.TokenCountStrikes(0, 0))
}

func TestVerifyTokenCount_BadSig(t *testing.T) {
	signer := testSigner(t)
	tail := signedTail(t, signer, "escrow-1", 1, 10)
	tail.Sig[0] ^= 0xff
	_, err := TokenCountFault(12, tail, "escrow-1", 1, allowSigner(signer), nil)
	require.Error(t, err)
}

func TestVerifyTokenCount_WrongInferenceId(t *testing.T) {
	signer := testSigner(t)
	tail := signedTail(t, signer, "escrow-1", 2, 10)
	_, err := TokenCountFault(12, tail, "escrow-1", 1, allowSigner(signer), nil)
	require.Error(t, err)
}

func TestVerifyTokenCount_NoExecutorDial(t *testing.T) {
	signer := testSigner(t)
	tail := signedTail(t, signer, "escrow-1", 1, 10)
	payload := &countingPayload{}
	fault, err := TokenCountFault(12, tail, "escrow-1", 1, allowSigner(signer), payload)
	require.NoError(t, err)
	require.Equal(t, types.ChallengeFault_CHALLENGE_FAULT_STRIKE, fault)
	require.Zero(t, payload.calls)
}

func TestApplyTokenCount_Cancels(t *testing.T) {
	hosts := errorTimeoutHosts(t)
	sm, user := newTestSM(t, hosts, 10000)
	slot, _ := applyFinishForChallenge(t, sm, user, hosts, 1)
	rec := sm.SnapshotState().Inferences[1]
	preBal := sm.SnapshotState().Balance
	tail := signedTail(t, hosts[slot], "escrow-1", 1, rec.OutputTokens/2)

	nonce := sm.SnapshotState().LatestNonce + 1
	_, err := sm.ApplyDiff(testutil.SignDiff(t, user, "escrow-1", nonce, []*types.DevshardTx{{
		Tx: &types.DevshardTx_TokenCount{TokenCount: &types.MsgTokenCount{
			InferenceId: 1, EscrowId: "escrow-1", Frame: tail,
		}},
	}}))
	require.NoError(t, err)

	st := sm.SnapshotState()
	require.Equal(t, types.StatusCancelled, st.Inferences[1].Status)
	require.Equal(t, preBal+rec.ActualCost, st.Balance)
	require.Equal(t, uint32(1), st.HostStats[slot].Cancelled)
	require.Zero(t, st.HostStats[slot].Invalid)
	require.Zero(t, st.HostStats[slot].Missed)
}

func TestApplyTokenCount_VoteIsRefused(t *testing.T) {
	hosts := errorTimeoutHosts(t)
	sm, user := newTestSM(t, hosts, 10000)
	applyFinishForChallenge(t, sm, user, hosts, 1)
	hash := sm.SnapshotState().Inferences[1].ResponseHash
	before := sm.SnapshotState()
	votes := challengeVotes(t, hosts, 1, types.ChallengeKind_CHALLENGE_KIND_TOKEN_COUNT, hash, []uint32{0, 2, 3})
	nonce := sm.SnapshotState().LatestNonce + 1
	_, err := sm.ApplyDiff(testutil.SignDiff(t, user, "escrow-1", nonce, []*types.DevshardTx{txChallenge(&types.MsgChallenge{
		InferenceId: 1,
		Kind:        types.ChallengeKind_CHALLENGE_KIND_TOKEN_COUNT,
		Votes:       votes,
	})}))
	require.ErrorIs(t, err, types.ErrUnsupportedChallengeKind)
	st := sm.SnapshotState()
	require.Equal(t, types.StatusFinished, st.Inferences[1].Status)
	require.Equal(t, before.Balance, st.Balance)
	require.Zero(t, st.HostStats[st.Inferences[1].ExecutorSlot].Cancelled)
}

func TestApplyTokenCount_BelowRatioRefused(t *testing.T) {
	hosts := errorTimeoutHosts(t)
	sm, user := newTestSM(t, hosts, 10000)
	slot, _ := applyFinishForChallenge(t, sm, user, hosts, 1)
	rec := sm.SnapshotState().Inferences[1]
	tail := signedTail(t, hosts[slot], "escrow-1", 1, rec.OutputTokens)
	nonce := sm.SnapshotState().LatestNonce + 1
	_, err := sm.ApplyDiff(testutil.SignDiff(t, user, "escrow-1", nonce, []*types.DevshardTx{{
		Tx: &types.DevshardTx_TokenCount{TokenCount: &types.MsgTokenCount{
			InferenceId: 1, EscrowId: "escrow-1", Frame: tail,
		}},
	}}))
	require.Error(t, err)
	require.Equal(t, types.StatusFinished, sm.SnapshotState().Inferences[1].Status)
}

type countingPayload struct {
	calls int
}

func (c *countingPayload) FetchPayload(uint64) ([]byte, error) {
	c.calls++
	return nil, nil
}

func signedTail(t *testing.T, signer signing.Signer, escrow string, inferenceID, tokenCount uint64) *types.ChatFrameEvidence {
	t.Helper()
	sum := []byte("tail-hash-tail-hash-tail-hash")
	preimage, err := types.CanonicalSignedBytes(&types.ChatFrameSignatureContent{
		EscrowId: escrow, InferenceId: inferenceID, ContentHash: sum, TokenCount: tokenCount, EndOfStream: true,
	})
	require.NoError(t, err)
	full, err := signer.Sign(preimage)
	require.NoError(t, err)
	sig, err := signing.CompactSignature(full)
	require.NoError(t, err)
	return &types.ChatFrameEvidence{
		EscrowId: escrow, InferenceId: inferenceID, ContentHash: sum,
		TokenCount: tokenCount, EndOfStream: true, Sig: sig,
	}
}

func TestVerifyTokenCount_IntermediateFrameIsRefused(t *testing.T) {
	signer := testSigner(t)
	mid := signCountedFrame(t, signer, "escrow-1", 1, []byte("tail-hash-tail-hash-tail-hash"), 10)
	_, err := TokenCountFault(12, mid, "escrow-1", 1, allowSigner(signer), nil)
	require.ErrorContains(t, err, "not the end of the stream")

	tail := signedTail(t, signer, "escrow-1", 1, 10)
	tail.EndOfStream = false
	_, err = TokenCountFault(12, tail, "escrow-1", 1, allowSigner(signer), nil)
	require.Error(t, err)
}
