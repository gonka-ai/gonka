package bridge

import (
	"context"
	"fmt"

	"devshard/types"

	inferencetypes "github.com/productscience/inference/x/inference/types"
	"google.golang.org/grpc"
)

type epochGroupQuerier interface {
	EpochGroupData(context.Context, *inferencetypes.QueryGetEpochGroupDataRequest, ...grpc.CallOption) (*inferencetypes.QueryGetEpochGroupDataResponse, error)
}

// QueryUsageAllowance prefers the epoch's on-chain allowance over the built-in table. It returns
// the zero value when neither has the model, and an error when the chain does not say.
func QueryUsageAllowance(ctx context.Context, query epochGroupQuerier, epochID uint64, modelID string) (types.UsageAllowance, error) {
	snapshot, err := QueryModelSnapshot(ctx, query, epochID, modelID)
	if err != nil {
		return types.UsageAllowance{}, err
	}
	if onChain := snapshot.UsageAllowance; onChain != nil {
		allowance := types.UsageAllowance{
			ServiceTokens:  uint64(onChain.ServiceTokens),
			ToolCallHeader: uint64(onChain.ToolCallHeader),
			ArgumentHeader: uint64(onChain.ArgumentHeader),
			PromptTemplate: uint64(onChain.PromptTemplate),
			InputSpread:    uint64(onChain.InputSpread),
			ThinkingKwarg:  onChain.ThinkingKwarg,
		}
		if allowance.Known() {
			return allowance, nil
		}
	}
	allowance, _ := types.UsageAllowanceFor(modelID)
	return allowance, nil
}

// QueryModelSnapshot reads the model record pinned to an epoch.
func QueryModelSnapshot(ctx context.Context, query epochGroupQuerier, epochID uint64, modelID string) (*inferencetypes.Model, error) {
	resp, err := query.EpochGroupData(ctx,
		&inferencetypes.QueryGetEpochGroupDataRequest{
			EpochIndex: epochID,
			ModelId:    modelID,
		})
	if err != nil {
		return nil, fmt.Errorf("EpochGroupData epoch=%d model=%s: %w", epochID, modelID, err)
	}
	if resp == nil || resp.EpochGroupData.ModelSnapshot == nil {
		return nil, fmt.Errorf("model snapshot not found for epoch %d model %s", epochID, modelID)
	}
	return resp.EpochGroupData.ModelSnapshot, nil
}
