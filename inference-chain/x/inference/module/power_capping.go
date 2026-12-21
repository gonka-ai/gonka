package inference

import (
	"context"
	"fmt"

	"github.com/productscience/inference/x/inference/keeper"
	"github.com/productscience/inference/x/inference/types"
)

// PowerCappingResult represents the result of power capping calculation
type PowerCappingResult struct {
	CappedParticipants []*types.ActiveParticipant // participants with capped powers
	TotalPower         int64                      // total power after capping
	WasCapped          bool                       // whether any capping was applied
}

// ApplyPowerCapping is the main entry point for universal power capping
// This applies to activeParticipants after ComputeNewWeights
// Now delegates to the shared implementation in keeper package
func ApplyPowerCapping(ctx context.Context, k keeper.Keeper, activeParticipants []*types.ActiveParticipant) *PowerCappingResult {
	return applyPowerCapping(ctx, k, activeParticipants, nil)
}

// Use the same reductions for real and trusted weight. The caller provides
// a separate trust projection, so reconciliation only handles Weight.
func applyPowerCapping(ctx context.Context, k keeper.Keeper, ps []*types.ActiveParticipant, allocation *modelAllocation) *PowerCappingResult {
	result := &PowerCappingResult{CappedParticipants: ps}
	enabled := false
	if len(ps) > 1 {
		limit := k.GetMaxIndividualPowerPercentage(ctx)
		enabled = limit != nil && !limit.ToDecimal().IsZero()
	}
	if enabled {
		result.CappedParticipants, result.WasCapped = keeper.ApplyPowerCappingForWeights(ps)
	}
	if allocation != nil {
		allocation.adjust(result.CappedParticipants, enabled)
	}
	for _, p := range result.CappedParticipants {
		result.TotalPower += p.Weight
	}
	return result
}

// ValidateCappingResults ensures power conservation and mathematical correctness
// This function is kept for unit testing validation, not used in production code
func ValidateCappingResults(original []*types.ActiveParticipant, capped []*types.ActiveParticipant, finalTotalPower int64) error {
	// Check participant count consistency
	if len(original) != len(capped) {
		return fmt.Errorf("participant count mismatch: original=%d, capped=%d", len(original), len(capped))
	}

	// Verify all participants are present and have non-negative power
	for i, participant := range capped {
		if participant.Weight < 0 {
			return fmt.Errorf("negative power detected for participant %s: %d", participant.Index, participant.Weight)
		}

		// Check that power was not increased (only decreased or unchanged)
		if participant.Weight > original[i].Weight {
			return fmt.Errorf("power increased for participant %s: original=%d, capped=%d",
				participant.Index, original[i].Weight, participant.Weight)
		}

		// Verify participant identity is preserved
		if participant.Index != original[i].Index {
			return fmt.Errorf("participant order changed at index %d: original=%s, capped=%s",
				i, original[i].Index, participant.Index)
		}
	}

	// Calculate total capped power and verify it matches
	calculatedTotal := int64(0)
	for _, participant := range capped {
		calculatedTotal += participant.Weight
	}

	if calculatedTotal != finalTotalPower {
		return fmt.Errorf("total power mismatch: calculated=%d, provided=%d", calculatedTotal, finalTotalPower)
	}

	// Verify total power didn't increase (can only decrease due to capping)
	originalTotal := int64(0)
	for _, participant := range original {
		originalTotal += participant.Weight
	}

	if finalTotalPower > originalTotal {
		return fmt.Errorf("total power increased after capping: original=%d, final=%d", originalTotal, finalTotalPower)
	}

	return nil
}
