package keeper

import (
	"context"
	"maps"
	"slices"

	errorsmod "cosmossdk.io/errors"
	mathsdk "cosmossdk.io/math"
	sdkerrors "github.com/cosmos/cosmos-sdk/types/errors"
	"github.com/shopspring/decimal"

	"github.com/productscience/inference/x/inference/types"
)

// requireUncappedConfirmedWeight refuses a weight limit when no uncapped model is eligible and carries confirmed weight.
func (k Keeper) requireUncappedConfirmedWeight(ctx context.Context, params types.Params) error {
	epoch, err := k.GetLiveConfirmedEpoch(ctx)
	if err != nil || epoch == nil {
		return err
	}
	delegation := params.GetDelegationParams()
	threshold := mathsdk.LegacyZeroDec()
	if configured := delegation.GetWThreshold(); configured != nil {
		threshold, err = configured.ToLegacyDec()
		if err != nil {
			return errorsmod.Wrap(err, "invalid params")
		}
	}
	for _, model := range params.GetPocParams().GetModelConfigs() {
		if model == nil || model.HasWeightLimit() || !slices.Contains(epoch.Models, model.ModelId) ||
			!k.IsValidGovernanceModel(ctx, model.ModelId) {
			continue
		}
		memberWeight, established := provenModelWeight(epoch, model.ModelId)
		if established > 0 &&
			types.MeetsModelWeightThreshold(memberWeight, epoch.TotalWeight, threshold) &&
			types.MeetsEstablishedModelHosts(established, delegation.GetVMin(), model.ModelId == delegation.GetInitialModelId(), epoch.Weights) {
			return nil
		}
	}
	return errorsmod.Wrap(sdkerrors.ErrInvalidRequest, "model limits require an eligible uncapped model with confirmed weight")
}

func provenModelWeight(epoch *LiveConfirmedEpoch, modelID string) (memberWeight, established int64) {
	for address, weight := range epoch.Weights {
		if weight <= 0 {
			continue
		}
		nodes := epoch.NodesByAddress[address][modelID]
		if slices.ContainsFunc(nodes, func(node *types.MLNodeInfo) bool {
			return node != nil && node.NodeId != "" && node.PocWeight > 0
		}) {
			memberWeight += weight
			established++
		}
	}
	return memberWeight, established
}

func modelLimitInputsChanged(stored, proposed types.Params) bool {
	previous := stored.GetDelegationParams()
	next := proposed.GetDelegationParams()
	if previous.GetInitialModelId() != next.GetInitialModelId() || previous.GetVMin() != next.GetVMin() ||
		!equalWeightThresholds(previous.GetWThreshold(), next.GetWThreshold()) {
		return true
	}
	return !maps.Equal(configuredModelLimits(stored.GetPocParams()), configuredModelLimits(proposed.GetPocParams()))
}

func configuredModelLimits(params *types.PocParams) map[string]uint32 {
	const unlimited = 0
	models := params.GetModelConfigs()
	limits := make(map[string]uint32, len(models))
	for _, model := range models {
		if model != nil {
			limit := uint32(unlimited)
			if model.HasWeightLimit() {
				limit = model.MaxWeightShareBps
			}
			limits[model.ModelId] = limit
		}
	}
	return limits
}

func equalWeightThresholds(previous, next *types.Decimal) bool {
	return decimal.New(previous.GetValue(), previous.GetExponent()).Equal(decimal.New(next.GetValue(), next.GetExponent()))
}
