package transport

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"

	"devshard/heightsync"
)

// Test flow:
//  1. Give a host a peer client for escrow-1 on a peer connection that has no session yet.
//  2. Probe the peer; the probe fails and the escrow is still an Attach door.
//  3. Close the host's peer clients; no Attach door is left.
func TestRepairProbe_ReturnsAttachDoor(t *testing.T) {
	pair := setupRepairPair(t)
	conn := NewPeerConn(PeerConnConfig{BaseURL: "http://127.0.0.1:1", HostAddress: pair.hosts[1].Address(), DoorEscrowID: "escrow-1", Signer: pair.hosts[0], DirectMux: true})
	t.Cleanup(conn.Close)
	server := pair.servers[0]
	server.SetPeerClients(map[int]HostPeerClient{1: NewRPCClient(NewHTTPClient("http://127.0.0.1:1", "escrow-1", pair.hosts[0]), conn, AllRPCEndpoints())})

	_, err := server.RepairProbe(context.Background(), 1, &heightsync.RepairRequest{})
	require.ErrorIs(t, err, ErrPeerNotReady)
	require.True(t, conn.hasAttachDoor(), "a probe must not release the door of an open session")

	server.CloseOutbound()
	require.False(t, conn.hasAttachDoor(), "a released session must leave no Attach door")
}
