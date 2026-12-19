package keeper

import (
	"testing"

	"github.com/productscience/inference/x/inference/types"
	"github.com/stretchr/testify/require"
)

func TestRewardLimitIncludesDelegation(t *testing.T) {
	data := &types.EpochGroupData{EpochIndex: 1, ModelWeightLimits: []*types.ModelWeightLimit{{
		ModelId: "light", ShareBps: 1500, Contributions: []*types.ModelWeightContribution{{Participant: "mixed", Weight: 150}},
	}}}
	var participants []types.Participant
	for _, id := range []string{"base", "mixed", "c", "d"} {
		participants = append(participants, types.Participant{Address: id, Status: types.ParticipantStatus_ACTIVE, CoinBalance: 37, CurrentEpochStats: &types.CurrentEpochStats{InferenceCount: 100}})
		data.ValidationWeights = append(data.ValidationWeights, createTestValidationWeight(id, 250, 0))
	}
	transfers := []*types.DelegationRewardTransfer{{From: "base", To: "mixed", ModelId: "light", Share: types.DecimalFromFloat(0.4)}}
	params := &types.BitcoinRewardParams{GenesisEpoch: 1, InitialEpochReward: 1000, DecayRate: types.DecimalFromFloat(0)}
	results, summary, err := CalculateParticipantBitcoinRewardsWithTransfers(participants, data, params, nil, modelNodesAndScales(data), transfers, nil, createTestLogger(t))
	require.NoError(t, err)
	require.Equal(t, uint64(150), results[0].Settle.RewardCoins)
	require.Equal(t, uint64(250), results[1].Settle.RewardCoins) // 100 base + 150 capped
	require.Equal(t, int64(100), summary.GovernanceAmount)
	total := uint64(summary.GovernanceAmount)
	for _, r := range results {
		require.Equal(t, uint64(37), r.Settle.WorkCoins)
		total += r.Settle.RewardCoins
	}
	require.Equal(t, uint64(1000), total)

	results, summary, err = GetBitcoinSettleAmountsWithTransfers(participants, data, params, nil, &SettleParameters{TotalSubsidySupply: 500}, modelNodesAndScales(data), transfers, nil, createTestLogger(t))
	require.NoError(t, err)
	require.Equal(t, int64(50), summary.GovernanceAmount)
	total = uint64(summary.GovernanceAmount)
	for _, r := range results {
		total += r.Settle.RewardCoins
	}
	require.Equal(t, uint64(500), total)
}

func TestModelFeesIndependentOfTransferOrder(t *testing.T) {
	limits := []*types.ModelWeightLimit{{ModelId: "x", ShareBps: 1000, Contributions: []*types.ModelWeightContribution{{Participant: "b", Weight: 10}}}}
	ab := &types.DelegationRewardTransfer{From: "a", To: "b", ModelId: "x", Share: types.DecimalFromFloat(.5)}
	bc := &types.DelegationRewardTransfer{From: "b", To: "c", ModelId: "y", Share: types.DecimalFromFloat(.1)}
	for _, order := range [][]*types.DelegationRewardTransfer{{ab, bc}, {bc, ab}} {
		full := map[string]uint64{"a": 200, "b": 100, "c": 700}
		earned := map[string]uint64{"a": 200, "b": 100, "c": 700}
		incoming := rewardAttribution{}
		transferRewards(earned, order, incoming, createTestLogger(t))
		require.Equal(t, uint64(181), incoming.coins(limits, full, earned, 1000, 1000)["b"])
	}
}

func TestModelFeeBudget(t *testing.T) {
	limits := []*types.ModelWeightLimit{{ModelId: "light", ShareBps: 1500, Contributions: []*types.ModelWeightContribution{{Participant: "direct", Weight: 150}}}}
	for _, fee := range []uint64{20, 150, 200} {
		incoming := rewardAttribution{"recipient": {"light": fee}}
		full := map[string]uint64{"direct": 150, "recipient": 50, "base": 800}
		earned := map[string]uint64{"direct": 150, "recipient": 50 + fee, "base": 800 - fee}
		paid := incoming.coins(limits, full, earned, 1000, 1000)
		require.Equal(t, 50+min(fee, 150), paid["recipient"])
		require.Equal(t, 150-min(fee, 150), paid["direct"])
		require.Equal(t, 800-fee, paid["base"])
	}
}
