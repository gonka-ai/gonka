package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"log"
	"log/slog"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"common/completionapi"

	"devshard/host"
	"devshard/internal/statetest"
	"devshard/internal/testutil"
	"devshard/signing"
	"devshard/stub"
	"devshard/types"
	"devshard/user"
)

func TestGateway_EvidenceBoundToWinningAttempt(t *testing.T) {
	book := newChallengeEvidenceBook(nil)
	winner := tailSnap("winner-hash")
	loser := tailSnap("loser-hash")
	book.Apply(1, "escrow-1", 10, "exec-win", winner)
	book.Apply(1, "escrow-1", 11, "exec-lose", loser)
	book.NoteWinner(1, "escrow-1", 10)
	got, ok := book.ForWinner("escrow-1", 10)
	require.True(t, ok)
	require.Equal(t, []byte("winner-hash"), got.Tail.ContentHash)
	_, ok = book.ForWinner("escrow-1", 11)
	require.False(t, ok)
}

func TestGateway_LoserEvidenceNeverAttachedToWinnerFinish(t *testing.T) {
	book := newChallengeEvidenceBook(nil)
	book.Apply(1, "escrow-1", 10, "exec-win", tailSnap("win"))
	book.Apply(1, "escrow-1", 11, "exec-lose", ChatEvidenceWithViolation("lose"))
	book.NoteWinner(1, "escrow-1", 10)
	got, ok := book.ForWinner("escrow-1", 10)
	require.True(t, ok)
	require.Empty(t, got.Violations)
}

func TestGateway_LoserEvidencePrunedAfterWinner(t *testing.T) {
	book := newChallengeEvidenceBook(nil)
	book.Apply(1, "escrow-1", 10, "exec-win", tailSnap("win"))
	book.Apply(1, "escrow-1", 11, "exec-lose", tailSnap("lose"))
	book.NoteWinner(1, "escrow-1", 10)
	_, ok := book.ForWinner("escrow-1", 11)
	require.False(t, ok)
	_, ok = book.ForWinner("escrow-1", 10)
	require.True(t, ok)
}

func TestGateway_WinnerEvidenceSurvivesRaceTeardown(t *testing.T) {
	book := newChallengeEvidenceBook(nil)
	book.Apply(1, "escrow-1", 10, "exec-win", tailSnap("win"))
	book.Apply(1, "escrow-1", 11, "exec-lose", tailSnap("lose"))
	book.NoteWinner(1, "escrow-1", 10)
	_ = book.store.Discard(context.Background(), "escrow-1", 11, "exec-lose")
	got, ok := book.ForWinner("escrow-1", 10)
	require.True(t, ok)
	require.Equal(t, []byte("win"), got.Tail.ContentHash)
}

func TestGateway_DurableWriteFailure_NoChallengeFromPartial(t *testing.T) {
	book := newChallengeEvidenceBook(failingEvidenceStore{})
	var logs bytes.Buffer
	prev := log.Writer()
	log.SetOutput(&logs)
	t.Cleanup(func() { log.SetOutput(prev) })
	book.Apply(1, "escrow-1", 4, "exec-a", tailSnap("partial"))
	_, ok := book.ForWinner("escrow-1", 4)
	require.False(t, ok)
	require.Contains(t, logs.String(), "challenge_evidence_persist_failed")
}

func TestEvidenceRowUsesFullValidatorAddress(t *testing.T) {
	const suffix = "suffix01"
	addrA := "gonka-host-aaaa-" + suffix
	addrB := "gonka-host-bbbb-" + suffix
	require.Equal(t, suffix, addrA[len(addrA)-8:])
	require.Equal(t, suffix, addrB[len(addrB)-8:])

	signer := testutil.MustGenerateKey(t)
	verifier := signing.NewSecp256k1Verifier()
	group := []types.SlotAssignment{
		{SlotID: 0, ValidatorAddress: addrA},
		{SlotID: 1, ValidatorAddress: addrB},
	}
	sm := statetest.MustStateMachine(t, "escrow-1", types.SessionConfig{VoteThreshold: 1}, group, 1000, signer.Address(), verifier)
	sess, err := user.NewSession(sm, signer, "escrow-1", group, []user.HostClient{&user.InProcessClient{}, &user.InProcessClient{}}, verifier)
	require.NoError(t, err)
	t.Cleanup(func() { _ = sess.Close() })
	require.Equal(t, addrA, sess.HostValidatorAddress(0))
	require.Equal(t, addrB, sess.HostValidatorAddress(1))
	require.Equal(t, suffix, sess.HostLabel(0))
	require.Equal(t, sess.HostLabel(0), sess.HostLabel(1))

	redundancy := NewRedundancy(sess, NewPerfTracker(nil), 2, "llama")
	t.Cleanup(redundancy.Stop)

	race := &raceGroup{evidenceID: 9}
	snapA := tailSnap("hash-a")
	redundancy.persistAttemptEvidence(race, &inflight{
		hostIdx:  0,
		hostID:   sess.HostLabel(0),
		escrowID: "escrow-1",
		nonce:    10,
		resp:     &host.HostResponse{ChatEvidence: &snapA},
	})
	snapB := tailSnap("hash-b")
	redundancy.recordChatEvidence(race.evidenceID, &inflight{
		hostIdx:  1,
		hostID:   sess.HostLabel(1),
		escrowID: "escrow-1",
		nonce:    11,
	}, snapB)

	ctx := context.Background()
	got, ok, err := redundancy.evidence.store.Get(ctx, "escrow-1", 10, addrA)
	require.NoError(t, err)
	require.True(t, ok)
	require.Equal(t, []byte("hash-a"), got.Tail.ContentHash)
	got, ok, err = redundancy.evidence.store.Get(ctx, "escrow-1", 11, addrB)
	require.NoError(t, err)
	require.True(t, ok)
	require.Equal(t, []byte("hash-b"), got.Tail.ContentHash)
	_, ok, err = redundancy.evidence.store.Get(ctx, "escrow-1", 10, suffix)
	require.NoError(t, err)
	require.False(t, ok)
	_, ok, err = redundancy.evidence.store.Get(ctx, "escrow-1", 11, suffix)
	require.NoError(t, err)
	require.False(t, ok)
	_, ok, err = redundancy.evidence.store.Get(ctx, "escrow-1", 11, addrA)
	require.NoError(t, err)
	require.False(t, ok)
}

func TestGateway_WinnerUnsetUntilNoted(t *testing.T) {
	book := newChallengeEvidenceBook(nil)
	book.Apply(7, "escrow-1", 10, "exec-win", tailSnap("win"))
	_, ok := book.ForWinner("escrow-1", 10)
	require.False(t, ok)
}

func TestGateway_WinnerFromDurableRows(t *testing.T) {
	path := filepath.Join(t.TempDir(), "challenge_evidence.db")
	store, err := host.NewSQLiteChallengeEvidenceStore(path)
	require.NoError(t, err)
	book := newChallengeEvidenceBook(store)
	book.Apply(7, "escrow-1", 10, "exec-win", tailSnap("win"))
	book.Apply(7, "escrow-1", 11, "exec-lose", tailSnap("lose"))
	book.mu.Lock()
	book.attempts = nil
	book.mu.Unlock()
	book.NoteWinner(7, "escrow-1", 10)
	got, ok := book.ForWinner("escrow-1", 10)
	require.True(t, ok)
	require.Equal(t, []byte("win"), got.Tail.ContentHash)
	_, ok = book.ForWinner("escrow-1", 11)
	require.False(t, ok)
	require.NoError(t, store.Close())

	reopened, err := host.NewSQLiteChallengeEvidenceStore(path)
	require.NoError(t, err)
	t.Cleanup(func() { _ = reopened.Close() })
	again := newChallengeEvidenceBook(reopened)
	got, ok = again.ForWinner("escrow-1", 10)
	require.True(t, ok)
	require.Equal(t, []byte("win"), got.Tail.ContentHash)
	_, ok = again.ForWinner("escrow-1", 11)
	require.False(t, ok)
}

func TestGateway_NoteWinnerDropsRace(t *testing.T) {
	book := newChallengeEvidenceBook(nil)
	book.Apply(7, "escrow-1", 10, "exec-win", tailSnap("win"))
	book.Apply(7, "escrow-1", 11, "exec-lose", tailSnap("lose"))
	book.NoteWinner(7, "escrow-1", 10)
	book.mu.Lock()
	defer book.mu.Unlock()
	_, ok := book.attempts[7]
	require.False(t, ok)
}

func TestGateway_SecondWinnerLeavesTheFirst(t *testing.T) {
	book := newChallengeEvidenceBook(nil)
	book.Apply(7, "escrow-1", 10, "exec-win", tailSnap("win"))
	book.Apply(7, "escrow-1", 11, "exec-lose", tailSnap("lose"))
	book.NoteWinner(7, "escrow-1", 10)
	book.NoteWinner(7, "escrow-1", 11)
	got, ok := book.ForWinner("escrow-1", 10)
	require.True(t, ok)
	require.Equal(t, []byte("win"), got.Tail.ContentHash)
	_, ok = book.ForWinner("escrow-1", 11)
	require.False(t, ok)
}

func TestRecordChatEvidence_SendsStrikeWhenStoreIsClosed(t *testing.T) {
	session, hosts := redundancySession(t, 3)
	redundancy := NewRedundancy(session, NewPerfTracker(nil), 3, "llama")
	t.Cleanup(redundancy.Stop)
	redundancy.evidence = nil

	params := user.InferenceParams{
		Model: "llama", Prompt: testutil.TestPrompt,
		InputLength: 100, MaxTokens: testutil.TestMaxTokens, StartedAt: 1000,
	}
	_, err := session.PrepareInference(context.Background(), params)
	require.NoError(t, err)
	nonce := session.Nonce()
	execIdx := int(nonce % uint64(len(hosts)))
	receipt := testutil.SignExecutorReceipt(t, hosts[execIdx], "escrow-1", nonce, testutil.TestPromptHash[:], "llama", 100, testutil.TestMaxTokens)
	require.NoError(t, session.ProcessResponse(execIdx, &host.HostResponse{Receipt: receipt}, nonce))
	require.NoError(t, session.SendPendingDiff(context.Background()))
	require.Equal(t, types.StatusStarted, session.StateMachine().SnapshotState().Inferences[nonce].Status)

	rec, ok := session.StateMachine().GetInference(nonce)
	require.True(t, ok)
	span := emptyStrikeSpan(t, hosts[execIdx], "escrow-1", nonce, rec.PromptHash)
	snap := host.ChatEvidenceSnapshot{Violations: []*types.ChatFrameSpanEvidence{span}}
	closed := false
	inf := &inflight{hostIdx: execIdx, escrowID: "escrow-1", nonce: nonce, cancel: func() { closed = true }}
	redundancy.recordChatEvidence(1, inf, snap)

	state := session.StateMachine().SnapshotState()
	require.True(t, closed)
	require.Equal(t, types.StatusCancelled, state.Inferences[nonce].Status)
	require.Equal(t, uint32(1), state.HostStats[uint32(execIdx)].Cancelled)
	require.Zero(t, state.HostStats[uint32(execIdx)].Invalid)
	require.Zero(t, pendingEmptyChunks(session, nonce))

	redundancy.recordChatEvidence(1, inf, snap)
	state = session.StateMachine().SnapshotState()
	require.Equal(t, types.StatusCancelled, state.Inferences[nonce].Status)
	require.Equal(t, uint32(1), state.HostStats[uint32(execIdx)].Cancelled)
}

func redundancySession(t *testing.T, n int) (*user.Session, []*signing.Secp256k1Signer) {
	t.Helper()
	hosts := make([]*signing.Secp256k1Signer, n)
	for i := range hosts {
		hosts[i] = testutil.MustGenerateKey(t)
	}
	gateway := testutil.MustGenerateKey(t)
	group := testutil.MakeGroup(hosts)
	config := testutil.DefaultConfig(n)
	verifier := signing.NewSecp256k1Verifier()
	clients := make([]user.HostClient, n)
	for i := range hosts {
		sm := statetest.MustStateMachine(t, "escrow-1", config, group, 100000, gateway.Address(), verifier)
		h, err := host.NewHost(sm, hosts[i], stub.NewInferenceEngine(), "escrow-1", group, nil, host.WithGrace(10))
		require.NoError(t, err)
		clients[i] = &user.InProcessClient{Host: h}
	}
	userSM := statetest.MustStateMachine(t, "escrow-1", config, group, 100000, gateway.Address(), verifier)
	session, err := user.NewSession(userSM, gateway, "escrow-1", group, clients, verifier)
	require.NoError(t, err)
	t.Cleanup(func() { _ = session.Close() })
	return session, hosts
}

func emptyStrikeSpan(t *testing.T, signer *signing.Secp256k1Signer, escrow string, inferenceID uint64, prompt []byte) *types.ChatFrameSpanEvidence {
	t.Helper()
	raw := []byte("data: {\"choices\":[{\"delta\":{}}]}\n\n")
	sum := types.ChatFrameCombine(types.ChatFrameSeed(escrow, inferenceID, prompt), [][]byte{types.ChatFrameChunkHash(raw, 0)})
	preimage, err := types.CanonicalSignedBytes(&types.ChatFrameSignatureContent{
		EscrowId: escrow, InferenceId: inferenceID, ContentHash: sum,
	})
	require.NoError(t, err)
	full, err := signer.Sign(preimage)
	require.NoError(t, err)
	sig, err := signing.CompactSignature(full)
	require.NoError(t, err)
	return &types.ChatFrameSpanEvidence{
		SpanBytes:   raw,
		ChunkHashes: [][]byte{types.ChatFrameChunkHash(raw, 0)},
		Cur: &types.ChatFrameEvidence{
			EscrowId: escrow, InferenceId: inferenceID, ContentHash: sum, Sig: sig,
		},
	}
}

func pendingEmptyChunks(session *user.Session, id uint64) int {
	n := 0
	for _, tx := range session.PendingTxs() {
		if tx.GetEmptyChunk().GetInferenceId() == id {
			n++
		}
	}
	return n
}

func TestGateway_SignedErrorMissDoesNotInvalidate(t *testing.T) {
	session, redundancy, hosts, nonce, execIdx, prompt := startStruckInference(t)
	line := `data: {"error":{"message":"boom","type":"server_error"}}`
	envelope, span := signedErrorProof(t, hosts[execIdx], "escrow-1", nonce, prompt, line)
	sum := sha256.Sum256(envelope)
	finish := queueExecutorFinish(t, session, hosts[execIdx], execIdx, nonce, sum[:])
	inf := signedErrorInflight(execIdx, nonce, line, span, finish, errorBesideEmptySpan(t, hosts[execIdx], "escrow-1", nonce, prompt, line))

	require.NotNil(t, redundancy.signedErrorMessage(inf, envelope))
	redundancy.recordChatEvidence(1, inf, *inf.resp.ChatEvidence)
	require.Equal(t, types.StatusStarted, session.StateMachine().SnapshotState().Inferences[nonce].Status)

	result, err := redundancy.runHandleTimeout(context.Background(), inf, user.InferenceParams{
		Model: "llama", Prompt: testutil.TestPrompt, InputLength: 100, MaxTokens: testutil.TestMaxTokens,
	}, true)
	require.NoError(t, err)
	require.True(t, result.Accepted)
	require.Zero(t, result.Votes)

	state := session.StateMachine().SnapshotState()
	require.Equal(t, types.StatusFailed, state.Inferences[nonce].Status)
	require.Equal(t, uint32(1), state.HostStats[uint32(execIdx)].Failed)
	require.Equal(t, uint32(0), state.HostStats[uint32(execIdx)].Missed)
	require.Equal(t, uint32(0), state.HostStats[uint32(execIdx)].Invalid)
	assertDiffHasFinishThenSignedError(t, session, nonce)
	assertNoVoteTx(t, session, nonce)
	require.Zero(t, emptyChunksInDiffs(session, nonce))
	require.Zero(t, pendingEmptyChunks(session, nonce))

	redundancy.recordChatEvidence(1, inf, *inf.resp.ChatEvidence)
	state = session.StateMachine().SnapshotState()
	require.Equal(t, types.StatusFailed, state.Inferences[nonce].Status)
	require.Equal(t, uint32(1), state.HostStats[uint32(execIdx)].Failed)
	require.Equal(t, uint32(0), state.HostStats[uint32(execIdx)].Invalid)
	require.Zero(t, pendingEmptyChunks(session, nonce))
	assertNoVoteTx(t, session, nonce)
}

func TestGateway_ErrorBesideEmptyDataInvalidatesWhenNotSigned(t *testing.T) {
	session, redundancy, hosts, nonce, execIdx, prompt := startStruckInference(t)
	line := `data: {"error":{"message":"boom","type":"server_error"}}`
	envelope, span := signedErrorProof(t, hosts[execIdx], "escrow-1", nonce, prompt, line)
	other := sha256.Sum256([]byte("not-the-envelope"))
	finish := queueExecutorFinish(t, session, hosts[execIdx], execIdx, nonce, other[:])
	inf := signedErrorInflight(execIdx, nonce, line, span, finish, errorBesideEmptySpan(t, hosts[execIdx], "escrow-1", nonce, prompt, line))

	require.Nil(t, redundancy.signedErrorMessage(inf, envelope))
	closed := false
	inf.cancel = func() { closed = true }
	redundancy.recordChatEvidence(1, inf, *inf.resp.ChatEvidence)
	require.Equal(t, types.StatusStarted, session.StateMachine().SnapshotState().Inferences[nonce].Status)

	result, err := redundancy.runHandleTimeout(context.Background(), inf, user.InferenceParams{
		Model: "llama", Prompt: testutil.TestPrompt, InputLength: 100, MaxTokens: testutil.TestMaxTokens,
	}, true)
	require.NoError(t, err)
	require.True(t, result.Accepted)
	require.Equal(t, "empty_chunk", result.Reason)
	require.True(t, closed)

	state := session.StateMachine().SnapshotState()
	require.Equal(t, types.StatusCancelled, state.Inferences[nonce].Status)
	require.Equal(t, uint32(1), state.HostStats[uint32(execIdx)].Cancelled)
	require.Equal(t, uint32(0), state.HostStats[uint32(execIdx)].Invalid)
	require.Equal(t, uint32(0), state.HostStats[uint32(execIdx)].Missed)
	require.Zero(t, pendingEmptyChunks(session, nonce))
	require.Equal(t, 1, emptyChunksInDiffs(session, nonce))
	assertNoVoteTx(t, session, nonce)

	redundancy.recordChatEvidence(1, inf, *inf.resp.ChatEvidence)
	state = session.StateMachine().SnapshotState()
	require.Equal(t, types.StatusCancelled, state.Inferences[nonce].Status)
	require.Equal(t, uint32(1), state.HostStats[uint32(execIdx)].Cancelled)
	require.Zero(t, pendingEmptyChunks(session, nonce))
	require.Equal(t, 1, emptyChunksInDiffs(session, nonce))
}

func TestGateway_OversizeSignedErrorStaysOutOfTheDiff(t *testing.T) {
	session, redundancy, hosts, nonce, execIdx, prompt := startStruckInference(t)
	line := "data: " + string(bytes.Repeat([]byte("x"), types.MaxSignedErrorProofBytes))
	envelope, span := signedErrorProof(t, hosts[execIdx], "escrow-1", nonce, prompt, line)
	require.Greater(t, len(span.GetSpanBytes()), types.MaxSignedErrorProofBytes)
	sum := sha256.Sum256(envelope)
	finish := queueExecutorFinish(t, session, hosts[execIdx], execIdx, nonce, sum[:])
	inf := signedErrorInflight(execIdx, nonce, line, span, finish, nil)

	require.Nil(t, redundancy.signedErrorMessage(inf, envelope))
	for _, tx := range session.PendingTxs() {
		require.Nil(t, tx.GetSignedError())
	}
	for _, diff := range session.Diffs() {
		for _, tx := range diff.Txs {
			require.Nil(t, tx.GetSignedError())
		}
	}
}

func TestGateway_NonStrikeSnapshotsDoNotQueue(t *testing.T) {
	session, redundancy, hosts, nonce, execIdx, prompt := startStruckInference(t)
	signer := hosts[execIdx]
	spilled := "data: " + string(bytes.Repeat([]byte("x"), types.ChatGzipCoalesceMax)) + "\n\n"
	contentDone := "data: {\"choices\":[{\"delta\":{\"content\":\"Hi\"}}]}\n\n" + "data: [DONE]\n\n"
	for _, body := range []string{spilled, contentDone} {
		span := signedChunkSpan(t, signer, "escrow-1", nonce, prompt, []byte(body))
		sent := redundancy.queueEmptyChunk(&inflight{hostIdx: execIdx, escrowID: "escrow-1", nonce: nonce}, host.ChatEvidenceSnapshot{
			Violations: []*types.ChatFrameSpanEvidence{span},
		})
		require.False(t, sent)
	}
	sent := redundancy.queueEmptyChunk(&inflight{hostIdx: execIdx, escrowID: "escrow-1", nonce: nonce}, host.ChatEvidenceSnapshot{})
	require.False(t, sent)
	require.Equal(t, types.StatusStarted, session.StateMachine().SnapshotState().Inferences[nonce].Status)
	require.Zero(t, pendingEmptyChunks(session, nonce))
	assertNoVoteTx(t, session, nonce)
}

func startStruckInference(t *testing.T) (*user.Session, *Redundancy, []*signing.Secp256k1Signer, uint64, int, []byte) {
	t.Helper()
	session, hosts := redundancySession(t, 3)
	redundancy := NewRedundancy(session, NewPerfTracker(nil), 3, "llama")
	t.Cleanup(redundancy.Stop)
	redundancy.evidence = nil
	_, err := session.PrepareInference(context.Background(), user.InferenceParams{
		Model: "llama", Prompt: testutil.TestPrompt,
		InputLength: 100, MaxTokens: testutil.TestMaxTokens, StartedAt: 1000,
	})
	require.NoError(t, err)
	nonce := session.Nonce()
	execIdx := int(nonce % uint64(len(hosts)))
	receipt := testutil.SignExecutorReceipt(t, hosts[execIdx], "escrow-1", nonce, testutil.TestPromptHash[:], "llama", 100, testutil.TestMaxTokens)
	require.NoError(t, session.ProcessResponse(execIdx, &host.HostResponse{Receipt: receipt}, nonce))
	require.NoError(t, session.SendPendingDiff(context.Background()))
	rec, ok := session.StateMachine().GetInference(nonce)
	require.True(t, ok)
	require.Equal(t, types.StatusStarted, rec.Status)
	return session, redundancy, hosts, nonce, execIdx, rec.PromptHash
}

func TestGateway_TriggersSignedCountChallenge(t *testing.T) {
	session, redundancy, hosts, nonce, execIdx, prompt := startStruckInference(t)
	queueExecutorFinish(t, session, hosts[execIdx], execIdx, nonce, bytes.Repeat([]byte{0xab}, 32))
	redundancy.countChallengeInline = true
	logs := captureSlog(t, slog.LevelInfo)

	line := `data: {"choices":[{"delta":{"content":"a"}}]}` + "\n\n"
	chunk := []byte(line)
	sum := types.ChatFrameCombine(types.ChatFrameSeed("escrow-1", nonce, prompt), [][]byte{types.ChatFrameChunkHash(chunk, 1)})
	preimage, err := types.CanonicalSignedBytes(&types.ChatFrameSignatureContent{
		EscrowId: "escrow-1", InferenceId: nonce, ContentHash: sum, TokenCount: 2,
	})
	require.NoError(t, err)
	full, err := hosts[execIdx].Sign(preimage)
	require.NoError(t, err)
	sig, err := signing.CompactSignature(full)
	require.NoError(t, err)
	span := &types.ChatFrameSpanEvidence{
		SpanBytes:            chunk,
		ChunkHashes:          [][]byte{types.ChatFrameChunkHash(chunk, 1)},
		ChunkLengths:         []uint32{uint32(len(chunk))},
		ChunkTimestampUnixMs: []int64{1},
		Cur: &types.ChatFrameEvidence{
			EscrowId: "escrow-1", InferenceId: nonce, ContentHash: sum, TokenCount: 2, Sig: sig,
		},
	}
	cancelled := false
	redundancy.recordChatEvidence(0, &inflight{
		hostIdx: execIdx, escrowID: "escrow-1", nonce: nonce,
		cancel: func() { cancelled = true },
	}, host.ChatEvidenceSnapshot{
		CountSpans: []*types.ChatFrameSpanEvidence{span},
	})
	require.Contains(t, logs.String(), "signed_count_mismatch")
	require.Contains(t, logs.String(), "signed_count=2")
	require.Contains(t, logs.String(), "content_tokens=1")
	require.Contains(t, logs.String(), "delta=2")
	require.True(t, cancelled)

	st := session.StateMachine().SnapshotState()
	require.Equal(t, types.StatusCancelled, st.Inferences[nonce].Status)
	require.Equal(t, uint32(1), st.HostStats[uint32(execIdx)].Cancelled)
	require.Zero(t, st.HostStats[uint32(execIdx)].Missed)
	var found bool
	for _, diff := range session.Diffs() {
		for _, tx := range diff.Txs {
			msg := tx.GetSignedCount()
			if msg == nil || msg.GetInferenceId() != nonce {
				continue
			}
			found = true
			require.Equal(t, span.GetSpanBytes(), msg.GetSpan().GetSpanBytes())
			require.Nil(t, tx.GetChallenge())
		}
	}
	require.True(t, found)
}

func TestGateway_FalseEndCancels(t *testing.T) {
	session, redundancy, hosts, nonce, execIdx, prompt := startStruckInference(t)
	line := `data: {"choices":[{"delta":{"content":"a"}}]}` + "\n\n"
	chunk := []byte(line)
	sum := types.ChatFrameCombine(types.ChatFrameSeed("escrow-1", nonce, prompt), [][]byte{types.ChatFrameChunkHash(chunk, 1)})
	preimage, err := types.CanonicalSignedBytes(&types.ChatFrameSignatureContent{
		EscrowId: "escrow-1", InferenceId: nonce, ContentHash: sum, TokenCount: 1, EndOfStream: true,
	})
	require.NoError(t, err)
	full, err := hosts[execIdx].Sign(preimage)
	require.NoError(t, err)
	sig, err := signing.CompactSignature(full)
	require.NoError(t, err)
	span := &types.ChatFrameSpanEvidence{
		SpanBytes:            chunk,
		ChunkHashes:          [][]byte{types.ChatFrameChunkHash(chunk, 1)},
		ChunkLengths:         []uint32{uint32(len(chunk))},
		ChunkTimestampUnixMs: []int64{1},
		Cur: &types.ChatFrameEvidence{
			EscrowId: "escrow-1", InferenceId: nonce, ContentHash: sum, TokenCount: 1, EndOfStream: true, Sig: sig,
		},
	}
	cancelled := false
	redundancy.recordChatEvidence(0, &inflight{
		hostIdx: execIdx, escrowID: "escrow-1", nonce: nonce,
		cancel: func() { cancelled = true },
	}, host.ChatEvidenceSnapshot{FalseEnd: span})
	require.True(t, cancelled)

	st := session.StateMachine().SnapshotState()
	require.Equal(t, types.StatusCancelled, st.Inferences[nonce].Status)
	require.Equal(t, uint32(1), st.HostStats[uint32(execIdx)].Cancelled)
	var found bool
	for _, diff := range session.Diffs() {
		for _, tx := range diff.Txs {
			msg := tx.GetFalseEnd()
			if msg == nil || msg.GetInferenceId() != nonce {
				continue
			}
			found = true
			require.Equal(t, span.GetSpanBytes(), msg.GetSpan().GetSpanBytes())
		}
	}
	require.True(t, found)
}

func TestGateway_TokenCountMismatchWarnsNoChallenge(t *testing.T) {
	session, redundancy, hosts, nonce, execIdx, _ := startStruckInference(t)
	queueExecutorFinishTokens(t, session, hosts[execIdx], execIdx, nonce, bytes.Repeat([]byte{0xab}, 32), 11)
	redundancy.countChallengeInline = true
	logs := captureSlog(t, slog.LevelInfo)
	redundancy.noteFinishTokenCount(tokenCountInflight(t, hosts[execIdx], execIdx, nonce, 10, true))
	require.Contains(t, logs.String(), "token_count_mismatch")
	require.Contains(t, logs.String(), "output_tokens=11")
	require.Contains(t, logs.String(), "signed_count=10")
	require.Contains(t, logs.String(), "delta=1")
	require.Contains(t, logs.String(), "action=warn")
	require.Contains(t, logs.String(), "span_mismatch=false")
	require.Contains(t, logs.String(), "usage_seen=false")
	require.Equal(t, types.StatusStarted, session.StateMachine().SnapshotState().Inferences[nonce].Status)
	require.Zero(t, challengeTxs(session, nonce))
	output, ok := pendingFinishOutput(session, nonce)
	require.True(t, ok)
	require.Equal(t, uint64(11), output)
}

func TestGateway_TokenCountStrikeAtRatio12(t *testing.T) {
	session, redundancy, hosts, nonce, execIdx, _ := startStruckInference(t)
	queueExecutorFinishTokens(t, session, hosts[execIdx], execIdx, nonce, bytes.Repeat([]byte{0xab}, 32), 12)
	redundancy.countChallengeInline = true
	logs := captureSlog(t, slog.LevelInfo)
	redundancy.noteFinishTokenCount(tokenCountInflight(t, hosts[execIdx], execIdx, nonce, 10, true))
	require.Contains(t, logs.String(), "action=strike")
	require.Contains(t, logs.String(), "delta=2")
	st := session.StateMachine().SnapshotState()
	require.Equal(t, types.StatusCancelled, st.Inferences[nonce].Status)
	require.Equal(t, uint32(1), st.HostStats[uint32(execIdx)].Cancelled)
	require.Zero(t, st.HostStats[uint32(execIdx)].Invalid)
	var found bool
	for _, diff := range session.Diffs() {
		for _, tx := range diff.Txs {
			msg := tx.GetTokenCount()
			if msg != nil && msg.GetInferenceId() == nonce {
				found = true
				require.Equal(t, "escrow-1", msg.GetEscrowId())
				require.True(t, msg.GetFrame().GetEndOfStream())
			}
			require.Nil(t, tx.GetChallenge())
		}
	}
	require.True(t, found)
}

func TestGateway_UsageDivergenceBelow12WarnsNoChallenge(t *testing.T) {
	session, redundancy, hosts, nonce, execIdx, _ := startStruckInference(t)
	queueExecutorFinishTokens(t, session, hosts[execIdx], execIdx, nonce, bytes.Repeat([]byte{0xab}, 32), 10)
	redundancy.countChallengeInline = true
	logs := captureSlog(t, slog.LevelInfo)
	inf := tokenCountInflight(t, hosts[execIdx], execIdx, nonce, 10, true)
	inf.noteUsageTokens(11)
	redundancy.noteFinishTokenCount(inf)
	require.Contains(t, logs.String(), "token_count_mismatch")
	require.Contains(t, logs.String(), "usage_tokens=11")
	require.Contains(t, logs.String(), "usage_ratio=1.100")
	require.Contains(t, logs.String(), "action=warn")
	require.Equal(t, types.StatusStarted, session.StateMachine().SnapshotState().Inferences[nonce].Status)
	require.Zero(t, challengeTxs(session, nonce))
	_, started := redundancy.tokenChallenged[nonce]
	require.False(t, started)
}

func TestGateway_UsageDivergenceAt12Warns(t *testing.T) {
	session, redundancy, hosts, nonce, execIdx, _ := startStruckInference(t)
	queueExecutorFinishTokens(t, session, hosts[execIdx], execIdx, nonce, bytes.Repeat([]byte{0xab}, 32), 10)
	redundancy.countChallengeInline = true
	logs := captureSlog(t, slog.LevelInfo)
	inf := tokenCountInflight(t, hosts[execIdx], execIdx, nonce, 10, true)
	inf.noteUsageTokens(12)
	redundancy.noteFinishTokenCount(inf)
	require.Contains(t, logs.String(), "token_count_mismatch")
	require.Contains(t, logs.String(), "usage_tokens=12")
	require.Contains(t, logs.String(), "usage_delta=2")
	require.Contains(t, logs.String(), "usage_ratio=1.200")
	require.Contains(t, logs.String(), "action=warn")
	_, started := redundancy.tokenChallenged[nonce]
	require.False(t, started)
	require.Equal(t, types.StatusStarted, session.StateMachine().SnapshotState().Inferences[nonce].Status)
	require.Zero(t, challengeTxs(session, nonce))
	for _, diff := range session.Diffs() {
		for _, tx := range diff.Txs {
			require.Nil(t, tx.GetTokenCount())
		}
	}
}

func TestGateway_TokenCountStrikeUsesFinishClaim(t *testing.T) {
	session, redundancy, hosts, nonce, execIdx, _ := startStruckInference(t)
	slot, ok := session.StateMachine().InferenceExecutorSlot(nonce)
	require.True(t, ok)
	msg := &types.MsgFinishInference{
		InferenceId: nonce, EscrowId: "escrow-1", ExecutorSlot: slot,
		ResponseHash: bytes.Repeat([]byte{0xab}, 32), ServedHash: testutil.TestServedHash,
		InputTokens: 100, OutputTokens: 12,
	}
	msg.ProposerSig = testutil.SignProposerTx(t, hosts[execIdx], msg)
	tx := &types.DevshardTx{Tx: &types.DevshardTx_FinishInference{FinishInference: msg}}
	output, seen, err := session.ProcessResponseFinish(execIdx, &host.HostResponse{Mempool: []*types.DevshardTx{tx}}, nonce)
	require.NoError(t, err)
	require.True(t, seen)
	require.Equal(t, uint64(12), output)
	require.NoError(t, session.SendPendingDiff(context.Background()))
	for _, pending := range session.PendingTxs() {
		require.Nil(t, pending.GetFinishInference())
	}
	rec, ok := session.StateMachine().GetInference(nonce)
	require.True(t, ok)
	require.Equal(t, types.StatusFinished, rec.Status)

	redundancy.countChallengeInline = true
	held := tokenCountInflight(t, hosts[execIdx], execIdx, nonce, 10, true)
	held.finishOutput = output
	held.finishSeen = true
	redundancy.noteFinishTokenCount(held)
	require.Equal(t, types.StatusCancelled, session.StateMachine().SnapshotState().Inferences[nonce].Status)

	session2, redundancy2, hosts2, nonce2, execIdx2, _ := startStruckInference(t)
	queueExecutorFinishTokens(t, session2, hosts2[execIdx2], execIdx2, nonce2, bytes.Repeat([]byte{0xab}, 32), 12)
	require.NoError(t, session2.SendPendingDiff(context.Background()))
	redundancy2.countChallengeInline = true
	redundancy2.noteFinishTokenCount(tokenCountInflight(t, hosts2[execIdx2], execIdx2, nonce2, 10, true))
	require.Equal(t, types.StatusCancelled, session2.StateMachine().SnapshotState().Inferences[nonce2].Status)
}

func TestGateway_CutStreamNeverChallenges(t *testing.T) {
	session, redundancy, hosts, nonce, execIdx, _ := startStruckInference(t)
	queueExecutorFinishTokens(t, session, hosts[execIdx], execIdx, nonce, bytes.Repeat([]byte{0xab}, 32), 100)
	redundancy.countChallengeInline = true
	logs := captureSlog(t, slog.LevelDebug)
	inf := tokenCountInflight(t, hosts[execIdx], execIdx, nonce, 80, true)
	inf.endedByGateway.Store(true)
	redundancy.noteFinishTokenCount(inf)
	require.Contains(t, logs.String(), "token_count_mismatch")
	require.Contains(t, logs.String(), "reason=cut_stream")
	require.Equal(t, types.StatusStarted, session.StateMachine().SnapshotState().Inferences[nonce].Status)
	require.Zero(t, challengeTxs(session, nonce))
}

func tokenCountInflight(t *testing.T, signer *signing.Secp256k1Signer, execIdx int, nonce, signed uint64, complete bool) *inflight {
	t.Helper()
	return &inflight{
		hostIdx: execIdx, escrowID: "escrow-1", nonce: nonce,
		resp: &host.HostResponse{ChatEvidence: &host.ChatEvidenceSnapshot{
			Complete: complete,
			Tail:     signedTailCount(t, signer, "escrow-1", nonce, signed),
		}},
	}
}

func signedTailCount(t *testing.T, signer *signing.Secp256k1Signer, escrow string, inferenceID, tokenCount uint64) *types.ChatFrameEvidence {
	t.Helper()
	sum := bytes.Repeat([]byte{0x22}, 32)
	preimage, err := types.CanonicalSignedBytes(&types.ChatFrameSignatureContent{
		EscrowId: escrow, InferenceId: inferenceID, ContentHash: sum, TokenCount: tokenCount, EndOfStream: true,
	})
	require.NoError(t, err)
	full, err := signer.Sign(preimage)
	require.NoError(t, err)
	sig, err := signing.CompactSignature(full)
	require.NoError(t, err)
	return &types.ChatFrameEvidence{
		EscrowId: escrow, InferenceId: inferenceID, ContentHash: sum, TokenCount: tokenCount, EndOfStream: true, Sig: sig,
	}
}

func captureSlog(t *testing.T, level slog.Level) *bytes.Buffer {
	t.Helper()
	var logs bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: level})))
	t.Cleanup(func() { slog.SetDefault(prev) })
	return &logs
}

func challengeTxs(session *user.Session, nonce uint64) int {
	n := 0
	for _, diff := range session.Diffs() {
		for _, tx := range diff.Txs {
			if tx.GetChallenge().GetInferenceId() == nonce {
				n++
			}
		}
	}
	return n
}

func queueExecutorFinish(t *testing.T, session *user.Session, signer *signing.Secp256k1Signer, execIdx int, nonce uint64, responseHash []byte) *types.MsgFinishInference {
	t.Helper()
	return queueExecutorFinishTokens(t, session, signer, execIdx, nonce, responseHash, 1)
}

func queueExecutorFinishTokens(t *testing.T, session *user.Session, signer *signing.Secp256k1Signer, execIdx int, nonce uint64, responseHash []byte, output uint64) *types.MsgFinishInference {
	t.Helper()
	slot, ok := session.StateMachine().InferenceExecutorSlot(nonce)
	require.True(t, ok)
	msg := &types.MsgFinishInference{
		InferenceId: nonce, EscrowId: "escrow-1", ExecutorSlot: slot,
		ResponseHash: responseHash, ServedHash: testutil.TestServedHash,
		InputTokens: 100, OutputTokens: output,
	}
	msg.ProposerSig = testutil.SignProposerTx(t, signer, msg)
	require.NoError(t, session.ProcessResponse(execIdx, &host.HostResponse{
		Mempool: []*types.DevshardTx{{Tx: &types.DevshardTx_FinishInference{FinishInference: msg}}},
	}, nonce))
	var queued bool
	for _, tx := range session.PendingTxs() {
		if tx.GetFinishInference().GetInferenceId() == nonce {
			queued = true
		}
	}
	require.True(t, queued)
	return msg
}

func signedErrorProof(t *testing.T, signer *signing.Secp256k1Signer, escrow string, inferenceID uint64, prompt []byte, line string) (envelope []byte, span *types.ChatFrameSpanEvidence) {
	t.Helper()
	var err error
	envelope, err = json.Marshal(completionapi.SerializedStreamedResponse{Events: []string{line}})
	require.NoError(t, err)
	event := []byte(line + "\n\n")
	span = &types.ChatFrameSpanEvidence{
		SpanBytes:   event,
		ChunkHashes: [][]byte{types.ChatFrameChunkHash(event, 0)},
		Cur:         signedChatFrame(t, signer, escrow, inferenceID, prompt, event),
	}
	return envelope, span
}

func signedErrorInflight(execIdx int, nonce uint64, line string, errorSpan *types.ChatFrameSpanEvidence, finish *types.MsgFinishInference, violation *types.ChatFrameSpanEvidence) *inflight {
	var violations []*types.ChatFrameSpanEvidence
	if violation != nil {
		violations = []*types.ChatFrameSpanEvidence{violation}
	}
	return &inflight{
		hostIdx: execIdx, escrowID: "escrow-1", nonce: nonce,
		errorStreamLines: []string{line},
		resp: &host.HostResponse{
			Mempool: []*types.DevshardTx{{Tx: &types.DevshardTx_FinishInference{FinishInference: finish}}},
			ChatEvidence: &host.ChatEvidenceSnapshot{
				ErrorSpan: errorSpan, Tail: errorSpan.GetCur(), Violations: violations,
			},
		},
	}
}

func errorBesideEmptySpan(t *testing.T, signer *signing.Secp256k1Signer, escrow string, inferenceID uint64, prompt []byte, line string) *types.ChatFrameSpanEvidence {
	t.Helper()
	raw := []byte("data: {\"choices\":[{\"delta\":{}}]}\n\n" + line + "\n\n")
	return signedChunkSpan(t, signer, escrow, inferenceID, prompt, raw)
}

func signedChunkSpan(t *testing.T, signer *signing.Secp256k1Signer, escrow string, inferenceID uint64, prompt, raw []byte) *types.ChatFrameSpanEvidence {
	t.Helper()
	sum := types.ChatFrameCombine(types.ChatFrameSeed(escrow, inferenceID, prompt), [][]byte{types.ChatFrameChunkHash(raw, 0)})
	frame := signedChatFrame(t, signer, escrow, inferenceID, prompt, raw)
	frame.ContentHash = sum
	return &types.ChatFrameSpanEvidence{
		SpanBytes: raw, ChunkHashes: [][]byte{types.ChatFrameChunkHash(raw, 0)}, Cur: frame,
	}
}

func signedChatFrame(t *testing.T, signer *signing.Secp256k1Signer, escrow string, inferenceID uint64, prompt, chunk []byte) *types.ChatFrameEvidence {
	t.Helper()
	sum := types.ChatFrameCombine(types.ChatFrameSeed(escrow, inferenceID, prompt), [][]byte{types.ChatFrameChunkHash(chunk, 0)})
	preimage, err := types.CanonicalSignedBytes(&types.ChatFrameSignatureContent{
		EscrowId: escrow, InferenceId: inferenceID, ContentHash: sum,
	})
	require.NoError(t, err)
	full, err := signer.Sign(preimage)
	require.NoError(t, err)
	sig, err := signing.CompactSignature(full)
	require.NoError(t, err)
	return &types.ChatFrameEvidence{
		EscrowId: escrow, InferenceId: inferenceID, ContentHash: sum, Sig: sig,
	}
}

func assertDiffHasFinishThenSignedError(t *testing.T, session *user.Session, id uint64) {
	t.Helper()
	found := false
	for _, diff := range session.Diffs() {
		finishAt, signedAt := -1, -1
		for i, tx := range diff.Txs {
			if tx.GetFinishInference().GetInferenceId() == id {
				finishAt = i
			}
			if tx.GetSignedError().GetInferenceId() == id {
				signedAt = i
			}
		}
		if finishAt >= 0 && signedAt > finishAt {
			found = true
		}
	}
	require.True(t, found)
}

func assertNoVoteTx(t *testing.T, session *user.Session, id uint64) {
	t.Helper()
	for _, diff := range session.Diffs() {
		for _, tx := range diff.Txs {
			require.NotEqual(t, id, tx.GetChallenge().GetInferenceId())
			require.NotEqual(t, id, tx.GetErrorMiss().GetInferenceId())
		}
	}
	for _, tx := range session.PendingTxs() {
		require.Nil(t, tx.GetChallenge())
		require.Nil(t, tx.GetErrorMiss())
	}
}

func emptyChunksInDiffs(session *user.Session, id uint64) int {
	n := 0
	for _, diff := range session.Diffs() {
		for _, tx := range diff.Txs {
			if tx.GetEmptyChunk().GetInferenceId() == id {
				n++
			}
		}
	}
	return n
}

func tailSnap(hash string) host.ChatEvidenceSnapshot {
	return host.ChatEvidenceSnapshot{Tail: &types.ChatFrameEvidence{ContentHash: []byte(hash), Sig: []byte("sig")}}
}

func ChatEvidenceWithViolation(hash string) host.ChatEvidenceSnapshot {
	return host.ChatEvidenceSnapshot{
		Tail: &types.ChatFrameEvidence{ContentHash: []byte(hash)},
		Violations: []*types.ChatFrameSpanEvidence{{
			SpanBytes: []byte("empty"),
			Cur:       &types.ChatFrameEvidence{ContentHash: []byte(hash + "-span")},
		}},
	}
}

type failingEvidenceStore struct{}

func (failingEvidenceStore) Get(context.Context, string, uint64, string) (host.ChallengeEvidence, bool, error) {
	return host.ChallengeEvidence{}, false, nil
}
func (failingEvidenceStore) Apply(context.Context, string, uint64, string, host.ChatEvidenceSnapshot) error {
	return fmt.Errorf("disk full")
}
func (failingEvidenceStore) Discard(context.Context, string, uint64, string) error { return nil }
func (failingEvidenceStore) PruneBefore(context.Context, time.Time) error          { return nil }
func (failingEvidenceStore) LiveExecutor(context.Context, string, uint64, uint64) (string, bool, error) {
	return "", false, nil
}
func (failingEvidenceStore) SetWinner(context.Context, string, uint64, uint64, string) error {
	return nil
}
func (failingEvidenceStore) RaceWinner(context.Context, string, uint64) (uint64, string, bool, error) {
	return 0, "", false, nil
}
func (failingEvidenceStore) WinnerExecutor(context.Context, string, uint64) (string, bool, error) {
	return "", false, nil
}
func (failingEvidenceStore) DiscardOthers(context.Context, string, uint64, uint64) error { return nil }
func (failingEvidenceStore) Live(context.Context, string) ([]host.ChallengeEvidence, error) {
	return nil, nil
}
