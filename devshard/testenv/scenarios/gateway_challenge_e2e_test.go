package scenarios

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"

	"common/completionapi"

	"devshard"
	"devshard/host"
	"devshard/internal/statetest"
	"devshard/internal/testutil"
	"devshard/signing"
	"devshard/stub"
	"devshard/types"
	"devshard/user"
)

// The cases in unified-gateway-challenge-plan.md, driven through the session
// and host code the gateway calls.

func TestGatewayChallenge_ContextLengthFitsCancels(t *testing.T) {
	session, _ := challengeSession(t, 90, &countingRenderer{n: 10}, "10000")
	nonce := runOneInference(t, session)
	span := contextLengthSpan()
	result, err := session.FinishContextLength(context.Background(), nonce, testutil.TestPrompt, span)
	require.NoError(t, err)
	require.True(t, result.Accepted)
	rec, ok := session.StateMachine().GetInference(nonce)
	require.True(t, ok)
	require.Equal(t, types.StatusCancelled, rec.Status)
	require.Equal(t, uint32(1), session.StateMachine().SnapshotState().HostStats[uint32(nonce%3)].Cancelled)
}

func TestGatewayChallenge_ContextLengthOverLimitFinishes(t *testing.T) {
	session, _ := challengeSession(t, 91, &countingRenderer{n: 150}, "200")
	nonce := runOneInference(t, session)
	result, err := session.FinishContextLength(context.Background(), nonce, testutil.TestPrompt, contextLengthSpan())
	require.NoError(t, err)
	require.True(t, result.Accepted)
	rec, ok := session.StateMachine().GetInference(nonce)
	require.True(t, ok)
	require.Equal(t, types.StatusFinished, rec.Status)
	require.Zero(t, session.StateMachine().SnapshotState().HostStats[uint32(nonce%3)].Cancelled)
}

func TestGatewayChallenge_ContextLengthRenderErrorFinishes(t *testing.T) {
	session, _ := challengeSession(t, 92, &countingRenderer{err: errRender}, "10000")
	nonce := runOneInference(t, session)
	result, err := session.FinishContextLength(context.Background(), nonce, testutil.TestPrompt, contextLengthSpan())
	require.NoError(t, err)
	require.True(t, result.Accepted)
	rec, ok := session.StateMachine().GetInference(nonce)
	require.True(t, ok)
	require.Equal(t, types.StatusFinished, rec.Status)
}

func TestGatewayChallenge_ContextLengthUnknownLimitFinishes(t *testing.T) {
	session, _ := challengeSession(t, 99, &countingRenderer{n: 10}, "")
	nonce := runOneInference(t, session)
	result, err := session.FinishContextLength(context.Background(), nonce, testutil.TestPrompt, contextLengthSpan())
	require.NoError(t, err)
	require.True(t, result.Accepted)
	rec, ok := session.StateMachine().GetInference(nonce)
	require.True(t, ok)
	require.Equal(t, types.StatusFinished, rec.Status)
}

func TestGatewayChallenge_ContextLengthNearLimitAbstains(t *testing.T) {
	// rendered 100 + spread 0 + max_tokens 64 fits 200. The same sum at the
	// largest tabulated spread (96) does not, so an unmeasured model abstains.
	session, _ := challengeSession(t, 100, &countingRenderer{n: 100}, "200")
	nonce := runOneInference(t, session)
	result, err := session.FinishContextLength(context.Background(), nonce, testutil.TestPrompt, contextLengthSpan())
	require.NoError(t, err)
	require.True(t, result.Accepted)
	rec, ok := session.StateMachine().GetInference(nonce)
	require.True(t, ok)
	require.Equal(t, types.StatusFinished, rec.Status)
}

func TestGatewayChallenge_EmptyChunkCancels(t *testing.T) {
	session, hosts := challengeSession(t, 93, &countingRenderer{n: 10}, "10000")
	nonce := runOneInference(t, session)
	rec := finishInference(t, session, nonce)
	exec := int(nonce % 3)
	span := emptyStrikeSpan(t, hosts[exec], "escrow-1", nonce, rec.PromptHash, "data: {\"choices\":[{\"delta\":{}}]}\n\n")
	require.True(t, session.QueueEmptyChunk(exec, nonce, span))
	require.NoError(t, session.SendPendingDiff(context.Background()))
	got, _ := session.StateMachine().GetInference(nonce)
	require.Equal(t, types.StatusCancelled, got.Status)
}

func TestGatewayChallenge_SignedCountCancels(t *testing.T) {
	session, hosts := challengeSession(t, 94, &countingRenderer{n: 10}, "10000")
	nonce := runOneInference(t, session)
	rec := finishInference(t, session, nonce)
	exec := int(nonce % 3)
	require.True(t, session.QueueSignedCount(exec, nonce, mismatchCountSpan(t, hosts[exec], "escrow-1", nonce, rec.PromptHash)))
	require.NoError(t, session.SendPendingDiff(context.Background()))
	got, _ := session.StateMachine().GetInference(nonce)
	require.Equal(t, types.StatusCancelled, got.Status)
}

func TestGatewayChallenge_FalseEndCancels(t *testing.T) {
	session, hosts := challengeSession(t, 95, &countingRenderer{n: 10}, "10000")
	nonce := runOneInference(t, session)
	rec := finishInference(t, session, nonce)
	exec := int(nonce % 3)
	require.True(t, session.QueueFalseEnd(exec, nonce, falseEndSpan(t, hosts[exec], "escrow-1", nonce, rec.PromptHash)))
	require.NoError(t, session.SendPendingDiff(context.Background()))
	got, _ := session.StateMachine().GetInference(nonce)
	require.Equal(t, types.StatusCancelled, got.Status)
}

func TestGatewayChallenge_TokenCountCancels(t *testing.T) {
	session, hosts := challengeSession(t, 96, &countingRenderer{n: 10}, "10000")
	nonce := runOneInference(t, session)
	rec := finishInference(t, session, nonce)
	exec := int(nonce % 3)
	frame := signedTail(t, hosts[exec], "escrow-1", nonce, rec.PromptHash, 1)
	require.True(t, session.QueueTokenCount(exec, nonce, frame, rec.OutputTokens))
	require.NoError(t, session.SendPendingDiff(context.Background()))
	got, _ := session.StateMachine().GetInference(nonce)
	require.Equal(t, types.StatusCancelled, got.Status)
}

func TestGatewayChallenge_TokenCountBelowThresholdStaysFinished(t *testing.T) {
	session, hosts := challengeSession(t, 101, &countingRenderer{n: 10}, "10000")
	nonce := runOneInference(t, session)
	rec := finishInference(t, session, nonce)
	exec := int(nonce % 3)
	frame := signedTail(t, hosts[exec], "escrow-1", nonce, rec.PromptHash, rec.OutputTokens)
	require.False(t, session.QueueTokenCount(exec, nonce, frame, rec.OutputTokens))
	got, _ := session.StateMachine().GetInference(nonce)
	require.Equal(t, types.StatusFinished, got.Status)
}

func TestGatewayChallenge_EmptyResponseCancels(t *testing.T) {
	session, _ := challengeSession(t, 97, &countingRenderer{n: 10}, "10000")
	nonce := runOneInference(t, session)
	finishInference(t, session, nonce)
	body := []byte(`{"choices":[{"message":{"content":"stub"}}],"usage":{"prompt_tokens":80,"completion_tokens":40}}`)
	require.True(t, session.QueueEmptyResponse(nonce, body))
	require.NoError(t, session.SendPendingDiff(context.Background()))
	got, _ := session.StateMachine().GetInference(nonce)
	require.Equal(t, types.StatusCancelled, got.Status)
}

func TestGatewayChallenge_SignedErrorFails(t *testing.T) {
	event, envelope := signedErrorBodies(t, `data: {"error":{"message":"boom","type":"server_error"}}`)
	session, hosts := challengeSessionEngine(t, 102, &countingRenderer{n: 10}, "10000", errorEngine(t, envelope))
	nonce := runOneInference(t, session)
	rec := finishInference(t, session, nonce)
	exec := int(nonce % 3)
	span := signedErrorSpan(t, hosts[exec], "escrow-1", nonce, rec.PromptHash, event)
	msg := session.SignedErrorMessage(exec, nonce, envelope, span)
	require.NotNil(t, msg)
	result, err := session.SubmitSignedError(context.Background(), nonce, msg)
	require.NoError(t, err)
	require.True(t, result.Accepted)
	got, _ := session.StateMachine().GetInference(nonce)
	require.Equal(t, types.StatusFailed, got.Status)
	require.Equal(t, uint32(1), session.StateMachine().SnapshotState().HostStats[uint32(exec)].Failed)
}

func TestGatewayChallenge_ContextLengthPhraseIsNotSignedError(t *testing.T) {
	event, envelope := signedErrorBodies(t, `data: {"error":{"message":"context length exceeded","type":"BadRequestError"}}`)
	session, hosts := challengeSessionEngine(t, 103, &countingRenderer{n: 10}, "10000", errorEngine(t, envelope))
	nonce := runOneInference(t, session)
	rec := finishInference(t, session, nonce)
	exec := int(nonce % 3)
	span := signedErrorSpan(t, hosts[exec], "escrow-1", nonce, rec.PromptHash, event)
	require.Nil(t, session.SignedErrorMessage(exec, nonce, envelope, span))
	got, _ := session.StateMachine().GetInference(nonce)
	require.Equal(t, types.StatusFinished, got.Status)
}

func TestGatewayChallenge_UnsignedEmptyCancels(t *testing.T) {
	session, _ := challengeSession(t, 104, &countingRenderer{n: 10}, "10000")
	nonce := runOneInference(t, session)
	body := []byte(`{"choices":[{"message":{"content":"stub"}}],"usage":{"prompt_tokens":80,"completion_tokens":40}}`)
	result, err := session.ReviewUnsigned(context.Background(), nonce, testutil.TestPrompt, body)
	require.NoError(t, err)
	require.True(t, result.Accepted)
	got, _ := session.StateMachine().GetInference(nonce)
	require.Equal(t, types.StatusCancelled, got.Status)
}

func TestGatewayChallenge_UnsignedLegalRefusalFinishes(t *testing.T) {
	eng := stub.NewInferenceEngine()
	eng.OutputTokens = 0
	session, _ := challengeSessionEngine(t, 105, &countingRenderer{n: 150}, "200", eng)
	nonce := runOneInference(t, session)
	body := eng.ResponseBody
	result, err := session.ReviewUnsigned(context.Background(), nonce, testutil.TestPrompt, body)
	require.NoError(t, err)
	require.True(t, result.Accepted)
	got, _ := session.StateMachine().GetInference(nonce)
	require.Equal(t, types.StatusFinished, got.Status)
}

func TestGatewayChallenge_UnsignedRenderErrorFinishes(t *testing.T) {
	eng := stub.NewInferenceEngine()
	eng.OutputTokens = 0
	session, _ := challengeSessionEngine(t, 106, &countingRenderer{err: errRender}, "10000", eng)
	nonce := runOneInference(t, session)
	result, err := session.ReviewUnsigned(context.Background(), nonce, testutil.TestPrompt, eng.ResponseBody)
	require.NoError(t, err)
	require.True(t, result.Accepted)
	got, _ := session.StateMachine().GetInference(nonce)
	require.Equal(t, types.StatusFinished, got.Status)
}

func TestGatewayChallenge_UnsignedTokensDoNotPay(t *testing.T) {
	session, _ := challengeSession(t, 107, &countingRenderer{n: 10}, "10000")
	nonce := runOneInference(t, session)
	finishInference(t, session, nonce)
	body := []byte("data: {\"choices\":[{\"delta\":{\"content\":\"a\"}}]}\n\n")
	result, err := session.ReviewUnsigned(context.Background(), nonce, testutil.TestPrompt, body)
	require.NoError(t, err)
	require.False(t, result.Accepted)
	got, _ := session.StateMachine().GetInference(nonce)
	require.Equal(t, types.StatusFinished, got.Status)
	require.Zero(t, got.ValidationReserved)
	require.False(t, got.ValidationAccounted)
}

func TestGatewayChallenge_PayValidationStaysClosed(t *testing.T) {
	session, _ := challengeSession(t, 98, &countingRenderer{n: 10}, "10000")
	nonce := runOneInference(t, session)
	finishInference(t, session, nonce)
	require.False(t, session.RequestValidation(nonce))
	got, _ := session.StateMachine().GetInference(nonce)
	require.Equal(t, types.StatusFinished, got.Status)
	require.Zero(t, got.ValidationReserved)
	require.False(t, got.ValidationAccounted)
}

type countingRenderer struct {
	n   int
	err error
}

func (c *countingRenderer) CountPrompt(context.Context, []byte) (int, error) {
	if c.err != nil {
		return 0, c.err
	}
	return c.n, nil
}

var errRender = errorString("render")

type errorString string

func (e errorString) Error() string { return string(e) }

func challengeSession(t *testing.T, epoch uint64, renderer host.PromptRenderer, limit string) (*user.Session, []*signing.Secp256k1Signer) {
	t.Helper()
	return challengeSessionEngine(t, epoch, renderer, limit, nil)
}

func challengeSessionEngine(t *testing.T, epoch uint64, renderer host.PromptRenderer, limit string, engine devshard.InferenceEngine) (*user.Session, []*signing.Secp256k1Signer) {
	t.Helper()
	if engine == nil {
		engine = stub.NewInferenceEngine()
	}
	restoreRender := host.SetContextLimitRenderer(renderer)
	restoreArgs := host.SetContextLimitArgs(func(gotEpoch uint64, model string) []string {
		if gotEpoch == epoch && model == "llama" && limit != "" {
			return []string{"--max-model-len", limit}
		}
		return nil
	})
	t.Cleanup(func() {
		restoreRender()
		restoreArgs()
	})

	const numHosts = 3
	const balance = 100000
	hosts := make([]*signing.Secp256k1Signer, numHosts)
	for i := range hosts {
		hosts[i] = testutil.MustGenerateKey(t)
	}
	gateway := testutil.MustGenerateKey(t)
	group := testutil.MakeGroup(hosts)
	config := testutil.DefaultConfig(numHosts)
	verifier := signing.NewSecp256k1Verifier()
	clients := make([]user.HostClient, numHosts)
	for i := range hosts {
		sm := statetest.MustStateMachine(t, "escrow-1", config, group, balance, gateway.Address(), verifier)
		h, err := host.NewHost(sm, hosts[i], engine, "escrow-1", group, nil, host.WithGrace(10), host.WithEpochID(epoch))
		require.NoError(t, err)
		clients[i] = &user.InProcessClient{Host: h}
	}
	userSM := statetest.MustStateMachine(t, "escrow-1", config, group, balance, gateway.Address(), verifier)
	session, err := user.NewSession(userSM, gateway, "escrow-1", group, clients, verifier)
	require.NoError(t, err)
	return session, hosts
}

func runOneInference(t *testing.T, session *user.Session) uint64 {
	t.Helper()
	resp, err := session.SendInference(context.Background(), user.InferenceParams{
		Model: "llama", Prompt: testutil.TestPrompt,
		InputLength: 100, MaxTokens: testutil.TestMaxTokens, StartedAt: 1000,
	})
	require.NoError(t, err)
	require.NotZero(t, resp.InferenceID)
	return resp.InferenceID
}

func finishInference(t *testing.T, session *user.Session, nonce uint64) types.InferenceRecord {
	t.Helper()
	require.NoError(t, session.SendPendingDiff(context.Background()))
	rec, ok := session.StateMachine().GetInference(nonce)
	require.True(t, ok)
	require.Equal(t, types.StatusFinished, rec.Status)
	return rec
}

func errorEngine(t *testing.T, envelope []byte) *stub.InferenceEngine {
	t.Helper()
	eng := stub.NewInferenceEngine()
	sum := sha256.Sum256(envelope)
	eng.ResponseBody = envelope
	eng.ResponseHash = sum[:]
	if served, err := stub.HashServedView(envelope); err == nil {
		eng.ServedHash = served
	} else {
		eng.ServedHash = sum[:]
	}
	return eng
}

func signedErrorBodies(t *testing.T, line string) (event, envelope []byte) {
	t.Helper()
	var err error
	envelope, err = json.Marshal(completionapi.SerializedStreamedResponse{Events: []string{line}})
	require.NoError(t, err)
	return []byte(line + "\n\n"), envelope
}

func signedErrorSpan(t *testing.T, signer *signing.Secp256k1Signer, escrow string, inferenceID uint64, prompt, event []byte) *types.ChatFrameSpanEvidence {
	t.Helper()
	sum := types.ChatFrameCombine(types.ChatFrameSeed(escrow, inferenceID, prompt), [][]byte{types.ChatFrameChunkHash(event, 0)})
	return &types.ChatFrameSpanEvidence{
		SpanBytes:   append([]byte(nil), event...),
		ChunkHashes: [][]byte{types.ChatFrameChunkHash(event, 0)},
		Cur:         signFrame(t, signer, escrow, inferenceID, sum, 0, false),
	}
}

func contextLengthSpan() *types.ChatFrameSpanEvidence {
	return &types.ChatFrameSpanEvidence{
		SpanBytes: []byte("data: {\"error\":{\"message\":\"context length exceeded\"}}\n\n"),
	}
}

func emptyStrikeSpan(t *testing.T, signer *signing.Secp256k1Signer, escrow string, inferenceID uint64, prompt []byte, body string) *types.ChatFrameSpanEvidence {
	t.Helper()
	raw := []byte(body)
	sum := types.ChatFrameCombine(types.ChatFrameSeed(escrow, inferenceID, prompt), [][]byte{types.ChatFrameChunkHash(raw, 0)})
	return &types.ChatFrameSpanEvidence{
		SpanBytes:   raw,
		ChunkHashes: [][]byte{types.ChatFrameChunkHash(raw, 0)},
		Cur:         signFrame(t, signer, escrow, inferenceID, sum, 0, false),
	}
}

func falseEndSpan(t *testing.T, signer *signing.Secp256k1Signer, escrow string, inferenceID uint64, prompt []byte) *types.ChatFrameSpanEvidence {
	t.Helper()
	raw := []byte("data: {\"choices\":[{\"delta\":{\"content\":\"a\"}}]}\n\n")
	sum := types.ChatFrameCombine(types.ChatFrameSeed(escrow, inferenceID, prompt), [][]byte{types.ChatFrameChunkHash(raw, 1)})
	return &types.ChatFrameSpanEvidence{
		SpanBytes:            raw,
		ChunkHashes:          [][]byte{types.ChatFrameChunkHash(raw, 1)},
		ChunkLengths:         []uint32{uint32(len(raw))},
		ChunkTimestampUnixMs: []int64{1},
		Cur:                  signFrame(t, signer, escrow, inferenceID, sum, 1, true),
	}
}

func mismatchCountSpan(t *testing.T, signer *signing.Secp256k1Signer, escrow string, inferenceID uint64, prompt []byte) *types.ChatFrameSpanEvidence {
	t.Helper()
	raw := []byte("data: {\"choices\":[{\"delta\":{\"content\":\"a\"}}]}\n\n")
	sum := types.ChatFrameCombine(types.ChatFrameSeed(escrow, inferenceID, prompt), [][]byte{types.ChatFrameChunkHash(raw, 1)})
	return &types.ChatFrameSpanEvidence{
		SpanBytes:            raw,
		ChunkHashes:          [][]byte{types.ChatFrameChunkHash(raw, 1)},
		ChunkLengths:         []uint32{uint32(len(raw))},
		ChunkTimestampUnixMs: []int64{1},
		Cur:                  signFrame(t, signer, escrow, inferenceID, sum, 2, false),
	}
}

func signedTail(t *testing.T, signer *signing.Secp256k1Signer, escrow string, inferenceID uint64, prompt []byte, count uint64) *types.ChatFrameEvidence {
	t.Helper()
	raw := []byte("data: {\"choices\":[{\"delta\":{\"content\":\"a\"}}]}\n\n")
	sum := types.ChatFrameCombine(types.ChatFrameSeed(escrow, inferenceID, prompt), [][]byte{types.ChatFrameChunkHash(raw, 1)})
	return signFrame(t, signer, escrow, inferenceID, sum, count, true)
}

func signFrame(t *testing.T, signer *signing.Secp256k1Signer, escrow string, inferenceID uint64, sum []byte, count uint64, end bool) *types.ChatFrameEvidence {
	t.Helper()
	preimage, err := types.CanonicalSignedBytes(&types.ChatFrameSignatureContent{
		EscrowId: escrow, InferenceId: inferenceID, ContentHash: sum, TokenCount: count, EndOfStream: end,
	})
	require.NoError(t, err)
	full, err := signer.Sign(preimage)
	require.NoError(t, err)
	sig, err := signing.CompactSignature(full)
	require.NoError(t, err)
	return &types.ChatFrameEvidence{
		EscrowId: escrow, InferenceId: inferenceID, ContentHash: sum, TokenCount: count, EndOfStream: end, Sig: sig,
	}
}
