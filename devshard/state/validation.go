package state

import (
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"math/bits"
	"slices"

	"devshard/types"
)

// DeriveSeed extracts a deterministic non-zero int64 seed from a signature.
// Takes first 8 bytes, masks to positive, ensures non-zero.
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

// deterministicHash returns a deterministic uint64 from seed and inferenceID.
// Uses sha256("%d:%d") -> first 8 bytes as big-endian uint64.
// Used for integer-only consensus logic (no float math across architectures).
func deterministicHash(seed int64, inferenceID uint64) uint64 {
	input := fmt.Sprintf("%d:%d", seed, inferenceID)
	sum := sha256.Sum256([]byte(input))
	return binary.BigEndian.Uint64(sum[:8])
}

// maxUsageChallengeVerifiers caps how many addresses are asked one by one
// before the whole group is.
const maxUsageChallengeVerifiers = 4

// usageChallengeQueue orders the addresses that check a challenged inference.
// The root of the previous diff seeds the draw. Each address is weighted by
// its slots and drawn once; the executor's address is excluded.
func usageChallengeQueue(previousRoot []byte, inferenceID uint64, group []types.SlotAssignment, executorSlot uint32) ([]string, error) {
	seed, err := DeriveSeed(previousRoot)
	if err != nil {
		return nil, err
	}
	h := deterministicHash(seed, inferenceID)
	addresses := make(map[uint32]string, len(group))
	for _, slot := range group {
		addresses[slot.SlotID] = slot.ValidatorAddress
	}
	executor := addresses[executorSlot]
	slots := slices.DeleteFunc(SortedSlotIDs(group), func(slot uint32) bool {
		return !usageChallengeVerifier(addresses[slot], executor)
	})
	queue := make([]string, 0, min(maxUsageChallengeVerifiers, len(slots)))
	for len(slots) > 0 && len(queue) < maxUsageChallengeVerifiers {
		address := addresses[slots[h%uint64(len(slots))]]
		queue = append(queue, address)
		slots = slices.DeleteFunc(slots, func(slot uint32) bool {
			return addresses[slot] == address
		})
	}
	return queue, nil
}

// uint64ProbabilityScale32 returns floor(numerator * 2^32 / denominator), clamped to [0, 2^32].
// It represents a rational in [0, 1] at 32-bit fixed-point scale without floating-point.
// denominator must be non-zero; callers guard that.
// The product numerator * 2^32 is formed in 128 bits (bits.Mul64); a naive numerator << 32
// would drop bits when numerator > 2^32-1.
func uint64ProbabilityScale32(numerator, denominator uint64) uint64 {
	const maxP = uint64(1) << 32
	if numerator >= denominator {
		return maxP
	}
	hi, lo := bits.Mul64(numerator, 1<<32)
	// numerator < denominator implies hi < denominator, so bits.Div64 does not overflow.
	q, _ := bits.Div64(hi, lo, denominator)
	return q
}

// uint32CeilScaledSum32 returns ceil(sumScaled / 2^32), where sumScaled is a sum of
// terms at 32-bit fixed-point scale (each term from uint64ProbabilityScale32).
func uint32CeilScaledSum32(sumScaled uint64) uint32 {
	const scale = uint64(1) << 32
	return uint32((sumScaled + scale - 1) >> 32)
}

// penalizePerInferenceScaled32 returns the per-inference contribution for unrevealed-seed penalty:
// floor((rateBasisPoints/10000) * validatorSlotCount / (totalSlots-executorSlots) * 2^32), clamped like
// uint64ProbabilityScale32. The result is a probability in [0, 1] represented as a uint64 in [0, 2^32]
// (32-bit fixed-point scale; see uint64ProbabilityScale32).
func penalizePerInferenceScaled32(rateBasisPoints, validatorSlotCount, totalSlotsMinusExecutor uint64) uint64 {
	return uint64ProbabilityScale32(rateBasisPoints*validatorSlotCount, 10000*totalSlotsMinusExecutor)
}

// ShouldValidate returns true if this validator should validate the given inference.
// Uses integer math only (no float64) to avoid architecture-dependent state root splits.
//
// Float reference (not used at runtime):
//
//	rate = rateBasisPoints / 10000
//	probability = rate * validatorSlotCount / (totalSlots - executorSlotCount)
//
// Combined (single division):
//
//	probability = (rateBasisPoints * validatorSlotCount) / ((totalSlots - executorSlotCount) * 10000)
//
// Conceptually: accept iff deterministicHash(seed, id) / 2^64 < probability (uniform draw in [0,1)).
// Implemented with 32-bit precision: (hash >> 32) < floor(probability * 2^32), using uint64ProbabilityScale32.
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

// OwedValidation reports whether a host still owes a validation for rec.
// Finished inferences are sampled with ShouldValidate. Challenged inferences
// are mandatory so VoteThreshold stays reachable. Work this host executed, or
// already participated in, is not owed.
//
// mySlots is the host's slot set. The predicate is pure: same inputs, same
// answer, so the owed set can be maintained at each record write.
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
