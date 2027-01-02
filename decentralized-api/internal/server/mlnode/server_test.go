package mlnode

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"common/utils"
	"decentralized-api/apiconfig"
	"decentralized-api/broker"
	"decentralized-api/chainphase"
	"decentralized-api/cosmosclient"
	"decentralized-api/mlnodeclient"
	"decentralized-api/observability"
	"decentralized-api/poc"
	"decentralized-api/poc/artifacts"

	"github.com/productscience/inference/x/inference/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

type stubBrokerChainBridge struct {
	models         []string
	scheme         types.PocScheme
	seqLen         int64
	decodeSteps    int64
	frozenScheme   types.PocScheme
	frozenSeqLen   int64
	frozenMax      int64
	overrideFrozen bool
}

const (
	testModelA = "model-a"
	testModelB = "org/model-b"
)

func (s stubBrokerChainBridge) GetHardwareNodes() (*types.QueryHardwareNodesResponse, error) {
	return &types.QueryHardwareNodesResponse{}, nil
}

func (s stubBrokerChainBridge) SubmitHardwareDiff(diff *types.MsgSubmitHardwareDiff) error {
	return nil
}

func (s stubBrokerChainBridge) GetBlockHash(height int64) (string, error) {
	return "", nil
}

func (s stubBrokerChainBridge) GetGovernanceModels() (*types.QueryModelsAllResponse, error) {
	models := make([]types.Model, 0, len(s.models))
	for _, modelID := range s.models {
		models = append(models, types.Model{Id: modelID})
	}
	return &types.QueryModelsAllResponse{Model: models}, nil
}

func (s stubBrokerChainBridge) GetCurrentEpochGroupData() (*types.QueryCurrentEpochGroupDataResponse, error) {
	return &types.QueryCurrentEpochGroupDataResponse{}, nil
}

func (s stubBrokerChainBridge) GetEpochGroupDataByModelId(pocHeight uint64, modelId string) (*types.QueryGetEpochGroupDataResponse, error) {
	return &types.QueryGetEpochGroupDataResponse{}, nil
}

func (s stubBrokerChainBridge) GetPreservedNodesSnapshot() (*types.QueryPreservedNodesSnapshotResponse, error) {
	return &types.QueryPreservedNodesSnapshotResponse{Found: false}, nil
}

func (s stubBrokerChainBridge) GetParams() (*types.QueryParamsResponse, error) {
	return &types.QueryParamsResponse{
		Params: types.Params{
			PocParams: &types.PocParams{
				PocScheme: s.scheme,
				Models:    s.recipeModels(s.scheme, s.seqLen, s.decodeSteps),
			},
		},
	}, nil
}

func recipeModel(id string, scheme types.PocScheme, seqLen, decodeSteps int64) *types.PoCModelConfig {
	return &types.PoCModelConfig{
		ModelId: id,
		Schemes: []*types.PocSchemeParams{{
			Scheme:      scheme,
			SeqLen:      seqLen,
			DecodeSteps: decodeSteps,
		}},
	}
}

func (s stubBrokerChainBridge) recipeModels(scheme types.PocScheme, seqLen, decodeSteps int64) []*types.PoCModelConfig {
	if len(s.models) == 0 {
		return []*types.PoCModelConfig{
			recipeModel(testModelA, scheme, seqLen, decodeSteps),
			recipeModel(testModelB, scheme, seqLen, decodeSteps),
		}
	}
	models := make([]*types.PoCModelConfig, 0, len(s.models))
	for _, id := range s.models {
		models = append(models, recipeModel(id, scheme, seqLen, decodeSteps))
	}
	return models
}

func (s stubBrokerChainBridge) GetPocStageRecipe(stageHeight int64) (*types.QueryPocStageRecipeResponse, error) {
	scheme, seqLen, decodeSteps := s.scheme, s.seqLen, s.decodeSteps
	if s.overrideFrozen {
		scheme, seqLen, decodeSteps = s.frozenScheme, s.frozenSeqLen, s.frozenMax
	}
	return &types.QueryPocStageRecipeResponse{
		Found: true,
		Recipe: &types.PocStageRecipe{
			StageHeight: stageHeight,
			Scheme:      scheme,
			Models:      s.recipeModels(scheme, seqLen, decodeSteps),
		},
	}, nil
}

func (s stubBrokerChainBridge) GetEpochPocRecipe(epochIndex uint64) (*types.QueryPocStageRecipeResponse, error) {
	return s.GetPocStageRecipe(int64(epochIndex))
}

func newMLNodeTestBroker(t *testing.T, phase types.EpochPhase, modelIDs ...string) *broker.Broker {
	return newMLNodeTestBrokerWithRecipe(t, phase, types.PocScheme_POC_SCHEME_PREFILL, 1, 0, modelIDs...)
}

func newMLNodeTestBrokerWithRecipe(t *testing.T, phase types.EpochPhase, scheme types.PocScheme, seqLen, decodeSteps int64, modelIDs ...string) *broker.Broker {
	t.Helper()
	return newMLNodeTestBrokerWithBridge(t, phase, stubBrokerChainBridge{
		models: modelIDs, scheme: scheme, seqLen: seqLen, decodeSteps: decodeSteps,
	})
}

func newMLNodeTestBrokerWithBridge(t *testing.T, phase types.EpochPhase, bridge stubBrokerChainBridge) *broker.Broker {
	t.Helper()

	tracker := &chainphase.ChainPhaseTracker{}
	tracker.Update(
		chainphase.BlockInfo{Height: 110, Hash: "test-hash"},
		&types.Epoch{Index: 1, PocStartBlockHeight: 100},
		&types.EpochParams{
			EpochLength:           1000,
			EpochShift:            0,
			PocStageDuration:      100,
			PocExchangeDuration:   50,
			PocValidationDelay:    10,
			PocValidationDuration: 100,
		},
		true,
		nil,
	)
	testBroker := broker.NewBroker(
		bridge,
		tracker,
		nil,
		"http://callback",
		mlnodeclient.NewMockClientFactory(),
		&apiconfig.ConfigManager{},
	)

	switch phase {
	case types.PoCValidatePhase:
		tracker.Update(chainphase.BlockInfo{Height: 220, Hash: "test-hash"}, &types.Epoch{Index: 1, PocStartBlockHeight: 100}, &types.EpochParams{
			EpochLength:           1000,
			EpochShift:            0,
			PocStageDuration:      100,
			PocExchangeDuration:   50,
			PocValidationDelay:    10,
			PocValidationDuration: 100,
		}, true, nil)
	case types.PoCGeneratePhase:
		// already set above
	}

	models := make(map[string]apiconfig.ModelConfig, len(bridge.models))
	for _, modelID := range bridge.models {
		models[modelID] = apiconfig.ModelConfig{}
	}

	loadResp := testBroker.LoadNodeToBroker(&apiconfig.InferenceNodeConfig{
		Host:             "127.0.0.1",
		InferenceSegment: "/inference",
		InferencePort:    8081,
		PoCSegment:       "/poc",
		PoCPort:          8082,
		Models:           models,
		Id:               "node-1",
		MaxConcurrent:    1,
	})
	resp := <-loadResp
	if resp.Error != nil {
		t.Fatalf("LoadNodeToBroker failed: %v", resp.Error)
	}

	return testBroker
}

func TestMetricsRoute_ExposesDefaultRegistry(t *testing.T) {
	server := NewServer(nil, newMLNodeTestBroker(t, types.PoCGeneratePhase, testModelA))
	require.NotNil(t, server.e.Server.ConnState, "ConnState hook must be wired (regression for b53fd8fcd)")

	// Seed a decentralized_api_* series so the exposition is non-vacuous.
	tracer := &observability.InferenceTracer{}
	_, op := tracer.StartRequest(t.Context(), http.MethodGet)
	op.Finish(nil)

	req := httptest.NewRequest(http.MethodGet, "/metrics", nil)
	rec := httptest.NewRecorder()
	server.e.ServeHTTP(rec, req)

	require.Equal(t, http.StatusOK, rec.Code)
	body := rec.Body.String()
	require.Contains(t, body, "decentralized_api_inference_active_operations")
	require.Contains(t, body, "go_")
}

func TestDevshardSDTargets_Shape(t *testing.T) {
	cm := &apiconfig.ConfigManager{}
	cm.SetDevshardVersions(apiconfig.DevshardVersionsCache{
		Versions: []apiconfig.DevshardVersion{
			{Name: "v2", Binary: "https://example/v2", SHA256: "abc"},
			{Name: "v4", Binary: "https://example/v4", SHA256: "def"},
			{Name: "", Binary: "ignored", SHA256: "x"},
		},
	})
	server := NewServer(nil, newMLNodeTestBroker(t, types.PoCGeneratePhase, testModelA), WithConfigManager(cm))

	req := httptest.NewRequest(http.MethodGet, "/sd/devshardd", nil)
	rec := httptest.NewRecorder()
	server.e.ServeHTTP(rec, req)

	require.Equal(t, http.StatusOK, rec.Code)
	var groups []prometheusTargetGroup
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &groups))
	require.Len(t, groups, 2)
	require.Equal(t, []string{"versiond:8080"}, groups[0].Targets)
	require.Equal(t, "v2", groups[0].Labels["version"])
	require.Equal(t, "/v2/metrics", groups[0].Labels["__metrics_path__"])
	require.Equal(t, "devshardd", groups[0].Labels["service"])
	require.Equal(t, "v4", groups[1].Labels["version"])
	require.Equal(t, "/v4/metrics", groups[1].Labels["__metrics_path__"])
}

func TestDevshardSDTargets_EmptyWithoutConfigManager(t *testing.T) {
	server := NewServer(nil, newMLNodeTestBroker(t, types.PoCGeneratePhase, testModelA))

	req := httptest.NewRequest(http.MethodGet, "/sd/devshardd", nil)
	rec := httptest.NewRecorder()
	server.e.ServeHTTP(rec, req)

	require.Equal(t, http.StatusOK, rec.Code)
	require.Equal(t, "[]", strings.TrimSpace(rec.Body.String()))
}

func TestV2GeneratedCallbackRequiresModelScopedRoute(t *testing.T) {
	artifactStore := artifacts.NewManagedArtifactStore(t.TempDir(), 3)
	defer artifactStore.Close()
	artifactStore.ActivateStage(100)

	server := NewServer(nil, newMLNodeTestBroker(t, types.PoCGeneratePhase, testModelA, testModelB), WithArtifactStore(artifactStore))

	body, err := json.Marshal(map[string]any{
		"block_hash":   "abc",
		"block_height": 100,
		"public_key":   "pub",
		"node_id":      1,
		"artifacts": []map[string]any{
			{"nonce": 1, "vector_b64": base64.StdEncoding.EncodeToString([]byte{1, 2, 3})},
		},
	})
	assert.NoError(t, err)

	unscopedReq := httptest.NewRequest(http.MethodPost, "/v2/poc-batches/generated", bytes.NewReader(body))
	unscopedReq.Header.Set("Content-Type", "application/json")
	unscopedRec := httptest.NewRecorder()
	server.e.ServeHTTP(unscopedRec, unscopedReq)
	assert.Equal(t, http.StatusNotFound, unscopedRec.Code)

	scopedReq := httptest.NewRequest(http.MethodPost, "/v2/poc-batches/model-a/generated", bytes.NewReader(body))
	scopedReq.Header.Set("Content-Type", "application/json")
	scopedRec := httptest.NewRecorder()
	server.e.ServeHTTP(scopedRec, scopedReq)
	assert.Equal(t, http.StatusOK, scopedRec.Code)

	secondReq := httptest.NewRequest(http.MethodPost, "/v2/poc-batches/org%252Fmodel-b/generated", bytes.NewReader(body))
	secondReq.Header.Set("Content-Type", "application/json")
	secondRec := httptest.NewRecorder()
	server.e.ServeHTTP(secondRec, secondReq)
	assert.Equal(t, http.StatusOK, secondRec.Code)

	modelStore, err := artifactStore.GetStore(100, testModelA)
	assert.NoError(t, err)
	assert.Equal(t, uint32(1), modelStore.Count())

	otherStore, err := artifactStore.GetStore(100, testModelB)
	assert.NoError(t, err)
	assert.Equal(t, uint32(1), otherStore.Count())
}

func postGeneratedBatch(t *testing.T, server *Server, modelID string, blockHeight int64) *httptest.ResponseRecorder {
	t.Helper()
	body, err := json.Marshal(map[string]any{
		"block_hash":   "abc",
		"block_height": blockHeight,
		"public_key":   "pub",
		"node_id":      1,
		"artifacts": []map[string]any{
			{"nonce": 1, "vector_b64": base64.StdEncoding.EncodeToString([]byte{1, 2, 3})},
		},
	})
	assert.NoError(t, err)
	req := httptest.NewRequest(http.MethodPost, "/v2/poc-batches/"+modelID+"/generated", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	server.e.ServeHTTP(rec, req)
	return rec
}

func TestV2GeneratedCallbackRejectsWrongStageHeight(t *testing.T) {
	artifactStore := artifacts.NewManagedArtifactStore(t.TempDir(), 3)
	defer artifactStore.Close()
	artifactStore.ActivateStage(100)

	server := NewServer(nil, newMLNodeTestBroker(t, types.PoCGeneratePhase, testModelA), WithArtifactStore(artifactStore))
	rec := postGeneratedBatch(t, server, testModelA, 999)
	assert.Equal(t, http.StatusBadRequest, rec.Code)

	_, err := artifactStore.GetStore(100, testModelA)
	assert.Error(t, err)
}

func TestV2GeneratedCallback_ChallengeStageRejectsOldHeight(t *testing.T) {
	poc.OpenChallenges.Reset()
	t.Cleanup(poc.OpenChallenges.Reset)
	poc.OpenChallenges.Replace("me", []*types.OpenPoCChallenge{{
		Challenge: &types.PoCChallenge{
			Target:      "me",
			StartHeight: 777,
			Seed:        []byte{1},
		},
		Finish:     2000,
		Generating: true,
	}}, 0)

	testBroker := newMLNodeTestBroker(t, types.PoCGeneratePhase, testModelA)
	testBroker.GetPhaseTracker().Update(
		chainphase.BlockInfo{Height: 800, Hash: "test-hash"},
		&types.Epoch{Index: 1, PocStartBlockHeight: 100},
		&types.EpochParams{
			EpochLength:           1000,
			EpochShift:            0,
			PocStageDuration:      100,
			PocExchangeDuration:   50,
			PocValidationDelay:    10,
			PocValidationDuration: 100,
		},
		true,
		nil,
	)

	artifactStore := artifacts.NewManagedArtifactStore(t.TempDir(), 3)
	defer artifactStore.Close()
	server := NewServer(nil, testBroker, WithArtifactStore(artifactStore))

	old := postGeneratedBatch(t, server, testModelA, 100)
	assert.Equal(t, http.StatusBadRequest, old.Code)

	ok := postGeneratedBatch(t, server, testModelA, 777)
	assert.Equal(t, http.StatusOK, ok.Code)

	_, err := artifactStore.GetStore(100, testModelA)
	assert.Error(t, err)
	modelStore, err := artifactStore.GetStore(777, testModelA)
	assert.NoError(t, err)
	assert.Equal(t, uint32(1), modelStore.Count())
}

func TestV3GeneratedCallback_ChallengeUsesFrozenEpochRecipe(t *testing.T) {
	poc.OpenChallenges.Reset()
	t.Cleanup(poc.OpenChallenges.Reset)
	poc.OpenChallenges.Replace("me", []*types.OpenPoCChallenge{{
		Challenge: &types.PoCChallenge{
			Target:      "me",
			StartHeight: 777,
			Seed:        []byte{1},
		},
		Finish:     2000,
		Generating: true,
	}}, 0)

	testBroker := newMLNodeTestBrokerWithBridge(t, types.PoCGeneratePhase, stubBrokerChainBridge{
		models:         []string{testModelA},
		scheme:         types.PocScheme_POC_SCHEME_PREFILL,
		seqLen:         128,
		overrideFrozen: true,
		frozenScheme:   types.PocScheme_POC_SCHEME_DECODE,
		frozenSeqLen:   256,
		frozenMax:      2,
	})
	testBroker.GetPhaseTracker().Update(
		chainphase.BlockInfo{Height: 800, Hash: "test-hash"},
		&types.Epoch{Index: 1, PocStartBlockHeight: 100},
		&types.EpochParams{
			EpochLength:           1000,
			EpochShift:            0,
			PocStageDuration:      100,
			PocExchangeDuration:   50,
			PocValidationDelay:    10,
			PocValidationDuration: 100,
		},
		true,
		nil,
	)

	artifactStore := artifacts.NewManagedArtifactStore(t.TempDir(), 3)
	defer artifactStore.Close()
	server := NewServer(nil, testBroker, WithArtifactStore(artifactStore))

	rec := postGeneratedBatch(t, server, testModelA, 777)
	require.Equal(t, http.StatusBadRequest, rec.Code, "v2 must not interpret a DECODE stage as PREFILL")
	body, err := json.Marshal(map[string]any{
		"block_height": 777, "public_key": "pub", "node_id": 1,
		"artifacts": []map[string]any{{"nonce": 1, "k_points_steps": []int{1, 2, 3}}},
	})
	require.NoError(t, err)
	req := httptest.NewRequest(http.MethodPost, "/v3/poc-batches/model-a/generated", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	rec = httptest.NewRecorder()
	server.e.ServeHTTP(rec, req)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	modelStore, err := artifactStore.GetStore(777, testModelA)
	assert.NoError(t, err)
	assert.Equal(t, uint32(1), modelStore.Count())
}

func TestV2ValidatedCallbackUsesPathModelID(t *testing.T) {
	mockRecorder := &cosmosclient.MockCosmosMessageClient{}
	mockRecorder.
		On("SubmitPocValidationsV2", mock.MatchedBy(func(msg *types.MsgSubmitPocValidationsV2) bool {
			return msg != nil &&
				msg.PocStageStartBlockHeight == 100 &&
				len(msg.Validations) == 1 &&
				msg.Validations[0].ModelId == testModelA
		})).
		Return(nil).
		Once()

	server := NewServer(mockRecorder, newMLNodeTestBroker(t, types.PoCValidatePhase, testModelA))

	body, err := json.Marshal(map[string]any{
		"block_hash":      "abc",
		"block_height":    100,
		"public_key":      "02b463f7f42e5f4f1d2d0bb1c4b9f8d2c3b1a09c72fbc5d0b8d4c53b37f6f2a540",
		"node_id":         1,
		"n_total":         5,
		"n_mismatch":      0,
		"mismatch_nonces": []int{},
		"p_value":         1.0,
		"fraud_detected":  false,
	})
	assert.NoError(t, err)

	req := httptest.NewRequest(http.MethodPost, "/v2/poc-batches/model-a/validated", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()

	server.e.ServeHTTP(rec, req)
	assert.Equal(t, http.StatusOK, rec.Code)
	mockRecorder.AssertExpectations(t)
}

func TestV2ValidatedCallbackSubmitsChallengeMsg(t *testing.T) {
	const pubKey = "02b463f7f42e5f4f1d2d0bb1c4b9f8d2c3b1a09c72fbc5d0b8d4c53b37f6f2a540"
	target, err := utils.PubKeyHexToAddress(pubKey)
	require.NoError(t, err)

	poc.OpenChallenges.Reset()
	t.Cleanup(poc.OpenChallenges.Reset)
	poc.OpenChallenges.Replace("me", []*types.OpenPoCChallenge{{
		Challenge: &types.PoCChallenge{
			Target:      target,
			StartHeight: 500,
		},
		Finish:     900,
		Generating: false,
	}}, 0)

	mockRecorder := &cosmosclient.MockCosmosMessageClient{}
	mockRecorder.
		On("SubmitPoCChallengeValidations", mock.MatchedBy(func(msg *types.MsgSubmitPoCChallengeValidations) bool {
			return msg != nil &&
				msg.PocStageStartBlockHeight == 500 &&
				len(msg.Validations) == 1 &&
				msg.Validations[0].ModelId == testModelA &&
				msg.Validations[0].ParticipantAddress == target
		})).
		Return(nil).
		Once()

	server := NewServer(mockRecorder, newMLNodeTestBroker(t, types.PoCValidatePhase, testModelA))

	body, err := json.Marshal(map[string]any{
		"block_hash":      "abc",
		"block_height":    500,
		"public_key":      pubKey,
		"node_id":         1,
		"n_total":         5,
		"n_mismatch":      0,
		"mismatch_nonces": []int{},
		"p_value":         1.0,
		"fraud_detected":  false,
	})
	assert.NoError(t, err)

	req := httptest.NewRequest(http.MethodPost, "/v2/poc-batches/model-a/validated", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	server.e.ServeHTTP(rec, req)
	assert.Equal(t, http.StatusOK, rec.Code)
	mockRecorder.AssertExpectations(t)
	mockRecorder.AssertNotCalled(t, "SubmitPocValidationsV2", mock.Anything)
}

func TestV2ValidatedCallback_HeightCollisionUsesRegularMsg(t *testing.T) {
	const pubKey = "02b463f7f42e5f4f1d2d0bb1c4b9f8d2c3b1a09c72fbc5d0b8d4c53b37f6f2a540"
	poc.OpenChallenges.Reset()
	t.Cleanup(poc.OpenChallenges.Reset)
	poc.OpenChallenges.Replace("me", []*types.OpenPoCChallenge{{
		Challenge: &types.PoCChallenge{
			Target:      "gonka1someoneelse",
			StartHeight: 500,
		},
		Finish:     900,
		Generating: false,
	}}, 0)

	mockRecorder := &cosmosclient.MockCosmosMessageClient{}
	mockRecorder.
		On("SubmitPocValidationsV2", mock.MatchedBy(func(msg *types.MsgSubmitPocValidationsV2) bool {
			return msg != nil && msg.PocStageStartBlockHeight == 500
		})).
		Return(nil).
		Once()

	server := NewServer(mockRecorder, newMLNodeTestBroker(t, types.PoCValidatePhase, testModelA))
	body, err := json.Marshal(map[string]any{
		"block_hash":      "abc",
		"block_height":    500,
		"public_key":      pubKey,
		"node_id":         1,
		"n_total":         5,
		"n_mismatch":      0,
		"mismatch_nonces": []int{},
		"p_value":         1.0,
		"fraud_detected":  false,
	})
	assert.NoError(t, err)
	req := httptest.NewRequest(http.MethodPost, "/v2/poc-batches/model-a/validated", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	server.e.ServeHTTP(rec, req)
	assert.Equal(t, http.StatusOK, rec.Code)
	mockRecorder.AssertExpectations(t)
	mockRecorder.AssertNotCalled(t, "SubmitPoCChallengeValidations", mock.Anything)
}

func TestGetVersions_OracleJSONContract(t *testing.T) {
	cm := &apiconfig.ConfigManager{}
	cm.SetDevshardVersions(apiconfig.DevshardVersionsCache{
		Versions: []apiconfig.DevshardVersion{
			{Name: "v1", Binary: "https://example/v1.zip", SHA256: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"},
		},
	})
	server := NewServer(nil, nil, WithConfigManager(cm))

	req := httptest.NewRequest(http.MethodGet, "/versions", nil)
	rec := httptest.NewRecorder()
	server.e.ServeHTTP(rec, req)
	assert.Equal(t, http.StatusOK, rec.Code)

	var body struct {
		Versions []struct {
			Name   string `json:"name"`
			Binary string `json:"binary"`
			SHA256 string `json:"sha256"`
		} `json:"versions"`
	}
	assert.NoError(t, json.Unmarshal(rec.Body.Bytes(), &body))
	assert.Len(t, body.Versions, 1)
	assert.Equal(t, "v1", body.Versions[0].Name)
	assert.Equal(t, "https://example/v1.zip", body.Versions[0].Binary)
	assert.Equal(t, "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", body.Versions[0].SHA256)
}

func TestV2ValidatedCallback_AbstainsOnNanSteps(t *testing.T) {
	mockRecorder := &cosmosclient.MockCosmosMessageClient{}
	server := NewServer(mockRecorder, newMLNodeTestBroker(t, types.PoCValidatePhase, testModelA))

	body, err := json.Marshal(map[string]any{
		"block_hash":      "abc",
		"block_height":    100,
		"public_key":      "02b463f7f42e5f4f1d2d0bb1c4b9f8d2c3b1a09c72fbc5d0b8d4c53b37f6f2a540",
		"node_id":         1,
		"n_total":         5,
		"n_mismatch":      0,
		"n_nan_steps":     2,
		"mismatch_nonces": []int{},
		"p_value":         1.0,
		"fraud_detected":  false,
	})
	assert.NoError(t, err)

	req := httptest.NewRequest(http.MethodPost, "/v2/poc-batches/model-a/validated", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	server.e.ServeHTTP(rec, req)

	assert.Equal(t, http.StatusOK, rec.Code)
	mockRecorder.AssertNotCalled(t, "SubmitPocValidationsV2", mock.Anything)
}

// Test flow:
//  1. Start tracking the validation job of one participant.
//  2. Post a /validated callback the API node abstains on.
//  3. The job counts as answered, and no vote is submitted.
func TestV2ValidatedCallback_AbstentionAnswersTheValidationJob(t *testing.T) {
	const stageHeight = 100
	const participantPublicKey = "02b463f7f42e5f4f1d2d0bb1c4b9f8d2c3b1a09c72fbc5d0b8d4c53b37f6f2a540"
	participantAddress, err := utils.PubKeyHexToAddress(participantPublicKey)
	require.NoError(t, err)
	require.True(t, poc.Verdicts.BeginStage(stageHeight, []poc.VerdictKey{{ParticipantAddress: participantAddress, ModelID: testModelA}}))
	t.Cleanup(func() { poc.Verdicts.EndStage(stageHeight) })

	mockRecorder := &cosmosclient.MockCosmosMessageClient{}
	server := NewServer(mockRecorder, newMLNodeTestBroker(t, types.PoCValidatePhase, testModelA))
	body, err := json.Marshal(mlnodeclient.ValidatedResultV2{BlockHeight: stageHeight, PublicKey: participantPublicKey, NTotal: 5, NNanSteps: 2})
	require.NoError(t, err)
	request := httptest.NewRequest(http.MethodPost, "/v2/poc-batches/model-a/validated", bytes.NewReader(body))
	request.Header.Set("Content-Type", "application/json")
	response := httptest.NewRecorder()
	server.e.ServeHTTP(response, request)

	require.Equal(t, http.StatusOK, response.Code)
	require.Equal(t, 1, poc.Verdicts.EndStage(stageHeight).Answered)
	mockRecorder.AssertNotCalled(t, "SubmitPocValidationsV2", mock.Anything)
}

func TestV3ValidatedCallbackUsesPathModelID(t *testing.T) {
	mockRecorder := &cosmosclient.MockCosmosMessageClient{}
	mockRecorder.
		On("SubmitPocValidationsV2", mock.MatchedBy(func(msg *types.MsgSubmitPocValidationsV2) bool {
			return msg != nil &&
				msg.PocStageStartBlockHeight == 100 &&
				len(msg.Validations) == 1 &&
				msg.Validations[0].ModelId == testModelA
		})).
		Return(nil).
		Once()

	server := NewServer(mockRecorder, newMLNodeTestBrokerWithBridge(t, types.PoCValidatePhase, stubBrokerChainBridge{models: []string{testModelA}, scheme: types.PocScheme_POC_SCHEME_DECODE, seqLen: 256, decodeSteps: 256}))

	body, err := json.Marshal(map[string]any{
		"block_hash":      "abc",
		"block_height":    100,
		"public_key":      "02b463f7f42e5f4f1d2d0bb1c4b9f8d2c3b1a09c72fbc5d0b8d4c53b37f6f2a540",
		"node_id":         1,
		"n_total":         5,
		"n_mismatch":      0,
		"mismatch_nonces": []int{},
		"p_value":         1.0,
		"fraud_detected":  false,
	})
	assert.NoError(t, err)

	req := httptest.NewRequest(http.MethodPost, "/v3/poc-batches/model-a/validated", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()

	server.e.ServeHTTP(rec, req)
	assert.Equal(t, http.StatusOK, rec.Code)
	mockRecorder.AssertExpectations(t)
}
