// Package quorum is the arithmetic of a timeout vote, shared by the vote queue and the sweep. See README.md.
package quorum

import (
	"devshard/state"
	"devshard/types"
)

// ExecutorSlot is the slot that runs a nonce in a group of the given size, as the protocol assigns it.
func ExecutorSlot(nonce uint64, groupSize int) int {
	return int(nonce % uint64(groupSize))
}

// Voteable reports whether a timeout vote on the nonce can gather more accept weight than the threshold.
func Voteable(group []types.SlotAssignment, threshold uint32, nonce uint64) bool {
	return state.TimeoutVoteable(group, threshold, nonce)
}
