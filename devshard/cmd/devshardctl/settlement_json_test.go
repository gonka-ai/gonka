package main

import (
	"testing"

	"devshard/state"
	"devshard/types"

	"github.com/stretchr/testify/require"
)

func TestBuildSettlementJSON_HostStatsInSlotOrder(t *testing.T) {
	const slots = 16
	payload := &state.SettlementPayload{RestHash: make([]byte, 32), HostStats: make(map[uint32]*types.HostStats, slots)}
	for slot := uint32(0); slot < slots; slot++ {
		payload.HostStats[slot] = &types.HostStats{Cost: uint64(slot)}
	}

	// Map iteration order changes between runs, one pass could be sorted by chance.
	for range 20 {
		settlement, err := buildSettlementJSON(payload)
		require.NoError(t, err)
		require.Len(t, settlement.HostStats, slots)
		for i, hs := range settlement.HostStats {
			require.EqualValues(t, i, hs.SlotID)
		}
	}
}
