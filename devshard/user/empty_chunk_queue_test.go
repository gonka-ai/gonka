package user

import (
	"bytes"
	"context"
	"fmt"
	"path/filepath"
	"strings"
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
	require.Equal(t, types.StatusCancelled, got.Status)
	require.False(t, session.QueueEmptyChunk(execIdx, nonce, first))
	require.False(t, session.QueueSignedCount(execIdx, nonce, mismatchCountSpan(t, hosts[execIdx], "escrow-1", nonce, rec.PromptHash)))
	require.Zero(t, pendingEmptyChunks(session, nonce))
	require.Zero(t, pendingSignedCounts(session, nonce))
}

func TestQueueCancelProof_OneBlocksTheOther(t *testing.T) {
	session, hosts, _ := setupSession(t, 3, 100000, 10)
	params := InferenceParams{
		Model: "llama", Prompt: testutil.TestPrompt,
		InputLength: 100, MaxTokens: testutil.TestMaxTokens, StartedAt: 1000,
	}
	nonce, execIdx := startConfirmForErrorMiss(t, session, hosts, params)
	rec, ok := session.StateMachine().GetInference(nonce)
	require.True(t, ok)
	empty := emptyStrikeSpan(t, hosts[execIdx], "escrow-1", nonce, rec.PromptHash, "data: {\"choices\":[{\"delta\":{}}]}\n\n")
	count := mismatchCountSpan(t, hosts[execIdx], "escrow-1", nonce, rec.PromptHash)

	require.True(t, session.QueueEmptyChunk(execIdx, nonce, empty))
	require.False(t, session.QueueSignedCount(execIdx, nonce, count))
	require.Equal(t, 1, pendingEmptyChunks(session, nonce))
	require.Zero(t, pendingSignedCounts(session, nonce))

	dropPendingProofs(session)
	require.True(t, session.QueueSignedCount(execIdx, nonce, count))
	require.False(t, session.QueueEmptyChunk(execIdx, nonce, empty))
	require.False(t, session.QueueFalseEnd(execIdx, nonce, falseEndSpan(t, hosts[execIdx], "escrow-1", nonce, rec.PromptHash)))
	require.Zero(t, pendingEmptyChunks(session, nonce))
	require.Equal(t, 1, pendingSignedCounts(session, nonce))
}

func TestQueueCancelProof_OverScheduleBudgetDoesNotQueue(t *testing.T) {
	session, hosts, _ := setupSession(t, 3, 100000, 10)
	params := InferenceParams{
		Model: "llama", Prompt: testutil.TestPrompt,
		InputLength: 100, MaxTokens: testutil.TestMaxTokens, StartedAt: 1000,
	}
	nonce, execIdx := startConfirmForErrorMiss(t, session, hosts, params)
	rec, ok := session.StateMachine().GetInference(nonce)
	require.True(t, ok)
	cfg := session.StateMachine().Config()
	budget := types.SpanEvidenceBudget(cfg.ChatFrameJoin, cfg.ChatFrameSignEvery)
	require.Less(t, budget, types.MaxSpanEvidenceAbsolute)
	pad := bytes.Repeat([]byte("x"), budget+1)

	count := mismatchCountSpan(t, hosts[execIdx], "escrow-1", nonce, rec.PromptHash)
	count.SpanBytes = pad
	require.False(t, session.QueueSignedCount(execIdx, nonce, count))
	require.Zero(t, pendingSignedCounts(session, nonce))

	end := falseEndSpan(t, hosts[execIdx], "escrow-1", nonce, rec.PromptHash)
	end.SpanBytes = pad
	require.False(t, session.QueueFalseEnd(execIdx, nonce, end))
	got, ok := session.StateMachine().GetInference(nonce)
	require.True(t, ok)
	require.Equal(t, types.StatusStarted, got.Status)
}

func TestQueueEmptyResponse_OverCapDoesNotQueue(t *testing.T) {
	session, hosts, _ := setupSession(t, 3, 100000, 10)
	params := InferenceParams{
		Model: "llama", Prompt: testutil.TestPrompt,
		InputLength: 100, MaxTokens: testutil.TestMaxTokens, StartedAt: 1000,
	}
	nonce, execIdx := startConfirmForErrorMiss(t, session, hosts, params)
	payload := bytes.Repeat([]byte("a"), types.MaxRequestEvidenceBytes+1)
	finishTx, _ := signedErrorFinishTx(t, hosts, nonce, execIdx, payload)
	session.mu.Lock()
	session.addPendingTx(finishTx)
	session.mu.Unlock()

	require.False(t, session.QueueEmptyResponse(nonce, payload))
	for _, tx := range session.PendingTxs() {
		require.Nil(t, tx.GetEmptyResponse())
	}

	atCap := bytes.Repeat([]byte("b"), types.MaxRequestEvidenceBytes)
	finishAtCap, _ := signedErrorFinishTx(t, hosts, nonce, execIdx, atCap)
	session.mu.Lock()
	session.pendingTxs = nil
	clear(session.pendingTxKeys)
	session.addPendingTx(finishAtCap)
	session.mu.Unlock()
	require.True(t, session.QueueEmptyResponse(nonce, atCap))
	var queued int
	for _, tx := range session.PendingTxs() {
		if got := tx.GetEmptyResponse(); got != nil {
			queued++
			require.Len(t, got.GetPayload(), types.MaxRequestEvidenceBytes)
		}
	}
	require.Equal(t, 1, queued)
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
	require.Equal(t, types.StatusCancelled, got.Status)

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

func TestQueueEmptyChunk_CapFollowsJoin(t *testing.T) {
	narrow := emptyChunkBesideContent(40 << 10)
	wide := emptyChunkBesideContent(100 << 10)
	require.Greater(t, len(narrow), types.RevealedChunkCap(2))
	require.Less(t, len(narrow), types.RevealedChunkCap(0))
	require.Greater(t, len(wide), types.RevealedChunkCap(0))
	require.Less(t, len(wide), types.RevealedChunkCap(10))

	t.Run("default", func(t *testing.T) {
		session, hosts, nonce, exec := startedForEmptyChunk(t, 0)
		rec, _ := session.StateMachine().GetInference(nonce)
		wideSpan := emptyStrikeSpan(t, hosts[exec], "escrow-1", nonce, rec.PromptHash, wide)
		require.False(t, session.QueueEmptyChunk(exec, nonce, wideSpan))
		require.Zero(t, pendingEmptyChunks(session, nonce))

		narrowSpan := emptyStrikeSpan(t, hosts[exec], "escrow-1", nonce, rec.PromptHash, narrow)
		require.True(t, session.QueueEmptyChunk(exec, nonce, narrowSpan))
		require.Equal(t, 1, pendingEmptyChunks(session, nonce))
	})

	t.Run("join 2", func(t *testing.T) {
		session, hosts, nonce, exec := startedForEmptyChunk(t, 2)
		rec, _ := session.StateMachine().GetInference(nonce)
		span := emptyStrikeSpan(t, hosts[exec], "escrow-1", nonce, rec.PromptHash, narrow)
		require.False(t, session.QueueEmptyChunk(exec, nonce, span))
		require.Zero(t, pendingEmptyChunks(session, nonce))
		require.Equal(t, types.StatusStarted, session.StateMachine().SnapshotState().Inferences[nonce].Status)
	})

	for _, join := range []uint32{10, 80} {
		t.Run(fmt.Sprintf("join %d", join), func(t *testing.T) {
			session, hosts, nonce, exec := startedForEmptyChunk(t, join)
			rec, _ := session.StateMachine().GetInference(nonce)
			span := emptyStrikeSpan(t, hosts[exec], "escrow-1", nonce, rec.PromptHash, wide)
			require.True(t, session.QueueEmptyChunk(exec, nonce, span))
			require.NoError(t, session.SendPendingDiff(context.Background()))
			got, ok := session.StateMachine().GetInference(nonce)
			require.True(t, ok)
			require.Equal(t, types.StatusCancelled, got.Status)
			require.Equal(t, uint32(1), session.StateMachine().SnapshotState().HostStats[got.ExecutorSlot].Cancelled)
		})
	}
}

func startedForEmptyChunk(t *testing.T, join uint32) (*Session, []*signing.Secp256k1Signer, uint64, int) {
	t.Helper()
	var session *Session
	var hosts []*signing.Secp256k1Signer
	if join == 0 {
		session, hosts, _ = setupSession(t, 3, 100000, 10)
	} else {
		cfg := testutil.DefaultConfig(3)
		cfg.ChatFrameJoin = join
		session, hosts, _ = setupSessionWithEngineConfig(t, 3, 100000, 10, nil, cfg)
	}
	params := InferenceParams{
		Model: "llama", Prompt: testutil.TestPrompt,
		InputLength: 100, MaxTokens: testutil.TestMaxTokens, StartedAt: 1000,
	}
	nonce, exec := startConfirmForErrorMiss(t, session, hosts, params)
	require.Equal(t, types.ClampedChatFrameJoin(join), types.ClampedChatFrameJoin(session.StateMachine().Config().ChatFrameJoin))
	return session, hosts, nonce, exec
}

func emptyChunkBesideContent(extra int) string {
	return "data: {\"choices\":[{\"delta\":{}}]}\n\n" +
		"data: {\"choices\":[{\"delta\":{\"content\":\"" + strings.Repeat("q", extra) + "\"}}]}\n\n"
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

func falseEndSpan(t *testing.T, signer *signing.Secp256k1Signer, escrow string, inferenceID uint64, prompt []byte) *types.ChatFrameSpanEvidence {
	t.Helper()
	raw := []byte(`data: {"choices":[{"delta":{"content":"a"}}]}` + "\n\n")
	sum := types.ChatFrameCombine(types.ChatFrameSeed(escrow, inferenceID, prompt), [][]byte{types.ChatFrameChunkHash(raw, 1)})
	preimage, err := types.CanonicalSignedBytes(&types.ChatFrameSignatureContent{
		EscrowId: escrow, InferenceId: inferenceID, ContentHash: sum, TokenCount: 1, EndOfStream: true,
	})
	require.NoError(t, err)
	full, err := signer.Sign(preimage)
	require.NoError(t, err)
	sig, err := signing.CompactSignature(full)
	require.NoError(t, err)
	return &types.ChatFrameSpanEvidence{
		SpanBytes:            raw,
		ChunkHashes:          [][]byte{types.ChatFrameChunkHash(raw, 1)},
		ChunkLengths:         []uint32{uint32(len(raw))},
		ChunkTimestampUnixMs: []int64{1},
		Cur: &types.ChatFrameEvidence{
			EscrowId: escrow, InferenceId: inferenceID, ContentHash: sum, TokenCount: 1, EndOfStream: true, Sig: sig,
		},
	}
}

func mismatchCountSpan(t *testing.T, signer *signing.Secp256k1Signer, escrow string, inferenceID uint64, prompt []byte) *types.ChatFrameSpanEvidence {
	t.Helper()
	raw := []byte(`data: {"choices":[{"delta":{"content":"a"}}]}` + "\n\n")
	sum := types.ChatFrameCombine(types.ChatFrameSeed(escrow, inferenceID, prompt), [][]byte{types.ChatFrameChunkHash(raw, 1)})
	preimage, err := types.CanonicalSignedBytes(&types.ChatFrameSignatureContent{
		EscrowId: escrow, InferenceId: inferenceID, ContentHash: sum, TokenCount: 2,
	})
	require.NoError(t, err)
	full, err := signer.Sign(preimage)
	require.NoError(t, err)
	sig, err := signing.CompactSignature(full)
	require.NoError(t, err)
	return &types.ChatFrameSpanEvidence{
		SpanBytes:            raw,
		ChunkHashes:          [][]byte{types.ChatFrameChunkHash(raw, 1)},
		ChunkLengths:         []uint32{uint32(len(raw))},
		ChunkTimestampUnixMs: []int64{1},
		Cur: &types.ChatFrameEvidence{
			EscrowId: escrow, InferenceId: inferenceID, ContentHash: sum, TokenCount: 2, Sig: sig,
		},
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

func pendingSignedCounts(s *Session, id uint64) int {
	n := 0
	for _, tx := range s.PendingTxs() {
		if tx.GetSignedCount().GetInferenceId() == id {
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
