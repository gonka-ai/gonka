package transport

import (
	"context"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	"devshard/host"
	"devshard/internal/testutil"
	"devshard/signing"
	"devshard/types"
)

func TestVerifyChallenge_FinishTxLeavesStarted(t *testing.T) {
	env := setupServerEnv(t)
	const inferenceID = uint64(1)
	start := testutil.SignDiff(t, env.userSigner, "escrow-1", 1, []*types.DevshardTx{testutil.StartTx(inferenceID)})
	execSig := testutil.SignExecutorReceipt(t, env.hostSigner, "escrow-1", inferenceID, testutil.TestPromptHash[:], "llama", 100, testutil.TestMaxTokens)
	confirm := testutil.SignDiff(t, env.userSigner, "escrow-1", 2, []*types.DevshardTx{
		{Tx: &types.DevshardTx_ConfirmStart{ConfirmStart: &types.MsgConfirmStart{
			InferenceId: inferenceID, ExecutorSig: execSig,
		}}},
	})
	finish := &types.MsgFinishInference{
		InferenceId:  inferenceID,
		ResponseHash: testutil.TestResponseHash, ServedHash: testutil.TestServedHash,
		InputTokens: 80, OutputTokens: 40,
		ExecutorSlot: 0,
		EscrowId:     "escrow-1",
	}
	finish.ProposerSig = testutil.SignProposerTx(t, env.hostSigner, finish)
	finishTx, err := proto.Marshal(&types.DevshardTx{Tx: &types.DevshardTx_FinishInference{FinishInference: finish}})
	require.NoError(t, err)

	diffs := make([]DiffJSON, 0, 2)
	for _, diff := range []types.Diff{start, confirm} {
		dj, err := DiffToJSON(diff)
		require.NoError(t, err)
		diffs = append(diffs, dj)
	}
	req := VerifyChallengeRequest{
		InferenceID: inferenceID,
		Kind:        types.ChallengeKind_CHALLENGE_KIND_EMPTY_CHUNK,
		Diffs:       diffs,
		FinishTx:    finishTx,
	}

	t.Run("kind not ready still leaves the record started", func(t *testing.T) {
		resp, err := env.server.ServeVerifyChallenge(context.Background(), req)
		require.NoError(t, err)
		require.Equal(t, host.ChallengeStatusReject, resp.Status)
		require.Equal(t, host.ChallengeCauseKindNotReady, resp.RejectCause)
		require.Nil(t, resp.Vote)
		assertStartedUnfinished(t, env, inferenceID)
	})

	t.Run("checker signs the finish hash", func(t *testing.T) {
		restore := host.SetChallengeChecker(types.ChallengeKind_CHALLENGE_KIND_EMPTY_CHUNK, func(*types.InferenceRecord, *types.VerifyChallengeEvidence, func(string) bool, int) (types.ChallengeFault, error) {
			return types.ChallengeFault_CHALLENGE_FAULT_STRIKE, nil
		})
		defer restore()
		resp, err := env.server.ServeVerifyChallenge(context.Background(), req)
		require.NoError(t, err)
		require.Equal(t, host.ChallengeStatusVote, resp.Status)
		require.NotNil(t, resp.Vote)
		content := &types.ChallengeVoteContent{
			EscrowId: "escrow-1", InferenceId: inferenceID,
			Kind: types.ChallengeKind_CHALLENGE_KIND_EMPTY_CHUNK, Fault: types.ChallengeFault_CHALLENGE_FAULT_STRIKE,
			ResponseHash: testutil.TestResponseHash,
		}
		data, err := types.CanonicalSignedBytes(content)
		require.NoError(t, err)
		recovered, err := signing.NewSecp256k1Verifier().RecoverAddress(data, resp.Vote.Signature)
		require.NoError(t, err)
		require.Equal(t, env.hostSigner.Address(), recovered)
		assertStartedUnfinished(t, env, inferenceID)
	})
}

func TestVerifyChallenge_ReturnsKeptVote(t *testing.T) {
	store := host.NewMemoryChallengeVoteStore()
	env := setupServerEnv(t, WithChallengeVoteStore(store))
	const inferenceID = uint64(1)
	start := testutil.SignDiff(t, env.userSigner, "escrow-1", 1, []*types.DevshardTx{testutil.StartTx(inferenceID)})
	execSig := testutil.SignExecutorReceipt(t, env.hostSigner, "escrow-1", inferenceID, testutil.TestPromptHash[:], "llama", 100, testutil.TestMaxTokens)
	confirm := testutil.SignDiff(t, env.userSigner, "escrow-1", 2, []*types.DevshardTx{
		{Tx: &types.DevshardTx_ConfirmStart{ConfirmStart: &types.MsgConfirmStart{
			InferenceId: inferenceID, ExecutorSig: execSig,
		}}},
	})
	finish := &types.MsgFinishInference{
		InferenceId:  inferenceID,
		ResponseHash: testutil.TestResponseHash, ServedHash: testutil.TestServedHash,
		InputTokens: 80, OutputTokens: 40,
		ExecutorSlot: 0,
		EscrowId:     "escrow-1",
	}
	finish.ProposerSig = testutil.SignProposerTx(t, env.hostSigner, finish)
	finishTx, err := proto.Marshal(&types.DevshardTx{Tx: &types.DevshardTx_FinishInference{FinishInference: finish}})
	require.NoError(t, err)
	diffs := make([]DiffJSON, 0, 2)
	for _, diff := range []types.Diff{start, confirm} {
		dj, err := DiffToJSON(diff)
		require.NoError(t, err)
		diffs = append(diffs, dj)
	}
	req := VerifyChallengeRequest{
		InferenceID: inferenceID,
		Kind:        types.ChallengeKind_CHALLENGE_KIND_EMPTY_CHUNK,
		Diffs:       diffs,
		FinishTx:    finishTx,
	}
	var checks atomic.Int32
	restore := host.SetChallengeChecker(types.ChallengeKind_CHALLENGE_KIND_EMPTY_CHUNK, func(*types.InferenceRecord, *types.VerifyChallengeEvidence, func(string) bool, int) (types.ChallengeFault, error) {
		checks.Add(1)
		return types.ChallengeFault_CHALLENGE_FAULT_STRIKE, nil
	})
	defer restore()

	first, err := env.server.ServeVerifyChallenge(context.Background(), req)
	require.NoError(t, err)
	require.Equal(t, host.ChallengeStatusVote, first.Status)
	require.NotNil(t, first.Vote)
	second, err := env.server.ServeVerifyChallenge(context.Background(), req)
	require.NoError(t, err)
	require.Equal(t, int32(1), checks.Load())
	require.True(t, proto.Equal(first.Vote, second.Vote))

	otherHash := append([]byte(nil), testutil.TestResponseHash...)
	otherHash[0] ^= 0xff
	otherFinish := &types.MsgFinishInference{
		InferenceId:  inferenceID,
		ResponseHash: otherHash, ServedHash: testutil.TestServedHash,
		InputTokens: 80, OutputTokens: 40,
		ExecutorSlot: 0,
		EscrowId:     "escrow-1",
	}
	otherFinish.ProposerSig = testutil.SignProposerTx(t, env.hostSigner, otherFinish)
	otherTx, err := proto.Marshal(&types.DevshardTx{Tx: &types.DevshardTx_FinishInference{FinishInference: otherFinish}})
	require.NoError(t, err)
	req.FinishTx = otherTx
	third, err := env.server.ServeVerifyChallenge(context.Background(), req)
	require.NoError(t, err)
	require.Equal(t, host.ChallengeStatusVote, third.Status)
	require.Equal(t, int32(2), checks.Load())
	require.False(t, proto.Equal(first.Vote, third.Vote))
}

func TestVerifyChallenge_StoredVoteRejectsWhenSealed(t *testing.T) {
	store := host.NewMemoryChallengeVoteStore()
	env := setupServerEnv(t, WithChallengeVoteStore(store))
	const inferenceID = uint64(1)
	start := testutil.SignDiff(t, env.userSigner, "escrow-1", 1, []*types.DevshardTx{testutil.StartTx(inferenceID)})
	execSig := testutil.SignExecutorReceipt(t, env.hostSigner, "escrow-1", inferenceID, testutil.TestPromptHash[:], "llama", 100, testutil.TestMaxTokens)
	confirm := testutil.SignDiff(t, env.userSigner, "escrow-1", 2, []*types.DevshardTx{
		{Tx: &types.DevshardTx_ConfirmStart{ConfirmStart: &types.MsgConfirmStart{
			InferenceId: inferenceID, ExecutorSig: execSig,
		}}},
	})
	finish := &types.MsgFinishInference{
		InferenceId:  inferenceID,
		ResponseHash: testutil.TestResponseHash, ServedHash: testutil.TestServedHash,
		InputTokens: 80, OutputTokens: 40,
		ExecutorSlot: 0,
		EscrowId:     "escrow-1",
	}
	finish.ProposerSig = testutil.SignProposerTx(t, env.hostSigner, finish)
	finishTx, err := proto.Marshal(&types.DevshardTx{Tx: &types.DevshardTx_FinishInference{FinishInference: finish}})
	require.NoError(t, err)
	diffs := make([]DiffJSON, 0, 2)
	for _, diff := range []types.Diff{start, confirm} {
		dj, err := DiffToJSON(diff)
		require.NoError(t, err)
		diffs = append(diffs, dj)
	}
	req := VerifyChallengeRequest{
		InferenceID: inferenceID,
		Kind:        types.ChallengeKind_CHALLENGE_KIND_EMPTY_CHUNK,
		Diffs:       diffs,
		FinishTx:    finishTx,
	}
	var checks atomic.Int32
	restore := host.SetChallengeChecker(types.ChallengeKind_CHALLENGE_KIND_EMPTY_CHUNK, func(*types.InferenceRecord, *types.VerifyChallengeEvidence, func(string) bool, int) (types.ChallengeFault, error) {
		checks.Add(1)
		return types.ChallengeFault_CHALLENGE_FAULT_STRIKE, nil
	})
	defer restore()

	first, err := env.server.ServeVerifyChallenge(context.Background(), req)
	require.NoError(t, err)
	require.Equal(t, host.ChallengeStatusVote, first.Status)
	require.NoError(t, env.sm.SealInference(inferenceID))
	require.True(t, env.server.host.InferenceSealed(inferenceID))

	second, err := env.server.ServeVerifyChallenge(context.Background(), req)
	require.NoError(t, err)
	require.Equal(t, host.ChallengeStatusReject, second.Status)
	require.Equal(t, host.ChallengeCauseSealed, second.RejectCause)
	require.Nil(t, second.Vote)
	require.Equal(t, int32(1), checks.Load())
	kept, ok, err := store.Get(context.Background(), "escrow-1", inferenceID, types.ChallengeKind_CHALLENGE_KIND_EMPTY_CHUNK, testutil.TestResponseHash)
	require.NoError(t, err)
	require.True(t, ok)
	require.True(t, proto.Equal(first.Vote, kept))
}

func assertStartedUnfinished(t *testing.T, env *serverTestEnv, inferenceID uint64) {
	t.Helper()
	got := env.server.host.SnapshotState().Inferences[inferenceID]
	require.NotNil(t, got)
	require.Equal(t, types.StatusStarted, got.Status)
	require.Empty(t, got.ResponseHash)
}
