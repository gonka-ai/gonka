package session

import (
	"context"
	"errors"
	"strings"
	"testing"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/require"

	"devshard/bridge"
	"devshard/transport/rpcserver"
)

// #2349: peers sign Attach with their warm (api) key. With a session the
// host admits a verified warm key (Server.AllowsSender); without one the
// roster path must admit it too, or every peer is denied until it prunes
// the escrow's epoch.
func TestAllowRPCPeer_NoSessionAdmitsSlotWarmKey(t *testing.T) {
	overrideLookupTTL(t, 0)
	const current = uint64(7)
	for _, epoch := range []uint64{current, current - 1} {
		id := "93" + string(rune('0'+epoch))
		warm := "gonka1warm"
		inner := &countingWarmBridge{
			countingEscrowBridge: countingEscrowBridge{found: map[string]*bridge.EscrowInfo{
				id: {EscrowID: id, CreatorAddress: "gonka1owner", Slots: []string{"gonka1a", "gonka1b"}, EpochID: epoch},
			}},
			warm: warm,
		}
		mgr := newRosterManager(t, current, inner)
		ctx := rpcserver.WithEscrowID(context.Background(), id)

		ok, err := mgr.allowRPCPeer(ctx, warm)
		require.NoError(t, err)
		require.True(t, ok, "epoch %d: a slot's warm key must open the Attach door without a session", epoch)
		ok, err = mgr.allowRPCPeer(ctx, warm)
		require.NoError(t, err)
		require.True(t, ok)
		require.Equal(t, int32(1), inner.warmCalls.Load(), "warm decision is cached on the roster entry")
		require.Equal(t, int32(1), inner.calls.Load())
	}
}

func TestAllowRPCPeer_NoSessionStillDeniesStranger(t *testing.T) {
	overrideLookupTTL(t, 0)
	const current = uint64(7)
	const id = "9310"
	inner := &countingWarmBridge{
		countingEscrowBridge: countingEscrowBridge{found: map[string]*bridge.EscrowInfo{
			id: {EscrowID: id, CreatorAddress: "gonka1owner", Slots: []string{"gonka1a"}, EpochID: current},
		}},
		warm: "gonka1warm",
	}
	mgr := newRosterManager(t, current, inner)

	ok, err := mgr.allowRPCPeer(rpcserver.WithEscrowID(context.Background(), id), "gonka1stranger")
	require.NoError(t, err)
	require.False(t, ok, "a peer that is not creator, slot or a slot's warm key stays permission_denied")
}

// A warm-key hit refunds the unknown-id charge, the same as payloadRoster,
// so a validator attaching on several escrows does not hit the 2/min cap.
func TestAllowRPCPeer_WarmKeyRefundsLookupBudget(t *testing.T) {
	overrideLookupLimits(t, 2, 100)
	overrideLookupTTL(t, 0)
	const current = uint64(7)
	warm := "gonka1warm"
	found := map[string]*bridge.EscrowInfo{}
	ids := []string{"9320", "9321", "9322", "9323"}
	for _, id := range ids {
		found[id] = rosterInfo(id, current, "gonka1owner", "gonka1slot")
	}
	inner := &warmKeyBridge{countingEscrowBridge: countingEscrowBridge{found: found}, warm: warm}
	mgr := newRosterManager(t, current, inner)

	for _, id := range ids {
		ok, err := mgr.allowRPCPeer(rpcserver.WithEscrowID(context.Background(), id), warm)
		require.NoError(t, err, id)
		require.True(t, ok, id)
	}
}

// A door outside the attach window can never open again: the caller must
// get the dead-door answer (FailedPrecondition, "escrow is not open"), not
// permission_denied, or PeerConn retries it every ~4 s until it prunes.
func TestAllowRPCPeer_ClosedDoorIsDeadDoorForCaller(t *testing.T) {
	overrideLookupTTL(t, 0)
	const current = uint64(7)
	for _, tc := range []struct {
		name  string
		epoch uint64
	}{
		{"current-2 cached", current - 2},
		{"pruned", current - 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const id = "9330"
			warm := "gonka1warm"
			inner := &countingWarmBridge{
				countingEscrowBridge: countingEscrowBridge{found: map[string]*bridge.EscrowInfo{
					id: {EscrowID: id, CreatorAddress: "gonka1owner", Slots: []string{"gonka1slot"}, EpochID: tc.epoch},
				}},
				warm: warm,
			}
			mgr := newRosterManager(t, current, inner)
			ctx := rpcserver.WithEscrowID(context.Background(), id)

			for _, peer := range []string{"gonka1slot", warm} {
				ok, err := mgr.allowRPCPeer(ctx, peer)
				require.False(t, ok)
				require.Error(t, err, "%s: closed door must be an error, not a plain deny", peer)
				mapped := rpcserver.MapSessionError(err)
				var ce *connect.Error
				require.True(t, errors.As(mapped, &ce))
				require.Equal(t, connect.CodeFailedPrecondition, ce.Code(), peer)
				require.True(t, strings.Contains(strings.ToLower(ce.Message()), "escrow is not open"), ce.Message())
				require.Empty(t, ce.Meta().Get("X-Devshard-Error"), "not escrow_not_found: versiond caps IPs on that")
			}
			require.Equal(t, int32(0), inner.warmCalls.Load(), "no warm-key query for a closed door")
		})
	}
}
