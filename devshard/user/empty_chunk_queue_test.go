package user

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"devshard/host"
	"devshard/internal/testutil"
	"devshard/signing"
	"devshard/types"
)

func TestQueueEmptyChunk_SecondSnapshotDoesNotDuplicate(t *testing.T) {
	session, hosts, _ := setupSession(t, 3, 100000, 10)
	params := InferenceParams{
		Model: "llama", Prompt: testutil.TestPrompt,
		InputLength: 100, MaxTokens: testutil.TestMaxTokens, StartedAt: 1000,
	}
	nonce, execIdx := startConfirmForErrorMiss(t, session, hosts, params)
	rec, ok := session.StateMachine().GetInference(nonce)
	require.True(t, ok)
	first := emptyStrikeSpan(t, hosts[execIdx], "escrow-1", nonce, rec.PromptHash, "data: {\"choices\":[{\"delta\":{}}]}\n\n")
	second := emptyStrikeSpan(t, hosts[execIdx], "escrow-1", nonce, rec.PromptHash, "data: {\"choices\":[{\"delta\":{\"content\":\"\"}}]}\n\n")

	require.True(t, session.QueueEmptyChunk(execIdx, nonce, first))
	require.True(t, session.QueueEmptyChunk(execIdx, nonce, second))
	require.Equal(t, 1, pendingEmptyChunks(session, nonce))
	var queued []byte
	for _, tx := range session.PendingTxs() {
		if tx.GetEmptyChunk().GetInferenceId() == nonce {
			queued = tx.GetEmptyChunk().GetSpan().GetSpanBytes()
		}
	}
	require.Equal(t, first.SpanBytes, queued)

	require.NoError(t, session.SendPendingDiff(context.Background()))
	got, ok := session.StateMachine().GetInference(nonce)
	require.True(t, ok)
	require.Equal(t, types.StatusInvalidated, got.Status)
	require.False(t, session.QueueEmptyChunk(execIdx, nonce, first))
	require.Zero(t, pendingEmptyChunks(session, nonce))
}

func TestQueueEmptyChunk_AppliedKeyIsNotQueuedAgain(t *testing.T) {
	session, hosts, _ := setupSession(t, 3, 100000, 10)
	params := InferenceParams{
		Model: "llama", Prompt: testutil.TestPrompt,
		InputLength: 100, MaxTokens: testutil.TestMaxTokens, StartedAt: 1000,
	}
	nonce, execIdx := startConfirmForErrorMiss(t, session, hosts, params)
	rec, ok := session.StateMachine().GetInference(nonce)
	require.True(t, ok)
	span := emptyStrikeSpan(t, hosts[execIdx], "escrow-1", nonce, rec.PromptHash, "data: {\"choices\":[{\"delta\":{}}]}\n\n")

	session.mu.Lock()
	session.appliedTxKeys[devshardTxKey(&types.DevshardTx{Tx: &types.DevshardTx_EmptyChunk{EmptyChunk: &types.MsgEmptyChunk{InferenceId: nonce}}})] = struct{}{}
	session.mu.Unlock()

	require.False(t, session.QueueEmptyChunk(execIdx, nonce, span))
	require.Zero(t, pendingEmptyChunks(session, nonce))
	require.Equal(t, types.StatusStarted, session.StateMachine().SnapshotState().Inferences[nonce].Status)
}

func TestRestoreEmptyChunks_ReopenedStoreQueuesOne(t *testing.T) {
	session, hosts, _ := setupSession(t, 3, 100000, 10)
	params := InferenceParams{
		Model: "llama", Prompt: testutil.TestPrompt,
		InputLength: 100, MaxTokens: testutil.TestMaxTokens, StartedAt: 1000,
	}
	nonce, execIdx := startConfirmForErrorMiss(t, session, hosts, params)
	rec, ok := session.StateMachine().GetInference(nonce)
	require.True(t, ok)
	span := emptyStrikeSpan(t, hosts[execIdx], "escrow-1", nonce, rec.PromptHash, "data: {\"choices\":[{\"delta\":{}}]}\n\n")

	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "evidence.db")
	store, err := host.NewSQLiteChallengeEvidenceStore(path)
	require.NoError(t, err)
	require.NoError(t, store.Apply(ctx, "escrow-1", nonce, hosts[execIdx].Address(), host.ChatEvidenceSnapshot{
		Violations: []*types.ChatFrameSpanEvidence{span, span},
	}))
	require.NoError(t, store.Close())

	reopened, err := host.NewSQLiteChallengeEvidenceStore(path)
	require.NoError(t, err)
	t.Cleanup(func() { _ = reopened.Close() })
	rows, err := reopened.Live(ctx, "escrow-1")
	require.NoError(t, err)
	require.Len(t, rows, 1)

	session.RestoreEmptyChunks(rows)
	session.RestoreEmptyChunks(rows)
	require.Equal(t, 1, pendingEmptyChunks(session, nonce))

	require.NoError(t, session.SendPendingDiff(ctx))
	got, ok := session.StateMachine().GetInference(nonce)
	require.True(t, ok)
	require.Equal(t, types.StatusInvalidated, got.Status)

	dropPendingProofs(session)
	session.RestoreEmptyChunks(rows)
	require.Zero(t, pendingEmptyChunks(session, nonce))
}

func TestAdmitExtra_DuplicateSignedError(t *testing.T) {
	session, _, _ := setupSession(t, 3, 100000, 10)
	tx := &types.DevshardTx{Tx: &types.DevshardTx_SignedError{SignedError: &types.MsgSignedError{InferenceId: 1}}}
	session.mu.Lock()
	candidates := session.admitExtraLocked(nil, tx)
	candidates = session.admitExtraLocked(candidates, tx)
	session.mu.Unlock()
	require.Len(t, candidates, 1)

	session.mu.Lock()
	session.appliedTxKeys["signed_error:1"] = struct{}{}
	again := session.admitExtraLocked(nil, tx)
	session.mu.Unlock()
	require.Empty(t, again)
}

func emptyStrikeSpan(t *testing.T, signer *signing.Secp256k1Signer, escrow string, inferenceID uint64, prompt []byte, body string) *types.ChatFrameSpanEvidence {
	t.Helper()
	raw := []byte(body)
	return &types.ChatFrameSpanEvidence{
		SpanBytes:   raw,
		ChunkHashes: [][]byte{types.ChatFrameChunkHash(raw, 0)},
		Cur:         signChatPrefix(t, signer, escrow, inferenceID, prompt, raw),
	}
}

func pendingEmptyChunks(s *Session, id uint64) int {
	n := 0
	for _, tx := range s.PendingTxs() {
		if tx.GetEmptyChunk().GetInferenceId() == id {
			n++
		}
	}
	return n
}

func dropPendingProofs(s *Session) {
	s.mu.Lock()
	s.pendingTxs = nil
	clear(s.pendingTxKeys)
	clear(s.strikeWithholdIDs)
	s.mu.Unlock()
}
