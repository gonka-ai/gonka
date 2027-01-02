package heightsync

import "devshard/types"

// See devshard/docs/height-sync-implementation.md#a-host-raise-must-match-the-response-envelope-of-its-hop.
func FilterHostRaises(floor, envelopeH uint64, envelopePresent bool, ownSlots map[uint32]struct{}, txs []*types.DevshardTx) (kept []*types.DevshardTx, omitted int) {
	if !envelopePresent || len(txs) == 0 {
		return txs, 0
	}
	kept = make([]*types.DevshardTx, 0, len(txs))
	for _, tx := range txs {
		if tx == nil {
			continue
		}
		if omitHostRaise(floor, envelopeH, ownSlots, tx) {
			omitted++
			continue
		}
		kept = append(kept, tx)
	}
	return kept, omitted
}

func omitHostRaise(floor, envelopeH uint64, ownSlots map[uint32]struct{}, tx *types.DevshardTx) bool {
	h, _, ok := RefStamp(tx)
	if !ok || h <= floor {
		return false
	}
	switch {
	case tx.GetHeightAck() != nil:
		slot := tx.GetHeightAck().SlotId
		if _, mine := ownSlots[slot]; !mine {
			return false
		}
		return h != envelopeH
	case tx.GetConfirmStart() != nil, tx.GetFinishInference() != nil:
		return h != envelopeH
	default:
		return false
	}
}
