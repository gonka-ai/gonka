package keeper

import (
	"context"

	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/productscience/inference/x/inference/types"
)

func (k msgServer) RegisterModel(goCtx context.Context, msg *types.MsgRegisterModel) (*types.MsgRegisterModelResponse, error) {
	if err := k.CheckPermission(goCtx, msg, GovernancePermission); err != nil {
		return nil, err
	}

	ctx := sdk.UnwrapSDKContext(goCtx)

	model := &types.Model{
		ProposedBy:             msg.ProposedBy,
		Id:                     msg.Id,
		UnitsOfComputePerToken: msg.UnitsOfComputePerToken,
		HfRepo:                 msg.HfRepo,
		HfCommit:               msg.HfCommit,
		ModelArgs:              msg.ModelArgs,
		VRam:                   msg.VRam,
		ThroughputPerNonce:     msg.ThroughputPerNonce,
		ValidationThreshold:    msg.ValidationThreshold,
		TapeFlipRate:           msg.TapeFlipRate,
		TapeEndGapLimit:        msg.TapeEndGapLimit,
	}
	if existing, found := k.GetGovernanceModel(ctx, msg.Id); found {
		if model.TapeFlipRate == nil {
			model.TapeFlipRate = existing.TapeFlipRate
		}
		if model.TapeEndGapLimit == nil {
			model.TapeEndGapLimit = existing.TapeEndGapLimit
		}
	}
	k.SetModel(ctx, model)

	return &types.MsgRegisterModelResponse{}, nil
}
