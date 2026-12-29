package session

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"devshard/bridge"
	"devshard/transport/rpcserver"
)

func overrideRosterPeerDenyTTL(t *testing.T, ttl time.Duration) {
	t.Helper()
	prev := rosterPeerDenyTTL
	rosterPeerDenyTTL = ttl
	t.Cleanup(func() { rosterPeerDenyTTL = prev })
}

// The warm-key log copy can be behind the chain: a key asked for before its
// grant reached the copy reads as "no grant" (a definitive deny), and the miss
// schedules a reload. Once the copy has the grant, the roster must not keep
// answering the earlier deny for the rest of the escrow's retention.
func TestPayloadPeer_LateGrantIsFoundAfterDenyTTL(t *testing.T) {
	overrideLookupTTL(t, 0)
	overrideRosterPeerDenyTTL(t, 50*time.Millisecond)
	const current = uint64(7)
	const id = "9340"
	warm := "gonka1newwarm"
	inner := &countingWarmBridge{
		countingEscrowBridge: countingEscrowBridge{found: map[string]*bridge.EscrowInfo{
			id: {EscrowID: id, CreatorAddress: "gonka1owner", Slots: []string{"gonka1a", "gonka1b"}, EpochID: current},
		}},
	}
	mgr := newRosterManager(t, current, inner)

	_, err := mgr.payloadRoster(id, warm)
	require.ErrorIs(t, err, errPayloadPeerDenied, "grant not in the copy yet")

	inner.warm = warm // the copy has loaded the grant

	_, err = mgr.payloadRoster(id, warm)
	require.ErrorIs(t, err, errPayloadPeerDenied, "inside the TTL the deny still answers (no rescan)")
	require.Equal(t, int32(2), inner.warmCalls.Load())

	time.Sleep(60 * time.Millisecond)
	got, err := mgr.payloadRoster(id, warm)
	require.NoError(t, err, "after the TTL the grant is found")
	require.Equal(t, id, got.EscrowID)
	require.Equal(t, int32(3), inner.warmCalls.Load(), "scan stops at the first matching slot")

	time.Sleep(60 * time.Millisecond)
	_, err = mgr.payloadRoster(id, warm)
	require.NoError(t, err)
	require.Equal(t, int32(3), inner.warmCalls.Load(), "an allow stays cached")
	require.Equal(t, int32(1), inner.calls.Load(), "one chain escrow lookup")
}

// Same for the no-session Attach door, which uses the roster decision since
// the #2349 fix.
func TestAllowRPCPeer_LateGrantOpensDoorAfterDenyTTL(t *testing.T) {
	overrideLookupTTL(t, 0)
	overrideRosterPeerDenyTTL(t, 50*time.Millisecond)
	const current = uint64(7)
	const id = "9341"
	warm := "gonka1newwarm"
	inner := &countingWarmBridge{
		countingEscrowBridge: countingEscrowBridge{found: map[string]*bridge.EscrowInfo{
			id: {EscrowID: id, CreatorAddress: "gonka1owner", Slots: []string{"gonka1a"}, EpochID: current},
		}},
	}
	mgr := newRosterManager(t, current, inner)
	ctx := rpcserver.WithEscrowID(context.Background(), id)

	ok, err := mgr.allowRPCPeer(ctx, warm)
	require.NoError(t, err)
	require.False(t, ok)

	inner.warm = warm
	time.Sleep(60 * time.Millisecond)
	ok, err = mgr.allowRPCPeer(ctx, warm)
	require.NoError(t, err)
	require.True(t, ok, "a grant the copy loaded after the first deny opens the door")
}

// A stranger is still answered from the cached deny inside the TTL: one scan,
// not one per request.
func TestPayloadPeer_StrangerDenyStillCachedInsideTTL(t *testing.T) {
	overrideLookupTTL(t, 0)
	const current = uint64(7)
	const id = "9342"
	inner := &countingWarmBridge{
		countingEscrowBridge: countingEscrowBridge{found: map[string]*bridge.EscrowInfo{
			id: {EscrowID: id, CreatorAddress: "gonka1owner", Slots: []string{"gonka1a", "gonka1b"}, EpochID: current},
		}},
	}
	mgr := newRosterManager(t, current, inner)

	for i := 0; i < 10; i++ {
		_, err := mgr.payloadRoster(id, "gonka1stranger")
		require.ErrorIs(t, err, errPayloadPeerDenied)
	}
	require.Equal(t, int32(2), inner.warmCalls.Load(), "one scan over two slots for ten requests")
}
