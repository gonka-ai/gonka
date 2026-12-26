package keeper

import (
	"context"
	"slices"

	errorsmod "cosmossdk.io/errors"
	sdk "github.com/cosmos/cosmos-sdk/types"
	sdkerrors "github.com/cosmos/cosmos-sdk/types/errors"
	"github.com/shopspring/decimal"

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
	next := req.Params.DelegationParams
	frozen, err := k.frozenLimitedModels(ctx)
	if err != nil {
		return nil, err
	}
	if len(frozen) > 0 {
		if err := next.ValidateModelLimits(frozen); err != nil {
			return nil, err
		}
		prev := stored.DelegationParams
		if next.InitialModelId != prev.GetInitialModelId() {
			return nil, errorsmod.Wrap(sdkerrors.ErrInvalidRequest, "cannot change initial model during limited PoC")
		}
		threshold := func(d *types.Decimal) decimal.Decimal { return decimal.New(d.GetValue(), d.GetExponent()) }
		if next.VMin != prev.GetVMin() || !threshold(next.WThreshold).Equal(threshold(prev.GetWThreshold())) {
			return nil, errorsmod.Wrap(sdkerrors.ErrInvalidRequest, "cannot change eligibility thresholds during limited PoC")
		}
	}
	if slices.ContainsFunc(req.Params.PocParams.GetModels(), (*types.PoCModelConfig).HasWeightLimit) {
		if _, found := k.GetGovernanceModel(ctx, next.InitialModelId); !found {
			return nil, errorsmod.Wrap(types.ErrInvalidModel, "initial model must exist before enabling model limits")
		}
		if err := k.requireUncappedConfirmedWeight(ctx, req.Params); err != nil {
			return nil, err
		}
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

// A governance update can remove future limits while the upcoming recipe still uses them.
func (k Keeper) frozenLimitedModels(ctx context.Context) ([]*types.PoCModelConfig, error) {
	upcoming, ok := k.GetUpcomingEpoch(ctx)
	if !ok {
		return nil, nil
	}
	recipe, found, err := k.getRegularPocStageRecipe(ctx, upcoming.PocStartBlockHeight)
	if err != nil || !found || !slices.ContainsFunc(recipe.Models, (*types.PoCModelConfig).HasWeightLimit) {
		return nil, err
	}
	return recipe.Models, nil
}
