package settlement

import (
	"devshard/state"
	"devshard/types"
)

// See devshard/docs/gateway-protocol-library.md, "Settlement root and list order".
func Root(payload state.SettlementPayload) ([]byte, error) {
	hostStatsHash, err := state.ComputeHostStatsHash(payload.HostStats)
	if err != nil {
		return nil, err
	}
	return state.ComputeStateRootFromRestHash(hostStatsHash, payload.RestHash, payload.Fees, types.PhaseSettlement, payload.StateRootAndProtocolVersion), nil
}

func PresentStats(perSlot map[uint32]*types.HostStats) map[uint32]*types.HostStats {
	present := make(map[uint32]*types.HostStats, len(perSlot))
	for slotID, hostStats := range perSlot {
		if hostStats == nil {
			continue
		}
		present[slotID] = hostStats
	}
	return present
}
