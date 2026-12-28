package types

import (
	"fmt"
	"math/bits"

	"github.com/productscience/inference/devshardfees"
	"github.com/productscience/inference/devshardversion"
)

// ValidateDevshardSettlementAccounting checks slot coverage, assignment bounds, miss/invalid counts and escrow debits without reading chain state or verifying signatures and pass-count policies.
func ValidateDevshardSettlementAccounting(escrow DevshardEscrow, msg *MsgSettleDevshardEscrow) error {
	if msg == nil {
		return fmt.Errorf("settlement is required")
	}
	if msg.StateRootAndProtocolVersion == "" {
		return fmt.Errorf("version is required")
	}
	slotCount := uint64(len(escrow.Slots))
	if slotCount == 0 {
		return fmt.Errorf("no slots in escrow")
	}
	usesInferenceFees := devshardversion.UsesAssignedCount(msg.StateRootAndProtocolVersion)
	if usesInferenceFees && len(msg.HostStats) != len(escrow.Slots) {
		return fmt.Errorf("inference settlement requires stats for every slot")
	}
	seen := make(map[uint32]bool, len(msg.HostStats))
	var totalCost, totalAssigned uint64
	var prevSlot uint32
	for i, hs := range msg.HostStats {
		if hs == nil {
			return fmt.Errorf("nil host stats")
		}
		if seen[hs.SlotId] {
			return fmt.Errorf("duplicate host_stats slot_id %d", hs.SlotId)
		}
		seen[hs.SlotId] = true
		if i > 0 && hs.SlotId <= prevSlot {
			return fmt.Errorf("host_stats slot_id %d is not strictly increasing", hs.SlotId)
		}
		prevSlot = hs.SlotId
		assigned, err := DevshardAssignedForSettlement(msg.StateRootAndProtocolVersion, msg.Nonce, slotCount, hs)
		if err != nil {
			return err
		}
		if usesInferenceFees {
			next, carry := bits.Add64(totalAssigned, assigned, 0)
			if carry != 0 {
				return fmt.Errorf("total assignments overflow")
			}
			totalAssigned = next
		}
		if uint64(hs.Missed) > assigned {
			return fmt.Errorf("slot %d missed count %d exceeds assigned per slot %d", hs.SlotId, hs.Missed, assigned)
		}
		completed := assigned - uint64(hs.Missed)
		if uint64(hs.Invalid) > completed {
			return fmt.Errorf("slot %d invalid count %d exceeds completed per slot %d", hs.SlotId, hs.Invalid, completed)
		}
		nextCost, carry := bits.Add64(totalCost, hs.Cost, 0)
		if carry != 0 {
			return fmt.Errorf("total cost overflow")
		}
		totalCost = nextCost
	}
	if usesInferenceFees {
		// Older escrows can store zeros; runtime bind resolves them to the same defaults.
		createFee, feePerNonce := devshardfees.Resolve(escrow.CreateDevshardFee, escrow.FeePerNonce)
		hi, fees := bits.Mul64(totalAssigned, feePerNonce)
		expected, carry := bits.Add64(fees, createFee, 0)
		if hi != 0 || carry != 0 || msg.Fees != expected {
			return fmt.Errorf("fees do not match assigned inferences")
		}
	}
	totalDebit, carry := bits.Add64(totalCost, msg.Fees, 0)
	if carry != 0 {
		return fmt.Errorf("total cost plus fees overflow")
	}
	if totalDebit > escrow.Amount {
		return fmt.Errorf("total debit %d (cost %d + fees %d) exceeds escrow amount %d", totalDebit, totalCost, msg.Fees, escrow.Amount)
	}
	return nil
}

// DevshardAssignedForSettlement treats a v7 zero as zero work. Legacy protocols use the routing-derived nonce count, which is only an upper bound for signed assignments.
func DevshardAssignedForSettlement(version string, nonce, slots uint64, hs *DevshardSettlementHostStats) (uint64, error) {
	if hs == nil {
		return 0, fmt.Errorf("nil host stats")
	}
	upper, err := devshardAssignedUpperBoundForSlot(nonce, slots, hs.SlotId)
	if err != nil {
		return 0, err
	}
	if !devshardversion.UsesAssignedCount(version) {
		if hs.Assigned != 0 {
			return 0, fmt.Errorf("assigned count requires devshard v7 or later")
		}
		return upper, nil
	}
	if hs.Assigned > upper {
		return 0, fmt.Errorf("slot %d assigned count %d exceeds routing upper bound %d", hs.SlotId, hs.Assigned, upper)
	}
	return hs.Assigned, nil
}

func devshardAssignedUpperBoundForSlot(latestNonce, slotCount uint64, slotID uint32) (uint64, error) {
	if slotCount == 0 {
		return 0, fmt.Errorf("slot count cannot be zero")
	}
	if uint64(slotID) >= slotCount {
		return 0, fmt.Errorf("slot %d out of range for slot count %d", slotID, slotCount)
	}
	// Nonce zero is unused, so slot zero first receives work at nonce slotCount.
	first := uint64(slotID)
	if slotID == 0 {
		first = slotCount
	}
	if latestNonce < first {
		return 0, nil
	}
	return 1 + (latestNonce-first)/slotCount, nil
}
