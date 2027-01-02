package poc

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"

	"decentralized-api/broker"
	"decentralized-api/chainphase"
	"decentralized-api/cosmosclient"
	"decentralized-api/mlnodeclient"

	"github.com/productscience/inference/x/inference/types"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
)

const (
	flakyReadStageHeight = int64(100)
	flakyReadModel       = "model"
)

var errChainRead = errors.New("connection reset by peer")

var flakyReadEpochParams = types.EpochParams{
	EpochLength:           1000,
	EpochMultiplier:       1,
	PocStageDuration:      20,
	PocExchangeDuration:   2,
	PocValidationDelay:    2,
	PocValidationDuration: 10,
}

// flakyQueryClient fails the first failuresPerRead calls of every read ValidateAll needs before it can dispatch work.
type flakyQueryClient struct {
	types.QueryClient
	failuresPerRead    int
	calls              map[string]int
	participantQueries int
}

func (c *flakyQueryClient) fail(read string) error {
	c.calls[read]++
	if c.calls[read] <= c.failuresPerRead {
		return errChainRead
	}
	return nil
}

func (c *flakyQueryClient) Params(context.Context, *types.QueryParamsRequest, ...grpc.CallOption) (*types.QueryParamsResponse, error) {
	return &types.QueryParamsResponse{Params: types.Params{PocParams: &types.PocParams{}}}, c.fail("params")
}

func (c *flakyQueryClient) PocStageRecipe(context.Context, *types.QueryPocStageRecipeRequest, ...grpc.CallOption) (*types.QueryPocStageRecipeResponse, error) {
	return &types.QueryPocStageRecipeResponse{Found: true, Recipe: &types.PocStageRecipe{}}, c.fail("recipe")
}

func (c *flakyQueryClient) AllPoCV2StoreCommitsForStage(context.Context, *types.QueryAllPoCV2StoreCommitsForStageRequest, ...grpc.CallOption) (*types.QueryAllPoCV2StoreCommitsForStageResponse, error) {
	return &types.QueryAllPoCV2StoreCommitsForStageResponse{Commits: []*types.PoCV2StoreCommitWithAddress{
		{ParticipantAddress: "participant", ModelId: flakyReadModel, Count: 1},
	}}, c.fail("commits")
}

func (c *flakyQueryClient) PoCValidationSnapshot(context.Context, *types.QueryPoCValidationSnapshotRequest, ...grpc.CallOption) (*types.QueryPoCValidationSnapshotResponse, error) {
	return &types.QueryPoCValidationSnapshotResponse{}, nil
}

func (c *flakyQueryClient) Participant(context.Context, *types.QueryGetParticipantRequest, ...grpc.CallOption) (*types.QueryGetParticipantResponse, error) {
	c.participantQueries++
	return &types.QueryGetParticipantResponse{}, nil
}

type singleNodeBroker struct{}

func (singleNodeBroker) NewNodeClient(*broker.Node) mlnodeclient.MLNodeClient {
	return mlnodeclient.NewMockClient()
}

func (singleNodeBroker) GetNodes() ([]broker.NodeResponse, error) {
	return []broker.NodeResponse{{State: broker.NodeState{
		CurrentStatus: types.HardwareNodeStatus_POC,
		AdminState:    broker.AdminState{Enabled: true},
	}}}, nil
}

func validateStageWithFlakyReads(t *testing.T, blockHeight int64, failuresPerRead int) *flakyQueryClient {
	t.Helper()
	queryClient := &flakyQueryClient{failuresPerRead: failuresPerRead, calls: map[string]int{}}
	synctest.Test(t, func(t *testing.T) {
		recorder := &cosmosclient.MockCosmosMessageClient{}
		recorder.On("NewInferenceQueryClient").Return(queryClient)
		tracker := &chainphase.ChainPhaseTracker{}
		tracker.Update(
			chainphase.BlockInfo{Height: blockHeight, Hash: "sampling-hash"},
			&types.Epoch{Index: 1, PocStartBlockHeight: flakyReadStageHeight}, &flakyReadEpochParams, true, nil)
		validator := NewOffChainValidator(recorder, singleNodeBroker{}, tracker, "", "", "validator", "", DefaultValidationConfig(), nil, nil)

		validator.ValidateAll(flakyReadStageHeight, "start-hash")
	})
	return queryClient
}

func TestValidateAllRetriesFailedChainReads(t *testing.T) {
	epoch := types.NewEpochContext(types.Epoch{Index: 1, PocStartBlockHeight: flakyReadStageHeight}, flakyReadEpochParams)

	queryClient := validateStageWithFlakyReads(t, epoch.StartOfPoCValidation(), 2)

	require.Equal(t, map[string]int{"params": 3, "recipe": 3, "commits": 3}, queryClient.calls)
	require.Equal(t, 1, queryClient.participantQueries, "the committed participant never became validation work")
}

func TestValidateAllStopsReadingAfterTheValidationWindow(t *testing.T) {
	epoch := types.NewEpochContext(types.Epoch{Index: 1, PocStartBlockHeight: flakyReadStageHeight}, flakyReadEpochParams)

	queryClient := validateStageWithFlakyReads(t, epoch.SetNewValidators()+1, 2)

	require.Equal(t, map[string]int{"params": 1}, queryClient.calls)
}
