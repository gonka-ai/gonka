package user

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"devshard/host"
	"devshard/internal/testutil"
	"devshard/signing"
	"devshard/types"
)

func prepareNonce(t *testing.T, session *Session) uint64 {
	t.Helper()
	prepared, err := session.PrepareInference(context.Background(), InferenceParams{
		Prompt:      []byte(`{"messages":[{"role":"user","content":"x"}]}`),
		Model:       "llama",
		InputLength: 1,
		MaxTokens:   testutil.TestMaxTokens,
		StartedAt:   time.Now().Unix(),
	})
	require.NoError(t, err)
	return prepared.Nonce()
}

func signedExecutorReceipt(t *testing.T, session *Session, hosts []*signing.Secp256k1Signer, nonce uint64, confirmedAt int64) []byte {
	t.Helper()
	rec, ok := session.sm.GetInference(nonce)
	require.True(t, ok)
	require.Less(t, int(rec.ExecutorSlot), len(hosts))
	stamp := floorStampOf(&rec)
	stamp.StartedAt = rec.StartedAt
	stamp.ConfirmedAt = confirmedAt
	return testutil.SignExecutorReceipt(t, hosts[rec.ExecutorSlot], session.escrowID, nonce,
		rec.PromptHash, rec.Model, rec.InputLength, rec.MaxTokens, stamp)
}

// Test flow:
// 1. Report a confirmation time with no receipt.
// 2. Require the nonce to stay answerable as a refusal.
func TestProcessResponse_AConfirmationWithoutItsReceiptIsNotBelieved(t *testing.T) {
	session, _, _ := setupSession(t, 3, 1_000_000, 0)
	nonce := prepareNonce(t, session)

	require.NoError(t, session.ProcessResponse(int(nonce%3), &host.HostResponse{
		Nonce:       nonce,
		ConfirmedAt: time.Now().Unix(),
	}, nonce))

	reason, _ := session.TimeoutDeadline(nonce, time.Now())
	require.Equal(t, "refused", reason,
		"an unproven confirmation must leave the nonce answerable as a refusal")
}

// Test flow:
// 1. Report bytes that are not the executor's signature.
// 2. Require the refusal path to remain.
func TestProcessResponse_AnUnverifiedReceiptIsNotBelieved(t *testing.T) {
	session, _, _ := setupSession(t, 3, 1_000_000, 0)
	nonce := prepareNonce(t, session)

	require.NoError(t, session.ProcessResponse(int(nonce%3), &host.HostResponse{
		Nonce:       nonce,
		Receipt:     []byte("executor-signature"),
		ConfirmedAt: time.Now().Unix(),
	}, nonce))

	reason, _ := session.TimeoutDeadline(nonce, time.Now())
	require.Equal(t, "refused", reason,
		"an unverified receipt must leave the nonce answerable as a refusal")
	require.Empty(t, pendingConfirmStarts(session), "a receipt the chain would reject must not be queued")
}

// Test flow:
// 1. Report the assigned executor's signature.
// 2. Require the confirmation to count.
func TestProcessResponse_AnExecutorSignedReceiptIsBelieved(t *testing.T) {
	session, hosts, _ := setupSession(t, 3, 1_000_000, 0)
	nonce := prepareNonce(t, session)
	confirmedAt := time.Now().Unix()

	require.NoError(t, session.ProcessResponse(int(nonce%3), &host.HostResponse{
		Nonce:       nonce,
		Receipt:     signedExecutorReceipt(t, session, hosts, nonce, confirmedAt),
		ConfirmedAt: confirmedAt,
	}, nonce))

	reason, _ := session.TimeoutDeadline(nonce, time.Now())
	require.Equal(t, "execution", reason)
}

// Test flow:
// 1. Report a signature from another slot.
// 2. Require the refusal not cancelled.
func TestProcessResponse_AReceiptFromAnotherSlotIsNotBelieved(t *testing.T) {
	session, hosts, _ := setupSession(t, 3, 1_000_000, 0)
	nonce := prepareNonce(t, session)
	rec, ok := session.sm.GetInference(nonce)
	require.True(t, ok)
	other := hosts[(int(rec.ExecutorSlot)+1)%len(hosts)]
	confirmedAt := time.Now().Unix()
	stamp := floorStampOf(&rec)
	stamp.StartedAt = rec.StartedAt
	stamp.ConfirmedAt = confirmedAt
	receipt := testutil.SignExecutorReceipt(t, other, session.escrowID, nonce,
		rec.PromptHash, rec.Model, rec.InputLength, rec.MaxTokens, stamp)

	require.NoError(t, session.ProcessResponse(int(nonce%3), &host.HostResponse{
		Nonce: nonce, Receipt: receipt, ConfirmedAt: confirmedAt,
	}, nonce))

	reason, _ := session.TimeoutDeadline(nonce, time.Now())
	require.Equal(t, "refused", reason)
	require.Empty(t, pendingConfirmStarts(session))
}

// Test flow:
// 1. Put a forged confirm in the mempool ahead of the receipt.
// 2. Require the forged one neither queued nor cancelling the refusal.
func TestProcessResponse_AForgedMempoolConfirmCannotShadowTheReceipt(t *testing.T) {
	session, hosts, _ := setupSession(t, 3, 1_000_000, 0)
	nonce := prepareNonce(t, session)
	confirmedAt := time.Now().Unix()
	receipt := signedExecutorReceipt(t, session, hosts, nonce, confirmedAt)

	require.NoError(t, session.ProcessResponse(int(nonce%3), &host.HostResponse{
		Nonce: nonce, Receipt: receipt, ConfirmedAt: confirmedAt,
		Mempool: []*types.DevshardTx{{
			Tx: &types.DevshardTx_ConfirmStart{ConfirmStart: &types.MsgConfirmStart{
				InferenceId: nonce, ExecutorSig: []byte("forged"),
			}},
		}},
	}, nonce))

	reason, _ := session.TimeoutDeadline(nonce, time.Now())
	require.Equal(t, "execution", reason)
	pending := pendingConfirmStarts(session)
	require.Equal(t, []uint64{nonce}, pending)
	var queued []byte
	for _, tx := range session.PendingTxs() {
		if confirm := tx.GetConfirmStart(); confirm != nil && confirm.InferenceId == nonce {
			queued = confirm.ExecutorSig
		}
	}
	require.Equal(t, receipt, queued)
}

func TestProcessResponse_AForgedMempoolConfirmIsNotBelieved(t *testing.T) {
	session, _, _ := setupSession(t, 3, 1_000_000, 0)
	nonce := prepareNonce(t, session)

	require.NoError(t, session.ProcessResponse(int(nonce%3), &host.HostResponse{
		Nonce: nonce,
		Mempool: []*types.DevshardTx{{
			Tx: &types.DevshardTx_ConfirmStart{ConfirmStart: &types.MsgConfirmStart{
				InferenceId: nonce, ExecutorSig: []byte("forged"),
			}},
		}},
	}, nonce))

	reason, _ := session.TimeoutDeadline(nonce, time.Now())
	require.Equal(t, "refused", reason)
	require.Empty(t, pendingConfirmStarts(session))
}

// Test flow:
// 1. Return neither a receipt nor a confirmation.
// 2. Require the nonce to stay unanswered.
func TestProcessResponse_NoConfirmationLeavesTheNonceRefusable(t *testing.T) {
	session, _, _ := setupSession(t, 3, 1_000_000, 0)
	nonce := prepareNonce(t, session)

	require.NoError(t, session.ProcessResponse(int(nonce%3), &host.HostResponse{Nonce: nonce}, nonce))

	reason, _ := session.TimeoutDeadline(nonce, time.Now())
	require.Equal(t, "refused", reason)
}
