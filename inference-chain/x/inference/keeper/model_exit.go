package keeper

import (
	"context"

	"github.com/productscience/inference/x/inference/types"
)

// ApplyModelExitSchedules advances due model-exit schedules and deletes governance models that left the PoC list.
func (k Keeper) ApplyModelExitSchedules(ctx context.Context, upcomingEpoch uint64) ([]string, error) {
	params, err := k.GetParams(ctx)
	if err != nil {
		return nil, err
	}
	result, err := types.ApplyModelExitSchedules(&params, upcomingEpoch)
	if err != nil {
		return nil, err
	}
	if !result.Changed {
		return nil, nil
	}
	if err := k.SetParams(ctx, params); err != nil {
		return nil, err
	}
	for _, modelID := range result.ExitedModelIDs {
		k.DeleteGovernanceModel(ctx, modelID)
	}
	return result.ExitedModelIDs, nil
}
