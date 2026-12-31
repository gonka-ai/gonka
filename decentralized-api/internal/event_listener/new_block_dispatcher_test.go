package event_listener

import (
	"context"
	"testing"
	"time"

	"decentralized-api/apiconfig"
	"decentralized-api/chainphase"
	"decentralized-api/internal/event_listener/chainevents"
	"decentralized-api/poc"

	coretypes "github.com/cometbft/cometbft/rpc/core/types"
	"github.com/productscience/inference/x/inference/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
)

func TestOnNewBlockDispatcher_ShouldTriggerReconciliation(t *testing.T) {
	testCases := []struct {
		name            string
		blockInterval   int
		timeInterval    time.Duration
		lastBlockHeight int64
		lastTime        time.Time
		epochState      *chainphase.EpochState
		expectedResult  bool
		description     string
	}{
		{
			name:            "should trigger due to block interval",
			blockInterval:   5,
			timeInterval:    30 * time.Second,
			lastBlockHeight: 10,
			lastTime:        time.Now().Add(-10 * time.Second), // Recent time
			epochState: &chainphase.EpochState{
				CurrentPhase: types.InferencePhase,
				CurrentBlock: chainphase.BlockInfo{
					Height: 16, // 16 - 10 = 6 blocks, >= 5
				},
			},
			expectedResult: true,
			description:    "6 blocks since last reconciliation, should trigger",
		},
		{
			name:            "should not trigger - too few blocks and recent time",
			blockInterval:   5,
			timeInterval:    30 * time.Second,
			lastBlockHeight: 10,
			lastTime:        time.Now().Add(-10 * time.Second), // Recent time
			epochState: &chainphase.EpochState{
				CurrentBlock: chainphase.BlockInfo{
					Height: 13, // 13 - 10 = 3 blocks, < 5
				},
			},
			expectedResult: false,
			description:    "Only 3 blocks since last reconciliation and time is recent",
		},
		{
			name:            "should trigger due to time interval",
			blockInterval:   5,
			timeInterval:    30 * time.Second,
			lastBlockHeight: 10,
			lastTime:        time.Now().Add(-40 * time.Second), // Old time
			epochState: &chainphase.EpochState{
				CurrentPhase: types.InferencePhase,
				CurrentBlock: chainphase.BlockInfo{
					Height: 12, // Only 2 blocks
				},
			},
			expectedResult: true,
			description:    "Time interval exceeded (40s > 30s)",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			// Create a fresh dispatcher for each test case
			dispatcher := &OnNewBlockDispatcher{
				reconciliationConfig: MlNodeReconciliationConfig{
					Inference: &MlNodeStageReconciliationConfig{
						BlockInterval: tc.blockInterval,
						TimeInterval:  tc.timeInterval,
					},
					PoC: &MlNodeStageReconciliationConfig{
						BlockInterval: tc.blockInterval,
						TimeInterval:  tc.timeInterval,
					},
					LastBlockHeight: tc.lastBlockHeight,
					LastTime:        tc.lastTime,
				},
			}

			result := dispatcher.shouldTriggerReconciliation(*tc.epochState)
			assert.Equal(t, tc.expectedResult, result, tc.description)
		})
	}
}

func TestShouldTriggerReconciliation_ChallengeGenerateUsesPoCInterval(t *testing.T) {
	t.Cleanup(poc.OpenChallenges.Reset)
	dispatcher := &OnNewBlockDispatcher{
		reconciliationConfig: MlNodeReconciliationConfig{
			Inference: &MlNodeStageReconciliationConfig{
				BlockInterval: 5,
				TimeInterval:  30 * time.Second,
			},
			PoC: &MlNodeStageReconciliationConfig{
				BlockInterval: 1,
				TimeInterval:  30 * time.Second,
			},
			LastBlockHeight: 15,
			LastTime:        time.Now(),
		},
	}
	epoch := chainphase.EpochState{
		CurrentPhase: types.InferencePhase,
		CurrentBlock: chainphase.BlockInfo{Height: 16},
		IsSynced:     true,
	}

	require.False(t, dispatcher.shouldTriggerReconciliation(epoch),
		"inference cadence is 5 blocks; 1 block later should not reconcile")

	poc.OpenChallenges.Replace("me", []*types.OpenPoCChallenge{{
		Challenge: &types.PoCChallenge{
			Target:      "me",
			StartHeight: 10,
		},
		Finish:     100,
		Generating: true,
	}}, 0)
	require.True(t, dispatcher.shouldTriggerReconciliation(epoch),
		"own challenge generate should reconcile on the PoC cadence so StartPocCommand can wind down")
}

func TestParseNewBlockInfo(t *testing.T) {
	// This test shows how we can test the parsing logic independently
	// without needing a real blockchain event

	testData := map[string]interface{}{
		"block": map[string]interface{}{
			"header": map[string]interface{}{
				"height":   "12345",
				"chain_id": "gonka-test",
				"time":     "2024-01-02T03:04:05Z",
			},
		},
		"block_id": map[string]interface{}{
			"hash": "ABCDEF123456",
		},
	}

	mockEvent := &chainevents.JSONRPCResponse{
		JSONRPC: "2.0",
		ID:      "test",
		Result: chainevents.Result{
			Query: "tm.event='NewBlock'",
			Data: chainevents.Data{
				Type:  "tendermint/event/NewBlock",
				Value: testData,
			},
			Events: make(map[string][]string),
		},
	}

	blockInfo, err := parseNewBlockInfo(mockEvent)

	assert.NoError(t, err)
	assert.Equal(t, int64(12345), blockInfo.Height)
	assert.Equal(t, "ABCDEF123456", blockInfo.Hash)
	assert.Equal(t, "gonka-test", blockInfo.ChainID)
	assert.Equal(t, time.Date(2024, 1, 2, 3, 4, 5, 0, time.UTC), blockInfo.Time.UTC())
}

type hangQueryClient struct {
	hangEpoch    bool
	hangVersions bool
}

func (c hangQueryClient) EpochInfo(ctx context.Context, _ *types.QueryEpochInfoRequest, _ ...grpc.CallOption) (*types.QueryEpochInfoResponse, error) {
	if c.hangEpoch {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	return &types.QueryEpochInfoResponse{
		Params: types.Params{
			EpochParams:          &types.EpochParams{},
			ValidationParams:     &types.ValidationParams{},
			DevshardEscrowParams: &types.DevshardEscrowParams{},
		},
		LatestEpoch: types.Epoch{Index: 1, PocStartBlockHeight: 1},
		BlockHeight: 10,
	}, nil
}

func (c hangQueryClient) Params(context.Context, *types.QueryParamsRequest, ...grpc.CallOption) (*types.QueryParamsResponse, error) {
	return &types.QueryParamsResponse{Params: types.Params{}}, nil
}

func (c hangQueryClient) DevshardApprovedVersions(ctx context.Context, _ *types.QueryDevshardApprovedVersionsRequest, _ ...grpc.CallOption) (*types.QueryDevshardApprovedVersionsResponse, error) {
	if c.hangVersions {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	return &types.QueryDevshardApprovedVersionsResponse{}, nil
}

func (c hangQueryClient) ListRandomSeeds(context.Context, *types.QueryRandomSeedsRequest, ...grpc.CallOption) (*types.QueryRandomSeedsResponse, error) {
	return &types.QueryRandomSeedsResponse{}, nil
}

func (c hangQueryClient) OpenPoCChallenges(context.Context, *types.QueryOpenPoCChallengesRequest, ...grpc.CallOption) (*types.QueryOpenPoCChallengesResponse, error) {
	return &types.QueryOpenPoCChallengesResponse{}, nil
}

func TestOnNewBlockDispatcher_HungEpochInfoReturnsWithinDeadline(t *testing.T) {
	orig := hostEventRPCDeadline
	hostEventRPCDeadline = 80 * time.Millisecond
	t.Cleanup(func() { hostEventRPCDeadline = orig })

	d := &OnNewBlockDispatcher{
		queryClient: hangQueryClient{hangEpoch: true},
		getStatusFunc: func() (*coretypes.ResultStatus, error) {
			return &coretypes.ResultStatus{SyncInfo: coretypes.SyncInfo{CatchingUp: false}}, nil
		},
	}

	done := make(chan error, 1)
	go func() {
		done <- d.ProcessNewBlock(context.Background(), chainphase.BlockInfo{Height: 10, Hash: "abc"})
	}()
	select {
	case err := <-done:
		require.Error(t, err)
	case <-time.After(time.Second):
		t.Fatal("ProcessNewBlock hung on EpochInfo")
	}
}

func TestOnNewBlockDispatcher_HungVersionsReturnsWithinDeadline(t *testing.T) {
	orig := hostEventRPCDeadline
	hostEventRPCDeadline = 80 * time.Millisecond
	t.Cleanup(func() { hostEventRPCDeadline = orig })

	d := &OnNewBlockDispatcher{
		queryClient:   hangQueryClient{hangVersions: true},
		phaseTracker:  &chainphase.ChainPhaseTracker{},
		configManager: &apiconfig.ConfigManager{},
		getStatusFunc: func() (*coretypes.ResultStatus, error) {
			return &coretypes.ResultStatus{SyncInfo: coretypes.SyncInfo{CatchingUp: true}}, nil
		},
		setHeightFunc: func(int64) error { return nil },
	}

	done := make(chan error, 1)
	go func() {
		done <- d.ProcessNewBlock(context.Background(), chainphase.BlockInfo{Height: 10, Hash: "abc"})
	}()
	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(time.Second):
		t.Fatal("ProcessNewBlock hung on DevshardApprovedVersions")
	}
}
