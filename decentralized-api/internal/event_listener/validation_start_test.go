package event_listener

import (
	"context"
	"errors"
	"testing"
	"time"

	"decentralized-api/chainphase"
	"decentralized-api/cosmosclient"
	"decentralized-api/internal"

	coretypes "github.com/cometbft/cometbft/rpc/core/types"
	"github.com/productscience/inference/x/inference/types"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
)

const validationStartDeadline = 5 * time.Second

type startedValidation struct {
	stageHeight int64
	blockHash   string
}

type recordingValidator struct {
	MockOffChainValidator
	started chan startedValidation
}

func (v *recordingValidator) ValidateAll(stageHeight int64, blockHash string) {
	v.started <- startedValidation{stageHeight: stageHeight, blockHash: blockHash}
}

type epochGroupQueryClient struct {
	types.QueryClient
}

func (epochGroupQueryClient) EpochGroupData(context.Context, *types.QueryGetEpochGroupDataRequest, ...grpc.CallOption) (*types.QueryGetEpochGroupDataResponse, error) {
	return &types.QueryGetEpochGroupDataResponse{EpochGroupData: types.EpochGroupData{
		ValidationWeights: []*types.ValidationWeight{{MemberAddress: integrationTestSeedParticipant, Weight: 1}},
	}}, nil
}

func activeParticipantCache() *internal.EpochGroupDataCache {
	recorder := &cosmosclient.MockCosmosMessageClient{}
	recorder.On("NewInferenceQueryClient").Return(epochGroupQueryClient{})
	return internal.NewEpochGroupDataCache(recorder)
}

func requireStartedValidation(t *testing.T, validator *recordingValidator, want startedValidation) {
	t.Helper()
	select {
	case got := <-validator.started:
		require.Equal(t, want, got)
	case <-time.After(validationStartDeadline):
		t.Fatalf("validation of stage %d did not start", want.stageHeight)
	}
}

func validationStartSetup(t *testing.T) (*IntegrationTestSetup, *recordingValidator, types.EpochContext) {
	t.Helper()
	setup := createIntegrationTestSetup(nil, nil)
	validator := &recordingValidator{started: make(chan startedValidation, 10)}
	setup.Dispatcher.offChainValidator = validator

	epoch := types.Epoch{Index: 1, PocStartBlockHeight: 100}
	setup.setLatestEpoch(epoch.PocStartBlockHeight, epoch)
	require.NoError(t, setup.simulateBlock(epoch.PocStartBlockHeight+1))
	return setup, validator, types.NewEpochContext(epoch, *setup.EpochParams)
}

func TestValidationStartsOnTheNextBlockWhenTheOpeningBlockIsNotProcessed(t *testing.T) {
	setup, validator, epoch := validationStartSetup(t)
	syncedStatus := setup.Dispatcher.getStatusFunc
	setup.Dispatcher.getStatusFunc = func() (*coretypes.ResultStatus, error) {
		return nil, errors.New("connection refused")
	}
	require.Error(t, setup.simulateBlock(epoch.StartOfPoCValidation()))
	setup.Dispatcher.getStatusFunc = syncedStatus

	require.NoError(t, setup.simulateBlock(epoch.StartOfPoCValidation()+1))

	requireStartedValidation(t, validator, startedValidation{stageHeight: 100, blockHash: "block-hash-100"})
}

func TestConfirmationValidationStartsOnTheNextBlockWhenTheOpeningBlockIsNotProcessed(t *testing.T) {
	const triggerHeight = 150
	setup, validator, _ := validationStartSetup(t)
	event := &types.ConfirmationPoCEvent{TriggerHeight: triggerHeight, GenerationStartHeight: triggerHeight + 2, PocSeedBlockHash: "seed-hash"}
	dispatch := func(blockHeight int64) {
		setup.PhaseTracker.Update(
			chainphase.BlockInfo{Height: blockHeight, Hash: "hash"},
			&types.Epoch{Index: 1, PocStartBlockHeight: 100}, setup.EpochParams, true, event)
		setup.Dispatcher.handlePhaseTransitions(t.Context(), *setup.PhaseTracker.GetCurrentEpochState())
	}
	setup.Dispatcher.epochGroupDataCache = activeParticipantCache()

	dispatch(event.GetValidationStart(setup.EpochParams) - 1)
	dispatch(event.GetValidationStart(setup.EpochParams) + 1)

	requireStartedValidation(t, validator, startedValidation{stageHeight: triggerHeight, blockHash: "seed-hash"})
}

func TestValidationStartsClaim(t *testing.T) {
	const (
		stage       = int64(100)
		windowStart = int64(124)
		windowEnd   = int64(133)
	)
	cases := []struct {
		name   string
		blocks []int64
		want   []bool
	}{
		{"opening block starts once", []int64{123, 124, 125}, []bool{false, true, false}},
		{"opening block after a restart", []int64{124, 125}, []bool{true, false}},
		{"opening block missed", []int64{123, 126, 127}, []bool{false, true, false}},
		{"last block of the window", []int64{123, 133}, []bool{false, true}},
		{"whole window missed", []int64{123, 134}, []bool{false, false}},
		{"restart inside the window", []int64{126, 127}, []bool{false, false}},
		{"earlier block processed late", []int64{124, 123, 125}, []bool{true, false, false}},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			var starts validationStarts
			for i, blockHeight := range testCase.blocks {
				require.Equal(t, testCase.want[i], starts.claim(stage, blockHeight, windowStart, windowEnd), "block %d", blockHeight)
			}
		})
	}
}

func TestValidationStartsReleaseAllowsAnotherStart(t *testing.T) {
	var starts validationStarts
	require.True(t, starts.claim(100, 124, 124, 133))

	starts.release(100)

	require.True(t, starts.claim(100, 125, 124, 133))
	require.False(t, starts.claim(100, 126, 124, 133))
}
