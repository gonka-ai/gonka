package settlement

import (
	"maps"
	"slices"

	"devshard/types"
)

// See devshard/docs/gateway-protocol-library.md, "Settlement root and list order".
func HostStatsBySlot(perSlot map[uint32]*types.HostStats) []HostStat {
	stats := make([]HostStat, 0, len(perSlot))
	for _, slotID := range slices.Sorted(maps.Keys(perSlot)) {
		hostStats := perSlot[slotID]
		stats = append(stats, HostStat{
			SlotID:               slotID,
			Missed:               hostStats.Missed,
			Invalid:              hostStats.Invalid,
			Cost:                 hostStats.Cost,
			RequiredValidations:  hostStats.RequiredValidations,
			CompletedValidations: hostStats.CompletedValidations,
			Validated:            hostStats.Validated,
			Finished:             hostStats.Finished,
			Assigned:             hostStats.Assigned,
		})
	}
	return stats
}

func SignaturesBySlot(perSlot map[uint32][]byte) []SlotSignature {
	signatures := make([]SlotSignature, 0, len(perSlot))
	for _, slotID := range slices.Sorted(maps.Keys(perSlot)) {
		signatures = append(signatures, SlotSignature{SlotID: slotID, Signature: perSlot[slotID]})
	}
	return signatures
}
