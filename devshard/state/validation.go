package state

import (
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"math/bits"

	"devshard/types"
)

func DeriveSeed(signature []byte) (int64, error) {
	if len(signature) < 8 {
		return 0, types.ErrSeedTooShort
	}
	raw := binary.BigEndian.Uint64(signature[:8])
	seed := int64(raw & ((1 << 63) - 1))
	if seed == 0 {
		seed = 1
	}
	return seed, nil
}

func deterministicHash(seed int64, inferenceID uint64) uint64 {
	input := fmt.Sprintf("%d:%d", seed, inferenceID)
	sum := sha256.Sum256([]byte(input))
	return binary.BigEndian.Uint64(sum[:8])
}

func uint64ProbabilityScale32(numerator, denominator uint64) uint64 {
	const maxP = uint64(1) << 32
	if numerator >= denominator {
		return maxP
	}
	hi, lo := bits.Mul64(numerator, 1<<32)
	q, _ := bits.Div64(hi, lo, denominator)
	return q
}

func uint32CeilScaledSum32(sumScaled uint64) uint32 {
	const scale = uint64(1) << 32
	return uint32((sumScaled + scale - 1) >> 32)
}

func penalizePerInferenceScaled32(rateBasisPoints, validatorSlotCount, totalSlotsMinusExecutor uint64) uint64 {
	return uint64ProbabilityScale32(rateBasisPoints*validatorSlotCount, 10000*totalSlotsMinusExecutor)
}

// See docs/state-machine.md, "Validation obligations".
func ShouldValidate(seed int64, inferenceID uint64, validatorSlotCount, executorSlotCount, totalSlots, rateBasisPoints uint32) bool {
	if totalSlots <= executorSlotCount {
		return false
	}
	numer := uint64(rateBasisPoints) * uint64(validatorSlotCount)
	denom := uint64(totalSlots-executorSlotCount) * 10000
	threshold := uint64ProbabilityScale32(numer, denom)
	hashInt := deterministicHash(seed, inferenceID)
	return (hashInt >> 32) < threshold
}

func OwedValidation(seed int64, inferenceID uint64, rec *types.InferenceRecord, mySlots map[uint32]bool, mySlotCount, executorSlotCount, totalSlots, rateBasisPoints uint32) bool {
	if rec == nil || mySlots[rec.ExecutorSlot] {
		return false
	}
	for slot := range mySlots {
		if rec.ValidatedBy.IsSet(slot) {
			return false
		}
	}
	switch rec.Status {
	case types.StatusChallenged:
		return true
	case types.StatusFinished:
		return ShouldValidate(seed, inferenceID, mySlotCount, executorSlotCount, totalSlots, rateBasisPoints)
	default:
		return false
	}
}
