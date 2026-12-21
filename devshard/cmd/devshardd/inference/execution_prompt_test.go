//go:build devshard_test

package inference

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
	"testing/synctest"

	devshardpkg "devshard"
	"devshard/chainoracle/blocks/headertime"
	"devshard/heightsync"
	"devshard/host"
	"devshard/internal/testutil"
	"devshard/signing"
	"devshard/state"
	"devshard/types"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Test flow:
//  1. Establish a signed height floor and submit a signed start with empty controls and no reasoning override.
//  2. Capture the execution request and replay the stored payload with enforced tokens.
//  3. Check both calls preserve the signed controls and the original prompt hash still verifies.
func TestSignedStartExecutionAndReplayPreservePromptControls(t *testing.T) {
	const prompt = `{"model":"llama","messages":[{"role":"user","content":"hi"}],"stream":true,"max_tokens":64,"thinking":true,"reasoning_effort":"max","logit_bias":{},"bad_words":[]}`
	const completion = `{"id":"test","object":"chat.completion","choices":[{"index":0,"message":{"role":"assistant","content":"Hi"},"finish_reason":"stop","logprobs":{"content":[{"token":"42","logprob":-0.1,"top_logprobs":[{"token":"42","logprob":-0.1},{"token":"43","logprob":-1.2}]}]}}],"usage":{"prompt_tokens":7,"completion_tokens":1}}`
	const epoch = 1
	ctx := t.Context()
	job := signedPromptExecutionJob(t, []byte(prompt))
	original, err := devshardpkg.CanonicalizeCommittedPrompt([]byte(prompt))
	require.NoError(t, err)
	promptHash := sha256.Sum256(original)
	require.Equal(t, promptHash[:], job.PromptHash)

	newResponse := func() *http.Response {
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": {"application/json"}},
			Body:       io.NopCloser(strings.NewReader(completion)),
		}
	}
	store := &memoryPayloads{}
	var execution, replay map[string]any
	result, err := executeInference(ctx, *job, store, epoch,
		func(_ context.Context, _ string, body []byte) (*http.Response, error) {
			require.NoError(t, json.Unmarshal(body, &execution))
			return newResponse(), nil
		}, fixedChainParams{}, false, fixedVocabularySize(0))
	require.NoError(t, err)

	request := devshardpkg.ValidateRequest{
		EscrowID: job.EscrowID, InferenceID: job.InferenceID, EpochID: epoch, Model: job.Model,
		PromptHash: job.PromptHash, ResponseHash: result.ResponseHash, ServedHash: result.ServedHash,
		InputTokens: result.InputTokens, OutputTokens: result.OutputTokens,
	}
	fetch := func(ctx context.Context, request devshardpkg.ValidateRequest, _ string, epoch uint64) ([]byte, []byte, error) {
		storedPrompt, storedResponse, err := store.Retrieve(ctx, request.EscrowID, request.InferenceID, epoch)
		require.NoError(t, err)
		require.Equal(t, original, storedPrompt, "stored prompt must retain the signed fields")
		require.NoError(t, verifyFetchedPayloadHashes(request, storedPrompt, storedResponse))
		return storedPrompt, storedResponse, nil
	}
	validator := newFaultTestValidator(epoch, true, fetch,
		func(_ context.Context, _, _ string, body []byte) (*http.Response, error) {
			require.NoError(t, json.Unmarshal(body, &replay))
			return newResponse(), nil
		}, nil)
	verdict, err := validator.Validate(ctx, request)
	require.NoError(t, err)
	require.True(t, verdict.Valid)

	for _, call := range []struct {
		name string
		body map[string]any
	}{{"execution", execution}, {"ML replay", replay}} {
		require.NotEmpty(t, call.body, "%s did not reach ML", call.name)
		assert.NotContains(t, call.body, "include_reasoning", "%s must preserve an omitted option", call.name)
		assert.Equal(t, true, call.body["thinking"], "%s must preserve thinking", call.name)
		assert.Equal(t, "max", call.body["reasoning_effort"], "%s must preserve reasoning_effort", call.name)
		assert.EqualValues(t, job.InferenceID, call.body["seed"], "%s must use the inference ID as the seed", call.name)
		assert.Equal(t, map[string]any{}, call.body["logit_bias"])
		assert.Equal(t, []any{}, call.body["bad_words"])
	}
	require.Contains(t, replay, "enforced_tokens")
	delete(replay, "enforced_tokens")
	require.Equal(t, execution, replay)
	require.Equal(t, prompt, string(job.Prompt))
	require.Equal(t, promptHash[:], job.PromptHash)
	storedPrompt, _, err := store.Retrieve(ctx, request.EscrowID, request.InferenceID, epoch)
	require.NoError(t, err)
	require.Equal(t, original, storedPrompt)
}

func signedPromptExecutionJob(t *testing.T, prompt []byte) *devshardpkg.ExecuteRequest {
	t.Helper()
	response, err := submitSignedPrompt(t, prompt)
	require.NoError(t, err)
	require.NotEmpty(t, response.Receipt)
	require.NotNil(t, response.ExecutionJob)
	return response.ExecutionJob
}

// Test flow:
//  1. Sign valid starts with one unsupported token control each, bypassing gateway normalization.
//  2. Require a payload refusal with no receipt or execution job.
func TestSignedStartRefusesUnsupportedTokenControls(t *testing.T) {
	for _, field := range []string{
		`"logit_bias":{"42":-10}`, `"bad_words":["hi"]`, `"allowed_token_ids":[]`,
		`"truncate_prompt_tokens":null`, `"include_reasoning":false`,
	} {
		t.Run(field, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				prompt := `{"model":"llama","messages":[{"role":"user","content":"hi"}],"max_tokens":64,` + field + "}"
				response, err := submitSignedPrompt(t, []byte(prompt))
				require.ErrorIs(t, err, types.ErrPayloadMismatch)
				require.ErrorContains(t, err, "unsupported token control")
				require.Nil(t, response)
			})
		})
	}
}

func submitSignedPrompt(t *testing.T, prompt []byte) (*host.HostResponse, error) {
	t.Helper()
	const escrowID, version = "escrow-1", "v7"
	const balance, inferenceID, height, timeMs = 10000, 3, 100, 1000
	owner := testutil.MustGenerateKey(t)
	signers := []*signing.Secp256k1Signer{
		testutil.MustGenerateKey(t), testutil.MustGenerateKey(t), testutil.MustGenerateKey(t), testutil.MustGenerateKey(t),
	}
	group := testutil.MakeGroup(signers)
	config := testutil.DefaultConfig(len(group))
	store := testutil.MustMemoryStore(t, escrowID, owner.Address(), config, group, balance)
	machine, err := state.NewStateMachine(escrowID, config, group, balance, owner.Address(), signing.NewSecp256k1Verifier(), store,
		state.WithVersion(version), state.WithHeaderTimes(headertime.New()), state.WithHeartbeatConfig(heightsync.HeartbeatConfig{}))
	require.NoError(t, err)
	h, err := host.NewHost(machine, signers[inferenceID%len(signers)], nil, escrowID, group, nil,
		host.WithChainOracle(host.StaticTipOracle(height)))
	require.NoError(t, err)
	t.Cleanup(h.Close)

	block := []byte{0xaa}
	heartbeat := &types.DevshardTx{Tx: &types.DevshardTx_Heartbeat{Heartbeat: &types.MsgHeartbeat{
		SlotsNum: uint64(len(group)), Reason: string(heightsync.ReasonQuietSession),
	}}}
	ack := &types.MsgHeightAck{
		RefNonce: 1, SlotId: 1, ObservedHeight: height, ObservedBlockHash: block,
		ObservedTimeMs: timeMs, SyncState: types.SyncState_SYNCED, PeerSeen: []byte{0xff},
	}
	require.NoError(t, heightsync.SignAck(signers[1], ack))
	start := testutil.StartTxVersioned(inferenceID, version)
	msg := start.GetStartInference()
	msg.PromptHash, err = devshardpkg.CanonicalPromptHash(prompt)
	require.NoError(t, err)
	msg.InputLength = uint64(len(prompt))
	msg.ObservedHeight, msg.ObservedBlockHash, msg.ObservedTimeMs = height, block, timeMs

	return h.HandleRequest(t.Context(), host.HostRequest{
		Nonce: inferenceID,
		Diffs: []types.Diff{
			testutil.SignDiff(t, owner, escrowID, 1, []*types.DevshardTx{heartbeat}),
			testutil.SignDiff(t, owner, escrowID, 2, []*types.DevshardTx{{Tx: &types.DevshardTx_HeightAck{HeightAck: ack}}}),
			testutil.SignDiff(t, owner, escrowID, inferenceID, []*types.DevshardTx{start}),
		},
		Payload: &host.InferencePayload{
			Prompt: prompt, Model: msg.Model, InputLength: msg.InputLength, MaxTokens: msg.MaxTokens,
		},
	})
}
