package state

import "devshard/types"

// TimeoutVoteable reports whether a timeout on nonce can gather more accept weight than threshold.
func TimeoutVoteable(group []types.SlotAssignment, threshold uint32, nonce uint64) bool {
	if len(group) == 0 {
		return true
	}
	executor := group[int(nonce%uint64(len(group)))].ValidatorAddress
	var voters uint32
	for _, slot := range group {
		if slot.ValidatorAddress != executor {
			voters++
		}
	}
	return voters > threshold
}
