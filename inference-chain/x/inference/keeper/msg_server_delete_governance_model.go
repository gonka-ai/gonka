package keeper

import (
	"context"
	"slices"

	errorsmod "cosmossdk.io/errors"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/productscience/inference/x/inference/types"
)

func (k msgServer) DeleteGovernanceModel(goCtx context.Context, msg *types.MsgDeleteGovernanceModel) (*types.MsgDeleteGovernanceModelResponse, error) {
	if err := k.CheckPermission(goCtx, msg, GovernancePermission); err != nil {
		return nil, err
	}

	ctx := sdk.UnwrapSDKContext(goCtx)
	if _, found := k.GetGovernanceModel(ctx, msg.Id); !found {
		return nil, types.ErrInvalidModel
	}

	params, err := k.GetParams(ctx)
	if err != nil {
		return nil, err
	}
	if msg.Id == params.DelegationParams.GetInitialModelId() {
		frozen, err := k.frozenLimitedModels(ctx)
		if err != nil {
			return nil, err
		}
		if len(frozen) > 0 || slices.ContainsFunc(params.PocParams.GetModels(), (*types.PoCModelConfig).HasWeightLimit) {
			return nil, errorsmod.Wrap(types.ErrInvalidModel, "cannot delete initial model while model limits apply")
		}
	}
	k.Keeper.DeleteGovernanceModel(ctx, msg.Id)
	return &types.MsgDeleteGovernanceModelResponse{}, nil
}
