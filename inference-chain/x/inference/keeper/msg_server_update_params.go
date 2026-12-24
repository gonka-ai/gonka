package keeper

import (
	"context"

	errorsmod "cosmossdk.io/errors"
	sdk "github.com/cosmos/cosmos-sdk/types"
	sdkerrors "github.com/cosmos/cosmos-sdk/types/errors"

	"github.com/productscience/inference/x/inference/types"
)

func (k msgServer) UpdateParams(goCtx context.Context, req *types.MsgUpdateParams) (*types.MsgUpdateParamsResponse, error) {
	if err := k.CheckPermission(goCtx, req, GovernancePermission); err != nil {
		return nil, err
	}

	if err := req.Params.Validate(); err != nil {
		return nil, errorsmod.Wrap(err, "invalid params")
	}
	if err := req.Params.FeeParams.RequireCappedGroups(); err != nil {
		return nil, errorsmod.Wrap(err, "invalid params")
	}

	// Legacy formats remain readable for migrations, but live updates must be
	// usable by the next regular PoC (including PREFILL's DECODE trial).
	if _, err := types.SnapshotPocStageRecipe(req.Params.PocParams, 0); err != nil {
		return nil, errorsmod.Wrap(err, "invalid PoC recipe")
	}

	ctx := sdk.UnwrapSDKContext(goCtx)
	// These two switches are not part of the full replace. Governance sets
	// them with the dedicated messages; a request that differs from the
	// stored values is rejected.
	stored, err := k.GetParams(goCtx)
	if err != nil {
		return nil, err
	}
	if req.Params.DevshardEscrowParams == nil {
		return nil, errorsmod.Wrap(sdkerrors.ErrInvalidRequest, "devshard escrow params are required")
	}
	ep := req.Params.DevshardEscrowParams
	storedSampled := false
	storedClock := false
	if stored.DevshardEscrowParams != nil {
		storedSampled = stored.DevshardEscrowParams.ApplySampledPassCount
		storedClock = stored.DevshardEscrowParams.HeightsyncTimeoutClock
	}
	if ep.ApplySampledPassCount != storedSampled || ep.HeightsyncTimeoutClock != storedClock {
		return nil, errorsmod.Wrap(sdkerrors.ErrInvalidRequest, "apply_sampled_pass_count / heightsync_timeout_clock are set by MsgSetApplySampledPassCount / MsgSetHeightsyncTimeoutClock")
	}
	if err := k.SetParams(ctx, req.Params); err != nil {
		return nil, err
	}

	err = k.PrecomputeSPRTValues(ctx)
	if err != nil {
		k.LogError("Failed to precompute SPRT values", types.Validation, "error", err)
		return nil, err
	}

	return &types.MsgUpdateParamsResponse{}, nil
}
