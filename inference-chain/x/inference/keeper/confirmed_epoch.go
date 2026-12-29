package keeper

import (
	"context"
	"fmt"

	"github.com/productscience/inference/x/inference/types"
)

// LiveConfirmedEpoch contains the effective epoch's proven model nodes and live confirmed weights.
type LiveConfirmedEpoch struct {
	Index          uint64
	Models         []string
	NodesByAddress map[string]map[string][]*types.MLNodeInfo
	Weights        map[string]int64
	TotalWeight    int64
}

// GetLiveConfirmedEpoch returns nil before the first effective epoch.
func (k Keeper) GetLiveConfirmedEpoch(ctx context.Context) (*LiveConfirmedEpoch, error) {
	epochIndex, found := k.GetEffectiveEpochIndex(ctx)
	if !found {
		return nil, nil
	}
	root, liveMembers, err := k.GetRootGroupDataWithLiveMembers(ctx)
	if err != nil {
		return nil, fmt.Errorf("load live previous-epoch members for confirmed weights: %w", err)
	}
	if root.EpochIndex != epochIndex {
		return nil, fmt.Errorf("previous-confirmed-weight epoch mismatch: effective=%d group=%d", epochIndex, root.EpochIndex)
	}
	nodes, err := k.aggregateEpochModelNodes(ctx, epochIndex, root.ValidationWeights)
	if err != nil {
		return nil, fmt.Errorf("load proven model nodes for epoch %d: %w", epochIndex, err)
	}
	result := &LiveConfirmedEpoch{
		Index:          epochIndex,
		Models:         root.SubGroupModels,
		NodesByAddress: nodes,
		Weights:        make(map[string]int64, len(liveMembers)),
	}
	scales := root.ConfirmationWeightScales
	coefficients := types.ConfirmationWeightCoefficients(scales)
	for _, member := range root.ValidationWeights {
		if member == nil || !liveMembers[member.MemberAddress] {
			continue
		}
		weight := max(member.Weight, 0)
		if len(scales) > 0 {
			rawConfirmation := types.ConfirmationWeightOfModelNodesWithCoefficients(nodes[member.MemberAddress], coefficients)
			weight = types.EffectiveConfirmedWeight(weight, member.ConfirmationWeight, rawConfirmation)
		}
		result.Weights[member.MemberAddress] = weight
	}
	for _, weight := range result.Weights {
		result.TotalWeight += weight
	}
	return result, nil
}
