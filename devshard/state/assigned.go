package state

import (
	"errors"
	"fmt"
	"math/bits"

	"devshard/types"
)

// ErrInvalidSnapshotFees means snapshot restore rejected the fees before changing state.
var ErrInvalidSnapshotFees = errors.New("invalid snapshot fees")

func validateAssignedSnapshot(st *types.EscrowState) error {
	live := make(map[uint32]uint64)
	for _, rec := range st.Inferences {
		if rec != nil {
			live[rec.ExecutorSlot]++
		}
	}
	var total uint64
	for _, slot := range st.Group {
		hs := st.HostStats[slot.SlotID]
		if hs == nil {
			return fmt.Errorf("missing host stats for slot %d", slot.SlotID)
		}
		if hs.Assigned < live[slot.SlotID] || hs.Assigned < uint64(hs.Missed) || uint64(hs.Finished) > hs.Assigned-uint64(hs.Missed) {
			return fmt.Errorf("inconsistent assigned count for slot %d", slot.SlotID)
		}
		next, carry := bits.Add64(total, hs.Assigned, 0)
		if carry != 0 || next > st.LatestNonce {
			return fmt.Errorf("assigned count exceeds snapshot nonce")
		}
		total = next
	}
	if total == 0 {
		for _, b := range st.SealedAcc {
			if b != 0 {
				return fmt.Errorf("sealed v7 history is missing assigned counts; use a new v7 escrow")
			}
		}
	}
	hi, inferenceFees := bits.Mul64(total, st.Config.FeePerNonce)
	expectedFees, carry := bits.Add64(inferenceFees, st.Config.CreateDevshardFee, 0)
	if hi != 0 || carry != 0 {
		return fmt.Errorf("%w: %w", ErrInvalidSnapshotFees, types.ErrCostOverflow)
	}
	if st.Fees != expectedFees {
		return fmt.Errorf("%w: %d does not match assigned inferences: expected %d", ErrInvalidSnapshotFees, st.Fees, expectedFees)
	}
	return nil
}
