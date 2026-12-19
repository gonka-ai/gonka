package keeper_test

import (
	"testing"

	"github.com/productscience/inference/testutil"
	keepertest "github.com/productscience/inference/testutil/keeper"
	"github.com/productscience/inference/x/inference/types"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func TestEstimateModelReward(t *testing.T) {
	k, ctx, _ := keepertest.InferenceKeeperReturningMocks(t)
	const epoch = 5
	require.NoError(t, k.SetEffectiveEpochIndex(ctx, epoch))
	require.NoError(t, k.SetEpoch(ctx, &types.Epoch{Index: epoch}))
	data := types.EpochGroupData{EpochIndex: epoch, TotalWeight: 1000, ModelWeightLimits: []*types.ModelWeightLimit{{ModelId: "light", ShareBps: 1500, Contributions: []*types.ModelWeightContribution{{Participant: testutil.Executor2, Weight: 150}}}}}
	active := types.ActiveParticipants{EpochId: epoch}
	for _, m := range []struct {
		id      string
		weights map[string]int64
	}{
		{"base", map[string]int64{testutil.Executor: 280, testutil.Validator: 280, testutil.Validator2: 290}},
		{"light", map[string]int64{testutil.Executor2: 150}},
	} {
		group := types.EpochGroupData{EpochIndex: epoch, ModelId: m.id}
		data.ConfirmationWeightScales = append(data.ConfirmationWeightScales, &types.ConfirmationWeightScale{ModelId: m.id, EffectiveCoefficient: types.DecimalFromFloat(1)})
		for addr, w := range m.weights {
			require.NoError(t, k.SetParticipant(ctx, types.Participant{Index: addr, Address: addr, Status: types.ParticipantStatus_ACTIVE, CurrentEpochStats: &types.CurrentEpochStats{InferenceCount: 100}}))
			active.Participants = append(active.Participants, &types.ActiveParticipant{Index: addr})
			data.ValidationWeights = append(data.ValidationWeights, &types.ValidationWeight{MemberAddress: addr, Weight: w, ConfirmationWeight: w})
			group.ValidationWeights = append(group.ValidationWeights, &types.ValidationWeight{MemberAddress: addr, MlNodes: []*types.MLNodeInfo{{PocWeight: w}}})
		}
		k.SetEpochGroupData(ctx, group)
	}
	require.NoError(t, k.SetActiveParticipants(ctx, active))
	require.NoError(t, k.SetDelegationRewardTransferSnapshot(ctx, types.DelegationRewardTransferSnapshot{EpochIndex: epoch}))
	k.SetEpochGroupData(ctx, data)
	_, err := k.EstimateModelReward(ctx, nil)
	require.Equal(t, codes.InvalidArgument, status.Code(err))
	low, err := k.EstimateModelReward(ctx, &types.QueryEstimateModelRewardRequest{ModelId: "light", NoncesPerMinute: 1, DurationSeconds: 1})
	require.NoError(t, err)
	require.Zero(t, low.RewardCoins)
	_, err = k.EstimateModelReward(ctx, &types.QueryEstimateModelRewardRequest{ModelId: "unknown", NoncesPerMinute: 1, DurationSeconds: 1})
	require.Equal(t, codes.NotFound, status.Code(err))
	req := &types.QueryEstimateModelRewardRequest{ModelId: "light", NoncesPerMinute: 75, DurationSeconds: 120}
	_, err = k.EstimateModelReward(ctx, req)
	require.Equal(t, codes.FailedPrecondition, status.Code(err))
	for _, scale := range data.ConfirmationWeightScales {
		scale.GroupCap = &types.ModelGroupCap{Weight: -1}
	}
	k.SetEpochGroupData(ctx, data)
	resp, err := k.EstimateModelReward(ctx, req)
	require.NoError(t, err)
	require.True(t, resp.Limited)
	require.Equal(t, uint64(75), resp.Weight)
	require.Positive(t, resp.RewardCoins)
	stored, _ := k.GetEpochGroupData(ctx, epoch, "")
	require.Equal(t, int64(150), stored.ValidationWeights[3].Weight)
	require.Len(t, stored.ModelWeightLimits[0].Contributions, 1)
	req.ModelId = "base"
	resp, err = k.EstimateModelReward(ctx, req)
	require.NoError(t, err)
	require.False(t, resp.Limited)
	require.Equal(t, uint64(150), resp.Weight)
	data.ConfirmationWeightScales[1].GroupCap = &types.ModelGroupCap{Weight: 100}
	k.SetEpochGroupData(ctx, data)
	req.ModelId = "light"
	resp, err = k.EstimateModelReward(ctx, req)
	require.NoError(t, err)
	require.True(t, resp.Limited)
	require.Equal(t, uint64(49), resp.Weight) // Existing group scaling truncates 150 * 0.333...

	// Only 100 units of existing weight are confirmed. Settlement reduces
	// the GPU's reward weight even though formation credits all 150.
	for _, v := range data.ValidationWeights {
		v.ConfirmationWeight = 0
	}
	data.ValidationWeights[0].ConfirmationWeight = 100
	k.SetEpochGroupData(ctx, data)
	req.ModelId = "base"
	resp, err = k.EstimateModelReward(ctx, req)
	require.NoError(t, err)
	require.Equal(t, uint64(150), resp.Weight)
	require.True(t, resp.Limited)
}
