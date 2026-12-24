package transport

import (
	"context"
	"encoding/json"
	"testing"
	"testing/synctest"

	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	"devshard"
	"devshard/host"
	"devshard/internal/testutil"
	"devshard/transport/rpcpb"
	"devshard/types"
)

type heldVideoEngine struct {
	devshard.InferenceEngine
	release chan struct{}
}

func (e heldVideoEngine) Execute(context.Context, devshard.ExecuteRequest) (*devshard.ExecuteResult, error) {
	<-e.release
	return &devshard.ExecuteResult{ResponseHash: testutil.TestResponseHash, ServedHash: testutil.TestServedHash}, nil
}

// Test flow:
//  1. Start a video on a host whose engine holds it, and ask as a voter does.
//  2. Assert the answer shows the video and no finish.
//  3. Let it end, and assert the answer carries the finish and no video.
func TestAVideoIsShownUntilItsFinishIsQueued(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const inference = uint64(1)
		prompt := []byte(`{"max_tokens":50,"model":"llama","prompt":"a cat"}`)
		hash, err := devshard.CanonicalPromptHash(prompt)
		require.NoError(t, err)
		release := make(chan struct{})
		env := setupServerEnvEngine(t, heldVideoEngine{release: release}, nil)
		start := testutil.StartTx(inference)
		start.GetStartInference().PromptHash = hash
		start.GetStartInference().InputLength = uint64(len(prompt))
		payload := &host.InferencePayload{Prompt: prompt, Model: "llama", InputLength: uint64(len(prompt)), MaxTokens: testutil.TestMaxTokens, StartedAt: start.GetStartInference().StartedAt}
		receipt, _, err := env.server.host.ChallengeReceipt(t.Context(), inference, payload, []types.Diff{testutil.SignDiff(t, env.userSigner, "escrow-1", 1, []*types.DevshardTx{start})})
		require.NoError(t, err)
		require.NotEmpty(t, receipt)
		ask := func() (videoRequest []byte, hasFinish bool) {
			answer, err := env.server.ServeChallengeReceipt(t.Context(), ChallengeReceiptRequest{InferenceID: inference})
			require.NoError(t, err)
			txs, err := DevshardTxsFromBytes(answer.Mempool)
			require.NoError(t, err)
			for _, tx := range txs {
				hasFinish = hasFinish || tx.GetFinishInference() != nil
			}
			return answer.VideoRequest, hasFinish
		}

		videoRequest, hasFinish := ask()
		require.JSONEq(t, string(prompt), string(videoRequest))
		require.False(t, hasFinish)

		close(release)
		synctest.Wait()
		videoRequest, hasFinish = ask()
		require.Empty(t, videoRequest)
		require.True(t, hasFinish)
	})
}

// Test flow:
//  1. Encode an answer to a challenge without a video, and with one, for both transports.
//  2. Assert an unset video adds nothing to either encoding and a set one survives both.
func TestTheVideoRequestTravelsOnlyWhenSet(t *testing.T) {
	without := &ChallengeReceiptResponse{Receipt: []byte("r")}
	with := &ChallengeReceiptResponse{Receipt: []byte("r"), VideoRequest: []byte(`{"prompt":"a"}`)}

	encoded, err := json.Marshal(without)
	require.NoError(t, err)
	require.JSONEq(t, `{"receipt":"cg=="}`, string(encoded))
	message, err := proto.Marshal(ChallengeReceiptResponseToProto(without))
	require.NoError(t, err)
	bare, err := proto.Marshal(&rpcpb.ChallengeReceiptResponse{Receipt: []byte("r")})
	require.NoError(t, err)
	require.Equal(t, bare, message)

	encoded, err = json.Marshal(with)
	require.NoError(t, err)
	var fromJSON ChallengeReceiptResponse
	require.NoError(t, json.Unmarshal(encoded, &fromJSON))
	require.Equal(t, with.VideoRequest, fromJSON.VideoRequest)
	require.Equal(t, with.VideoRequest, ChallengeReceiptResponseFromProto(ChallengeReceiptResponseToProto(with)).VideoRequest)
}
