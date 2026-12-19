package broker

import (
	"context"
	"decentralized-api/apiconfig"
	"decentralized-api/chainphase"
	"decentralized-api/mlnodeclient"
	"decentralized-api/participant"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/productscience/inference/x/inference/types"
	"github.com/stretchr/testify/mock"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/exp/slog"
)

type MockBrokerChainBridge struct {
	mock.Mock
}

func (m *MockBrokerChainBridge) GetHardwareNodes() (*types.QueryHardwareNodesResponse, error) {
	args := m.Called()
	return args.Get(0).(*types.QueryHardwareNodesResponse), args.Error(1)
}

func (m *MockBrokerChainBridge) SubmitHardwareDiff(diff *types.MsgSubmitHardwareDiff) error {
	args := m.Called(diff)
	return args.Error(0)
}

func (m *MockBrokerChainBridge) GetBlockHash(height int64) (string, error) {
	args := m.Called(height)
	return args.String(0), args.Error(1)
}

func (m *MockBrokerChainBridge) GetGovernanceModels() (*types.QueryModelsAllResponse, error) {
	args := m.Called()
	if args.Get(0) == nil {
		return nil, args.Error(1)
	}
	return args.Get(0).(*types.QueryModelsAllResponse), args.Error(1)
}

func (m *MockBrokerChainBridge) GetCurrentEpochGroupData() (*types.QueryCurrentEpochGroupDataResponse, error) {
	args := m.Called()
	if args.Get(0) == nil {
		return nil, args.Error(1)
	}
	return args.Get(0).(*types.QueryCurrentEpochGroupDataResponse), args.Error(1)
}

func (m *MockBrokerChainBridge) GetEpochGroupDataByModelId(pocHeight uint64, modelId string) (*types.QueryGetEpochGroupDataResponse, error) {
	args := m.Called(pocHeight, modelId)
	if args.Get(0) == nil {
		return nil, args.Error(1)
	}
	return args.Get(0).(*types.QueryGetEpochGroupDataResponse), args.Error(1)
}

func (m *MockBrokerChainBridge) GetPreservedNodesSnapshot() (*types.QueryPreservedNodesSnapshotResponse, error) {
	args := m.Called()
	if args.Get(0) == nil {
		return nil, args.Error(1)
	}
	return args.Get(0).(*types.QueryPreservedNodesSnapshotResponse), args.Error(1)
}

func (m *MockBrokerChainBridge) GetParams() (*types.QueryParamsResponse, error) {
	args := m.Called()
	if args.Get(0) == nil {
		return nil, args.Error(1)
	}
	return args.Get(0).(*types.QueryParamsResponse), args.Error(1)
}

func (m *MockBrokerChainBridge) GetPocStageRecipe(stageHeight int64) (*types.QueryPocStageRecipeResponse, error) {
	args := m.Called(stageHeight)
	if args.Get(0) == nil {
		return nil, args.Error(1)
	}
	return args.Get(0).(*types.QueryPocStageRecipeResponse), args.Error(1)
}

func (m *MockBrokerChainBridge) GetEpochPocRecipe(epochIndex uint64) (*types.QueryPocStageRecipeResponse, error) {
	args := m.Called(epochIndex)
	if args.Get(0) == nil {
		return nil, args.Error(1)
	}
	return args.Get(0).(*types.QueryPocStageRecipeResponse), args.Error(1)
}

func NewTestBroker() *Broker {
	participantInfo := participant.CosmosInfo{
		Address: "cosmos1dummyaddress",
		PubKey:  "dummyPubKey",
	}
	phaseTracker := &chainphase.ChainPhaseTracker{}
	phaseTracker.Update(
		chainphase.BlockInfo{Height: 1, Hash: "hash-1"},
		&types.Epoch{Index: 100, PocStartBlockHeight: 100},
		&types.EpochParams{},
		true,
		nil,
	)

	mockChainBridge := &MockBrokerChainBridge{}
	mockChainBridge.On("GetGovernanceModels").Return(&types.QueryModelsAllResponse{
		Model: []types.Model{
			{Id: "model1"},
		},
	}, nil)

	// Setup meaningful mock responses for epoch data
	parentEpochData := &types.QueryCurrentEpochGroupDataResponse{
		EpochGroupData: types.EpochGroupData{
			PocStartBlockHeight: 100,
			SubGroupModels:      []string{"model1"},
		},
	}
	model1EpochData := &types.QueryGetEpochGroupDataResponse{
		EpochGroupData: types.EpochGroupData{
			PocStartBlockHeight: 100,
			ModelSnapshot:       &types.Model{Id: "model1"},
			ValidationWeights: []*types.ValidationWeight{
				{
					MemberAddress: "cosmos1dummyaddress",
					MlNodes: []*types.MLNodeInfo{
						{NodeId: "test-node-1"},
					},
				},
			},
		},
	}

	mockChainBridge.On("GetCurrentEpochGroupData").Return(parentEpochData, nil)
	mockChainBridge.On("GetPocStageRecipe", mock.Anything).Return(&types.QueryPocStageRecipeResponse{}, nil).Maybe()
	// Mock for parent group query (empty modelId) - returns SubGroupModels list
	parentGroupResp := &types.QueryGetEpochGroupDataResponse{
		EpochGroupData: types.EpochGroupData{
			PocStartBlockHeight: 100,
			EpochIndex:          100,
			SubGroupModels:      []string{"model1"},
		},
	}
	mockChainBridge.On("GetEpochGroupDataByModelId", uint64(100), "").Return(parentGroupResp, nil)
	mockChainBridge.On("GetEpochGroupDataByModelId", uint64(100), "model1").Return(model1EpochData, nil)

	mockConfigManager := &apiconfig.ConfigManager{}
	return NewBroker(mockChainBridge, phaseTracker, participantInfo, "", mlnodeclient.NewMockClientFactory(), mockConfigManager)
}

func newTestBrokerWithChainBridge(mockChainBridge *MockBrokerChainBridge) *Broker {
	return newTestBrokerWithParticipantAddress(mockChainBridge, "cosmos1dummyaddress")
}

func newTestBrokerWithParticipantAddress(mockChainBridge *MockBrokerChainBridge, address string) *Broker {
	participantInfo := participant.CosmosInfo{
		Address: address,
		PubKey:  "dummyPubKey",
	}
	phaseTracker := &chainphase.ChainPhaseTracker{}
	phaseTracker.Update(
		chainphase.BlockInfo{Height: 1, Hash: "hash-1"},
		&types.Epoch{Index: 100, PocStartBlockHeight: 100},
		&types.EpochParams{},
		true,
		nil,
	)
	return NewBroker(mockChainBridge, phaseTracker, participantInfo, "", mlnodeclient.NewMockClientFactory(), &apiconfig.ConfigManager{})
}

func TestResolvePoCModelForNode_PrefersEpochMLNodes(t *testing.T) {
	broker := NewTestBroker()
	nodeState := &NodeState{
		EpochModels: map[string]types.Model{
			"model-a": {Id: "model-a"},
			"model-b": {Id: "model-b"},
		},
		EpochMLNodes: map[string]types.MLNodeInfo{
			"model-b": {NodeId: "node-1"},
		},
	}
	params := &pocParams{
		models: map[string]apiconfig.PoCModelConfigCache{
			"model-a": {ModelId: "model-a", SeqLen: 128},
			"model-b": {ModelId: "model-b", SeqLen: 256},
		},
	}

	model, ok := broker.resolvePoCModelForNode(nodeState, map[string]ModelArgs{
		"model-a": {},
		"model-b": {},
	}, params)
	require.True(t, ok)
	assert.Equal(t, "model-b", model.ModelId)
	assert.Equal(t, int64(256), model.SeqLen)
}

func TestResolvePoCModelForNode_FallsBackToConfiguredModel(t *testing.T) {
	broker := NewTestBroker()
	nodeState := &NodeState{
		EpochModels:  map[string]types.Model{},
		EpochMLNodes: map[string]types.MLNodeInfo{},
	}
	params := &pocParams{
		models: map[string]apiconfig.PoCModelConfigCache{
			"model-a": {ModelId: "model-a", SeqLen: 128},
		},
	}

	model, ok := broker.resolvePoCModelForNode(nodeState, map[string]ModelArgs{
		"model-a": {},
	}, params)
	require.True(t, ok)
	assert.Equal(t, "model-a", model.ModelId)
}

func TestResolvePoCModelForNode_FallsBackToFirstConfiguredModelPresentInParams(t *testing.T) {
	broker := NewTestBroker()
	nodeState := &NodeState{
		EpochModels:  map[string]types.Model{},
		EpochMLNodes: map[string]types.MLNodeInfo{},
	}
	params := &pocParams{
		models: map[string]apiconfig.PoCModelConfigCache{
			"model-b": {ModelId: "model-b", SeqLen: 256},
		},
	}

	model, ok := broker.resolvePoCModelForNode(nodeState, map[string]ModelArgs{
		"model-a": {},
		"model-b": {},
	}, params)
	require.True(t, ok)
	assert.Equal(t, "model-b", model.ModelId)
	assert.Equal(t, int64(256), model.SeqLen)
}

func TestResolvePoCModelForNode_SkipsWithoutResolvableModel(t *testing.T) {
	broker := NewTestBroker()
	nodeState := &NodeState{
		EpochModels:  map[string]types.Model{},
		EpochMLNodes: map[string]types.MLNodeInfo{},
	}
	params := &pocParams{
		models: map[string]apiconfig.PoCModelConfigCache{
			"model-a": {ModelId: "model-a", SeqLen: 128},
			"model-b": {ModelId: "model-b", SeqLen: 256},
		},
	}

	_, ok := broker.resolvePoCModelForNode(nodeState, map[string]ModelArgs{}, params)
	assert.False(t, ok)
}

func TestResolveNodeModelID_FallsBackToFirstNodeModel(t *testing.T) {
	modelID, ok := ResolveNodeModelID(nil, map[string]ModelArgs{
		"z-model": {},
		"a-model": {},
		"m-model": {},
	})
	require.True(t, ok)
	assert.Equal(t, "a-model", modelID)
}

func TestResolveNodeModelID_PrefersEpochMLNode(t *testing.T) {
	modelID, ok := ResolveNodeModelID(
		map[string]types.MLNodeInfo{"model-b": {NodeId: "node-1"}},
		map[string]ModelArgs{"model-a": {}, "model-b": {}},
	)
	require.True(t, ok)
	assert.Equal(t, "model-b", modelID)
}

func TestResolveNodeModelID_RejectsUnsupportedEpochAssignment(t *testing.T) {
	modelID, ok := ResolveNodeModelID(
		map[string]types.MLNodeInfo{"model-a": {NodeId: "node-1"}},
		map[string]ModelArgs{"model-b": {}},
	)
	require.False(t, ok)
	assert.Equal(t, "", modelID)
}

func TestResolveNodeModelID_RejectsMultipleEpochEntries(t *testing.T) {
	modelID, ok := ResolveNodeModelID(
		map[string]types.MLNodeInfo{"model-a": {}, "model-b": {}},
		map[string]ModelArgs{"model-c": {}, "model-d": {}},
	)
	require.False(t, ok)
	assert.Equal(t, "", modelID)
}

func TestResolveSupportedNodeModelID_FiltersConfiguredFallbackAgainstPoCParams(t *testing.T) {
	broker := NewTestBroker()
	require.NoError(t, broker.configManager.SetPoCParams(apiconfig.PoCParamsCache{
		Models: []apiconfig.PoCModelConfigCache{
			{ModelId: "model-b", SeqLen: 256},
		},
	}))

	modelID, ok := broker.resolveSupportedNodeModelID(nil, map[string]ModelArgs{
		"model-a": {},
		"model-b": {},
	})
	require.True(t, ok)
	assert.Equal(t, "model-b", modelID)
}

func TestResolveSupportedNodeModelID_NoRegressionWhenAllModelsSupported(t *testing.T) {
	broker := NewTestBroker()
	require.NoError(t, broker.configManager.SetPoCParams(apiconfig.PoCParamsCache{
		Models: []apiconfig.PoCModelConfigCache{
			{ModelId: "model-a", SeqLen: 128},
			{ModelId: "model-b", SeqLen: 256},
		},
	}))

	modelID, ok := broker.resolveSupportedNodeModelID(nil, map[string]ModelArgs{
		"model-b": {},
		"model-a": {},
	})
	require.True(t, ok)
	assert.Equal(t, "model-a", modelID)
}

func TestGetCommandForState_UsesConfiguredFallbackForGeneration(t *testing.T) {
	broker := NewTestBroker()
	nodeState := &NodeState{
		IntendedStatus:    types.HardwareNodeStatus_POC,
		PocIntendedStatus: PocStatusGenerating,
		EpochModels:       map[string]types.Model{},
		EpochMLNodes:      map[string]types.MLNodeInfo{},
	}

	cmd := broker.getCommandForState("node-1", nodeState, map[string]ModelArgs{
		"model-a": {},
		"model-b": {},
	}, &pocParams{
		startPoCBlockHeight: 100,
		startPoCBlockHash:   "hash",
		models: map[string]apiconfig.PoCModelConfigCache{
			"model-a": {ModelId: "model-a", SeqLen: 128},
			"model-b": {ModelId: "model-b", SeqLen: 256},
		},
	}, nil, 2, nil)

	generateCmd, ok := cmd.(StartPoCNodeCommandV2)
	require.True(t, ok)
	assert.Equal(t, "model-a", generateCmd.Model)
	assert.Equal(t, int64(128), generateCmd.SeqLen)
}

func TestGetCommandForState_UsesNodeAssignedModel(t *testing.T) {
	broker := NewTestBroker()
	nodeState := &NodeState{
		IntendedStatus:    types.HardwareNodeStatus_POC,
		PocIntendedStatus: PocStatusGenerating,
		EpochModels: map[string]types.Model{
			"model-a": {Id: "model-a"},
			"model-b": {Id: "model-b"},
		},
		EpochMLNodes: map[string]types.MLNodeInfo{
			"model-b": {NodeId: "node-1"},
		},
	}

	cmd := broker.getCommandForState("node-1", nodeState, map[string]ModelArgs{
		"model-a": {},
		"model-b": {},
	}, &pocParams{
		startPoCBlockHeight: 100,
		startPoCBlockHash:   "hash",
		models: map[string]apiconfig.PoCModelConfigCache{
			"model-a": {ModelId: "model-a", SeqLen: 128},
			"model-b": {ModelId: "model-b", SeqLen: 256},
		},
	}, nil, 2, nil)

	generateCmd, ok := cmd.(StartPoCNodeCommandV2)
	require.True(t, ok)
	assert.Equal(t, "model-b", generateCmd.Model)
	assert.Equal(t, int64(256), generateCmd.SeqLen)
}

func TestUpdateNodeWithEpochData_RetriesAfterEmptyParentGroup(t *testing.T) {
	mockChainBridge := &MockBrokerChainBridge{}
	broker := newTestBrokerWithChainBridge(mockChainBridge)
	participantAddress := broker.participantInfo.GetAddress()
	mockChainBridge.On("GetEpochGroupDataByModelId", uint64(100), "").Return(&types.QueryGetEpochGroupDataResponse{
		EpochGroupData: types.EpochGroupData{
			EpochIndex:     100,
			SubGroupModels: nil,
		},
	}, nil).Once()
	mockChainBridge.On("GetEpochGroupDataByModelId", uint64(100), "").Return(&types.QueryGetEpochGroupDataResponse{
		EpochGroupData: types.EpochGroupData{
			EpochIndex:     100,
			SubGroupModels: []string{"model-a"},
			TotalWeight:    10,
		},
	}, nil).Once()
	mockChainBridge.On("GetEpochGroupDataByModelId", uint64(100), "model-a").Return(&types.QueryGetEpochGroupDataResponse{
		EpochGroupData: types.EpochGroupData{
			EpochIndex:     100,
			ModelSnapshot:  &types.Model{Id: "model-a"},
			TotalWeight:    10,
			SubGroupModels: nil,
			ValidationWeights: []*types.ValidationWeight{
				{
					MemberAddress: participantAddress,
					MlNodes: []*types.MLNodeInfo{
						{NodeId: "node-1"},
					},
				},
			},
		},
	}, nil).Once()

	broker.mu.Lock()
	broker.nodes["node-1"] = &NodeWithState{
		Node: Node{
			Id:     "node-1",
			Models: map[string]ModelArgs{"model-a": {}},
		},
		State: NodeState{
			EpochModels:  map[string]types.Model{},
			EpochMLNodes: map[string]types.MLNodeInfo{},
		},
	}
	broker.mu.Unlock()

	epochState := broker.phaseTracker.GetCurrentEpochState()
	require.NotNil(t, epochState)

	require.NoError(t, broker.UpdateNodeWithEpochData(epochState))
	assert.Zero(t, broker.lastEpochIndex)
	assert.Empty(t, broker.nodes["node-1"].State.EpochMLNodes)

	require.NoError(t, broker.UpdateNodeWithEpochData(epochState))
	assert.Equal(t, uint64(100), broker.lastEpochIndex)
	assert.Contains(t, broker.nodes["node-1"].State.EpochMLNodes, "model-a")
	mockChainBridge.AssertExpectations(t)
}

func TestEnsurePreservedMembershipCached_AppliesSnapshot(t *testing.T) {
	mockChainBridge := &MockBrokerChainBridge{}
	broker := newTestBrokerWithChainBridge(mockChainBridge)

	broker.mu.Lock()
	broker.nodes["node-1"] = &NodeWithState{
		Node: Node{Id: "node-1", Models: map[string]ModelArgs{"model-a": {}}},
		State: NodeState{
			EpochModels:     map[string]types.Model{},
			EpochMLNodes:    map[string]types.MLNodeInfo{},
			PreservedModels: map[string]bool{},
			AdminState:      AdminState{Enabled: true},
		},
	}
	broker.mu.Unlock()

	epochState := &chainphase.EpochState{
		LatestEpoch: types.NewEpochContext(
			types.Epoch{Index: 100, PocStartBlockHeight: 100},
			types.EpochParams{},
		),
		CurrentBlock: chainphase.BlockInfo{Height: 150, Hash: "hash-150"},
		CurrentPhase: types.InferencePhase,
		IsSynced:     true,
	}

	mockChainBridge.On("GetPreservedNodesSnapshot").Return(&types.QueryPreservedNodesSnapshotResponse{
		Found: true,
		Snapshot: &types.PreservedNodesSnapshot{
			ModelPreservedNodes: []*types.ModelPreservedNodes{
				{
					ModelId: "model-a",
					Participants: []*types.ParticipantPreservedNodes{
						{ParticipantId: "cosmos1dummyaddress", NodeIds: []string{"node-1"}},
					},
				},
			},
		},
	}, nil)

	require.NoError(t, broker.EnsurePreservedMembershipCached(epochState))

	broker.mu.RLock()
	defer broker.mu.RUnlock()
	assert.True(t, broker.nodes["node-1"].State.PreservedModels["model-a"])
}

func TestEnsurePreservedMembershipCached_ClearsWhenNotFound(t *testing.T) {
	mockChainBridge := &MockBrokerChainBridge{}
	broker := newTestBrokerWithChainBridge(mockChainBridge)

	broker.mu.Lock()
	broker.nodes["node-1"] = &NodeWithState{
		Node: Node{Id: "node-1", Models: map[string]ModelArgs{"model-a": {}}},
		State: NodeState{
			EpochModels:     map[string]types.Model{},
			EpochMLNodes:    map[string]types.MLNodeInfo{},
			PreservedModels: map[string]bool{"model-a": true},
			AdminState:      AdminState{Enabled: true},
		},
	}
	broker.mu.Unlock()

	epochState := &chainphase.EpochState{
		LatestEpoch: types.NewEpochContext(
			types.Epoch{Index: 100, PocStartBlockHeight: 100},
			types.EpochParams{},
		),
		CurrentBlock: chainphase.BlockInfo{Height: 150, Hash: "hash-150"},
		CurrentPhase: types.InferencePhase,
		IsSynced:     true,
	}

	mockChainBridge.On("GetPreservedNodesSnapshot").Return(&types.QueryPreservedNodesSnapshotResponse{Found: false}, nil)

	require.NoError(t, broker.EnsurePreservedMembershipCached(epochState))

	broker.mu.RLock()
	defer broker.mu.RUnlock()
	assert.Empty(t, broker.nodes["node-1"].State.PreservedModels)
}

func TestEnsurePreservedMembershipCached_SkipsAdminDisabledNodes(t *testing.T) {
	mockChainBridge := &MockBrokerChainBridge{}
	broker := newTestBrokerWithChainBridge(mockChainBridge)

	broker.mu.Lock()
	broker.nodes["node-1"] = &NodeWithState{
		Node: Node{Id: "node-1", Models: map[string]ModelArgs{"model-a": {}}},
		State: NodeState{
			EpochModels:     map[string]types.Model{},
			EpochMLNodes:    map[string]types.MLNodeInfo{},
			PreservedModels: map[string]bool{},
			AdminState:      AdminState{Enabled: false, Epoch: 99},
		},
	}
	broker.mu.Unlock()

	epochState := &chainphase.EpochState{
		LatestEpoch: types.NewEpochContext(
			types.Epoch{Index: 100, PocStartBlockHeight: 100},
			types.EpochParams{},
		),
		CurrentBlock: chainphase.BlockInfo{Height: 150, Hash: "hash-150"},
		CurrentPhase: types.InferencePhase,
		IsSynced:     true,
	}

	mockChainBridge.On("GetPreservedNodesSnapshot").Return(&types.QueryPreservedNodesSnapshotResponse{
		Found: true,
		Snapshot: &types.PreservedNodesSnapshot{
			ModelPreservedNodes: []*types.ModelPreservedNodes{
				{
					ModelId: "model-a",
					Participants: []*types.ParticipantPreservedNodes{
						{ParticipantId: "cosmos1dummyaddress", NodeIds: []string{"node-1"}},
					},
				},
			},
		},
	}, nil)

	require.NoError(t, broker.EnsurePreservedMembershipCached(epochState))

	broker.mu.RLock()
	defer broker.mu.RUnlock()
	assert.False(t, broker.nodes["node-1"].State.PreservedModels["model-a"])
}

func TestEnsurePreservedMembershipCached_IgnoresOtherParticipantSnapshot(t *testing.T) {
	mockChainBridge := &MockBrokerChainBridge{}
	broker := newTestBrokerWithChainBridge(mockChainBridge)

	broker.mu.Lock()
	broker.nodes["node-1"] = &NodeWithState{
		Node: Node{Id: "node-1", Models: map[string]ModelArgs{"model-a": {}}},
		State: NodeState{
			EpochModels:     map[string]types.Model{},
			EpochMLNodes:    map[string]types.MLNodeInfo{},
			PreservedModels: map[string]bool{},
			AdminState:      AdminState{Enabled: true},
		},
	}
	broker.mu.Unlock()

	epochState := &chainphase.EpochState{
		LatestEpoch: types.NewEpochContext(
			types.Epoch{Index: 100, PocStartBlockHeight: 100},
			types.EpochParams{},
		),
		CurrentBlock: chainphase.BlockInfo{Height: 150, Hash: "hash-150"},
		CurrentPhase: types.InferencePhase,
		IsSynced:     true,
	}

	mockChainBridge.On("GetPreservedNodesSnapshot").Return(&types.QueryPreservedNodesSnapshotResponse{
		Found: true,
		Snapshot: &types.PreservedNodesSnapshot{
			ModelPreservedNodes: []*types.ModelPreservedNodes{
				{
					ModelId: "model-a",
					Participants: []*types.ParticipantPreservedNodes{
						{ParticipantId: "cosmos1otherparticipant", NodeIds: []string{"node-1"}},
					},
				},
			},
		},
	}, nil)

	require.NoError(t, broker.EnsurePreservedMembershipCached(epochState))

	broker.mu.RLock()
	defer broker.mu.RUnlock()
	assert.Empty(t, broker.nodes["node-1"].State.PreservedModels)
}

func TestEnsurePreservedMembershipCached_KeepsCacheWhenParticipantAddressUnavailable(t *testing.T) {
	mockChainBridge := &MockBrokerChainBridge{}
	broker := newTestBrokerWithParticipantAddress(mockChainBridge, "")

	broker.mu.Lock()
	broker.nodes["node-1"] = &NodeWithState{
		Node: Node{Id: "node-1", Models: map[string]ModelArgs{"model-a": {}}},
		State: NodeState{
			EpochModels:     map[string]types.Model{},
			EpochMLNodes:    map[string]types.MLNodeInfo{},
			PreservedModels: map[string]bool{"model-a": true},
			AdminState:      AdminState{Enabled: true},
		},
	}
	broker.mu.Unlock()

	epochState := &chainphase.EpochState{
		LatestEpoch: types.NewEpochContext(
			types.Epoch{Index: 100, PocStartBlockHeight: 100},
			types.EpochParams{},
		),
		CurrentBlock: chainphase.BlockInfo{Height: 150, Hash: "hash-150"},
		CurrentPhase: types.InferencePhase,
		IsSynced:     true,
	}

	mockChainBridge.On("GetPreservedNodesSnapshot").Return(&types.QueryPreservedNodesSnapshotResponse{
		Found: true,
		Snapshot: &types.PreservedNodesSnapshot{
			ModelPreservedNodes: []*types.ModelPreservedNodes{
				{
					ModelId: "model-a",
					Participants: []*types.ParticipantPreservedNodes{
						{ParticipantId: "cosmos1dummyaddress", NodeIds: []string{"node-1"}},
					},
				},
			},
		},
	}, nil)

	err := broker.EnsurePreservedMembershipCached(epochState)
	require.ErrorContains(t, err, "participant address unavailable")

	broker.mu.RLock()
	defer broker.mu.RUnlock()
	assert.True(t, broker.nodes["node-1"].State.PreservedModels["model-a"])
}

func TestNodeAvailable_ValidationInferenceCapableNode(t *testing.T) {
	const model = "model1"
	// AdminState enabled with an epoch below the current one keeps the node
	// operational regardless of phase, isolating the status-bypass under test.
	const currentEpoch = uint64(5)
	operationalAdmin := AdminState{Enabled: true, Epoch: 0}

	newNode := func(mutate func(state *NodeState)) *NodeWithState {
		state := NodeState{
			IntendedStatus: types.HardwareNodeStatus_INFERENCE,
			CurrentStatus:  types.HardwareNodeStatus_INFERENCE,
			AdminState:     operationalAdmin,
			EpochModels:    map[string]types.Model{model: {}},
		}
		mutate(&state)
		return &NodeWithState{
			Node:  Node{Id: "node1", MaxConcurrent: 1},
			State: state,
		}
	}

	// capableValidating is a fully validation-inference-capable node in the
	// validation step. It passes every gate on its own; each negative case below
	// composes it with a single defect to prove that only the INFERENCE-status
	// gates are bypassed and all remaining gates still apply.
	capableValidating := func(state *NodeState) {
		state.IntendedStatus = types.HardwareNodeStatus_POC
		state.CurrentStatus = types.HardwareNodeStatus_POC
		state.PocIntendedStatus = PocStatusValidating
		state.PoCValidationInference = true
	}
	withDefect := func(defect func(state *NodeState)) func(state *NodeState) {
		return func(state *NodeState) {
			capableValidating(state)
			defect(state)
		}
	}

	testCases := []struct {
		name          string
		node          *NodeWithState
		wantAvailable bool
	}{
		{
			name:          "validation-capable node in validation step is available despite POC status",
			node:          newNode(capableValidating),
			wantAvailable: true,
		},
		{
			name: "POC node without capability stays unavailable",
			node: newNode(func(state *NodeState) {
				state.IntendedStatus = types.HardwareNodeStatus_POC
				state.CurrentStatus = types.HardwareNodeStatus_POC
				state.PocIntendedStatus = PocStatusValidating
				state.PoCValidationInference = false
			}),
			wantAvailable: false,
		},
		{
			name: "validation-capable node in generation step stays unavailable",
			node: newNode(func(state *NodeState) {
				state.IntendedStatus = types.HardwareNodeStatus_POC
				state.CurrentStatus = types.HardwareNodeStatus_POC
				state.PocIntendedStatus = PocStatusGenerating
				state.PoCValidationInference = true
			}),
			wantAvailable: false,
		},
		{
			name:          "plain inference node remains available",
			node:          newNode(func(state *NodeState) {}),
			wantAvailable: true,
		},
		{
			name: "node intended for inference but not yet in inference state stays unavailable",
			node: newNode(func(state *NodeState) {
				state.CurrentStatus = types.HardwareNodeStatus_POC // intended INFERENCE, not there yet
			}),
			wantAvailable: false,
		},
		{
			name: "capable node still blocked while reconciling",
			node: newNode(withDefect(func(state *NodeState) {
				state.ReconcileInfo = &ReconcileInfo{Status: types.HardwareNodeStatus_POC, PocStatus: PocStatusValidating}
			})),
			wantAvailable: false,
		},
		{
			name: "capable node still blocked when locked to capacity",
			node: newNode(withDefect(func(state *NodeState) {
				state.LockCount = 1 // == MaxConcurrent
			})),
			wantAvailable: false,
		},
		{
			name: "capable node still blocked when administratively disabled",
			node: newNode(withDefect(func(state *NodeState) {
				state.AdminState = AdminState{Enabled: false, Epoch: 0}
			})),
			wantAvailable: false,
		},
		{
			name: "capable node still blocked when it lacks the requested model",
			node: newNode(withDefect(func(state *NodeState) {
				state.EpochModels = map[string]types.Model{}
			})),
			wantAvailable: false,
		},
	}

	broker := &Broker{}
	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			available, reason := broker.nodeAvailable(testCase.node, model, currentEpoch, types.PoCValidatePhase)
			assert.Equal(t, testCase.wantAvailable, available, "reason: %s", reason)
		})
	}
}

func TestSingleNode(t *testing.T) {
	broker := NewTestBroker()
	node := apiconfig.InferenceNodeConfig{
		Host:          "localhost",
		InferencePort: 8080,
		PoCPort:       5000,
		Models:        map[string]apiconfig.ModelConfig{"model1": {Args: make([]string, 0)}},
		Id:            "node1",
		MaxConcurrent: 1,
	}

	registerNodeAndSetInferenceStatus(t, broker, node)

	availableNode := make(chan *Node, 2)
	queueMessage(t, broker, LockAvailableNode{Model: "model1", Response: availableNode})
	runningNode := <-availableNode
	if runningNode == nil {
		t.Fatalf("expected node1, got nil")
	}
	if runningNode.Id != node.Id {
		t.Fatalf("expected node1, got: %s", runningNode.Id)
	}
	queueMessage(t, broker, LockAvailableNode{Model: "model1", Response: availableNode})
	if <-availableNode != nil {
		t.Fatalf("expected nil, got %s", runningNode.Id)
	}
}

func registerNodeAndSetInferenceStatus(t *testing.T, broker *Broker, node apiconfig.InferenceNodeConfig) {
	t.Helper()

	// Seed the client the broker dials, including PoCSegment. A URL without the
	// segment is a different mock, so the real client stays STOPPED and a status
	// sample from that window is applied over INFERENCE.
	seedMockInferenceClient(broker, node)

	cmd := NewRegisterNodeCommand(node)
	nodeIsRegistered := cmd.Response
	queueMessage(t, broker, cmd)

	// Wait for the 1st command to be propagated,
	// so our set status timestamp comes after the initial registration timestamp
	_ = <-nodeIsRegistered

	mlNode := types.MLNodeInfo{
		NodeId:             node.Id,
		Throughput:         0,
		PocWeight:          10,
		TimeslotAllocation: []bool{true, false},
	}

	var modelId string
	for m, _ := range node.Models {
		modelId = m
		break
	}
	if modelId == "" {
		t.Fatalf("expected modelId, got empty string")
	}
	model := types.Model{
		Id: modelId,
	}
	broker.UpdateNodeEpochData([]*types.MLNodeInfo{&mlNode}, modelId, model)

	inferenceUpCommand := NewInferenceUpAllCommand()
	queueMessage(t, broker, inferenceUpCommand)
	<-inferenceUpCommand.Response

	if !waitForNodeInferenceReady(broker, node.Id, 2*time.Second) {
		setNodeActualStatus(t, broker, node.Id, time.Now())
		if !waitForNodeInferenceReady(broker, node.Id, 2*time.Second) {
			t.Fatalf("Node did not reach INFERENCE status in time")
		}
	}

	// A status query stamps time.Now() when it returns, and an equal timestamp
	// overwrites the current status. Pin INFERENCE ahead of any sample that
	// observed STOPPED during bring-up and has not been applied yet.
	setNodeActualStatus(t, broker, node.Id, time.Now().Add(time.Hour))
	if !waitForNodeInferenceReady(broker, node.Id, 2*time.Second) {
		t.Fatalf("Node did not stay in INFERENCE status")
	}
}

func seedMockInferenceClient(broker *Broker, node apiconfig.InferenceNodeConfig) {
	pocURL := fmt.Sprintf("http://%s:%d%s", node.Host, node.PoCPort, node.PoCSegment)
	inferenceURL := fmt.Sprintf("http://%s:%d%s", node.Host, node.InferencePort, node.InferenceSegment)
	mockFactory := broker.mlNodeClientFactory.(*mlnodeclient.MockClientFactory)
	mockClient := mockFactory.CreateClient(pocURL, inferenceURL).(*mlnodeclient.MockClient)
	mockClient.Mu.Lock()
	mockClient.CurrentState = mlnodeclient.MlNodeState_INFERENCE
	mockClient.InferenceIsHealthy = true
	mockClient.Mu.Unlock()
}

func setNodeActualStatus(t *testing.T, broker *Broker, nodeID string, timestamp time.Time) {
	t.Helper()
	setStatusCommand := NewSetNodesActualStatusCommand([]StatusUpdate{{
		NodeId:          nodeID,
		RegistrationSeq: nodeRegistrationSeq(t, broker, nodeID),
		PrevStatus:      types.HardwareNodeStatus_UNKNOWN,
		NewStatus:       types.HardwareNodeStatus_INFERENCE,
		Timestamp:       timestamp,
	}})
	queueMessage(t, broker, setStatusCommand)
	<-setStatusCommand.Response
}

func waitForNodeInferenceReady(broker *Broker, nodeID string, timeout time.Duration) bool {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		nodes, err := broker.GetNodes()
		if err == nil {
			for _, n := range nodes {
				if n.Node.Id == nodeID &&
					n.State.IntendedStatus == types.HardwareNodeStatus_INFERENCE &&
					n.State.CurrentStatus == types.HardwareNodeStatus_INFERENCE &&
					n.State.ReconcileInfo == nil {
					return true
				}
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	return false
}

func TestNodeRemoval(t *testing.T) {
	broker := NewTestBroker()
	node := apiconfig.InferenceNodeConfig{
		Host:          "localhost",
		InferencePort: 8080,
		PoCPort:       5000,
		Models:        map[string]apiconfig.ModelConfig{"model1": {Args: make([]string, 0)}},
		Id:            "node1",
		MaxConcurrent: 1,
	}

	registerNodeAndSetInferenceStatus(t, broker, node)

	availableNode := make(chan *Node, 2)
	queueMessage(t, broker, LockAvailableNode{Model: "model1", Response: availableNode})
	runningNode := <-availableNode
	if runningNode == nil {
		t.Fatalf("expected node1, got nil")
	}
	if runningNode.Id != node.Id {
		t.Fatalf("expected node1, got: %s", runningNode.Id)
	}
	release := make(chan bool, 2)
	queueMessage(t, broker, RemoveNode{node.Id, release})
	if !<-release {
		t.Fatalf("expected true, got false")
	}
	queueMessage(t, broker, LockAvailableNode{Model: "model1", Response: availableNode})
	if <-availableNode != nil {
		t.Fatalf("expected nil, got node")
	}
}

func TestRemoveNode_UnknownID(t *testing.T) {
	broker := NewTestBroker()

	resp := make(chan bool, 2)
	queueMessage(t, broker, RemoveNode{NodeId: "missing", Response: resp})
	select {
	case existed := <-resp:
		require.False(t, existed)
	case <-time.After(2 * time.Second):
		t.Fatal("RemoveNode did not return for an unknown id")
	}

	nodes, err := broker.GetNodes()
	require.NoError(t, err)
	require.Empty(t, nodes)
}

func TestRemoveNode_NilCancelInFlightTask(t *testing.T) {
	broker := NewTestBroker()
	cmd := NewRegisterNodeCommand(testRegisterNodeConfig("node1", "localhost", 8080, 5000))
	require.NoError(t, broker.QueueMessage(cmd))
	resp := <-cmd.Response
	require.NoError(t, resp.Error)

	// RegisterNode starts the status worker, which briefly installs a cancel
	// while reconciliation has no command. Wait until that pass has cleared
	// it, so RemoveNode is exercised with no in-flight task.
	require.Eventually(t, func() bool {
		broker.mu.RLock()
		defer broker.mu.RUnlock()
		nws := broker.nodes["node1"]
		if nws == nil {
			return false
		}
		return nws.State.CurrentStatus != types.HardwareNodeStatus_UNKNOWN &&
			nws.State.ReconcileInfo == nil &&
			nws.State.cancelInFlightTask == nil
	}, 2*time.Second, 5*time.Millisecond)

	removeResp := make(chan bool, 2)
	queueMessage(t, broker, RemoveNode{NodeId: "node1", Response: removeResp})
	select {
	case existed := <-removeResp:
		require.True(t, existed)
	case <-time.After(2 * time.Second):
		t.Fatal("RemoveNode did not return when cancelInFlightTask was nil")
	}

	nodes, err := broker.GetNodes()
	require.NoError(t, err)
	require.Empty(t, nodes)
	_, exists := broker.nodeWorkGroup.GetWorker("node1")
	require.False(t, exists)
}

func TestRemoveNodeDoesNotBlockStartPocCommand(t *testing.T) {
	broker := NewTestBroker()
	mockBridge := broker.chainBridge.(*MockBrokerChainBridge)
	mockBridge.On("GetBlockHash", mock.Anything).Return("hash", nil).Maybe()
	mockBridge.On("GetParams").Return(&types.QueryParamsResponse{Params: types.Params{}}, nil).Maybe()

	hung := createTestNode("hung-node")
	live := createTestNode("live-node")
	hung.State.IntendedStatus = types.HardwareNodeStatus_INFERENCE
	live.State.IntendedStatus = types.HardwareNodeStatus_INFERENCE

	broker.mu.Lock()
	broker.nodes["hung-node"] = hung
	broker.nodes["live-node"] = live
	broker.mu.Unlock()

	hungWorker := NewNodeWorkerWithClient("hung-node", hung, mlnodeclient.NewMockClient(), broker)
	broker.nodeWorkGroup.AddWorker("hung-node", hungWorker)

	started := make(chan struct{})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	require.True(t, hungWorker.Submit(ctx, &TestCommand{
		ExecuteFn: func(ctx context.Context, w *NodeWorker) NodeResult {
			close(started)
			<-ctx.Done()
			return NodeResult{Succeeded: false, Error: ctx.Err().Error()}
		},
	}))
	<-started

	broker.phaseTracker.Update(
		chainphase.BlockInfo{Height: 105, Hash: "hash-poc"},
		&types.Epoch{Index: 1, PocStartBlockHeight: 100},
		&types.EpochParams{
			EpochLength:           100,
			EpochMultiplier:       1,
			PocStageDuration:      20,
			PocExchangeDuration:   1,
			PocValidationDelay:    2,
			PocValidationDuration: 10,
		},
		true,
		nil,
	)
	require.Equal(t, types.PoCGeneratePhase, broker.phaseTracker.GetCurrentEpochState().CurrentPhase)

	removeResp := make(chan bool, 2)
	queueMessage(t, broker, RemoveNode{NodeId: "hung-node", Response: removeResp})

	select {
	case removed := <-removeResp:
		require.True(t, removed)
	case <-time.After(2 * time.Second):
		t.Fatal("RemoveNode blocked the broker command loop while a worker HTTP call was in flight")
	}

	startPoc := NewStartPocCommand()
	queueMessage(t, broker, startPoc)
	select {
	case <-startPoc.Response:
	case <-time.After(2 * time.Second):
		t.Fatal("StartPocCommand did not execute; it was likely stuck behind RemoveNode")
	}

	require.Equal(t, types.HardwareNodeStatus_POC, live.State.IntendedStatus)
	require.Equal(t, PocStatusGenerating, live.State.PocIntendedStatus)

	broker.mu.RLock()
	_, hungStillRegistered := broker.nodes["hung-node"]
	broker.mu.RUnlock()
	require.False(t, hungStillRegistered)
}

func TestRemoveNodeCancelsInFlightWorker(t *testing.T) {
	broker := NewTestBroker()

	hung := createTestNode("hung-node")
	ctx, cancel := context.WithCancel(context.Background())
	hung.State.cancelInFlightTask = cancel

	broker.mu.Lock()
	broker.nodes["hung-node"] = hung
	broker.mu.Unlock()

	hungWorker := NewNodeWorkerWithClient("hung-node", hung, mlnodeclient.NewMockClient(), broker)
	broker.nodeWorkGroup.AddWorker("hung-node", hungWorker)

	started := make(chan struct{})
	finished := make(chan error, 1)
	require.True(t, hungWorker.Submit(ctx, &TestCommand{
		ExecuteFn: func(ctx context.Context, w *NodeWorker) NodeResult {
			close(started)
			<-ctx.Done()
			finished <- ctx.Err()
			return NodeResult{Succeeded: false, Error: ctx.Err().Error()}
		},
	}))
	<-started

	var queuedRan atomic.Bool
	require.True(t, hungWorker.Submit(ctx, &TestCommand{
		ExecuteFn: func(ctx context.Context, w *NodeWorker) NodeResult {
			queuedRan.Store(true)
			return NodeResult{Succeeded: true}
		},
	}))

	removeResp := make(chan bool, 2)
	queueMessage(t, broker, RemoveNode{NodeId: "hung-node", Response: removeResp})
	select {
	case removed := <-removeResp:
		require.True(t, removed)
	case <-time.After(2 * time.Second):
		cancel()
		t.Fatal("RemoveNode blocked the broker command loop")
	}

	select {
	case err := <-finished:
		require.ErrorIs(t, err, context.Canceled)
	case <-time.After(2 * time.Second):
		cancel()
		t.Fatal("RemoveNode did not cancel the in-flight worker command")
	}
	require.False(t, queuedRan.Load(), "queued worker command must not start after RemoveNode")
}

func TestModelMismatch(t *testing.T) {
	broker := NewTestBroker()
	node := apiconfig.InferenceNodeConfig{
		Host:          "localhost",
		InferencePort: 8080,
		PoCPort:       5000,
		Models:        map[string]apiconfig.ModelConfig{"model1": {Args: make([]string, 0)}},
		Id:            "node1",
		MaxConcurrent: 1,
	}

	registerNodeAndSetInferenceStatus(t, broker, node)

	availableNode := make(chan *Node, 2)
	queueMessage(t, broker, LockAvailableNode{Model: "model2", Response: availableNode})
	if <-availableNode != nil {
		t.Fatalf("expected nil, got node1")
	}
}

func TestHighConcurrency(t *testing.T) {
	broker := NewTestBroker()
	node := apiconfig.InferenceNodeConfig{
		Host:          "localhost",
		InferencePort: 8080,
		PoCPort:       5000,
		Models:        map[string]apiconfig.ModelConfig{"model1": {Args: make([]string, 0)}},
		Id:            "node1",
		MaxConcurrent: 100,
	}

	registerNodeAndSetInferenceStatus(t, broker, node)

	availableNode := make(chan *Node, 2)
	for i := 0; i < 100; i++ {
		queueMessage(t, broker, LockAvailableNode{Model: "model1", Response: availableNode})
		if <-availableNode == nil {
			t.Fatalf("expected node1, got nil")
		}
	}
}

func TestMultipleNodes(t *testing.T) {
	broker := NewTestBroker()
	node1 := apiconfig.InferenceNodeConfig{
		Host:          "localhost",
		InferencePort: 8080,
		PoCPort:       5000,
		Models:        map[string]apiconfig.ModelConfig{"model1": {Args: make([]string, 0)}},
		Id:            "node1",
		MaxConcurrent: 1,
	}
	node2 := apiconfig.InferenceNodeConfig{
		Host:          "localhost",
		InferencePort: 8081,
		PoCPort:       5001,
		Models:        map[string]apiconfig.ModelConfig{"model1": {Args: make([]string, 0)}},
		Id:            "node2",
		MaxConcurrent: 1,
	}
	registerNodeAndSetInferenceStatus(t, broker, node1)
	registerNodeAndSetInferenceStatus(t, broker, node2)

	availableNode := make(chan *Node, 2)
	queueMessage(t, broker, LockAvailableNode{Model: "model1", Response: availableNode})
	firstNode := <-availableNode
	if firstNode == nil {
		t.Fatalf("expected node1 or node2, got nil")
	}
	println("First Node: " + firstNode.Id)
	if firstNode.Id != node1.Id && firstNode.Id != node2.Id {
		t.Fatalf("expected node1 or node2, got: %s", firstNode.Id)
	}
	queueMessage(t, broker, LockAvailableNode{Model: "model1", Response: availableNode})
	secondNode := <-availableNode
	if secondNode == nil {
		t.Fatalf("expected another node, got nil")
	}
	println("Second Node: " + secondNode.Id)
	if secondNode.Id == firstNode.Id {
		t.Fatalf("expected different node from 1, got: %s", secondNode.Id)
	}
}

func queueMessage(t *testing.T, broker *Broker, command Command) {
	err := broker.QueueMessage(command)
	if err != nil {
		t.Fatalf("error sending message: %v", err)
	}
}

func nodeRegistrationSeq(t *testing.T, broker *Broker, nodeId string) uint64 {
	t.Helper()
	nodes, err := broker.GetNodes()
	require.NoError(t, err)
	for _, n := range nodes {
		if n.Node.Id == nodeId {
			return n.State.RegistrationSeq
		}
	}
	t.Fatalf("node %s not found", nodeId)
	return 0
}

func nodeLockCount(t *testing.T, broker *Broker, nodeId string) int {
	t.Helper()
	nodes, err := broker.GetNodes()
	require.NoError(t, err)
	for _, n := range nodes {
		if n.Node.Id == nodeId {
			return n.State.LockCount
		}
	}
	t.Fatalf("node %s not found", nodeId)
	return 0
}

func TestReleaseNode(t *testing.T) {
	broker := NewTestBroker()
	node := apiconfig.InferenceNodeConfig{
		Host:          "localhost",
		InferencePort: 8080,
		PoCPort:       5000,
		Models:        map[string]apiconfig.ModelConfig{"model1": {Args: make([]string, 0)}},
		Id:            "node1",
		MaxConcurrent: 1,
	}
	registerNodeAndSetInferenceStatus(t, broker, node)

	availableNode := make(chan *Node, 2)
	queueMessage(t, broker, LockAvailableNode{Model: "model1", Response: availableNode})
	runningNode := <-availableNode
	require.NotNil(t, runningNode)
	require.Equal(t, node.Id, runningNode.Id)
	release := make(chan bool, 2)
	queueMessage(t, broker, ReleaseNode{
		NodeId:          runningNode.Id,
		RegistrationSeq: runningNode.RegistrationSeq,
		Outcome:         InferenceSuccess{},
		Response:        release,
	})

	b := <-release
	require.True(t, b, "expected release response to be true")
	queueMessage(t, broker, LockAvailableNode{Model: "model1", Response: availableNode})
	require.NotNil(t, <-availableNode, "expected node1, got nil")
}

func TestReleaseNode_RejectsStaleRegistrationSeq(t *testing.T) {
	broker := NewTestBroker()
	node := apiconfig.InferenceNodeConfig{
		Host:          "localhost",
		InferencePort: 8080,
		PoCPort:       5000,
		Models:        map[string]apiconfig.ModelConfig{"model1": {Args: make([]string, 0)}},
		Id:            "node1",
		MaxConcurrent: 1,
	}
	registerNodeAndSetInferenceStatus(t, broker, node)

	availableNode := make(chan *Node, 2)
	queueMessage(t, broker, LockAvailableNode{Model: "model1", Response: availableNode})
	oldLease := <-availableNode
	require.NotNil(t, oldLease)
	oldSeq := oldLease.RegistrationSeq
	require.NotZero(t, oldSeq)

	remove := make(chan bool, 2)
	queueMessage(t, broker, RemoveNode{NodeId: node.Id, Response: remove})
	require.True(t, <-remove)

	registerNodeAndSetInferenceStatus(t, broker, node)
	require.Equal(t, 0, nodeLockCount(t, broker, node.Id))

	release := make(chan bool, 2)
	queueMessage(t, broker, ReleaseNode{
		NodeId:          node.Id,
		RegistrationSeq: oldSeq,
		Outcome:         InferenceSuccess{},
		Response:        release,
	})
	require.False(t, <-release)
	require.Equal(t, 0, nodeLockCount(t, broker, node.Id))

	queueMessage(t, broker, LockAvailableNode{Model: "model1", Response: availableNode})
	require.NotNil(t, <-availableNode)
	queueMessage(t, broker, LockAvailableNode{Model: "model1", Response: availableNode})
	require.Nil(t, <-availableNode, "stale release must not open an extra admission slot")
}

func TestReleaseNode_DoesNotDecrementBelowZero(t *testing.T) {
	broker := NewTestBroker()
	node := apiconfig.InferenceNodeConfig{
		Host:          "localhost",
		InferencePort: 8080,
		PoCPort:       5000,
		Models:        map[string]apiconfig.ModelConfig{"model1": {Args: make([]string, 0)}},
		Id:            "node1",
		MaxConcurrent: 1,
	}
	registerNodeAndSetInferenceStatus(t, broker, node)

	release := make(chan bool, 2)
	queueMessage(t, broker, ReleaseNode{
		NodeId:          node.Id,
		RegistrationSeq: nodeRegistrationSeq(t, broker, node.Id),
		Outcome:         InferenceSuccess{},
		Response:        release,
	})
	require.False(t, <-release)
	require.Equal(t, 0, nodeLockCount(t, broker, node.Id))

	availableNode := make(chan *Node, 2)
	queueMessage(t, broker, LockAvailableNode{Model: "model1", Response: availableNode})
	require.NotNil(t, <-availableNode)
	queueMessage(t, broker, LockAvailableNode{Model: "model1", Response: availableNode})
	require.Nil(t, <-availableNode, "lock count must not go negative")
}

func TestRoundTripSegment(t *testing.T) {
	broker := NewTestBroker()
	node := apiconfig.InferenceNodeConfig{
		Host:             "localhost",
		InferenceSegment: "/is",
		InferencePort:    8080,
		PoCSegment:       "/is",
		PoCPort:          5000,
		Models:           map[string]apiconfig.ModelConfig{"model1": {Args: make([]string, 0)}},
		Id:               "node1",
		MaxConcurrent:    1,
	}
	registerNodeAndSetInferenceStatus(t, broker, node)

	availableNode := make(chan *Node, 2)
	queueMessage(t, broker, LockAvailableNode{Model: "model1", Response: availableNode})
	runningNode := <-availableNode
	if runningNode == nil {
		t.Fatalf("expected node1, got nil")
	}
	if runningNode.Id != node.Id {
		t.Fatalf("expected node1, got: %s", runningNode.Id)
	}
	if runningNode.InferenceSegment != node.InferenceSegment {
		slog.Warn("Inference segment not matching", "expected", node, "got", runningNode)
		t.Fatalf("expected inference segment /is, got: %s", runningNode.InferenceSegment)
	}
}

func TestCapacityCheck(t *testing.T) {
	broker := NewTestBroker()
	node := apiconfig.InferenceNodeConfig{
		Host:          "localhost",
		InferencePort: 8080,
		PoCPort:       5000,
		Models:        map[string]apiconfig.ModelConfig{"model1": {Args: make([]string, 0)}},
		Id:            "node1",
		MaxConcurrent: 1,
	}
	if err := broker.QueueMessage(RegisterNode{node, make(chan NodeCommandResponse, 0)}); err == nil {
		t.Fatalf("expected error, got nil")
	}
}

func TestNodeShouldBeOperationalTest(t *testing.T) {
	adminState := AdminState{
		Enabled: true,
		Epoch:   10,
	}
	require.False(t, ShouldBeOperational(adminState, 10, types.PoCGeneratePhase))
	require.False(t, ShouldBeOperational(adminState, 10, types.PoCGenerateWindDownPhase))
	require.False(t, ShouldBeOperational(adminState, 10, types.PoCValidatePhase))
	require.False(t, ShouldBeOperational(adminState, 10, types.PoCValidateWindDownPhase))
	require.True(t, ShouldBeOperational(adminState, 10, types.InferencePhase))

	adminState = AdminState{
		Enabled: false,
		Epoch:   11,
	}
	require.True(t, ShouldBeOperational(adminState, 11, types.PoCGeneratePhase))
	require.True(t, ShouldBeOperational(adminState, 11, types.PoCGenerateWindDownPhase))
	require.True(t, ShouldBeOperational(adminState, 11, types.PoCValidatePhase))
	require.True(t, ShouldBeOperational(adminState, 11, types.PoCValidateWindDownPhase))
	require.True(t, ShouldBeOperational(adminState, 11, types.InferencePhase))

	require.False(t, ShouldBeOperational(adminState, 12, types.PoCGeneratePhase))
	require.False(t, ShouldBeOperational(adminState, 12, types.PoCGenerateWindDownPhase))
	require.False(t, ShouldBeOperational(adminState, 12, types.PoCValidatePhase))
	require.False(t, ShouldBeOperational(adminState, 12, types.PoCValidateWindDownPhase))
	require.False(t, ShouldBeOperational(adminState, 12, types.InferencePhase))
}

func TestVersionedUrls(t *testing.T) {
	node := Node{
		Host:             "example.com",
		InferencePort:    8080,
		InferenceSegment: "/api/v1",
		PoCPort:          9090,
		PoCSegment:       "/api/v1",
	}

	// Test InferenceUrl without version (backward compatibility)
	expectedInferenceUrl := "http://example.com:8080/api/v1"
	actualInferenceUrl := node.InferenceUrl()
	assert.Equal(t, expectedInferenceUrl, actualInferenceUrl)

	// Test InferenceUrlWithVersion with empty version (should fall back to non-versioned)
	actualInferenceUrlEmpty := node.InferenceUrlWithVersion("")
	assert.Equal(t, expectedInferenceUrl, actualInferenceUrlEmpty)

	// Test InferenceUrlWithVersion with version
	expectedVersionedInferenceUrl := "http://example.com:8080/v3.0.8/api/v1"
	actualVersionedInferenceUrl := node.InferenceUrlWithVersion("v3.0.8")
	assert.Equal(t, expectedVersionedInferenceUrl, actualVersionedInferenceUrl)

	// Test PoCUrl without version (backward compatibility)
	expectedPocUrl := "http://example.com:9090/api/v1"
	actualPocUrl := node.PoCUrl()
	assert.Equal(t, expectedPocUrl, actualPocUrl)

	// Test PoCUrlWithVersion with empty version (should fall back to non-versioned)
	actualPocUrlEmpty := node.PoCUrlWithVersion("")
	assert.Equal(t, expectedPocUrl, actualPocUrlEmpty)

	// Test PoCUrlWithVersion with version
	expectedVersionedPocUrl := "http://example.com:9090/v3.0.8/api/v1"
	actualVersionedPocUrl := node.PoCUrlWithVersion("v3.0.8")
	assert.Equal(t, expectedVersionedPocUrl, actualVersionedPocUrl)
}

func TestImmediateClientRefreshLogic(t *testing.T) {
	// Test the immediate client refresh logic
	broker := NewTestBroker()

	// Test case 1: Should not refresh when lastUsedVersion is empty (first time)
	assert.False(t, broker.configManager.ShouldRefreshClients(), "Should not refresh on first time")

	// Test the RefreshAllClients functionality by registering a node
	node := apiconfig.InferenceNodeConfig{
		Host:          "localhost",
		InferencePort: 8080,
		PoCPort:       5000,
		Models:        map[string]apiconfig.ModelConfig{"model1": {Args: make([]string, 0)}},
		Id:            "node1",
		MaxConcurrent: 1,
	}

	registerNodeAndSetInferenceStatus(t, broker, node)

	// Get the worker and mock client factory
	worker, exists := broker.nodeWorkGroup.GetWorker("node1")
	require.True(t, exists, "Worker should exist")

	mockFactory := broker.mlNodeClientFactory.(*mlnodeclient.MockClientFactory)

	// Get the client using the actual key that would be used
	allClients := mockFactory.GetAllClients()
	var mockClient *mlnodeclient.MockClient
	for _, client := range allClients {
		mockClient = client
		break // Get the first (and likely only) client
	}
	require.NotNil(t, mockClient, "Mock client should exist")

	initialStopCalled := mockClient.GetStopCalled()

	// Dynamic client creation means refresh is effectively a no-op for the HTTP client.
	worker.RefreshClientImmediate("v3.0.8", "v3.1.0")
	time.Sleep(10 * time.Millisecond)
	assert.Equal(t, initialStopCalled, mockClient.GetStopCalled(), "Stop should not be invoked when clients are created per request")

	worker.RefreshClientImmediate("v3.1.0", "v3.2.0")
	time.Sleep(10 * time.Millisecond)
	assert.Equal(t, initialStopCalled, mockClient.GetStopCalled(), "Stop should remain unchanged on repeated refreshes")
}

func TestUpdateNodeConfiguration(t *testing.T) {
	broker := NewTestBroker()
	node := apiconfig.InferenceNodeConfig{
		Host:          "localhost",
		InferencePort: 8080,
		PoCPort:       5000,
		Models:        map[string]apiconfig.ModelConfig{"model1": {Args: make([]string, 0)}},
		Id:            "node1",
		MaxConcurrent: 1,
	}

	registerNodeAndSetInferenceStatus(t, broker, node)

	// Capture initial node info
	nodesBefore, err := broker.GetNodes()
	require.NoError(t, err)
	require.Equal(t, 1, len(nodesBefore))
	before := nodesBefore[0]
	require.Equal(t, types.HardwareNodeStatus_INFERENCE, before.State.CurrentStatus)
	beforeNodeNum := before.Node.NodeNum

	// Get mock client and capture StopCalled baseline
	mockFactory := broker.mlNodeClientFactory.(*mlnodeclient.MockClientFactory)
	var mockClient *mlnodeclient.MockClient
	for _, c := range mockFactory.GetAllClients() {
		mockClient = c
		break
	}
	require.NotNil(t, mockClient, "Mock client should exist")

	// Prepare an update: change host, ports, models, maxConcurrent, hardware
	updated := apiconfig.InferenceNodeConfig{
		Host:             "127.0.0.1",
		InferenceSegment: "/api",
		InferencePort:    9090,
		PoCSegment:       "/api",
		PoCPort:          5050,
		Models:           map[string]apiconfig.ModelConfig{"model1": {Args: []string{"--foo", "bar"}}},
		Id:               "node1",
		MaxConcurrent:    3,
		Hardware:         []apiconfig.Hardware{{Type: "GPU", Count: 2}},
	}

	// Queue UpdateNode
	command := NewUpdateNodeCommand(updated)
	resp := command.Response
	err = broker.QueueMessage(command)
	require.NoError(t, err)
	out := <-resp
	require.NotNil(t, out)
	require.NotNil(t, out.Node)
	require.Nil(t, out.Error)

	// Validate updated view
	nodesAfter, err := broker.GetNodes()
	require.NoError(t, err)
	require.Equal(t, 1, len(nodesAfter))
	after := nodesAfter[0]

	assert.Equal(t, updated.Host, after.Node.Host)
	assert.Equal(t, updated.InferenceSegment, after.Node.InferenceSegment)
	assert.Equal(t, updated.InferencePort, after.Node.InferencePort)
	assert.Equal(t, updated.PoCSegment, after.Node.PoCSegment)
	assert.Equal(t, updated.PoCPort, after.Node.PoCPort)
	assert.Equal(t, updated.MaxConcurrent, after.Node.MaxConcurrent)
	assert.Equal(t, beforeNodeNum, after.Node.NodeNum, "NodeNum should be preserved")
	assert.Equal(t, types.HardwareNodeStatus_INFERENCE, after.State.CurrentStatus, "Current status should remain unchanged")

	// Validate models args updated
	require.Contains(t, after.Node.Models, "model1")
	assert.Equal(t, []string{"--foo", "bar"}, after.Node.Models["model1"].Args)
}

func TestValidateInferenceNode_FieldCorrectness(t *testing.T) {
	broker := NewTestBroker()

	tests := []struct {
		name    string
		node    apiconfig.InferenceNodeConfig
		wantErr bool
		errMsg  string
	}{
		{
			name: "valid node",
			node: apiconfig.InferenceNodeConfig{
				Id:               "node1",
				Host:             "localhost",
				InferencePort:    8080,
				PoCPort:          5000,
				InferenceSegment: "/api",
				PoCSegment:       "/api",
				MaxConcurrent:    5,
				Models:           map[string]apiconfig.ModelConfig{"model1": {}},
			},
			wantErr: false,
		},
		{
			name: "empty node id",
			node: apiconfig.InferenceNodeConfig{
				Id:               "",
				Host:             "localhost",
				InferencePort:    8080,
				PoCPort:          5000,
				InferenceSegment: "/api",
				PoCSegment:       "/api",
				MaxConcurrent:    5,
				Models:           map[string]apiconfig.ModelConfig{"model1": {}},
			},
			wantErr: true,
			errMsg:  "node id is required",
		},
		{
			name: "whitespace only node id",
			node: apiconfig.InferenceNodeConfig{
				Id:               "   ",
				Host:             "localhost",
				InferencePort:    8080,
				PoCPort:          5000,
				InferenceSegment: "/api",
				PoCSegment:       "/api",
				MaxConcurrent:    5,
				Models:           map[string]apiconfig.ModelConfig{"model1": {}},
			},
			wantErr: true,
			errMsg:  "node id is required",
		},
		{
			name: "empty host",
			node: apiconfig.InferenceNodeConfig{
				Id:               "node1",
				Host:             "",
				InferencePort:    8080,
				PoCPort:          5000,
				InferenceSegment: "/api",
				PoCSegment:       "/api",
				MaxConcurrent:    5,
				Models:           map[string]apiconfig.ModelConfig{"model1": {}},
			},
			wantErr: true,
			errMsg:  "host is required",
		},
		{
			name: "inference port too low",
			node: apiconfig.InferenceNodeConfig{
				Id:               "node1",
				Host:             "localhost",
				InferencePort:    0,
				PoCPort:          5000,
				InferenceSegment: "/api",
				PoCSegment:       "/api",
				MaxConcurrent:    5,
				Models:           map[string]apiconfig.ModelConfig{"model1": {}},
			},
			wantErr: true,
			errMsg:  "inference_port must be between 1 and 65535",
		},
		{
			name: "inference port too high",
			node: apiconfig.InferenceNodeConfig{
				Id:               "node1",
				Host:             "localhost",
				InferencePort:    65536,
				PoCPort:          5000,
				InferenceSegment: "/api",
				PoCSegment:       "/api",
				MaxConcurrent:    5,
				Models:           map[string]apiconfig.ModelConfig{"model1": {}},
			},
			wantErr: true,
			errMsg:  "inference_port must be between 1 and 65535",
		},
		{
			name: "poc port too low",
			node: apiconfig.InferenceNodeConfig{
				Id:               "node1",
				Host:             "localhost",
				InferencePort:    8080,
				PoCPort:          0,
				InferenceSegment: "/api",
				PoCSegment:       "/api",
				MaxConcurrent:    5,
				Models:           map[string]apiconfig.ModelConfig{"model1": {}},
			},
			wantErr: true,
			errMsg:  "poc_port must be between 1 and 65535",
		},
		{
			name: "poc port too high",
			node: apiconfig.InferenceNodeConfig{
				Id:               "node1",
				Host:             "localhost",
				InferencePort:    8080,
				PoCPort:          70000,
				InferenceSegment: "/api",
				PoCSegment:       "/api",
				MaxConcurrent:    5,
				Models:           map[string]apiconfig.ModelConfig{"model1": {}},
			},
			wantErr: true,
			errMsg:  "poc_port must be between 1 and 65535",
		},
		{
			name: "max concurrent zero",
			node: apiconfig.InferenceNodeConfig{
				Id:               "node1",
				Host:             "localhost",
				InferencePort:    8080,
				PoCPort:          5000,
				InferenceSegment: "/api",
				PoCSegment:       "/api",
				MaxConcurrent:    0,
				Models:           map[string]apiconfig.ModelConfig{"model1": {}},
			},
			wantErr: true,
			errMsg:  "max_concurrent must be greater than 0",
		},
		{
			name: "max concurrent negative",
			node: apiconfig.InferenceNodeConfig{
				Id:               "node1",
				Host:             "localhost",
				InferencePort:    8080,
				PoCPort:          5000,
				InferenceSegment: "/api",
				PoCSegment:       "/api",
				MaxConcurrent:    -1,
				Models:           map[string]apiconfig.ModelConfig{"model1": {}},
			},
			wantErr: true,
			errMsg:  "max_concurrent must be greater than 0",
		},
		{
			name: "no models",
			node: apiconfig.InferenceNodeConfig{
				Id:               "node1",
				Host:             "localhost",
				InferencePort:    8080,
				PoCPort:          5000,
				InferenceSegment: "/api",
				PoCSegment:       "/api",
				MaxConcurrent:    5,
				Models:           map[string]apiconfig.ModelConfig{},
			},
			wantErr: true,
			errMsg:  "at least one model must be specified",
		},
		{
			name: "nil models",
			node: apiconfig.InferenceNodeConfig{
				Id:               "node1",
				Host:             "localhost",
				InferencePort:    8080,
				PoCPort:          5000,
				InferenceSegment: "/api",
				PoCSegment:       "/api",
				MaxConcurrent:    5,
				Models:           nil,
			},
			wantErr: true,
			errMsg:  "at least one model must be specified",
		},
		{
			name: "empty segments are allowed",
			node: apiconfig.InferenceNodeConfig{
				Id:               "node1",
				Host:             "localhost",
				InferencePort:    8080,
				PoCPort:          5000,
				InferenceSegment: "",
				PoCSegment:       "",
				MaxConcurrent:    5,
				Models:           map[string]apiconfig.ModelConfig{"model1": {}},
			},
			wantErr: false,
		},
		{
			name: "valid port boundaries",
			node: apiconfig.InferenceNodeConfig{
				Id:               "node1",
				Host:             "localhost",
				InferencePort:    1,
				PoCPort:          65535,
				InferenceSegment: "/api",
				PoCSegment:       "/api",
				MaxConcurrent:    1,
				Models:           map[string]apiconfig.ModelConfig{"model1": {}},
			},
			wantErr: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := broker.validateInferenceNode(tt.node, "")
			if tt.wantErr {
				require.Error(t, err)
				if tt.errMsg != "" {
					assert.Contains(t, err.Error(), tt.errMsg)
				}
			} else {
				require.NoError(t, err)
			}
		})
	}
}

func TestValidateInferenceNode_StandardConfigs(t *testing.T) {
	broker := NewTestBroker()

	nodes := []apiconfig.InferenceNodeConfig{
		{
			Id:            "node1",
			Host:          "inference",
			InferencePort: 5000,
			PoCPort:       8080,
			MaxConcurrent: 500,
			Models: map[string]apiconfig.ModelConfig{
				"Qwen/Qwen3-32B-FP8": {
					Args: []string{},
				},
			},
		},
		{
			Id:            "node1",
			Host:          "inference",
			InferencePort: 5000,
			PoCPort:       5000,
			MaxConcurrent: 500,
			Models: map[string]apiconfig.ModelConfig{
				"Qwen/Qwen3-32B-FP8": {
					Args: []string{},
				},
			},
		},
		{
			Id:            "node1",
			Host:          "inference",
			InferencePort: 5000,
			PoCPort:       8080,
			MaxConcurrent: 500,
			Models: map[string]apiconfig.ModelConfig{
				"Qwen/Qwen2.5-7B-Instruct": {
					Args: []string{
						"--quantization", "fp8",
						"--gpu-memory-utilization", "0.9",
					},
				},
			},
		},
		{
			Id:            "node1",
			Host:          "inference",
			InferencePort: 5000,
			PoCPort:       8080,
			MaxConcurrent: 500,
			Models: map[string]apiconfig.ModelConfig{
				"Qwen/Qwen2.5-7B-Instruct": {
					Args: []string{
						"--quantization", "fp8",
						"--tensor-parallel-size", "4",
						"--pipeline-parallel-size", "2",
					},
				},
			},
		},
		{
			Id:            "node1",
			Host:          "inference",
			InferencePort: 5000,
			PoCPort:       8080,
			MaxConcurrent: 500,
			Models: map[string]apiconfig.ModelConfig{
				"Qwen/QwQ-32B": {
					Args: []string{
						"--quantization", "fp8",
						"--kv-cache-dtype", "fp8",
					},
				},
			},
		},
		{
			Id:            "node1",
			Host:          "inference",
			InferencePort: 5000,
			PoCPort:       8080,
			MaxConcurrent: 500,
			Models: map[string]apiconfig.ModelConfig{
				"Qwen/QwQ-32B": {
					Args: []string{
						"--quantization", "fp8",
						"--tensor-parallel-size", "4",
						"--kv-cache-dtype", "fp8",
					},
				},
			},
		},
		{
			Id:            "node1",
			Host:          "inference",
			InferencePort: 5000,
			PoCPort:       8080,
			MaxConcurrent: 500,
			Models: map[string]apiconfig.ModelConfig{
				"Qwen/QwQ-32B": {
					Args: []string{
						"--quantization", "fp8",
						"--tensor-parallel-size", "4",
						"--pipeline-parallel-size", "2",
						"--kv-cache-dtype", "fp8",
					},
				},
			},
		},
	}

	for i, node := range nodes {
		t.Run(fmt.Sprintf("QwenConfig%d", i+1), func(t *testing.T) {
			require.NoError(t, broker.validateInferenceNode(node, ""))
		})
	}
}

func TestValidateInferenceNode_HostPortUniqueness(t *testing.T) {
	broker := NewTestBroker()

	// Register first node
	node1 := apiconfig.InferenceNodeConfig{
		Id:               "node1",
		Host:             "localhost",
		InferencePort:    8080,
		PoCPort:          5000,
		InferenceSegment: "/api",
		PoCSegment:       "/api",
		MaxConcurrent:    5,
		Models:           map[string]apiconfig.ModelConfig{"model1": {}},
	}

	cmd := NewRegisterNodeCommand(node1)
	err := broker.QueueMessage(cmd)
	require.NoError(t, err)
	response := <-cmd.Response
	require.NotNil(t, response)
	require.Nil(t, response.Error)
	require.NotNil(t, response.Node)

	// Give broker time to process the registration
	time.Sleep(50 * time.Millisecond)

	tests := []struct {
		name    string
		node    apiconfig.InferenceNodeConfig
		wantErr bool
		errMsg  string
	}{
		{
			name: "duplicate inference host+port",
			node: apiconfig.InferenceNodeConfig{
				Id:               "node2",
				Host:             "localhost",
				InferencePort:    8080, // Same as node1
				PoCPort:          6000, // Different PoC port
				InferenceSegment: "/api",
				PoCSegment:       "/api",
				MaxConcurrent:    5,
				Models:           map[string]apiconfig.ModelConfig{"model1": {}},
			},
			wantErr: true,
			errMsg:  "duplicate inference host+port combination",
		},
		{
			name: "duplicate poc host+port",
			node: apiconfig.InferenceNodeConfig{
				Id:               "node3",
				Host:             "localhost",
				InferencePort:    8081, // Different inference port
				PoCPort:          5000, // Same as node1
				InferenceSegment: "/api",
				PoCSegment:       "/api",
				MaxConcurrent:    5,
				Models:           map[string]apiconfig.ModelConfig{"model1": {}},
			},
			wantErr: true,
			errMsg:  "duplicate PoC host+port combination",
		},
		{
			name: "different host, same ports - should be valid",
			node: apiconfig.InferenceNodeConfig{
				Id:               "node4",
				Host:             "127.0.0.1", // Different host
				InferencePort:    8080,        // Same ports
				PoCPort:          5000,
				InferenceSegment: "/api",
				PoCSegment:       "/api",
				MaxConcurrent:    5,
				Models:           map[string]apiconfig.ModelConfig{"model1": {}},
			},
			wantErr: false,
		},
		{
			name: "same host, different ports - should be valid",
			node: apiconfig.InferenceNodeConfig{
				Id:               "node5",
				Host:             "localhost",
				InferencePort:    8081, // Different ports
				PoCPort:          5001,
				InferenceSegment: "/api",
				PoCSegment:       "/api",
				MaxConcurrent:    5,
				Models:           map[string]apiconfig.ModelConfig{"model1": {}},
			},
			wantErr: false,
		},
		{
			name: "both ports duplicate on same host",
			node: apiconfig.InferenceNodeConfig{
				Id:               "node6",
				Host:             "localhost",
				InferencePort:    8080, // Same as node1
				PoCPort:          5000, // Same as node1
				InferenceSegment: "/api",
				PoCSegment:       "/api",
				MaxConcurrent:    5,
				Models:           map[string]apiconfig.ModelConfig{"model1": {}},
			},
			wantErr: true,
			errMsg:  "duplicate inference host+port combination", // Should catch inference port first
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := broker.validateInferenceNode(tt.node, "")
			if tt.wantErr {
				require.Error(t, err)
				if tt.errMsg != "" {
					assert.Contains(t, err.Error(), tt.errMsg)
				}
			} else {
				require.NoError(t, err)
			}
		})
	}
}

func TestValidateInferenceNode_UpdateExcludesSelf(t *testing.T) {
	broker := NewTestBroker()

	// Register first node
	node1 := apiconfig.InferenceNodeConfig{
		Id:               "node1",
		Host:             "localhost",
		InferencePort:    8080,
		PoCPort:          5000,
		InferenceSegment: "/api",
		PoCSegment:       "/api",
		MaxConcurrent:    5,
		Models:           map[string]apiconfig.ModelConfig{"model1": {}},
	}

	cmd := NewRegisterNodeCommand(node1)
	err := broker.QueueMessage(cmd)
	require.NoError(t, err)
	response1 := <-cmd.Response
	require.NotNil(t, response1)
	require.Nil(t, response1.Error)
	require.NotNil(t, response1.Node)

	// Give broker time to process the registration
	time.Sleep(50 * time.Millisecond)

	// Register second node with different ports
	node2 := apiconfig.InferenceNodeConfig{
		Id:               "node2",
		Host:             "localhost",
		InferencePort:    8081,
		PoCPort:          5001,
		InferenceSegment: "/api",
		PoCSegment:       "/api",
		MaxConcurrent:    5,
		Models:           map[string]apiconfig.ModelConfig{"model1": {}},
	}

	cmd2 := NewRegisterNodeCommand(node2)
	err = broker.QueueMessage(cmd2)
	require.NoError(t, err)
	response2 := <-cmd2.Response
	require.NotNil(t, response2)
	require.Nil(t, response2.Error)
	require.NotNil(t, response2.Node)

	// Give broker time to process the second registration
	time.Sleep(50 * time.Millisecond)

	// Update node1 to use node2's ports - should fail (duplicate)
	updatedNode1 := apiconfig.InferenceNodeConfig{
		Id:               "node1",
		Host:             "localhost",
		InferencePort:    8081, // node2's port
		PoCPort:          5001, // node2's port
		InferenceSegment: "/api",
		PoCSegment:       "/api",
		MaxConcurrent:    5,
		Models:           map[string]apiconfig.ModelConfig{"model1": {}},
	}

	err = broker.validateInferenceNode(updatedNode1, "node1") // Exclude node1 from check
	require.Error(t, err)
	assert.Contains(t, err.Error(), "duplicate")

	// Update node1 to use same ports as itself - should succeed (excluded from check)
	samePortsNode1 := apiconfig.InferenceNodeConfig{
		Id:               "node1",
		Host:             "localhost",
		InferencePort:    8080, // node1's original port
		PoCPort:          5000, // node1's original port
		InferenceSegment: "/api",
		PoCSegment:       "/api",
		MaxConcurrent:    10, // Changed max concurrent
		Models:           map[string]apiconfig.ModelConfig{"model1": {}},
	}

	err = broker.validateInferenceNode(samePortsNode1, "node1") // Exclude node1 from check
	require.NoError(t, err, "Should allow updating node to keep same ports when excluding self")
}

// registerTwoNodesOnSameHost is a helper function that registers 2 nodes with the same host but different ports
// and asserts both are successfully registered. Returns the broker and both node configs.
// If node1 or node2 are nil, default configurations will be used.
func registerTwoNodesOnSameHost(t *testing.T, broker *Broker, node1 *apiconfig.InferenceNodeConfig, node2 *apiconfig.InferenceNodeConfig) (apiconfig.InferenceNodeConfig, apiconfig.InferenceNodeConfig) {
	defaultNode1 := apiconfig.InferenceNodeConfig{
		Id:            "node1",
		Host:          "localhost",
		InferencePort: 8080,
		PoCPort:       5000,
		MaxConcurrent: 5,
		Models:        map[string]apiconfig.ModelConfig{"model1": {}},
	}

	defaultNode2 := apiconfig.InferenceNodeConfig{
		Id:            "node2",
		Host:          "localhost",
		InferencePort: 8081,
		PoCPort:       5001,
		MaxConcurrent: 5,
		Models:        map[string]apiconfig.ModelConfig{"model1": {}},
	}

	// Use provided nodes or defaults
	if node1 == nil {
		node1 = &defaultNode1
	}
	if node2 == nil {
		node2 = &defaultNode2
	}

	node1Config := *node1
	node2Config := *node2

	// Register node1
	cmd1 := NewRegisterNodeCommand(node1Config)
	err := broker.QueueMessage(cmd1)
	require.NoError(t, err)
	response1 := <-cmd1.Response
	require.NotNil(t, response1)
	require.Nil(t, response1.Error, "node1 registration should succeed")
	require.NotNil(t, response1.Node)
	require.Equal(t, node1Config.Id, response1.Node.Id)

	// Give broker time to process the registration
	time.Sleep(50 * time.Millisecond)

	// Register node2
	cmd2 := NewRegisterNodeCommand(node2Config)
	err = broker.QueueMessage(cmd2)
	require.NoError(t, err)
	response2 := <-cmd2.Response
	require.NotNil(t, response2)
	require.Nil(t, response2.Error, "node2 registration should succeed")
	require.NotNil(t, response2.Node)
	require.Equal(t, node2Config.Id, response2.Node.Id)

	// Give broker time to process the second registration
	time.Sleep(50 * time.Millisecond)

	// Verify both nodes are registered
	nodes, err := broker.GetNodes()
	require.NoError(t, err)
	require.Equal(t, 2, len(nodes), "Both nodes should be registered")

	// Verify node IDs
	nodeIds := make(map[string]bool)
	for _, node := range nodes {
		nodeIds[node.Node.Id] = true
	}
	require.True(t, nodeIds[node1Config.Id], "node1 should be registered")
	require.True(t, nodeIds[node2Config.Id], "node2 should be registered")

	return node1Config, node2Config
}

func TestRegisterTwoNodesOnSameHost(t *testing.T) {
	broker := NewTestBroker()
	node1, node2 := registerTwoNodesOnSameHost(t, broker, nil, nil)

	// Additional verification: check ports are different
	nodes, err := broker.GetNodes()
	require.NoError(t, err)

	var foundNode1, foundNode2 *NodeResponse
	for i := range nodes {
		if nodes[i].Node.Id == node1.Id {
			foundNode1 = &nodes[i]
		}
		if nodes[i].Node.Id == node2.Id {
			foundNode2 = &nodes[i]
		}
	}

	require.NotNil(t, foundNode1, "node1 should be found")
	require.NotNil(t, foundNode2, "node2 should be found")
	require.Equal(t, node1.InferencePort, foundNode1.Node.InferencePort)
	require.Equal(t, node1.PoCPort, foundNode1.Node.PoCPort)
	require.Equal(t, node2.InferencePort, foundNode2.Node.InferencePort)
	require.Equal(t, node2.PoCPort, foundNode2.Node.PoCPort)
	require.NotEqual(t, foundNode1.Node.InferencePort, foundNode2.Node.InferencePort, "Inference ports should be different")
	require.NotEqual(t, foundNode1.Node.PoCPort, foundNode2.Node.PoCPort, "PoC ports should be different")
}

func TestUpdateNodePortCollision(t *testing.T) {
	broker := NewTestBroker()
	node1, node2 := registerTwoNodesOnSameHost(t, broker, nil, nil)

	// Try to update node2 to use node1's ports - should fail
	updatedNode2 := apiconfig.InferenceNodeConfig{
		Id:            node2.Id,
		Host:          node2.Host,
		InferencePort: node1.InferencePort, // Collision with node1
		PoCPort:       node1.PoCPort,       // Collision with node1
		MaxConcurrent: node2.MaxConcurrent,
		Models:        node2.Models,
	}

	cmd := NewUpdateNodeCommand(updatedNode2)
	err := broker.QueueMessage(cmd)
	require.NoError(t, err)
	response := <-cmd.Response
	require.NotNil(t, response)
	require.NotNil(t, response.Error, "Update should fail due to port collision")
	require.Contains(t, response.Error.Error(), "duplicate", "Error should mention duplicate ports")
	require.Nil(t, response.Node, "Node should be nil on error")

	// Verify node2's ports haven't changed
	nodes, err := broker.GetNodes()
	require.NoError(t, err)
	var foundNode2 *NodeResponse
	for i := range nodes {
		if nodes[i].Node.Id == node2.Id {
			foundNode2 = &nodes[i]
			break
		}
	}
	require.NotNil(t, foundNode2)
	require.Equal(t, node2.InferencePort, foundNode2.Node.InferencePort, "node2 inference port should remain unchanged")
	require.Equal(t, node2.PoCPort, foundNode2.Node.PoCPort, "node2 PoC port should remain unchanged")
}

func TestUpdateNodeNoCollision(t *testing.T) {
	broker := NewTestBroker()
	node1, node2 := registerTwoNodesOnSameHost(t, broker, nil, nil)

	// Update node2 to use different ports that don't collide with node1
	updatedNode2 := apiconfig.InferenceNodeConfig{
		Id:            node2.Id,
		Host:          node2.Host,
		InferencePort: 8082, // Different from both node1 (8080) and original node2 (8081)
		PoCPort:       5002, // Different from both node1 (5000) and original node2 (5001)
		MaxConcurrent: node2.MaxConcurrent,
		Models:        node2.Models,
	}

	cmd := NewUpdateNodeCommand(updatedNode2)
	err := broker.QueueMessage(cmd)
	require.NoError(t, err)
	response := <-cmd.Response
	require.NotNil(t, response)
	require.Nil(t, response.Error, "Update should succeed")
	require.NotNil(t, response.Node)
	require.Equal(t, node2.Id, response.Node.Id)

	// Give broker time to process the update
	time.Sleep(50 * time.Millisecond)

	// Verify node2's ports have been updated
	nodes, err := broker.GetNodes()
	require.NoError(t, err)
	var foundNode2 *NodeResponse
	for i := range nodes {
		if nodes[i].Node.Id == node2.Id {
			foundNode2 = &nodes[i]
			break
		}
	}
	require.NotNil(t, foundNode2)
	require.Equal(t, updatedNode2.InferencePort, foundNode2.Node.InferencePort, "node2 inference port should be updated")
	require.Equal(t, updatedNode2.PoCPort, foundNode2.Node.PoCPort, "node2 PoC port should be updated")

	// Verify node1's ports remain unchanged
	var foundNode1 *NodeResponse
	for i := range nodes {
		if nodes[i].Node.Id == node1.Id {
			foundNode1 = &nodes[i]
			break
		}
	}
	require.NotNil(t, foundNode1)
	require.Equal(t, node1.InferencePort, foundNode1.Node.InferencePort, "node1 inference port should remain unchanged")
	require.Equal(t, node1.PoCPort, foundNode1.Node.PoCPort, "node1 PoC port should remain unchanged")
}

func TestUpdateNodeSwapPorts(t *testing.T) {
	broker := NewTestBroker()
	node1, node2 := registerTwoNodesOnSameHost(t, broker, nil, nil)

	// Swap PoC and inference ports of node2
	// Original: InferencePort=8081, PoCPort=5001
	// After swap: InferencePort=5001, PoCPort=8081
	swappedNode2 := apiconfig.InferenceNodeConfig{
		Id:            node2.Id,
		Host:          node2.Host,
		InferencePort: node2.PoCPort,       // Swap: use old PoC port for inference
		PoCPort:       node2.InferencePort, // Swap: use old inference port for PoC
		MaxConcurrent: node2.MaxConcurrent,
		Models:        node2.Models,
	}

	cmd := NewUpdateNodeCommand(swappedNode2)
	err := broker.QueueMessage(cmd)
	require.NoError(t, err)
	response := <-cmd.Response
	require.NotNil(t, response)
	require.Nil(t, response.Error, "Update should succeed when swapping ports")
	require.NotNil(t, response.Node)
	require.Equal(t, node2.Id, response.Node.Id)

	// Give broker time to process the update
	time.Sleep(50 * time.Millisecond)

	// Verify node2's ports have been swapped
	nodes, err := broker.GetNodes()
	require.NoError(t, err)
	var foundNode2 *NodeResponse
	for i := range nodes {
		if nodes[i].Node.Id == node2.Id {
			foundNode2 = &nodes[i]
			break
		}
	}
	require.NotNil(t, foundNode2)
	require.Equal(t, swappedNode2.InferencePort, foundNode2.Node.InferencePort, "node2 inference port should be swapped")
	require.Equal(t, swappedNode2.PoCPort, foundNode2.Node.PoCPort, "node2 PoC port should be swapped")
	require.Equal(t, node2.PoCPort, foundNode2.Node.InferencePort, "Inference port should equal original PoC port")
	require.Equal(t, node2.InferencePort, foundNode2.Node.PoCPort, "PoC port should equal original inference port")

	// Verify no collision occurred - node1 should still have its original ports
	var foundNode1 *NodeResponse
	for i := range nodes {
		if nodes[i].Node.Id == node1.Id {
			foundNode1 = &nodes[i]
			break
		}
	}
	require.NotNil(t, foundNode1)
	require.Equal(t, node1.InferencePort, foundNode1.Node.InferencePort, "node1 inference port should remain unchanged")
	require.Equal(t, node1.PoCPort, foundNode1.Node.PoCPort, "node1 PoC port should remain unchanged")
}

func TestUpdateNodeHostCollisionWithPortChange(t *testing.T) {
	broker := NewTestBroker()

	// Setup: Two nodes with same ports but different hosts
	node1 := &apiconfig.InferenceNodeConfig{
		Id:            "node1",
		Host:          "host1",
		InferencePort: 8080,
		PoCPort:       5000,
		MaxConcurrent: 5,
		Models:        map[string]apiconfig.ModelConfig{"model1": {}},
	}

	node2 := &apiconfig.InferenceNodeConfig{
		Id:            "node2",
		Host:          "host2",
		InferencePort: 8080, // Same ports as node1
		PoCPort:       5000, // Same ports as node1
		MaxConcurrent: 5,
		Models:        map[string]apiconfig.ModelConfig{"model1": {}},
	}

	// Register both nodes
	registeredNode1, registeredNode2 := registerTwoNodesOnSameHost(t, broker, node1, node2)

	// Verify initial state: same ports, different hosts
	nodes, err := broker.GetNodes()
	require.NoError(t, err)
	var foundNode1, foundNode2 *NodeResponse
	for i := range nodes {
		if nodes[i].Node.Id == registeredNode1.Id {
			foundNode1 = &nodes[i]
		}
		if nodes[i].Node.Id == registeredNode2.Id {
			foundNode2 = &nodes[i]
		}
	}
	require.NotNil(t, foundNode1)
	require.NotNil(t, foundNode2)
	require.Equal(t, registeredNode1.InferencePort, foundNode2.Node.InferencePort, "Initial ports should be the same")
	require.Equal(t, registeredNode1.PoCPort, foundNode2.Node.PoCPort, "Initial PoC ports should be the same")
	require.NotEqual(t, foundNode1.Node.Host, foundNode2.Node.Host, "Initial hosts should be different")

	// Step 1: Try to update node2 to have the same host as node1 (causing collision) - should fail
	updatedNode2SameHost := apiconfig.InferenceNodeConfig{
		Id:            registeredNode2.Id,
		Host:          registeredNode1.Host,          // Same host as node1
		InferencePort: registeredNode2.InferencePort, // Same ports (collision!)
		PoCPort:       registeredNode2.PoCPort,       // Same ports (collision!)
		MaxConcurrent: registeredNode2.MaxConcurrent,
		Models:        registeredNode2.Models,
	}

	cmd1 := NewUpdateNodeCommand(updatedNode2SameHost)
	err = broker.QueueMessage(cmd1)
	require.NoError(t, err)
	response1 := <-cmd1.Response
	require.NotNil(t, response1)
	require.NotNil(t, response1.Error, "Update should fail due to port collision when host becomes the same")
	require.Contains(t, response1.Error.Error(), "duplicate", "Error should mention duplicate ports")
	require.Nil(t, response1.Node, "Node should be nil on error")

	// Verify node2 hasn't changed
	time.Sleep(50 * time.Millisecond)
	nodes, err = broker.GetNodes()
	require.NoError(t, err)
	for i := range nodes {
		if nodes[i].Node.Id == registeredNode2.Id {
			foundNode2 = &nodes[i]
			break
		}
	}
	require.NotNil(t, foundNode2)
	require.Equal(t, registeredNode2.Host, foundNode2.Node.Host, "node2 host should remain unchanged after failed update")
	require.Equal(t, registeredNode2.InferencePort, foundNode2.Node.InferencePort, "node2 inference port should remain unchanged")
	require.Equal(t, registeredNode2.PoCPort, foundNode2.Node.PoCPort, "node2 PoC port should remain unchanged")

	// Step 2: Update node2 to have the same host as node1 but change ports to avoid collision - should succeed
	updatedNode2DifferentPorts := apiconfig.InferenceNodeConfig{
		Id:            registeredNode2.Id,
		Host:          registeredNode1.Host, // Same host as node1
		InferencePort: 8082,                 // Different port to avoid collision
		PoCPort:       5002,                 // Different port to avoid collision
		MaxConcurrent: registeredNode2.MaxConcurrent,
		Models:        registeredNode2.Models,
	}

	cmd2 := NewUpdateNodeCommand(updatedNode2DifferentPorts)
	err = broker.QueueMessage(cmd2)
	require.NoError(t, err)
	response2 := <-cmd2.Response
	require.NotNil(t, response2)
	require.Nil(t, response2.Error, "Update should succeed when changing ports to avoid collision")
	require.NotNil(t, response2.Node)
	require.Equal(t, registeredNode2.Id, response2.Node.Id)

	// Give broker time to process the update
	time.Sleep(50 * time.Millisecond)

	// Verify node2 has been updated successfully
	nodes, err = broker.GetNodes()
	require.NoError(t, err)
	for i := range nodes {
		if nodes[i].Node.Id == registeredNode2.Id {
			foundNode2 = &nodes[i]
			break
		}
	}
	require.NotNil(t, foundNode2)
	require.Equal(t, updatedNode2DifferentPorts.Host, foundNode2.Node.Host, "node2 host should be updated to match node1")
	require.Equal(t, updatedNode2DifferentPorts.InferencePort, foundNode2.Node.InferencePort, "node2 inference port should be updated")
	require.Equal(t, updatedNode2DifferentPorts.PoCPort, foundNode2.Node.PoCPort, "node2 PoC port should be updated")

	// Verify node1 remains unchanged
	for i := range nodes {
		if nodes[i].Node.Id == registeredNode1.Id {
			foundNode1 = &nodes[i]
			break
		}
	}
	require.NotNil(t, foundNode1)
	require.Equal(t, registeredNode1.Host, foundNode1.Node.Host, "node1 host should remain unchanged")
	require.Equal(t, registeredNode1.InferencePort, foundNode1.Node.InferencePort, "node1 inference port should remain unchanged")
	require.Equal(t, registeredNode1.PoCPort, foundNode1.Node.PoCPort, "node1 PoC port should remain unchanged")

	// Verify both nodes now have the same host but different ports
	require.Equal(t, foundNode1.Node.Host, foundNode2.Node.Host, "Both nodes should have the same host")
	require.NotEqual(t, foundNode1.Node.InferencePort, foundNode2.Node.InferencePort, "Inference ports should be different")
	require.NotEqual(t, foundNode1.Node.PoCPort, foundNode2.Node.PoCPort, "PoC ports should be different")
}

func TestAreHardwareNodesEqual_Version(t *testing.T) {
	a := &types.HardwareNode{Host: "host", Port: "9090", Models: []string{"m1"}}
	b := &types.HardwareNode{Host: "host", Port: "9090", Models: []string{"m1"}}

	assert.True(t, areHardwareNodesEqual(a, b), "nodes with empty version should be equal")

	a.Version = "v1.0.0"
	b.Version = "v1.0.0"
	assert.True(t, areHardwareNodesEqual(a, b), "nodes with same version should be equal")

	b.Version = "v1.0.1"
	assert.False(t, areHardwareNodesEqual(a, b), "nodes with different versions should not be equal")

	a.Version = "v1.0.1"
	a.Host = "other"
	assert.False(t, areHardwareNodesEqual(a, b), "nodes with different hosts should not be equal")
	a.Host = b.Host
	a.Port = "1"
	assert.False(t, areHardwareNodesEqual(a, b), "nodes with different ports should not be equal")
}

func TestConvertInferenceNodeToHardwareNode_Version(t *testing.T) {
	node := createTestNode("node-1")
	node.State.MlNodeVersion = "v2.3.4"

	hw := convertInferenceNodeToHardwareNode(node, node.Node.Models)

	assert.Equal(t, "v2.3.4", hw.Version)
}

func TestCalculateNodesDiff_FiltersUnsupportedConfiguredModelsFromHardwareDiff(t *testing.T) {
	broker := NewTestBroker()
	require.NoError(t, broker.configManager.SetPoCParams(apiconfig.PoCParamsCache{
		Models: []apiconfig.PoCModelConfigCache{
			{ModelId: "model-a", SeqLen: 128},
		},
	}))

	node := createTestNode("node-1")
	node.Node.Models = map[string]ModelArgs{
		"model-a": {},
		"model-b": {},
	}

	diff := broker.calculateNodesDiff(map[string]*types.HardwareNode{}, map[string]*NodeWithState{
		"node-1": node,
	})

	require.Len(t, diff.NewOrModified, 1)
	assert.Equal(t, []string{"model-a"}, diff.NewOrModified[0].Models)
}

func TestSetNodesActualStatusCommand_MlNodeVersion(t *testing.T) {
	node := createTestNode("node-1")

	broker := &Broker{
		nodes: map[string]*NodeWithState{
			"node-1": node,
		},
	}

	cmd := NewSetNodesActualStatusCommand([]StatusUpdate{
		{
			NodeId:        "node-1",
			PrevStatus:    types.HardwareNodeStatus_UNKNOWN,
			NewStatus:     types.HardwareNodeStatus_INFERENCE,
			MlNodeVersion: "v3.0.0",
		},
	})
	cmd.Execute(broker)
	<-cmd.Response

	assert.Equal(t, "v3.0.0", node.State.MlNodeVersion)
}

func TestSetNodesActualStatusCommand_RejectsStatusObservedBeforeTransition(t *testing.T) {
	node := createTestNodeWithStatus("node-1", types.HardwareNodeStatus_POC)
	observedAt := time.Now()
	node.State.StatusTimestamp = observedAt

	broker := &Broker{
		nodes: map[string]*NodeWithState{
			"node-1": node,
		},
	}

	cmd := NewSetNodesActualStatusCommand([]StatusUpdate{
		{
			NodeId:     "node-1",
			PrevStatus: types.HardwareNodeStatus_UNKNOWN,
			NewStatus:  types.HardwareNodeStatus_STOPPED,
			Timestamp:  observedAt,
		},
	})
	cmd.Execute(broker)
	<-cmd.Response

	assert.Equal(t, types.HardwareNodeStatus_POC, node.State.CurrentStatus)
}

func TestSetNodesActualStatusCommand_RejectsStaleRegistrationSeq(t *testing.T) {
	node := createTestNodeWithStatus("node-1", types.HardwareNodeStatus_INFERENCE)
	node.State.RegistrationSeq = 2
	node.State.StatusTimestamp = time.Now().Add(-time.Minute)

	broker := &Broker{
		nodes: map[string]*NodeWithState{
			"node-1": node,
		},
	}

	cmd := NewSetNodesActualStatusCommand([]StatusUpdate{
		{
			NodeId:          "node-1",
			RegistrationSeq: 1,
			PrevStatus:      types.HardwareNodeStatus_INFERENCE,
			NewStatus:       types.HardwareNodeStatus_FAILED,
			Timestamp:       time.Now(),
		},
	})
	cmd.Execute(broker)
	<-cmd.Response

	assert.Equal(t, types.HardwareNodeStatus_INFERENCE, node.State.CurrentStatus)
}

func TestSameRegistration(t *testing.T) {
	require.False(t, sameRegistration(nil, 1))

	node := createTestNode("n1")
	node.State.RegistrationSeq = 2
	require.False(t, sameRegistration(node, 1))
	require.True(t, sameRegistration(node, 2))
}

func TestReconcile_SkipsStaleSnapshotAfterReregister(t *testing.T) {
	phaseTracker := &chainphase.ChainPhaseTracker{}
	phaseTracker.Update(
		chainphase.BlockInfo{Height: 1, Hash: "hash-1"},
		&types.Epoch{Index: 100, PocStartBlockHeight: 100},
		&types.EpochParams{},
		true,
		nil,
	)
	b := &Broker{
		nodes:                make(map[string]*NodeWithState),
		nodeWorkGroup:        NewNodeWorkGroup(),
		phaseTracker:         phaseTracker,
		highPriorityCommands: make(chan Command, 8),
		lowPriorityCommands:  make(chan Command, 8),
		configManager:        &apiconfig.ConfigManager{},
		mlNodeClientFactory:  mlnodeclient.NewMockClientFactory(),
	}

	oldNode := createTestNodeWithStatus("n1", types.HardwareNodeStatus_UNKNOWN)
	oldNode.State.IntendedStatus = types.HardwareNodeStatus_INFERENCE
	oldNode.State.RegistrationSeq = 1
	oldWorker := NewNodeWorkerWithClient("n1", oldNode, mlnodeclient.NewMockClient(), b)
	b.nodes["n1"] = oldNode
	b.nodeWorkGroup.AddWorker("n1", oldWorker)

	replacement := createTestNodeWithStatus("n1", types.HardwareNodeStatus_UNKNOWN)
	replacement.State.IntendedStatus = types.HardwareNodeStatus_INFERENCE
	replacement.State.RegistrationSeq = 2
	newMock := mlnodeclient.NewMockClient()
	newWorker := NewNodeWorkerWithClient("n1", replacement, newMock, b)
	defer newWorker.Shutdown()

	snapshotted := make(chan struct{})
	resume := make(chan struct{})
	b.afterSnapshot = func() {
		close(snapshotted)
		<-resume
	}

	done := make(chan struct{})
	go func() {
		b.reconcile(*phaseTracker.GetCurrentEpochState())
		close(done)
	}()

	select {
	case <-snapshotted:
	case <-time.After(2 * time.Second):
		t.Fatal("reconcile did not snapshot before dispatch")
	}

	b.mu.Lock()
	b.nodes["n1"] = replacement
	b.mu.Unlock()
	b.nodeWorkGroup.RemoveWorker("n1")
	b.nodeWorkGroup.AddWorker("n1", newWorker)
	close(resume)

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("reconcile did not finish after resume")
	}

	require.Nil(t, replacement.State.ReconcileInfo)
	require.Nil(t, replacement.State.cancelInFlightTask)
	require.Equal(t, uint64(0), replacement.State.DeploymentGeneration)
	time.Sleep(50 * time.Millisecond)
	require.Equal(t, 0, newMock.GetInferenceUpCalled())
	select {
	case cmd := <-b.highPriorityCommands:
		t.Fatalf("unexpected command queued after stale snapshot: %T", cmd)
	default:
	}
}

func TestClearReconcileIfSeq_IgnoresReplacement(t *testing.T) {
	node := createTestNode("n1")
	node.State.RegistrationSeq = 2
	node.State.ReconcileInfo = &ReconcileInfo{Status: types.HardwareNodeStatus_INFERENCE}
	node.State.cancelInFlightTask = func() {}
	b := &Broker{nodes: map[string]*NodeWithState{"n1": node}}

	b.clearReconcileIfSeq("n1", 1)
	require.NotNil(t, node.State.ReconcileInfo)
	require.NotNil(t, node.State.cancelInFlightTask)

	b.clearReconcileIfSeq("n1", 2)
	require.Nil(t, node.State.ReconcileInfo)
	require.Nil(t, node.State.cancelInFlightTask)
}

func TestReconcile_DispatchesWhenRegistrationSeqMatches(t *testing.T) {
	phaseTracker := &chainphase.ChainPhaseTracker{}
	phaseTracker.Update(
		chainphase.BlockInfo{Height: 1, Hash: "hash-1"},
		&types.Epoch{Index: 100, PocStartBlockHeight: 100},
		&types.EpochParams{},
		true,
		nil,
	)
	b := &Broker{
		nodes:                make(map[string]*NodeWithState),
		nodeWorkGroup:        NewNodeWorkGroup(),
		phaseTracker:         phaseTracker,
		highPriorityCommands: make(chan Command, 8),
		lowPriorityCommands:  make(chan Command, 8),
		configManager:        &apiconfig.ConfigManager{},
		mlNodeClientFactory:  mlnodeclient.NewMockClientFactory(),
	}

	node := createTestNodeWithStatus("n1", types.HardwareNodeStatus_UNKNOWN)
	node.State.IntendedStatus = types.HardwareNodeStatus_INFERENCE
	node.State.RegistrationSeq = 1
	mock := mlnodeclient.NewMockClient()
	worker := NewNodeWorkerWithClient("n1", node, mock, b)
	defer worker.Shutdown()
	b.nodes["n1"] = node
	b.nodeWorkGroup.AddWorker("n1", worker)

	b.reconcile(*phaseTracker.GetCurrentEpochState())

	require.NotNil(t, node.State.ReconcileInfo)
	require.Equal(t, uint64(1), node.State.DeploymentGeneration)
}

func testRegisterNodeConfig(id, host string, inferencePort, pocPort int) apiconfig.InferenceNodeConfig {
	return apiconfig.InferenceNodeConfig{
		Id:               id,
		Host:             host,
		InferencePort:    inferencePort,
		PoCPort:          pocPort,
		InferenceSegment: "/api",
		PoCSegment:       "/api",
		MaxConcurrent:    5,
		Models:           map[string]apiconfig.ModelConfig{"model1": {}},
	}
}

func TestRegisterNode_RejectsDuplicateID(t *testing.T) {
	b := NewTestBroker()
	original := testRegisterNodeConfig("node1", "localhost", 8080, 5000)
	cmd := NewRegisterNodeCommand(original)
	require.NoError(t, b.QueueMessage(cmd))
	resp := <-cmd.Response
	require.NoError(t, resp.Error)
	require.NotNil(t, resp.Node)

	originalWorker, ok := b.nodeWorkGroup.GetWorker("node1")
	require.True(t, ok)
	seq := nodeRegistrationSeq(t, b, "node1")
	nodeNum := b.curMaxNodesNum.Load()
	require.Equal(t, uint64(1), seq)
	require.Equal(t, uint64(1), nodeNum)

	retry := testRegisterNodeConfig("node1", "127.0.0.1", 9090, 5050)
	cmd2 := NewRegisterNodeCommand(retry)
	require.NoError(t, b.QueueMessage(cmd2))
	resp2 := <-cmd2.Response
	require.Error(t, resp2.Error)
	require.True(t, errors.Is(resp2.Error, ErrNodeAlreadyExists))
	require.Nil(t, resp2.Node)

	nodes, err := b.GetNodes()
	require.NoError(t, err)
	require.Len(t, nodes, 1)
	require.Equal(t, "localhost", nodes[0].Node.Host)
	require.Equal(t, 8080, nodes[0].Node.InferencePort)
	require.Equal(t, seq, nodes[0].State.RegistrationSeq)
	require.Equal(t, nodeNum, b.curMaxNodesNum.Load())
	require.Equal(t, seq, b.nextRegistrationSeq.Load())

	worker, ok := b.nodeWorkGroup.GetWorker("node1")
	require.True(t, ok)
	require.Same(t, originalWorker, worker)
	require.Len(t, b.nodeWorkGroup.workers, 1)
}

func TestRegisterNode_ConcurrentDuplicateID(t *testing.T) {
	b := NewTestBroker()
	cfgs := []apiconfig.InferenceNodeConfig{
		testRegisterNodeConfig("node1", "localhost", 8080, 5000),
		testRegisterNodeConfig("node1", "127.0.0.1", 9090, 5050),
	}

	var wg sync.WaitGroup
	results := make([]NodeCommandResponse, len(cfgs))
	wg.Add(len(cfgs))
	for i, cfg := range cfgs {
		go func(i int, cfg apiconfig.InferenceNodeConfig) {
			defer wg.Done()
			cmd := NewRegisterNodeCommand(cfg)
			if err := b.QueueMessage(cmd); err != nil {
				results[i] = NodeCommandResponse{Error: err}
				return
			}
			results[i] = <-cmd.Response
		}(i, cfg)
	}
	wg.Wait()

	successes := 0
	for _, resp := range results {
		if resp.Error == nil {
			successes++
			require.NotNil(t, resp.Node)
			continue
		}
		require.True(t, errors.Is(resp.Error, ErrNodeAlreadyExists), "unexpected error: %v", resp.Error)
	}
	require.Equal(t, 1, successes)

	nodes, err := b.GetNodes()
	require.NoError(t, err)
	require.Len(t, nodes, 1)
	require.Len(t, b.nodeWorkGroup.workers, 1)
	require.Equal(t, uint64(1), b.curMaxNodesNum.Load())
	require.Equal(t, uint64(1), b.nextRegistrationSeq.Load())
}

func TestRegisterNode_DoesNotIncrementCountersWhenWorkerExists(t *testing.T) {
	b := NewTestBroker()
	orphan := createTestNode("node1")
	orphan.Node.Host = "other-host"
	orphan.Node.InferencePort = 1
	orphan.Node.PoCPort = 2
	worker := NewNodeWorkerWithClient("node1", orphan, mlnodeclient.NewMockClient(), b)
	defer worker.Shutdown()
	require.True(t, b.nodeWorkGroup.AddWorker("node1", worker))

	cmd := NewRegisterNodeCommand(testRegisterNodeConfig("node1", "localhost", 8080, 5000))
	require.NoError(t, b.QueueMessage(cmd))
	resp := <-cmd.Response
	require.Error(t, resp.Error)
	require.True(t, errors.Is(resp.Error, ErrNodeAlreadyExists))
	require.Equal(t, uint64(0), b.curMaxNodesNum.Load())
	require.Equal(t, uint64(0), b.nextRegistrationSeq.Load())
	got, ok := b.nodeWorkGroup.GetWorker("node1")
	require.True(t, ok)
	require.Same(t, worker, got)
	nodes, err := b.GetNodes()
	require.NoError(t, err)
	require.Empty(t, nodes)
}

func TestRefreshValidationInferenceFlags(t *testing.T) {
	// Test flow:
	// 1. Three nodes are in PoC validation: "capable" and "steady" have poc_validation_inference=true, "plain" has false.
	// 2. The capable node's ML node drops the flag (vLLM lost its backends) while its StatusTimestamp is fresh.
	// 3. The refresh queries both flagged nodes but not "plain", ignoring the 60 s per-node age gate, and updates only "capable".
	// 4. Applying the queued update makes the broker report the flag false and the node unavailable for inference.
	const model = "model1"
	b := &Broker{
		nodes:               make(map[string]*NodeWithState),
		configManager:       &apiconfig.ConfigManager{},
		mlNodeClientFactory: mlnodeclient.NewMockClientFactory(),
	}
	newValidating := func(id string, flag bool) *NodeWithState {
		node := createTestNodeWithStatus(id, types.HardwareNodeStatus_POC)
		node.Node.Host = id
		node.State.PocIntendedStatus = PocStatusValidating
		node.State.PoCValidationInference = flag
		node.State.StatusTimestamp = time.Now()
		node.State.EpochModels = map[string]types.Model{model: {}}
		b.nodes[id] = node
		mock := b.NewNodeClient(&node.Node).(*mlnodeclient.MockClient)
		mock.CurrentState = mlnodeclient.MlNodeState_INFERENCE
		mock.PowStatusV2 = "VALIDATING"
		mock.PoCValidationInference = flag
		return node
	}
	capable := newValidating("capable", true)
	plain := newValidating("plain", false)
	steady := newValidating("steady", true)
	capableMock := b.NewNodeClient(&capable.Node).(*mlnodeclient.MockClient)
	plainMock := b.NewNodeClient(&plain.Node).(*mlnodeclient.MockClient)
	steadyMock := b.NewNodeClient(&steady.Node).(*mlnodeclient.MockClient)

	snapshot := func() []NodeResponse {
		cmd := NewGetNodesCommand()
		cmd.Execute(b)
		return <-cmd.Response
	}

	capableMock.PoCValidationInference = false
	updates := b.validationFlagUpdates(snapshot())

	require.Len(t, updates, 1)
	assert.Equal(t, "capable", updates[0].NodeId)
	assert.False(t, updates[0].PoCValidationInference)
	assert.Equal(t, 1, capableMock.GetNodeStateCalled())
	assert.Equal(t, 1, steadyMock.GetNodeStateCalled(), "an unchanged flag is queried but queues no update")
	assert.Equal(t, 0, plainMock.GetNodeStateCalled(), "a node that cannot serve during validation must not be re-queried")

	cmd := NewSetNodesActualStatusCommand(updates)
	cmd.Execute(b)
	<-cmd.Response

	assert.False(t, capable.State.PoCValidationInference)
	available, reason := b.nodeAvailable(capable, model, 5, types.PoCValidatePhase)
	assert.False(t, available, "reason: %s", reason)
	assert.True(t, steady.State.PoCValidationInference)
}
