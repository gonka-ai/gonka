package user

import (
	"testing"

	"github.com/stretchr/testify/require"

	"devshard/internal/testutil"
	"devshard/types"
)

func TestPayValidation_RequestValidationQueues(t *testing.T) {
	session, hosts, user := setupSession(t, 3, 100000, 10)
	sm := session.StateMachine()
	require.False(t, session.RequestValidation(1))

	nonce := sm.LatestNonce() + 1
	_, err := sm.ApplyDiff(testutil.SignDiff(t, user, "escrow-1", nonce, []*types.DevshardTx{{
		Tx: &types.DevshardTx_StartInference{StartInference: &types.MsgStartInference{
			InferenceId: 1, PromptHash: []byte("prompt"), Model: "llama",
			InputLength: 100, MaxTokens: testutil.TestMaxTokens,
		}},
	}}))
	require.NoError(t, err)
	require.False(t, session.RequestValidation(1))

	execSig := testutil.SignExecutorReceipt(t, hosts[1], "escrow-1", 1, []byte("prompt"), "llama", 100, testutil.TestMaxTokens)
	nonce++
	_, err = sm.ApplyDiff(testutil.SignDiff(t, user, "escrow-1", nonce, []*types.DevshardTx{{
		Tx: &types.DevshardTx_ConfirmStart{ConfirmStart: &types.MsgConfirmStart{
			InferenceId: 1, ExecutorSig: execSig,
		}},
	}}))
	require.NoError(t, err)

	finish := &types.MsgFinishInference{
		InferenceId: 1, ResponseHash: testutil.TestResponseHash, ServedHash: testutil.TestServedHash,
		InputTokens: 80, OutputTokens: 40, ExecutorSlot: 1, EscrowId: "escrow-1",
	}
	finish.ProposerSig = testutil.SignProposerTx(t, hosts[1], finish)
	nonce++
	_, err = sm.ApplyDiff(testutil.SignDiff(t, user, "escrow-1", nonce, []*types.DevshardTx{{
		Tx: &types.DevshardTx_FinishInference{FinishInference: finish},
	}}))
	require.NoError(t, err)
	require.Empty(t, session.PendingTxs())

	require.False(t, session.RequestValidation(1))
	require.Empty(t, session.PendingTxs())
}
