package session

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"

	"devshard/bridge"
	"devshard/heightsync"
	"devshard/stub"
)

// Test flow:
//  1. Bind an escrow with one peer.
//  2. Release its session by settlement or by epoch eviction.
//  3. A repair probe reports that the session's peer clients are closed.
func TestHostManager_ReleaseClosesPeerClients(t *testing.T) {
	for name, release := range map[string]func(*testing.T, *HostManager){
		"settlement finalized": func(t *testing.T, mgr *HostManager) { require.NoError(t, mgr.HandleSettlementFinalized("9001")) },
		"epoch eviction":       func(t *testing.T, mgr *HostManager) { require.Equal(t, 1, mgr.EvictBefore(8)) },
	} {
		t.Run(name, func(t *testing.T) {
			local, remote := mustGenerateKey(t), mustGenerateKey(t)
			mgr := waitRecoveryRepairsOnCleanup(t, NewHostManager(newManagerTestStore(t), local, stub.NewInferenceEngine(), stub.NewValidationEngine(), nil, "v6", &mockBridge{}, nil, nil))
			server, err := mgr.getOrCreate("9001", &bridge.EscrowInfo{EscrowID: "9001", EpochID: 7, Amount: 100000, CreatorAddress: mustGenerateKey(t).Address(), Slots: []string{remote.Address(), local.Address()}})
			require.NoError(t, err)

			release(t, mgr)

			_, err = server.RepairProbe(context.Background(), 0, &heightsync.RepairRequest{})
			require.ErrorContains(t, err, "peer clients closed")
		})
	}
}
