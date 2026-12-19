package keeper

import (
	"context"
	"math"

	"github.com/productscience/inference/x/inference/types"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// EstimateModelReward prices one additional fully confirmed GPU at the
// snapshot's coefficients. Assume full collateral for the new GPU,
// holding confirmation, penalties and delegations fixed. No hypothetical state is persisted.
func (k Keeper) EstimateModelReward(ctx context.Context, req *types.QueryEstimateModelRewardRequest) (*types.QueryEstimateModelRewardResponse, error) {
	if req == nil || req.ModelId == "" || req.NoncesPerMinute == 0 || req.DurationSeconds == 0 || req.NoncesPerMinute > math.MaxInt64/req.DurationSeconds {
		return nil, status.Error(codes.InvalidArgument, "provide model, positive nonce rate and PoC duration within range")
	}
	snapshot, ok := k.GetDelegationRewardTransferSnapshot(ctx)
	if !ok || snapshot.EpochIndex == 0 {
		return nil, status.Error(codes.NotFound, "reward snapshot not found")
	}
	in, found, err := k.loadBitcoinRewardInputs(ctx, snapshot.EpochIndex)
	if err != nil {
		return nil, status.Error(codes.Internal, err.Error())
	}
	if !found {
		return nil, status.Error(codes.NotFound, "participants not found")
	}
	raw := int64(req.NoncesPerMinute * req.DurationSeconds / 60)
	if raw > math.MaxUint32 {
		return nil, status.Error(codes.InvalidArgument, "nonce count exceeds PoC commit range")
	}
	if in.Params.GetPocParams().GetPocNormalizationEnabled() {
		epoch := in.Params.GetEpochParams()
		factor := types.PocTimeFactor(int64(req.DurationSeconds), epoch.GetPocStageDuration()+epoch.GetPocExchangeDuration())
		if factor.IsPositive() {
			normalized := factor.MulInt64(raw).TruncateInt()
			if !normalized.IsInt64() {
				return nil, status.Error(codes.OutOfRange, "normalized weight overflow")
			}
			raw = normalized.Int64()
		}
	}
	return k.estimateGPU(ctx, in, req.ModelId, raw)
}

func (k Keeper) estimateGPU(ctx context.Context, in *bitcoinRewardInputs, id string, raw int64) (*types.QueryEstimateModelRewardResponse, error) {
	const gpu = "hypothetical-gpu"
	data := &in.EpochGroupData
	coefficients := types.ConfirmationWeightCoefficients(data.ConfirmationWeightScales)
	coefficient, ok := coefficients[id]
	if !ok {
		return nil, status.Error(codes.NotFound, "no active model coefficient")
	}
	if raw < in.Params.GetEpochValidationParams().EpochAcceptanceWeightFloor() {
		return &types.QueryEstimateModelRewardResponse{EpochIndex: data.EpochIndex}, nil
	}
	scaled := coefficient.MulInt64(raw).TruncateInt()
	if !scaled.IsInt64() || scaled.IsNegative() || scaled.Int64() > math.MaxInt64-data.TotalWeight {
		return nil, status.Error(codes.InvalidArgument, "weight out of range")
	}
	in.Participants = append(in.Participants, types.Participant{Address: gpu, Status: types.ParticipantStatus_ACTIVE, CurrentEpochStats: &types.CurrentEpochStats{}})
	in.ParticipantMLNodes[gpu] = map[string][]*types.MLNodeInfo{id: {{PocWeight: raw}}}
	data.ValidationWeights = append(data.ValidationWeights, &types.ValidationWeight{MemberAddress: gpu, ConfirmationWeight: scaled.Int64()})
	allocation := &ModelAllocation{limits: map[string]uint32{}, Rows: map[string]map[string]uint64{}}
	for _, limit := range data.ModelWeightLimits {
		allocation.limits[limit.ModelId] = limit.ShareBps
	}

	for _, scale := range data.ConfirmationWeightScales {
		coeff, ok := coefficients[scale.ModelId]
		if !ok {
			continue
		}
		row := map[string]int64{}
		for host, models := range in.ParticipantMLNodes {
			nodes := models[scale.ModelId]
			if len(nodes) == 0 {
				continue
			}
			var count int64
			for _, node := range nodes {
				if node.GetPocWeight() < 0 || node.GetPocWeight() > math.MaxInt64-count {
					return nil, status.Error(codes.OutOfRange, "invalid raw weight")
				}
				count += node.GetPocWeight()
			}
			row[host] = count
		}
		if scale.GroupCap == nil {
			return nil, status.Error(codes.FailedPrecondition, "epoch snapshot lacks model group caps")
		}
		if _, _, ok := allocation.AddGroup(scale.ModelId, row, coeff, scale.GroupCap.Weight); !ok {
			return nil, status.Error(codes.OutOfRange, "model weight overflow")
		}
	}
	weights := allocation.Cap(0)
	participants := make([]*types.ActiveParticipant, 0, len(data.ValidationWeights))
	for _, v := range data.ValidationWeights {
		participants = append(participants, &types.ActiveParticipant{Index: v.MemberAddress, Weight: weights[v.MemberAddress]})
	}
	if err := k.AdjustWeightsByCollateral(ctx, participants[:len(participants)-1]); err != nil {
		return nil, status.Error(codes.Internal, err.Error())
	}
	if limit := k.GetMaxIndividualPowerPercentage(ctx); limit != nil && !limit.ToDecimal().IsZero() {
		participants, _ = ApplyPowerCappingForWeights(participants)
	}
	allocation.Reconcile(ctx, k, participants, false)
	data.ModelWeightLimits = allocation.Snapshot()
	data.TotalWeight = 0
	for i, v := range data.ValidationWeights {
		v.Weight = participants[i].Weight
		data.TotalWeight += v.Weight
	}
	credited := participants[len(participants)-1].Weight
	response := &types.QueryEstimateModelRewardResponse{EpochIndex: data.EpochIndex, Weight: uint64(credited), Limited: credited < scaled.Int64()}
	amounts, payout, err := GetBitcoinSettleAmountsWithTransfers(in.Participants, data, in.Params.BitcoinRewardParams, in.ValidationParams, in.SettleParameters, in.ParticipantMLNodes, in.RewardTransfers, in.RewardPenalties, k.Logger())
	if err != nil {
		return nil, status.Error(codes.Internal, err.Error())
	}
	for _, a := range amounts {
		if a.Settle.Participant == gpu {
			response.RewardCoins = a.Settle.RewardCoins
			if a.TotalRewardWeight > 0 && payout.Amount > 0 && response.RewardCoins < rewardShare(uint64(payout.Amount), response.Weight, a.TotalRewardWeight) {
				response.Limited = true
			}
			return response, nil
		}
	}
	return nil, status.Error(codes.Internal, "estimated participant missing")
}
