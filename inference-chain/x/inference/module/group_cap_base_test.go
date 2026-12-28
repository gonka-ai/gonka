package inference

import (
	"math"
	"testing"

	mathsdk "cosmossdk.io/math"
	storetypes "cosmossdk.io/store/types"
	"github.com/stretchr/testify/require"

	"github.com/productscience/inference/testutil"
	"github.com/productscience/inference/x/inference/types"
)

func TestGetPreviousConfirmedWeights_GroupCapBaseUsesPreCollateralWeight(t *testing.T) {
	k, ctx, groupStub := newMinimalInferenceKeeperWithStub(t)

	const prevEpoch = uint64(5)
	require.NoError(t, k.SetEffectiveEpochIndex(ctx, prevEpoch))
	groupStub.excludedMembers = map[string]bool{testutil.Executor: true}

	k.SetEpochGroupData(ctx, types.EpochGroupData{
		EpochIndex:     prevEpoch,
		EpochGroupId:   77,
		SubGroupModels: []string{"model-a"},
		ConfirmationWeightScales: []*types.ConfirmationWeightScale{
			{ModelId: "model-a", WeightScaleFactor: types.DecimalFromFloat(1)},
		},
		ValidationWeights: []*types.ValidationWeight{
			{MemberAddress: testutil.Validator, Weight: 20, ConfirmationWeight: 50},
			{MemberAddress: testutil.Validator2, Weight: 200, ConfirmationWeight: 100},
			{MemberAddress: testutil.Executor, Weight: 300, ConfirmationWeight: 300},
		},
	})
	k.SetEpochGroupData(ctx, types.EpochGroupData{
		EpochIndex: prevEpoch,
		ModelId:    "model-a",
		ValidationWeights: []*types.ValidationWeight{
			{MemberAddress: testutil.Validator, MlNodes: []*types.MLNodeInfo{{PocWeight: 100}}},
			{MemberAddress: testutil.Validator2, MlNodes: []*types.MLNodeInfo{{PocWeight: 100}}},
			{MemberAddress: testutil.Executor, MlNodes: []*types.MLNodeInfo{{PocWeight: 300}}},
		},
	})
	require.NoError(t, k.SetActiveParticipants(ctx, types.ActiveParticipants{
		EpochId:                     prevEpoch,
		PreCollateralWeightRecorded: true,
		Participants: []*types.ActiveParticipant{
			{Index: testutil.Validator, Weight: 20, PreCollateralWeight: 100},
			{Index: testutil.Validator2, Weight: 200, PreCollateralWeight: 200},
			{Index: testutil.Executor, Weight: 300, PreCollateralWeight: 300},
		},
	}))

	am := NewAppModule(nil, k, nil, nil, nil, nil)
	previous, err := am.getPreviousConfirmedWeights(ctx)
	require.NoError(t, err)

	require.Equal(t, map[string]int64{
		testutil.Validator:  10,
		testutil.Validator2: 200,
	}, previous.weights)
	require.Equal(t, int64(210), previous.totalWeight)

	require.NotNil(t, previous.groupCapBase)
	require.Equal(t, map[string]int64{
		testutil.Validator:  50,
		testutil.Validator2: 200,
	}, previous.groupCapBase.weights)
	require.Equal(t, int64(250), previous.groupCapBaseTotal())
}

func TestGetPreviousConfirmedWeights_LegacyEpochFallsBackToConfirmedTotal(t *testing.T) {
	k, ctx := newMinimalInferenceKeeper(t)

	const prevEpoch = uint64(5)
	require.NoError(t, k.SetEffectiveEpochIndex(ctx, prevEpoch))
	k.SetEpochGroupData(ctx, types.EpochGroupData{
		EpochIndex: prevEpoch,
		ValidationWeights: []*types.ValidationWeight{
			{MemberAddress: testutil.Validator, Weight: 20},
		},
	})
	require.NoError(t, k.SetActiveParticipants(ctx, types.ActiveParticipants{
		EpochId: prevEpoch,
		Participants: []*types.ActiveParticipant{
			{Index: testutil.Validator, Weight: 20},
		},
	}))

	am := NewAppModule(nil, k, nil, nil, nil, nil)
	previous, err := am.getPreviousConfirmedWeights(ctx)
	require.NoError(t, err)

	require.Nil(t, previous.groupCapBase)
	require.Equal(t, int64(20), previous.totalWeight)
	require.Equal(t, int64(20), previous.groupCapBaseTotal())
}

func TestGetPreviousConfirmedWeights_RecordedEpochWithoutPreviousParticipantsKeepsZeroBase(t *testing.T) {
	k, ctx := newMinimalInferenceKeeper(t)

	const prevEpoch = uint64(5)
	require.NoError(t, k.SetEffectiveEpochIndex(ctx, prevEpoch))
	k.SetEpochGroupData(ctx, types.EpochGroupData{
		EpochIndex: prevEpoch,
		ValidationWeights: []*types.ValidationWeight{
			{MemberAddress: testutil.Validator, Weight: 20},
		},
	})
	require.NoError(t, k.SetActiveParticipants(ctx, types.ActiveParticipants{
		EpochId:                     prevEpoch,
		PreCollateralWeightRecorded: true,
	}))

	am := NewAppModule(nil, k, nil, nil, nil, nil)
	previous, err := am.getPreviousConfirmedWeights(ctx)
	require.NoError(t, err)

	require.NotNil(t, previous.groupCapBase)
	require.Equal(t, map[string]int64{testutil.Validator: 0}, previous.groupCapBase.weights)
	require.Equal(t, int64(0), previous.groupCapBaseTotal())
}

func TestZeroFailedMissRateWeights_ZeroesGroupCapBase(t *testing.T) {
	previous := &previousConfirmedWeights{
		epochIndex:   5,
		weights:      map[string]int64{"alice": 8, "bob": 60},
		totalWeight:  68,
		groupCapBase: &groupCapBaseWeights{weights: map[string]int64{"alice": 40, "bob": 60}, totalWeight: 100},
	}

	result := zeroFailedMissRateWeights(previous, map[string]struct{}{
		"alice":   {},
		"unknown": {},
	})

	require.Equal(t, int64(60), result.totalWeight)
	require.Equal(t, map[string]int64{"alice": 0, "bob": 60}, result.groupCapBase.weights)
	require.Equal(t, int64(60), result.groupCapBaseTotal())
	require.Equal(t, map[string]int64{"alice": 40, "bob": 60}, previous.groupCapBase.weights)
	require.Equal(t, int64(100), previous.groupCapBaseTotal())
}

func TestRecordPreCollateralWeights(t *testing.T) {
	participants := []*types.ActiveParticipant{
		{Index: "alice", Weight: 20},
		nil,
		{Index: "bob", Weight: 60, PreCollateralWeight: 99},
	}

	recordPreCollateralWeights(participants, map[string]int64{"alice": 100})

	require.Equal(t, int64(100), participants[0].PreCollateralWeight)
	require.Equal(t, int64(0), participants[2].PreCollateralWeight)
}

func testnetLikeGroupCapCalculator() *DelegationWeightCalculator {
	return &DelegationWeightCalculator{
		Groups: map[string]*GroupData{
			"qwen3-4b": {
				Members:          []string{"a", "b"},
				MemberPocWeights: map[string]int64{"a": 7000, "b": 5638},
				ConsensusKoeff:   mathsdk.LegacyOneDec(),
				IsInitialGroup:   true,
			},
			"qwen2.5-7b": {
				Members:          []string{"c", "d"},
				MemberPocWeights: map[string]int64{"c": 4858, "d": 4000},
				ConsensusKoeff:   mathsdk.LegacyOneDec(),
			},
		},
		ConsensusWeights:   map[string]int64{"a": 514, "b": 431, "c": 98, "d": 51},
		TotalNetworkWeight: 1707,
		Params:             WeightParams{CapFactor: mathsdk.LegacyMustNewDecFromStr("0.75")},
	}
}

func TestComputeConsensusWeights_LegacyCapBindsOnPostCollateralTotal(t *testing.T) {
	wc := testnetLikeGroupCapCalculator()

	result, summaries := wc.ComputeConsensusWeights([]string{"qwen2.5-7b", "qwen3-4b"})

	require.Equal(t, int64(1280), summaries[0].Cap)
	require.Less(t, result["c"]+result["d"], int64(1281))
}

func TestComputeConsensusWeights_PreCollateralBaseDoesNotBind(t *testing.T) {
	wc := testnetLikeGroupCapCalculator()
	wc.GroupCapBaseWeight = 21496
	wc.HasGroupCapBase = true

	result, summaries := wc.ComputeConsensusWeights([]string{"qwen2.5-7b", "qwen3-4b"})

	require.Equal(t, int64(16122), summaries[0].Cap)
	require.True(t, summaries[0].Scale.Equal(mathsdk.LegacyOneDec()))
	require.Equal(t, int64(4858), result["c"])
	require.Equal(t, int64(4000), result["d"])
	require.Equal(t, int64(7000), result["a"])
}

func TestComputeConsensusWeights_PreCollateralBaseStillCapsOversizedGroup(t *testing.T) {
	wc := testnetLikeGroupCapCalculator()
	wc.GroupCapBaseWeight = 4000
	wc.HasGroupCapBase = true

	result, summaries := wc.ComputeConsensusWeights([]string{"qwen2.5-7b", "qwen3-4b"})

	require.Equal(t, int64(3000), summaries[0].Cap)
	require.LessOrEqual(t, result["c"]+result["d"], int64(3000))
	require.Equal(t, int64(5638), result["b"])
}

func TestComputeGroupCap_ZeroRecordedBaseIsNotLegacyFallback(t *testing.T) {
	wc := testnetLikeGroupCapCalculator()
	wc.HasGroupCapBase = true

	require.Equal(t, int64(0), wc.ComputeGroupCap("qwen2.5-7b"))
	require.Equal(t, int64(-1), wc.ComputeGroupCap("qwen3-4b"))
}

func TestNewGroupCapBaseWeights_RejectsOverflow(t *testing.T) {
	half := int64(math.MaxInt64/2 + 1)
	_, err := newGroupCapBaseWeights(map[string]int64{"alice": half, "bob": half})
	require.Error(t, err)

	base, err := newGroupCapBaseWeights(map[string]int64{"alice": 40, "bob": 60})
	require.NoError(t, err)
	require.Equal(t, int64(100), base.totalWeight)

	base, err = newGroupCapBaseWeights(nil)
	require.NoError(t, err)
	require.Nil(t, base)
}

func TestGetPreviousConfirmedWeights_UnreadablePreviousParticipantsFails(t *testing.T) {
	k, ctx, _ := newMinimalInferenceKeeperWithStub(t)

	const prevEpoch = uint64(5)
	require.NoError(t, k.SetEffectiveEpochIndex(ctx, prevEpoch))
	k.SetEpochGroupData(ctx, types.EpochGroupData{
		EpochIndex:   prevEpoch,
		EpochGroupId: 77,
		ValidationWeights: []*types.ValidationWeight{
			{MemberAddress: testutil.Validator, Weight: 100},
		},
	})

	storeKey := ctx.MultiStore().(interface {
		StoreKeysByName() map[string]storetypes.StoreKey
	}).StoreKeysByName()[types.StoreKey]
	require.NotNil(t, storeKey)
	ctx.KVStore(storeKey).Set(types.ActiveParticipantsFullKey(prevEpoch), []byte{0x4a, 0x01, 0x00})

	_, found, err := k.GetActiveParticipantsWithError(ctx, prevEpoch)
	require.Error(t, err)
	require.False(t, found)

	am := NewAppModule(nil, k, nil, nil, nil, nil)
	_, err = am.getPreviousConfirmedWeights(ctx)
	require.Error(t, err)
}
