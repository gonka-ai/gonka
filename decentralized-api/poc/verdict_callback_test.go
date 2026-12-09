package poc_test

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"common/utils"
	"decentralized-api/apiconfig"
	"decentralized-api/broker"
	"decentralized-api/chainphase"
	"decentralized-api/cosmosclient"
	"decentralized-api/internal/server/mlnode"
	"decentralized-api/mlnodeclient"
	"decentralized-api/poc"

	"github.com/productscience/inference/x/inference/types"
	"github.com/stretchr/testify/require"
)

type verdictTestChain struct {
	broker.BrokerChainBridge
}

// The broker's periodic background sync can outlive this test.
func (verdictTestChain) GetHardwareNodes() (*types.QueryHardwareNodesResponse, error) {
	return nil, errors.New("hardware sync unavailable in callback test")
}

func (verdictTestChain) GetPocStageRecipe(height int64) (*types.QueryPocStageRecipeResponse, error) {
	return &types.QueryPocStageRecipeResponse{Found: true, Recipe: &types.PocStageRecipe{
		StageHeight: height, Scheme: types.PocScheme_POC_SCHEME_PREFILL,
		Models: []*types.PoCModelConfig{{ModelId: "test-model"}},
	}}, nil
}

type verdictVoteRecorder struct {
	cosmosclient.CosmosMessageClient
	votes []*types.MsgSubmitPocValidationsV2
}

func (r *verdictVoteRecorder) SubmitPocValidationsV2(msg *types.MsgSubmitPocValidationsV2) error {
	r.votes = append(r.votes, msg)
	return nil
}

func TestRedispatchOverdue_ValidatedCallbackRecoversLostJob(t *testing.T) {
	const height int64 = 100
	const callbackBase = "http://callback"
	require.True(t, poc.Verdicts.BeginStage(height))
	t.Cleanup(func() { poc.Verdicts.EndStage(height) })
	phase := &chainphase.ChainPhaseTracker{}
	phase.Update(chainphase.BlockInfo{Height: 220, Hash: "test-hash"},
		&types.Epoch{Index: 1, PocStartBlockHeight: height},
		&types.EpochParams{
			EpochLength: 1000, PocStageDuration: 100, PocExchangeDuration: 50,
			PocValidationDelay: 10, PocValidationDuration: 100,
		}, true, nil)
	clients := mlnodeclient.NewMockClientFactory()
	b := broker.NewBroker(verdictTestChain{}, phase, nil, callbackBase, clients, &apiconfig.ConfigManager{})
	recorder := &verdictVoteRecorder{}
	server := mlnode.NewServer(recorder, b)
	v := poc.NewOffChainValidator(recorder, b, phase, callbackBase, "", "", "", poc.DefaultValidationConfig(), nil, nil)
	nodes := []broker.NodeResponse{
		{Node: broker.Node{Host: "silent", PoCPort: 8080, NodeNum: 1, Models: map[string]broker.ModelArgs{"test-model": {}}}},
		{Node: broker.Node{Host: "responding", PoCPort: 8080, NodeNum: 2, Models: map[string]broker.ModelArgs{"test-model": {}}}},
	}
	// The two compressed keys identify distinct validatees on the callback path.
	keys := []string{
		"0279be667ef9dcbbac55a06295ce870b07029bfcdb2dce28d959f2815b16f81798",
		"0379be667ef9dcbbac55a06295ce870b07029bfcdb2dce28d959f2815b16f81798",
	}
	counter := 0
	for _, key := range keys {
		addr, err := utils.PubKeyHexToAddress(key)
		require.NoError(t, err)
		require.True(t, v.DispatchVerdictForTest(t.Context(), height, addr, key, nodes, &counter))
	}

	postVerdict := func(job *mlnodeclient.PoCGenerateRequestV2) {
		t.Helper()
		body, err := json.Marshal(mlnodeclient.ValidatedResultV2{
			BlockHeight: job.BlockHeight, PublicKey: job.PublicKey, NodeId: job.NodeId, NTotal: int64(len(job.Nonces)),
		})
		require.NoError(t, err)
		req := httptest.NewRequest(http.MethodPost, job.URL+"/validated", bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		resp := httptest.NewRecorder()
		server.ServeHTTP(resp, req)
		require.Equal(t, http.StatusOK, resp.Code, resp.Body.String())
	}
	silent := clients.GetClientForNode(nodes[0].Node.PoCUrl())
	answering := clients.GetClientForNode(nodes[1].Node.PoCUrl())
	require.NotNil(t, silent)
	require.NotNil(t, answering)
	require.NotNil(t, silent.LastGenerateV2Req)
	require.NotNil(t, answering.LastGenerateV2Req)
	require.Equal(t, keys[0], silent.LastGenerateV2Req.PublicKey)
	require.Equal(t, keys[1], answering.LastGenerateV2Req.PublicKey)

	now := time.Now().Add(11 * time.Minute)
	v.CheckVerdictsForTest(t.Context(), height, now)
	require.Equal(t, 1, answering.GenerateV2Called)
	postVerdict(answering.LastGenerateV2Req)
	v.CheckVerdictsForTest(t.Context(), height, now.Add(time.Minute))
	require.Equal(t, 2, answering.GenerateV2Called)
	require.Equal(t, keys[0], answering.LastGenerateV2Req.PublicKey)
	postVerdict(answering.LastGenerateV2Req)
	v.CheckVerdictsForTest(t.Context(), height, now.Add(2*time.Minute))
	require.Equal(t, 1, silent.GenerateV2Called)
	require.Equal(t, 2, answering.GenerateV2Called)

	require.Len(t, recorder.votes, 2)
	for i, key := range []string{keys[1], keys[0]} {
		addr, err := utils.PubKeyHexToAddress(key)
		require.NoError(t, err)
		require.Equal(t, height, recorder.votes[i].PocStageStartBlockHeight)
		require.Equal(t, []*types.PoCValidationEntryV2{{ParticipantAddress: addr, ModelId: "test-model", ValidatedWeight: 1}}, recorder.votes[i].Validations)
	}
	stats := poc.Verdicts.Stats(height)
	require.Equal(t, 2, stats.Dispatched)
	require.Equal(t, 2, stats.Answered)
	require.Equal(t, 1, stats.Redispatched)
	require.Equal(t, 1, stats.AnsweredRedispatch)
	require.Zero(t, stats.Lost)
	require.Empty(t, stats.LostByNode)
}
