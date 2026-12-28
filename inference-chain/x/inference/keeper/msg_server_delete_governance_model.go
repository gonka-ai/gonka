package keeper

import (
	"context"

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
	if _, configured := params.PocParams.GetModelConfig(msg.Id); configured {
		return nil, errorsmod.Wrap(types.ErrInvalidModel, "remove model from PoC parameters before deletion")
	}
	frozen, err := k.frozenLimitedModels(ctx)
	if err != nil {
		return nil, err
	}
	// Fallback excludes delisted models even after the PoC recipe is frozen.
	for _, model := range frozen {
		if model.GetModelId() == msg.Id {
			return nil, errorsmod.Wrap(types.ErrInvalidModel, "cannot delete model during limited PoC")
		}
	}
	k.Keeper.DeleteGovernanceModel(ctx, msg.Id)
	return &types.MsgDeleteGovernanceModelResponse{}, nil
}
