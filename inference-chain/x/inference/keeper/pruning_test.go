package keeper_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math"
	"testing"

	"cosmossdk.io/collections"
	sdk "github.com/cosmos/cosmos-sdk/types"
	keepertest "github.com/productscience/inference/testutil/keeper"
	"github.com/productscience/inference/x/inference/keeper"
	"github.com/productscience/inference/x/inference/types"
	"github.com/stretchr/testify/require"
)

type PruningSettings struct {
	InferenceThreshold int64
	PocThreshold       int64
	InferenceMaxPrune  int64
	PocMaxPrune        int64
}

func setPruningConfig(ctx context.Context, k keeper.Keeper, settings PruningSettings) {
	params, err := k.GetParams(ctx)
	if err != nil {
		panic(err)
	}
	if settings.InferenceThreshold > 0 {
		params.EpochParams.InferencePruningEpochThreshold = uint64(settings.InferenceThreshold)
	}
	if settings.PocThreshold > 0 {
		params.PocParams.PocDataPruningEpochThreshold = uint64(settings.PocThreshold)
	}
	if settings.InferenceMaxPrune > 0 {
		params.EpochParams.InferencePruningMax = settings.InferenceMaxPrune
	}
	if settings.PocMaxPrune > 0 {
		params.EpochParams.PocPruningMax = settings.PocMaxPrune
	}
	_ = k.SetParams(ctx, params)
}

func mkAddr(i int) string {
	b := bytes.Repeat([]byte{byte(i)}, 20)
	return sdk.AccAddress(b).String()
}

// TestPruningBasic tests the basic functionality of the pruning system
func TestPruningBasic(t *testing.T) {
	k, ctx := keepertest.InferenceKeeper(t)
	err := k.PruningState.Set(ctx, types.PruningState{})

	require.NoError(t, err)
	// Create a test inference
	inference := types.Inference{
		Index:   "test-inference",
		EpochId: 1,
		Status:  types.InferenceStatus_FINISHED,
	}

	// Add inference to the store without calculating developer stats
	k.SetInference(ctx, inference)

	// Verify inference exists
	_, found := k.GetInference(ctx, "test-inference")
	require.True(t, found, "Inference should exist before pruning")

	// Run pruning with a threshold that should prune the inference
	err = k.Prune(ctx, 4) // Current epoch 4, threshold 2
	require.NoError(t, err)

	// Verify inference was pruned
	_, found = k.GetInference(ctx, "test-inference")
	require.False(t, found, "Inference should be pruned")
	pruningState, err := k.PruningState.Get(ctx)
	require.NoError(t, err)
	require.Equal(t, int64(2), pruningState.InferencePrunedEpoch, "Pruning epoch should be 2")
	require.Equal(t, int64(3), pruningState.PocValidationsPrunedEpoch, "Pruning epoch should be 3")
	require.Equal(t, int64(3), pruningState.PocBatchesPrunedEpoch, "Pruning epoch should be 3")
	err = k.Prune(ctx, 4)
	require.NoError(t, err)
	require.Equal(t, int64(2), pruningState.InferencePrunedEpoch, "Pruning epoch should be 2")
	require.Equal(t, int64(3), pruningState.PocValidationsPrunedEpoch, "Pruning epoch should be 3")
	require.Equal(t, int64(3), pruningState.PocBatchesPrunedEpoch, "Pruning epoch should be 3")
}

// TestPruningEpochThreshold tests that only inferences older than the threshold are pruned
func TestPruningEpochThreshold(t *testing.T) {
	k, ctx := keepertest.InferenceKeeper(t)
	err := k.PruningState.Set(ctx, types.PruningState{})

	// Create inferences with different epoch IDs
	inferences := []types.Inference{
		{
			Index:   "inference-epoch1",
			EpochId: 1, // Old enough to be pruned
			Status:  types.InferenceStatus_FINISHED,
		},
		{
			Index:   "inference-epoch2",
			EpochId: 2, // Old enough to be pruned
			Status:  types.InferenceStatus_FINISHED,
		},
		{
			Index:   "inference-epoch3",
			EpochId: 3, // Not old enough to be pruned
			Status:  types.InferenceStatus_FINISHED,
		},
		{
			Index:   "inference-epoch4",
			EpochId: 4, // Current epoch, should not be pruned
			Status:  types.InferenceStatus_FINISHED,
		},
	}

	// Add inferences to the store without calculating developer stats
	for _, inf := range inferences {
		k.SetInference(ctx, inf)
	}

	// Run pruning with threshold 2
	err = k.Prune(ctx, 4) // Current epoch 4, threshold 2
	require.NoError(t, err)

	// Verify correct inferences were pruned
	_, found := k.GetInference(ctx, "inference-epoch1")
	require.False(t, found, "Inference from epoch 1 should be pruned")

	_, found = k.GetInference(ctx, "inference-epoch2")
	require.False(t, found, "Inference from epoch 2 should be pruned")

	_, found = k.GetInference(ctx, "inference-epoch3")
	require.True(t, found, "Inference from epoch 3 should not be pruned")

	_, found = k.GetInference(ctx, "inference-epoch4")
	require.True(t, found, "Inference from epoch 4 should not be pruned")
}

// TestPruningStatusPreservation tests that inferences with VOTING and STARTED status are not pruned
func TestPruningStatusPreservation(t *testing.T) {
	k, ctx := keepertest.InferenceKeeper(t)
	err := k.PruningState.Set(ctx, types.PruningState{})
	require.NoError(t, err)
	require.NoError(t, k.SetEffectiveEpochIndex(ctx, 4))

	// Create inferences with different statuses
	inferences := []types.Inference{
		{
			Index:   "inference-voting",
			EpochId: 1,
			Status:  types.InferenceStatus_VOTING,
		},
		{
			Index:   "inference-started",
			EpochId: 1,
			Status:  types.InferenceStatus_STARTED,
		},
		{
			Index:   "inference-finished",
			EpochId: 1,
			Status:  types.InferenceStatus_FINISHED,
		},
	}

	// Add inferences to the store
	for _, inf := range inferences {
		require.NoError(t, k.SetInference(ctx, inf))
	}

	// Run pruning with threshold that should prune old inferences
	err = k.Prune(ctx, 4) // Current epoch 4, threshold 2
	require.NoError(t, err)

	// Verify VOTING inference was not pruned
	_, found := k.GetInference(ctx, "inference-voting")
	require.True(t, found, "Inference with VOTING status should not be pruned")

	// Verify STARTED inference was not pruned
	_, found = k.GetInference(ctx, "inference-started")
	require.True(t, found, "Inference with STARTED status should not be pruned")

	// Verify FINISHED inference was pruned
	_, found = k.GetInference(ctx, "inference-finished")
	require.False(t, found, "Inference with FINISHED status should be pruned")

	// Active records are moved to the current epoch rather than dropped from
	// the index, so they can be reconsidered after their status changes.
	for _, id := range []string{"inference-voting", "inference-started"} {
		hasOriginal, err := k.InferencesToPrune.Has(ctx, collections.Join(int64(1), id))
		require.NoError(t, err)
		require.False(t, hasOriginal)
		hasRetry, err := k.InferencesToPrune.Has(ctx, collections.Join(int64(4), id))
		require.NoError(t, err)
		require.True(t, hasRetry)
	}

	// A normal status update may recreate the original-epoch index. The later
	// retry must remove both indexes and the now-terminal inference.
	for _, inf := range inferences[:2] {
		inf.Status = types.InferenceStatus_FINISHED
		require.NoError(t, k.SetInference(ctx, inf))
	}
	require.NoError(t, k.SetEffectiveEpochIndex(ctx, 7))
	require.NoError(t, k.Prune(ctx, 7))

	for _, id := range []string{"inference-voting", "inference-started"} {
		_, found := k.GetInference(ctx, id)
		require.False(t, found, "terminal inference %q should be pruned on retry", id)
		for _, epoch := range []int64{1, 4} {
			hasIndex, err := k.InferencesToPrune.Has(ctx, collections.Join(epoch, id))
			require.NoError(t, err)
			require.False(t, hasIndex, "stale pruning index for %q at epoch %d", id, epoch)
		}
	}
}

func TestInferencePruningRetriesUnreadableRecord(t *testing.T) {
	k, ctx := keepertest.InferenceKeeper(t)
	require.NoError(t, k.PruningState.Set(ctx, types.PruningState{}))
	params, err := k.GetParams(ctx)
	require.NoError(t, err)
	pruner := k.GetInferencePruner(params)
	pruner.Threshold = 2

	// A genuinely missing inference only needs its dangling index removed.
	missing := collections.Join(int64(1), "a-missing")
	require.NoError(t, k.InferencesToPrune.Set(ctx, missing, collections.NoValue{}))
	inf := types.Inference{Index: "b-unreadable", EpochId: 1, Status: types.InferenceStatus_VOTING}
	key := collections.Join(int64(1), inf.Index)
	require.NoError(t, k.SetInference(ctx, inf))
	require.NoError(t, keeper.SetInferenceRawBytesForTesting(k, ctx, inf.Index, []byte{0xff}))

	require.ErrorIs(t, pruner.Prune(ctx, k, 4), collections.ErrEncoding)
	_, err = k.InferencesToPrune.Get(ctx, missing)
	require.ErrorIs(t, err, collections.ErrNotFound)
	_, err = k.Inferences.Get(ctx, inf.Index)
	require.ErrorIs(t, err, collections.ErrEncoding)
	_, err = k.InferencesToPrune.Get(ctx, key)
	require.NoError(t, err)
	state, err := k.PruningState.Get(ctx)
	require.NoError(t, err)
	require.Zero(t, state.InferencePrunedEpoch)

	// Repair only the value. The retained index must drive the next attempt.
	inf.Status = types.InferenceStatus_FINISHED
	require.NoError(t, k.SetInferenceWithoutPruning(ctx, inf))
	require.NoError(t, pruner.Prune(ctx, k, 4))
	_, err = k.Inferences.Get(ctx, inf.Index)
	require.ErrorIs(t, err, collections.ErrNotFound)
	_, err = k.InferencesToPrune.Get(ctx, key)
	require.ErrorIs(t, err, collections.ErrNotFound)
}

func TestPruningLargeThresholdDoesNotWrap(t *testing.T) {
	k, ctx := keepertest.InferenceKeeper(t)
	require.NoError(t, k.PruningState.Set(ctx, types.PruningState{}))
	params, err := k.GetParams(ctx)
	require.NoError(t, err)
	params.EpochParams.InferencePruningEpochThreshold = math.MaxUint64
	params.PocParams.PocDataPruningEpochThreshold = math.MaxUint64
	require.NoError(t, k.SetParams(ctx, params))
	for _, inf := range []types.Inference{
		{Index: "current", EpochId: 8, Status: types.InferenceStatus_FINISHED},
		{Index: "orphan", EpochId: 0, Status: types.InferenceStatus_EXPIRED},
	} {
		require.NoError(t, k.SetInference(ctx, inf))
	}

	require.NoError(t, k.Prune(ctx, 8))
	for _, id := range []string{"current", "orphan"} {
		_, err := k.Inferences.Get(ctx, id)
		require.NoError(t, err, id)
	}
	state, err := k.PruningState.Get(ctx)
	require.NoError(t, err)
	require.Zero(t, state.InferencePrunedEpoch)
	require.Zero(t, state.PocBatchesPrunedEpoch)
	require.False(t, state.EpochZeroInferencesPruned)
}

func TestPruningNonPositiveLimitDoesNotMutateState(t *testing.T) {
	for _, limit := range []int64{0, -1} {
		t.Run(fmt.Sprintf("limit_%d", limit), func(t *testing.T) {
			k, ctx := keepertest.InferenceKeeper(t)
			require.NoError(t, k.PruningState.Set(ctx, types.PruningState{}))

			inference := types.Inference{
				Index:   "inference-finished",
				EpochId: 1,
				Status:  types.InferenceStatus_FINISHED,
			}
			require.NoError(t, k.SetInference(ctx, inference))

			params, err := k.GetParams(ctx)
			require.NoError(t, err)
			params.EpochParams.InferencePruningMax = limit
			require.NoError(t, k.GetInferencePruner(params).Prune(ctx, k, 4))

			_, found := k.GetInference(ctx, inference.Index)
			require.True(t, found)
			hasIndex, err := k.InferencesToPrune.Has(ctx, collections.Join(int64(inference.EpochId), inference.Index))
			require.NoError(t, err)
			require.True(t, hasIndex)
		})
	}
}

func TestPrunerStopsAfterPartialFailure(t *testing.T) {
	k, ctx := keepertest.InferenceKeeper(t)
	require.NoError(t, k.PruningState.Set(ctx, types.PruningState{}))

	for _, key := range []collections.Pair[int64, string]{
		collections.Join(int64(1), "a"),
		collections.Join(int64(1), "b"),
		collections.Join(int64(1), "c"),
		collections.Join(int64(2), "later-epoch"),
	} {
		require.NoError(t, k.InferencesToPrune.Set(ctx, key, collections.NoValue{}))
	}

	errInjected := errors.New("injected removal failure")
	removeCalls := 0
	pruner := keeper.Pruner[collections.Pair[int64, string], collections.NoValue]{
		Threshold:  1,
		PruningMax: 3,
		List:       k.InferencesToPrune,
		Ranger: func(_ context.Context, epoch int64) collections.Ranger[collections.Pair[int64, string]] {
			return collections.NewPrefixedPairRange[int64, string](epoch)
		},
		GetLastPruned: func(state types.PruningState) int64 {
			return state.InferencePrunedEpoch
		},
		SetLastPruned: func(state *types.PruningState, epoch int64) {
			state.InferencePrunedEpoch = epoch
		},
		Remover: func(ctx context.Context, key collections.Pair[int64, string]) error {
			removeCalls++
			if removeCalls == 3 {
				return errInjected
			}
			return k.InferencesToPrune.Remove(ctx, key)
		},
		Logger: k,
	}

	err := pruner.Prune(ctx, k, 3)
	require.ErrorIs(t, err, errInjected)
	require.Equal(t, 3, removeCalls)

	// The failed epoch is not marked complete and no later epoch is touched.
	state, err := k.PruningState.Get(ctx)
	require.NoError(t, err)
	require.Equal(t, int64(0), state.InferencePrunedEpoch)
	hasLater, err := k.InferencesToPrune.Has(ctx, collections.Join(int64(2), "later-epoch"))
	require.NoError(t, err)
	require.True(t, hasLater)
}

func TestPruningMultipleEpochs(t *testing.T) {
	k, ctx := keepertest.InferenceKeeper(t)
	err := k.PruningState.Set(ctx, types.PruningState{})

	// Create inferences for 10 epochs
	inferences := []types.Inference{}
	for i := 1; i <= 10; i++ {
		inferences = append(inferences, types.Inference{
			Index:   fmt.Sprintf("inference-epoch%d", i),
			EpochId: uint64(i),
			Status:  types.InferenceStatus_FINISHED,
		})
	}

	// Add inferences to the store
	for _, inf := range inferences {
		k.SetInference(ctx, inf)
	}

	// Run pruning with threshold 1 at epoch 10
	setPruningConfig(ctx, k, PruningSettings{
		InferenceThreshold: 1,
	})
	err = k.Prune(ctx, 10)
	require.NoError(t, err)

	// With threshold 1 and current epoch 10, we prune up to epoch 9
	for i := 1; i <= 9; i++ {
		_, found := k.GetInference(ctx, fmt.Sprintf("inference-epoch%d", i))
		require.False(t, found, fmt.Sprintf("Inference from epoch %d should be pruned", i))
	}

	// Epoch 10 should remain
	_, found := k.GetInference(ctx, "inference-epoch10")
	require.True(t, found, "Inference from epoch 10 should not be pruned")
}

func TestEpochGroupValidationEntryPruningMaxLimit(t *testing.T) {
	k, ctx := keepertest.InferenceKeeper(t)
	require.NoError(t, k.PruningState.Set(ctx, types.PruningState{}))

	setPruningConfig(ctx, k, PruningSettings{
		InferenceThreshold: 2,
		InferenceMaxPrune:  4,
	})

	participant := "validator-1"
	for i := 0; i < 10; i++ {
		require.NoError(t, k.SetEpochGroupValidation(ctx, 1, participant, fmt.Sprintf("inf-%d", i)))
	}
	for i := 0; i < 2; i++ {
		require.NoError(t, k.SetEpochGroupValidation(ctx, 2, participant, fmt.Sprintf("future-%d", i)))
	}

	current := int64(3) // threshold 2 => prune up to epoch 1
	require.NoError(t, k.Prune(ctx, current))
	egv, found := k.GetEpochGroupValidations(ctx, participant, 1)
	require.True(t, found)
	require.Len(t, egv.ValidatedInferences, 6)

	require.NoError(t, k.Prune(ctx, current))
	egv, found = k.GetEpochGroupValidations(ctx, participant, 1)
	require.True(t, found)
	require.Len(t, egv.ValidatedInferences, 2)

	require.NoError(t, k.Prune(ctx, current))
	_, found = k.GetEpochGroupValidations(ctx, participant, 1)
	require.False(t, found)

	egvEpoch2, found := k.GetEpochGroupValidations(ctx, participant, 2)
	require.True(t, found)
	require.Len(t, egvEpoch2.ValidatedInferences, 2)
}

// TestInferencePruningMaxLimit_MultiCall_EpochAdvanceAfterEmpty ensures we respect the per-call max
// and only advance the InferencePrunedEpoch after a subsequent call when the epoch becomes empty
func TestInferencePruningMaxLimit_MultiCall_EpochAdvanceAfterEmpty(t *testing.T) {
	k, ctx := keepertest.InferenceKeeper(t)
	require.NoError(t, k.PruningState.Set(ctx, types.PruningState{}))

	// Create 10 finished inferences all in epoch 1
	for i := 0; i < 10; i++ {
		inf := types.Inference{
			Index:   fmt.Sprintf("inf-%d", i),
			EpochId: 1,
			Status:  types.InferenceStatus_FINISHED,
		}
		_ = k.SetInference(ctx, inf)
	}

	// Configure pruning: inference threshold 2 so endEpoch=current-2, and max per call 4
	setPruningConfig(ctx, k, PruningSettings{InferenceThreshold: 2, InferenceMaxPrune: 4})

	// Choose current epoch so that only epoch 1 is eligible (endEpoch = 1)
	current := int64(3)

	countRemaining := func() int {
		c := 0
		for i := 0; i < 10; i++ {
			if _, found := k.GetInference(ctx, fmt.Sprintf("inf-%d", i)); found {
				c++
			}
		}
		return c
	}

	// 1st prune: remove 4
	require.NoError(t, k.Prune(ctx, current))
	require.Equal(t, 6, countRemaining())
	st, _ := k.PruningState.Get(ctx)
	require.Equal(t, int64(0), st.InferencePrunedEpoch, "should not advance pruned epoch until epoch becomes empty and a subsequent call occurs")

	// 2nd prune: remove 4 (total 8 removed)
	require.NoError(t, k.Prune(ctx, current))
	require.Equal(t, 2, countRemaining())
	st, _ = k.PruningState.Get(ctx)
	require.Equal(t, int64(0), st.InferencePrunedEpoch)

	// 3rd prune: remove last 2
	require.NoError(t, k.Prune(ctx, current))
	require.Equal(t, 0, countRemaining())
	st, _ = k.PruningState.Get(ctx)
	require.Equal(t, int64(0), st.InferencePrunedEpoch, "still not advanced in same call when items were pruned")

	// 4th prune: nothing to prune in epoch 1, now marker should advance
	require.NoError(t, k.Prune(ctx, current))
	st, _ = k.PruningState.Get(ctx)
	require.Equal(t, int64(1), st.InferencePrunedEpoch, "should advance after verifying epoch is empty")
}

// TestPoCValidationsPruningMaxLimit_MultiCall_EpochAdvanceAfterEmpty mirrors the inference case
func TestPoCValidationsPruningMaxLimit_MultiCall_EpochAdvanceAfterEmpty(t *testing.T) {
	k, ctx := keepertest.InferenceKeeper(t)
	require.NoError(t, k.PruningState.Set(ctx, types.PruningState{}))

	prunedEpoch := int64(2)
	prunedEpochBlockHeight := int64(20)
	// Create 10 validations in epoch 2 (eligible when current=3, threshold=1, end=2)
	p := mkAddr(1)
	for i := 0; i < 10; i++ {
		v := mkAddr(100 + i)
		err := k.SetPoCValidation(ctx, types.PoCValidation{
			ParticipantAddress:          p,
			ValidatorParticipantAddress: v,
			PocStageStartBlockHeight:    prunedEpochBlockHeight,
		})
		require.NoError(t, err)
	}

	// Configure pruning: PoC threshold 1, PoC max prune 4
	setPruningConfig(ctx, k, PruningSettings{PocThreshold: 1, PocMaxPrune: 4})
	current := int64(3) // start=1, end=2

	getCount := func() uint64 {
		c, err := k.GetPocValidationCountByStage(ctx, prunedEpochBlockHeight)
		require.NoError(t, err)
		return c
	}
	err := k.Epochs.Set(ctx, uint64(prunedEpoch), types.Epoch{
		Index:               uint64(prunedEpoch),
		PocStartBlockHeight: prunedEpochBlockHeight,
	})
	require.NoError(t, err)

	// 1st prune: epoch 1 empty so marker may become 1, epoch 2 prunes 4
	require.NoError(t, k.Prune(ctx, current))
	require.Equal(t, uint64(6), getCount())
	st, _ := k.PruningState.Get(ctx)
	require.Equal(t, int64(1), st.PocValidationsPrunedEpoch, "should only be advanced past empty epochs; not the non-empty epoch 2")

	// 2nd prune: remove 4 more (left 2)
	require.NoError(t, k.Prune(ctx, current))
	require.Equal(t, uint64(2), getCount())
	st, _ = k.PruningState.Get(ctx)
	require.Equal(t, int64(1), st.PocValidationsPrunedEpoch)

	// 3rd prune: remove last 2
	require.NoError(t, k.Prune(ctx, current))
	require.Equal(t, uint64(0), getCount())
	st, _ = k.PruningState.Get(ctx)
	require.Equal(t, int64(1), st.PocValidationsPrunedEpoch, "not advanced in same call")

	// 4th prune: epoch 2 now empty, marker should advance to 2
	require.NoError(t, k.Prune(ctx, current))
	st, _ = k.PruningState.Get(ctx)
	require.Equal(t, int64(2), st.PocValidationsPrunedEpoch)
}

// TestPoCBatchesPruningMaxLimit_MultiCall_EpochAdvanceAfterEmpty mirrors the validations case
func TestPoCBatchesPruningMaxLimit_MultiCall_EpochAdvanceAfterEmpty(t *testing.T) {
	k, ctx := keepertest.InferenceKeeper(t)
	require.NoError(t, k.PruningState.Set(ctx, types.PruningState{}))

	prunedEpoch := 2
	prunedEpochBlockHeight := int64(20)
	// Create 10 batches in epoch 2 (eligible when current=3, threshold=1, end=2)
	p := mkAddr(2)
	for i := 0; i < 10; i++ {
		err := k.SetPocBatch(ctx, types.PoCBatch{
			ParticipantAddress:       p,
			PocStageStartBlockHeight: prunedEpochBlockHeight,
			BatchId:                  fmt.Sprintf("b-%d", i),
		})
		require.NoError(t, err)
	}

	// Configure pruning: PoC threshold 1, PoC max prune 4
	setPruningConfig(ctx, k, PruningSettings{PocThreshold: 1, PocMaxPrune: 4})
	current := int64(3)

	getCount := func() uint64 {
		c, err := k.GetPoCBatchesCountByStage(ctx, prunedEpochBlockHeight)
		require.NoError(t, err)
		return c
	}
	err := k.Epochs.Set(ctx, uint64(prunedEpoch), types.Epoch{
		Index:               uint64(prunedEpoch),
		PocStartBlockHeight: prunedEpochBlockHeight,
	})
	require.NoError(t, err)

	// 1st prune
	require.NoError(t, k.Prune(ctx, current))
	require.Equal(t, uint64(6), getCount())
	st, _ := k.PruningState.Get(ctx)
	require.Equal(t, int64(1), st.PocBatchesPrunedEpoch)

	// 2nd prune
	require.NoError(t, k.Prune(ctx, current))
	require.Equal(t, uint64(2), getCount())
	st, _ = k.PruningState.Get(ctx)
	require.Equal(t, int64(1), st.PocBatchesPrunedEpoch)

	// 3rd prune: empty the epoch
	require.NoError(t, k.Prune(ctx, current))
	require.Equal(t, uint64(0), getCount())
	st, _ = k.PruningState.Get(ctx)
	require.Equal(t, int64(1), st.PocBatchesPrunedEpoch)

	// 4th prune: advance epoch marker
	require.NoError(t, k.Prune(ctx, current))
	st, _ = k.PruningState.Get(ctx)
	require.Equal(t, int64(2), st.PocBatchesPrunedEpoch)
}

func TestDevshardPruningPostPruneHook(t *testing.T) {
	k, ctx := keepertest.InferenceKeeper(t)
	require.NoError(t, k.PruningState.Set(ctx, types.PruningState{}))

	prunedEpoch := uint64(1)
	addr1 := sdk.AccAddress([]byte("addr1_______________"))
	addr2 := sdk.AccAddress([]byte("addr2_______________"))

	// 1. Setup data that should be cleared by PostPruneEpoch
	// DevshardHostEpochStatsMap
	err := k.DevshardHostEpochStatsMap.Set(ctx, collections.Join(prunedEpoch, addr1), types.DevshardHostEpochStats{
		Participant: addr1.String(),
		EpochIndex:  prunedEpoch,
	})
	require.NoError(t, err)
	err = k.DevshardHostEpochStatsMap.Set(ctx, collections.Join(prunedEpoch, addr2), types.DevshardHostEpochStats{
		Participant: addr2.String(),
		EpochIndex:  prunedEpoch,
	})
	require.NoError(t, err)

	// DevshardEscrowEpochCount
	err = k.DevshardEscrowEpochCount.Set(ctx, prunedEpoch, 10)
	require.NoError(t, err)

	// Add an escrow to the epoch to be pruned
	escrowID := uint64(1)
	err = k.DevshardEscrows.Set(ctx, escrowID, types.DevshardEscrow{
		Id:         escrowID,
		EpochIndex: prunedEpoch,
		Settled:    true,
	})
	require.NoError(t, err)
	err = k.DevshardEscrowsByEpoch.Set(ctx, collections.Join(prunedEpoch, escrowID), collections.NoValue{})
	require.NoError(t, err)

	// Epochs 1 and 2 are both eligible. Empty epoch 2 must not advance the
	// marker past epoch 1 before its host stats and escrow count are cleared.
	currentEpoch := int64(4)

	require.NoError(t, k.Prune(ctx, currentEpoch))
	_, err = k.DevshardEscrows.Get(ctx, escrowID)
	require.ErrorIs(t, err, collections.ErrNotFound)
	st, err := k.PruningState.Get(ctx)
	require.NoError(t, err)
	require.Equal(t, int64(2), st.DevshardPrunedEpoch)

	// Verify PostPruneEpoch cleared the data
	_, err = k.DevshardEscrowEpochCount.Get(ctx, prunedEpoch)
	require.ErrorIs(t, err, collections.ErrNotFound)

	statsFound := false
	iter, _ := k.DevshardHostEpochStatsMap.Iterate(ctx, collections.NewPrefixedPairRange[uint64, sdk.AccAddress](prunedEpoch))
	if iter.Valid() {
		statsFound = true
	}
	iter.Close()
	require.False(t, statsFound, "DevshardHostEpochStats should be cleared")
}

func TestPrunerRetriesFailedPostPruneEpoch(t *testing.T) {
	k, ctx := keepertest.InferenceKeeper(t)
	require.NoError(t, k.PruningState.Set(ctx, types.PruningState{}))
	params, err := k.GetParams(ctx)
	require.NoError(t, err)
	pruner := k.GetDevshardPruner(params)
	pruner.PruningMax = 1
	require.NoError(t, k.DevshardEscrowsByEpoch.Set(ctx, collections.Join(uint64(1), uint64(1)), collections.NoValue{}))
	postPrune := pruner.PostPruneEpoch
	injected := errors.New("post-prune failure")
	var calls []int64
	pruner.PostPruneEpoch = func(ctx context.Context, epoch int64) error {
		calls = append(calls, epoch)
		if len(calls) == 1 {
			return injected
		}
		return postPrune(ctx, epoch)
	}

	require.NoError(t, pruner.Prune(ctx, k, 4))
	require.Empty(t, calls, "the epoch cannot be finalized at the deletion limit")
	require.ErrorIs(t, pruner.Prune(ctx, k, 4), injected)
	state, err := k.PruningState.Get(ctx)
	require.NoError(t, err)
	require.Equal(t, int64(0), state.DevshardPrunedEpoch)
	require.Equal(t, []int64{1}, calls)

	require.NoError(t, pruner.Prune(ctx, k, 4))
	state, err = k.PruningState.Get(ctx)
	require.NoError(t, err)
	require.Equal(t, int64(2), state.DevshardPrunedEpoch)
	require.Equal(t, []int64{1, 1, 2}, calls)
}

// TestPrunerMultiEpochBacklogBudget tests that prunedCount accumulates across epochs
// and respects the per-block PruningMax budget, based on bonujel's 2026-07-30 reproduction case.
//
// Scenario: 6 eligible epochs with varying counts, PruningMax=1000.
// Expected behavior:
//   - Each EndBlock call deletes at most 1000 items total across all epochs
//   - Eventually all epochs are completely cleared (no items orphaned)
//   - Marker advances only after an epoch is fully cleared
func TestPrunerMultiEpochBacklogBudget(t *testing.T) {
	k, ctx := keepertest.InferenceKeeper(t)
	err := k.PruningState.Set(ctx, types.PruningState{})
	require.NoError(t, err)

	// Setup: 6 epochs with counts [5000, 300, 4000, 200, 3000, 100]
	// Total: 12,600 items
	epochCounts := []struct {
		epoch int64
		count int
	}{
		{1, 5000},
		{2, 300},
		{3, 4000},
		{4, 200},
		{5, 3000},
		{6, 100},
	}

	inferenceIndex := 0
	for _, ec := range epochCounts {
		for i := 0; i < ec.count; i++ {
			inf := types.Inference{
				Index:   fmt.Sprintf("inf-epoch%d-%d", ec.epoch, i),
				EpochId: uint64(ec.epoch),
				Status:  types.InferenceStatus_FINISHED,
			}
			k.SetInference(ctx, inf)
			inferenceIndex++
		}
	}

	// Configure pruning: threshold=2 (keep latest 2 epochs), max=1000
	setPruningConfig(ctx, k, PruningSettings{
		InferenceThreshold: 2,
		InferenceMaxPrune:  1000,
	})

	// Current epoch = 8, so eligible epochs are 1-6
	currentEpoch := int64(8)

	// Track deletions per block
	type blockDeletion struct {
		blockNum int
		deleted  int
	}
	var deletions []blockDeletion
	blockNum := 0

	// Run pruning until all eligible epochs are cleared
	maxIterations := 20 // Safety limit
	allCleared := false
	for iter := 0; iter < maxIterations; iter++ {
		blockNum++

		// Count items before pruning
		countBefore := 0
		for _, ec := range epochCounts {
			for i := 0; i < ec.count; i++ {
				if _, found := k.GetInference(ctx, fmt.Sprintf("inf-epoch%d-%d", ec.epoch, i)); found {
					countBefore++
				}
			}
		}

		if countBefore == 0 && allCleared {
			// All cleared and marker advanced
			break
		}

		if countBefore == 0 {
			allCleared = true
		}

		err = k.Prune(ctx, currentEpoch)
		require.NoError(t, err)

		// Count items after pruning
		countAfter := 0
		for _, ec := range epochCounts {
			for i := 0; i < ec.count; i++ {
				if _, found := k.GetInference(ctx, fmt.Sprintf("inf-epoch%d-%d", ec.epoch, i)); found {
					countAfter++
				}
			}
		}

		deleted := countBefore - countAfter
		if deleted > 0 {
			deletions = append(deletions, blockDeletion{blockNum, deleted})
		}

		// Assertion (a): Each block deletes at most PruningMax items
		require.LessOrEqual(t, deleted, 1000,
			"Block %d deleted %d items, exceeding PruningMax=1000", blockNum, deleted)
	}

	// Assertion (b): All items eventually deleted (no orphaned data)
	finalCount := 0
	for _, ec := range epochCounts {
		for i := 0; i < ec.count; i++ {
			if _, found := k.GetInference(ctx, fmt.Sprintf("inf-epoch%d-%d", ec.epoch, i)); found {
				finalCount++
			}
		}
	}
	require.Equal(t, 0, finalCount,
		"Expected all items to be pruned, but %d items remain. Deletions per block: %+v",
		finalCount, deletions)

	// Verify marker advanced to epoch 6
	pruningState, err := k.PruningState.Get(ctx)
	require.NoError(t, err)
	require.Equal(t, int64(6), pruningState.InferencePrunedEpoch,
		"Expected marker to advance to epoch 6 after all epochs cleared")

	t.Logf("Successfully pruned 12,600 items across 6 epochs in %d blocks. Deletions: %+v",
		blockNum, deletions)
}

// setValidationDetails is a helper to seed InferenceValidationDetails for an epoch.
func setValidationDetails(ctx context.Context, k keeper.Keeper, epochId uint64, count int) {
	for i := 0; i < count; i++ {
		k.SetInferenceValidationDetails(ctx, types.InferenceValidationDetails{
			EpochId:     epochId,
			InferenceId: fmt.Sprintf("epoch%d-inf-%d", epochId, i),
		})
	}
}

func countValidationDetails(ctx context.Context, k keeper.Keeper, epochId uint64) int {
	return len(k.GetInferenceValidationDetailsForEpoch(ctx, epochId))
}

// TestInferenceValidationDetailsPruningThreshold verifies only epochs older than the
// fixed threshold (5) are pruned, and epochs within the claim window are kept.
func TestInferenceValidationDetailsPruningThreshold(t *testing.T) {
	k, ctx := keepertest.InferenceKeeper(t)
	require.NoError(t, k.PruningState.Set(ctx, types.PruningState{}))

	// Seed several epochs. With current epoch 10 and threshold 5, endEpoch = 5,
	// so epochs 1..5 are eligible and 6..10 must be kept.
	for e := uint64(1); e <= 10; e++ {
		setValidationDetails(ctx, k, e, 3)
	}

	// First call drains epochs 1..5; the marker only advances on a later call
	// once each epoch is confirmed empty (same behavior as the InferencePruner).
	require.NoError(t, k.Prune(ctx, 10))

	for e := uint64(1); e <= 5; e++ {
		require.Equal(t, 0, countValidationDetails(ctx, k, e),
			"epoch %d should be pruned", e)
	}
	for e := uint64(6); e <= 10; e++ {
		require.Equal(t, 3, countValidationDetails(ctx, k, e),
			"epoch %d is within the claim window and must be kept", e)
	}

	// Second call finds epochs 1..5 empty and advances the pruned marker.
	require.NoError(t, k.Prune(ctx, 10))
	st, err := k.PruningState.Get(ctx)
	require.NoError(t, err)
	require.Equal(t, int64(5), st.InferenceValidationDetailsPrunedEpoch,
		"pruned marker should advance to endEpoch once epochs are empty")
}

// TestInferenceValidationDetailsPruningMaxLimit ensures the per-block max is respected
// and the pruned-epoch marker only advances once the epoch is fully drained.
func TestInferenceValidationDetailsPruningMaxLimit(t *testing.T) {
	k, ctx := keepertest.InferenceKeeper(t)
	require.NoError(t, k.PruningState.Set(ctx, types.PruningState{}))

	// All entries in epoch 1; with current epoch 6 and threshold 5, endEpoch = 1.
	total := int(keeper.InferenceValidationDetailsPruningMaxPerBlock) + 250
	setValidationDetails(ctx, k, 1, total)
	current := int64(6)

	// 1st prune: removes exactly PruningMax, marker not yet advanced.
	require.NoError(t, k.Prune(ctx, current))
	remaining := countValidationDetails(ctx, k, 1)
	require.Equal(t, total-int(keeper.InferenceValidationDetailsPruningMaxPerBlock), remaining)
	st, _ := k.PruningState.Get(ctx)
	require.Equal(t, int64(0), st.InferenceValidationDetailsPrunedEpoch,
		"marker should not advance while items remain")

	// 2nd prune: removes the rest (still < max), marker still not advanced in same call.
	require.NoError(t, k.Prune(ctx, current))
	require.Equal(t, 0, countValidationDetails(ctx, k, 1))
	st, _ = k.PruningState.Get(ctx)
	require.Equal(t, int64(0), st.InferenceValidationDetailsPrunedEpoch)

	// 3rd prune: epoch 1 empty, marker advances.
	require.NoError(t, k.Prune(ctx, current))
	st, _ = k.PruningState.Get(ctx)
	require.Equal(t, int64(1), st.InferenceValidationDetailsPrunedEpoch,
		"marker should advance after verifying epoch is empty")
}

// TestInferenceValidationDetailsPruningIdempotent verifies repeated Prune calls with
// nothing new to prune are safe and keep the current-window data intact.
func TestInferenceValidationDetailsPruningIdempotent(t *testing.T) {
	k, ctx := keepertest.InferenceKeeper(t)
	require.NoError(t, k.PruningState.Set(ctx, types.PruningState{}))

	for e := uint64(1); e <= 8; e++ {
		setValidationDetails(ctx, k, e, 2)
	}

	// current 8, threshold 5 => endEpoch 3, so epochs 1..3 pruned, 4..8 kept.
	require.NoError(t, k.Prune(ctx, 8))
	require.NoError(t, k.Prune(ctx, 8))
	require.NoError(t, k.Prune(ctx, 8))

	for e := uint64(1); e <= 3; e++ {
		require.Equal(t, 0, countValidationDetails(ctx, k, e))
	}
	for e := uint64(4); e <= 8; e++ {
		require.Equal(t, 2, countValidationDetails(ctx, k, e))
	}
	st, _ := k.PruningState.Get(ctx)
	require.Equal(t, int64(3), st.InferenceValidationDetailsPrunedEpoch)
}
