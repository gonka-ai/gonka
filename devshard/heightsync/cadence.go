package heightsync

// See devshard/docs/height-sync-implementation.md#sync-turn-windows.
func ComputeCadenceSwallow(forcedStart, forcedEnd, anchorK, slotsNum uint64) (swallowUntil, swallowFe uint64, ok bool) {
	if anchorK == 0 || slotsNum == 0 || anchorK < slotsNum {
		return 0, 0, false
	}
	for i := uint64(1); ; i++ {
		pStart := i * anchorK
		pEnd := pStart + slotsNum - 1
		if pStart > forcedEnd+anchorK {
			break
		}
		if forcedStart <= pEnd && forcedEnd >= pStart {
			if forcedEnd > pStart && forcedEnd < pEnd {
				return pEnd, forcedEnd, true
			}
		}
	}
	return 0, 0, false
}

type EscrowHeightSyncHints struct {
	ForcedStart, ForcedEnd         uint64
	CadenceSwallowUntil, SwallowFe uint64
	TurnK, TurnSlots               uint64
}
