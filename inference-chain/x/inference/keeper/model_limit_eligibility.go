package keeper

import (
	"context"

	errorsmod "cosmossdk.io/errors"
	mathsdk "cosmossdk.io/math"
	sdkerrors "github.com/cosmos/cosmos-sdk/types/errors"

	"github.com/productscience/inference/x/inference/types"
)

// requireUncappedConfirmedWeight refuses a weight limit when no uncapped model is eligible and carries confirmed weight.
func (k Keeper) requireUncappedConfirmedWeight(ctx context.Context, params types.Params) error {
	models := params.GetPocParams().GetModelConfigs()
	if !hasWeightLimit(models) {
		return nil
	}
	epochIndex, found := k.GetEffectiveEpochIndex(ctx)
	if !found {
		return nil
	}
	root, found, err := k.GetEpochGroupDataWithError(ctx, epochIndex, "")
	if err != nil {
		return err
	}
	if !found {
		return errorsmod.Wrap(sdkerrors.ErrInvalidRequest, "model limits require an eligible uncapped model with confirmed weight")
	}
	weights := confirmedWeights(root.ValidationWeights)
	members, err := k.hardwareMembersByModel(ctx)
	if err != nil {
		return err
	}
	delegation := params.GetDelegationParams()
	threshold, err := weightThreshold(delegation.GetWThreshold())
	if err != nil {
		return errorsmod.Wrap(err, "invalid params")
	}
	totalWeight := int64(0)
	confirmedHosts := int64(0)
	for _, weight := range weights {
		totalWeight += weight
		if weight > 0 {
			confirmedHosts++
		}
	}
	for _, model := range models {
		if model == nil || model.HasWeightLimit() || model.ModelId == "" {
			continue
		}
		if uncappedModelCarriesConfirmedWeight(k, ctx, model.ModelId, delegation, threshold, members[model.ModelId], weights, totalWeight, confirmedHosts) {
			return nil
		}
	}
	return errorsmod.Wrap(sdkerrors.ErrInvalidRequest, "model limits require an eligible uncapped model with confirmed weight")
}

func hasWeightLimit(models []*types.PoCModelConfig) bool {
	for _, model := range models {
		if model.HasWeightLimit() {
			return true
		}
	}
	return false
}

func confirmedWeights(validationWeights []*types.ValidationWeight) map[string]int64 {
	weights := make(map[string]int64, len(validationWeights))
	useConfirmation := false
	for _, weight := range validationWeights {
		if weight != nil && weight.ConfirmationWeight > 0 {
			useConfirmation = true
			break
		}
	}
	for _, weight := range validationWeights {
		if weight == nil || weight.MemberAddress == "" {
			continue
		}
		value := weight.Weight
		if useConfirmation {
			value = weight.ConfirmationWeight
		}
		if value < 0 {
			value = 0
		}
		weights[weight.MemberAddress] = value
	}
	return weights
}

func (k Keeper) hardwareMembersByModel(ctx context.Context) (map[string]map[string]bool, error) {
	nodes, err := k.GetAllHardwareNodes(ctx)
	if err != nil {
		return nil, err
	}
	members := map[string]map[string]bool{}
	for _, participant := range nodes {
		if participant == nil {
			continue
		}
		for _, node := range participant.HardwareNodes {
			if node == nil {
				continue
			}
			for _, modelID := range node.Models {
				if modelID == "" {
					continue
				}
				if members[modelID] == nil {
					members[modelID] = map[string]bool{}
				}
				members[modelID][participant.Participant] = true
			}
		}
	}
	return members, nil
}

func weightThreshold(value *types.Decimal) (mathsdk.LegacyDec, error) {
	if value == nil || (value.Value == 0 && value.Exponent == 0) {
		return mathsdk.LegacyZeroDec(), nil
	}
	return value.ToLegacyDec()
}

func uncappedModelCarriesConfirmedWeight(
	k Keeper,
	ctx context.Context,
	modelID string,
	delegation *types.DelegationParams,
	threshold mathsdk.LegacyDec,
	members map[string]bool,
	weights map[string]int64,
	totalWeight int64,
	confirmedHosts int64,
) bool {
	if _, found := k.GetGovernanceModel(ctx, modelID); !found {
		return false
	}
	memberWeight := int64(0)
	established := int64(0)
	for address := range members {
		weight := weights[address]
		memberWeight += weight
		if weight > 0 {
			established++
		}
	}
	if !threshold.IsZero() && memberWeight < threshold.MulInt64(totalWeight).TruncateInt64() {
		return false
	}
	vMin := delegation.GetVMin()
	if vMin > 0 && established < vMin {
		initial := modelID == delegation.GetInitialModelId()
		if !initial || confirmedHosts >= vMin {
			return false
		}
	}
	return established > 0
}
