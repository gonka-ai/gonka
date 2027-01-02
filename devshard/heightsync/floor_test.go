package heightsync_test

import (
	"math"
	"testing"

	"github.com/stretchr/testify/require"

	"devshard/heightsync"
)

func claim(signer uint32, height uint64, hash []byte) heightsync.FloorClaim {
	return heightsync.FloorClaim{Signer: signer, Height: height, Hash: hash}
}

func TestFloorIndex_PointBehindLagsTheLatestRaise(t *testing.T) {
	f := heightsync.NewFloorIndex()
	f.Observe(1, []heightsync.FloorClaim{{Signer: 0, Height: 100, Hash: []byte{0xaa}, TimeMs: 1_000}})

	_, known, behind := f.PointBehind(2, heightsync.SealDrainFloorLagBlocks)
	require.True(t, known)
	require.False(t, behind, "the latest raise is not a settlement clock")

	f.Observe(2, []heightsync.FloorClaim{{Signer: 1, Height: 110, Hash: []byte{0xbb}, TimeMs: 9_000}})
	p, known, behind := f.PointBehind(3, heightsync.SealDrainFloorLagBlocks)
	require.True(t, known)
	require.True(t, behind)
	require.Equal(t, uint64(100), p.Height)
	require.Equal(t, int64(1_000), p.TimeMs)

	f.Observe(3, []heightsync.FloorClaim{{Signer: 1, Height: 114, Hash: []byte{0xcc}, TimeMs: 9_500}})
	p, known, behind = f.PointBehind(4, heightsync.SealDrainFloorLagBlocks)
	require.True(t, known)
	require.True(t, behind)
	require.Equal(t, uint64(110), p.Height, "four blocks past 110 makes that point the clock")
	require.Equal(t, int64(9_000), p.TimeMs)
}

func TestFloorIndex_AsOfExcludesTheQueriedNonce(t *testing.T) {
	f := heightsync.NewFloorIndex()
	hash := []byte{0xaa}
	f.Observe(5, []heightsync.FloorClaim{claim(0, 100, hash)})

	h, _, known := f.AsOf(5)
	require.True(t, known)
	require.Zero(t, h, "F(m) is the floor *below* m, so a stamp is never judged against itself")

	h, gotHash, known := f.AsOf(6)
	require.True(t, known)
	require.Equal(t, uint64(100), h)
	require.Equal(t, hash, gotHash, "the floor carries the hash of the block that set it")
}

func TestFloorIndex_RunningMaxIsMonotoneInNonce(t *testing.T) {
	f := heightsync.NewFloorIndex()
	hash := []byte{0xaa}
	f.Observe(1, []heightsync.FloorClaim{claim(0, 10, hash)})
	f.Observe(2, []heightsync.FloorClaim{claim(0, 30, hash)})
	f.Observe(3, []heightsync.FloorClaim{claim(0, 20, hash)})
	f.Observe(4, []heightsync.FloorClaim{claim(0, 40, hash)})

	for _, tc := range []struct{ query, want uint64 }{
		{1, 0}, {2, 10}, {3, 30}, {4, 30}, {5, 40}, {99, 40},
	} {
		h, _, known := f.AsOf(tc.query)
		require.True(t, known)
		require.Equalf(t, tc.want, h, "F(%d)", tc.query)
	}
	require.Equal(t, 3, f.Len(), "a height below the running max adds no entry")
}

func TestFloorIndex_IgnoresAbsentStamps(t *testing.T) {
	f := heightsync.NewFloorIndex()
	f.Observe(1, []heightsync.FloorClaim{claim(0, 50, nil)})
	f.Observe(2, []heightsync.FloorClaim{claim(0, 0, []byte{0xaa})})

	h, _, known := f.AsOf(10)
	require.True(t, known)
	require.Zero(t, h)
	require.Zero(t, f.Len())
}

func TestFloorIndex_PrunedRangeIsUnknownNotHigher(t *testing.T) {
	f := heightsync.NewFloorIndex()
	hash := []byte{0xaa}
	for i := uint64(1); i <= heightsync.DefaultFloorWindow+10; i++ {
		f.Observe(i, []heightsync.FloorClaim{claim(0, i*10, hash)})
	}
	require.Equal(t, heightsync.DefaultFloorWindow, f.Len(), "the index stays bounded")

	_, _, known := f.AsOf(2)
	require.False(t, known, "a pruned range is unknowable, not a higher floor")

	h, _, known := f.AsOf(heightsync.DefaultFloorWindow + 11)
	require.True(t, known)
	require.Equal(t, uint64((heightsync.DefaultFloorWindow+10)*10), h)
}

func TestFloorIndex_CloneIsIndependent(t *testing.T) {
	f := heightsync.NewFloorIndex()
	hash := []byte{0xaa}
	f.Observe(1, []heightsync.FloorClaim{claim(0, 10, hash)})

	cp := f.Clone()
	cp.Observe(2, []heightsync.FloorClaim{claim(0, 99, hash)})

	h, _, _ := f.AsOf(3)
	require.Equal(t, uint64(10), h, "trial-apply must not leak into committed state")
	h, _, _ = cp.AsOf(3)
	require.Equal(t, uint64(99), h)
}

func TestFloorIndex_HostClaimRaisesAtAnyDistance(t *testing.T) {
	f := heightsync.NewFloorIndex()
	good, far := []byte{0xaa}, []byte{0xbb}
	f.Observe(1, []heightsync.FloorClaim{claim(0, 100, good)})

	f.Observe(2, []heightsync.FloorClaim{claim(1, math.MaxUint64/2, far)})

	h, hash, known := f.AsOf(3)
	require.True(t, known)
	require.Equal(t, uint64(math.MaxUint64/2), h)
	require.Equal(t, far, hash)

	p, known := f.PointAsOf(3)
	require.True(t, known)
	require.Equal(t, uint32(1), p.Author, "the entry names the claimant, so L6 blames it and not the carriers")
	require.Equal(t, uint64(2), p.Nonce)
}

func TestFloorIndex_PoisonedLowFloorRecovers(t *testing.T) {
	f := heightsync.NewFloorIndex()
	old, live := []byte{0xaa}, []byte{0xbb}

	f.Observe(1, []heightsync.FloorClaim{claim(0, 1, old)})
	h, _, _ := f.AsOf(2)
	require.Equal(t, uint64(1), h, "the first host-signed claim seeds F, however stale")

	f.Observe(2, []heightsync.FloorClaim{claim(1, 10_000, live)})
	h, hash, _ := f.AsOf(3)
	require.Equal(t, uint64(10_000), h, "an honest host at the real tip repairs the escrow's clock alone")
	require.Equal(t, live, hash)
}

func TestFloorIndex_CarryOfTheFloorAddsNoEntry(t *testing.T) {
	f := heightsync.NewFloorIndex()
	hash := []byte{0xaa}
	f.Observe(1, []heightsync.FloorClaim{claim(0, 100, hash)})

	f.Observe(2, []heightsync.FloorClaim{claim(2, 100, hash), claim(3, 100, hash)})

	require.Equal(t, 1, f.Len())
	p, _ := f.PointAsOf(3)
	require.Equal(t, uint32(0), p.Author, "the carriers did not take over authorship of the height")
}

func TestFloorIndex_BootstrapSeedsFromTheFirstHostStamp(t *testing.T) {
	f := heightsync.NewFloorIndex()
	hash := []byte{0xaa}

	f.Observe(1, []heightsync.FloorClaim{
		claim(heightsync.SequencerSigner, 8_000_000, hash),
	})
	h, _, _ := f.AsOf(2)
	require.Zero(t, h, "a user stamp is not a height source, so it cannot seed the escrow's clock")

	f.Observe(2, []heightsync.FloorClaim{claim(0, 7_999_998, hash)})
	h, _, _ = f.AsOf(3)
	require.Equal(t, uint64(7_999_998), h, "the first host-signed stamp seeds F")
}

func TestRefStamp_CoversEveryDiffResidentHeight(t *testing.T) {
	hash := []byte{0xaa}

	h, gotHash, ok := heightsync.RefStamp(hbTx(50, 3, hash, nil))
	require.True(t, ok, "a heartbeat height is a reference height")
	require.Equal(t, uint64(50), h)
	require.Equal(t, hash, gotHash)

	h, _, ok = heightsync.RefStamp(ackTxAt(1, 4, 50, hash))
	require.True(t, ok, "an ack height is a reference height")
	require.Equal(t, uint64(50), h)

	h, gotHash, ok = heightsync.RefStamp(confirmTxAt(7, 50, hash))
	require.True(t, ok)
	require.Equal(t, uint64(50), h)
	require.Equal(t, hash, gotHash)

	_, _, ok = heightsync.RefStamp(ackTxAt(1, 4, 50, nil))
	require.False(t, ok)
}

func TestRefProducingNonce_PerMessageBasis(t *testing.T) {
	hash := []byte{0xaa}

	m, ok := heightsync.RefProducingNonce(9, startTxAt(9, 50, hash))
	require.True(t, ok)
	require.Equal(t, uint64(9), m)

	m, ok = heightsync.RefProducingNonce(9, hbTx(50, 3, hash, nil))
	require.True(t, ok)
	require.Equal(t, uint64(9), m)

	m, ok = heightsync.RefProducingNonce(9, confirmTxAt(3, 50, hash))
	require.True(t, ok)
	require.Equal(t, uint64(3), m)

	m, ok = heightsync.RefProducingNonce(9, finishTxAt(3, 50, hash))
	require.True(t, ok)
	require.Equal(t, uint64(3), m)

	m, ok = heightsync.RefProducingNonce(9, ackTxAt(3, 4, 50, hash))
	require.True(t, ok)
	require.Equal(t, uint64(4), m)
}

func TestFloorIndex_SequencerStampsNeverRaise(t *testing.T) {
	hash := []byte{0xaa}
	f := heightsync.NewFloorIndex()
	f.Observe(1, []heightsync.FloorClaim{claim(0, 100, hash)})

	f.Observe(2, []heightsync.FloorClaim{
		claim(heightsync.SequencerSigner, 180, hash),
	})
	h, _, _ := f.AsOf(3)
	require.Equal(t, uint64(100), h, "a heartbeat above F does not raise")

	gossip := f.Clone()
	gossip.Observe(2, []heightsync.FloorClaim{
		claim(heightsync.SequencerSigner, 180, hash),
	})
	gh, _, _ := gossip.AsOf(3)
	require.Equal(t, h, gh, "gossip of the same Diff yields the same F")

	f.Observe(3, []heightsync.FloorClaim{claim(1, 180, hash)})
	h, _, _ = f.AsOf(4)
	require.Equal(t, uint64(180), h, "a host ack at that H does raise")
}
