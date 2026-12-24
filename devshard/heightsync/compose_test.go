package heightsync_test

import (
	"testing"

	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	"devshard/heightsync"
	"devshard/types"
)

// TestFilterHostRaises_MismatchedEnvelopeOmitsRaise is the compose half of spec
// §14: a host stamp > F with envelope t < stamp is not composed as a raise.
// Gossip of whatever did land still yields the same F — Observe never sees the
// omitted tx.
func TestFilterHostRaises_MismatchedEnvelopeOmitsRaise(t *testing.T) {
	hash := []byte{0xaa}
	own := map[uint32]struct{}{0: {}}
	ack := ackTxAt(1, 0, 180, hash)

	kept, n := heightsync.FilterHostRaises(100, 90, true, own, []*types.DevshardTx{ack})
	require.Equal(t, 1, n)
	require.Empty(t, kept)

	// Matching envelope: the raise is this hop's first-party tip.
	kept, n = heightsync.FilterHostRaises(100, 180, true, own, []*types.DevshardTx{ack})
	require.Zero(t, n)
	require.Len(t, kept, 1)

	// Carry (stamp == F) with a lower envelope is the honest lagging path.
	carry := ackTxAt(1, 0, 100, hash)
	kept, n = heightsync.FilterHostRaises(100, 90, true, own, []*types.DevshardTx{carry})
	require.Zero(t, n)
	require.Len(t, kept, 1)

	// No envelope (in-process / omit): do not drop; L4 cannot run anyway.
	kept, n = heightsync.FilterHostRaises(100, 0, false, own, []*types.DevshardTx{ack})
	require.Zero(t, n)
	require.Len(t, kept, 1)

	// Another slot's gossiped ack is not bound to this hop's envelope.
	other := ackTxAt(1, 1, 180, hash)
	kept, n = heightsync.FilterHostRaises(100, 90, true, own, []*types.DevshardTx{other})
	require.Zero(t, n)
	require.Len(t, kept, 1)
}

func TestFilterHostRaises_SequencerStampsPass(t *testing.T) {
	hash := []byte{0xaa}
	hb := hbTx(180, 3, hash, nil)
	kept, n := heightsync.FilterHostRaises(100, 90, true, map[uint32]struct{}{0: {}}, []*types.DevshardTx{hb})
	require.Zero(t, n)
	require.Len(t, kept, 1)
}

// Test flow:
//  1. Offer a Finish, an own ack and a ConfirmStart stamped around the envelope height.
//  2. Assert a Finish passes up to the envelope, a ConfirmStart only at it, and an own ack below it is omitted.
//  3. Assert no tx is rewritten.
func TestFilterHostRaises_OnlyAFinishMayRaiseBelowTheEnvelope(t *testing.T) {
	hash := []byte{0xaa}
	const floor, envelope = 100, 180
	finishAt := func(height uint64) *types.DevshardTx { return finishTxAt(7, height, hash) }
	ackAt := func(height uint64) *types.DevshardTx { return ackTxAt(1, 0, height, hash) }
	confirmAt := func(height uint64) *types.DevshardTx { return confirmTxAt(7, height, hash) }
	for _, tc := range []struct {
		name string
		tx   *types.DevshardTx
		kept bool
	}{
		{"finish carrying the floor", finishAt(floor), true},
		{"finish between the floor and the envelope", finishAt(envelope - 1), true},
		{"finish at the envelope", finishAt(envelope), true},
		{"finish above the envelope", finishAt(envelope + 1), false},
		{"ack below the envelope", ackAt(envelope - 1), false},
		{"confirm below the envelope", confirmAt(envelope - 1), false},
		{"confirm at the envelope", confirmAt(envelope), true},
		{"confirm above the envelope", confirmAt(envelope + 1), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			before := proto.Clone(tc.tx)
			kept, omitted := heightsync.FilterHostRaises(floor, envelope, true, map[uint32]struct{}{0: {}}, []*types.DevshardTx{tc.tx})
			require.True(t, proto.Equal(before, tc.tx))
			if !tc.kept {
				require.Equal(t, 1, omitted)
				require.Empty(t, kept)
				return
			}
			require.Zero(t, omitted)
			require.Equal(t, []*types.DevshardTx{tc.tx}, kept)
		})
	}
}
