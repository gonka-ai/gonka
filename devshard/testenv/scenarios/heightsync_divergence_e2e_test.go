package scenarios

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"

	"devshard/heightsync"
	"devshard/types"
)

var divergedOracleHeights = []int64{1000, 998, 900, 5}

func TestHeightSync_E2E_WideDivergenceNeverBlocksInferences(t *testing.T) {
	ctx := context.Background()

	hostOracles := make([]*staticOracle, len(divergedOracleHeights))
	for i, h := range divergedOracleHeights {
		hostOracles[i] = staticOracleWith(h, []byte{0xd0, byte(i), byte(h & 0xff)})
	}
	st, _ := setupFourHostHTTPHeightSyncCourier(t, hostOracles)
	seedHTTPSession(t, st.Session)
	params := defaultInferenceParams()

	const nonces = 12
	for n := uint64(1); n <= nonces; n++ {
		_, err := st.Session.SendInference(ctx, params)
		require.NoErrorf(t, err, "nonce=%d served by slot %d must not fail on height divergence",
			n, hostIdxForNonce(n))
		syncHostsFromSession(t, st)
	}

	sm := st.Session.StateMachine()
	require.Equal(t, uint64(nonces), sm.LatestNonce())
	snap := sm.SnapshotState()

	seen := make(map[int64]bool)
	for i, srv := range st.Servers {
		ar := srv.HeightSyncAuditRing()
		require.NotNil(t, ar)
		var sawOwn bool
		for _, a := range ar.List(st.HostAddrs[i]) {
			if a.Direction != "response" {
				continue
			}
			seen[a.MainnetHeight] = true
			if a.MainnetHeight == divergedOracleHeights[i] {
				sawOwn = true
			}
		}
		require.Truef(t, sawOwn, "host %d must attest its own tip %d, not a roster-wide value",
			i, divergedOracleHeights[i])
	}
	require.True(t, seen[divergedOracleHeights[0]] && seen[divergedOracleHeights[3]],
		"both ends of the spread must reach the log for the dispute layer to have a case")

	recs := snap.Inferences
	for _, id := range []uint64{1, 2} {
		require.Zerof(t, recs[id].StartedAtHeight,
			"inference %d predates any host stamp, so the sequencer omits", id)
	}

	floor, _, known := sm.HeightSyncFloorAsOf(3)
	require.True(t, known)
	require.Equal(t, uint64(divergedOracleHeights[1]), floor,
		"a lone host claim seeds F at any distance")

	for id := uint64(1); id < nonces; id++ {
		at, floorHash, known := sm.HeightSyncFloorAsOf(id)
		require.True(t, known)
		require.Equalf(t, at, recs[id].StartedAtHeight, "inference %d starts at exactly F", id)
		tip := uint64(divergedOracleHeights[hostIdxForNonce(id)])
		wantConfirm := tip
		if at > tip && heightsync.StampPresent(floorHash) {
			wantConfirm = at
		}
		require.Equalf(t, wantConfirm, recs[id].ConfirmedAtHeight,
			"inference %d: slot %d confirm carries max(tip, F)", id, hostIdxForNonce(id))
	}

	require.Equal(t, 3, hostIdxForNonce(3))
	require.Equal(t, floor, recs[3].ConfirmedAtHeight,
		"the most-behind slot carries the floor instead of declining to stamp")

	top := uint64(divergedOracleHeights[0])
	floor, _, known = sm.HeightSyncFloorAsOf(6)
	require.True(t, known)
	require.Equal(t, top, floor)
	for _, id := range []uint64{6, 7, 8, 9, 10, 11} {
		require.Equalf(t, top, recs[id].StartedAtHeight, "inference %d start", id)
		require.Equalf(t, top, recs[id].ConfirmedAtHeight,
			"inference %d: slot %d stamps the settled floor", id, hostIdxForNonce(id))
	}

	for i, srv := range st.Servers {
		ml := srv.HeightSyncMarks()
		if ml == nil {
			continue
		}
		require.Falsef(t, ml.HasKind(heightsync.MarkDisputeOriginator),
			"host %d must not be named originator of a dispute it did not cause", i)
		require.Falsef(t, ml.HasKind(heightsync.MarkDisputeCarrier),
			"host %d must not see a carrier contradiction on an honest exchange", i)
		require.Falsef(t, ml.HasKind(heightsync.MarkHeightUnbacked),
			"host %d must not see an unbacked stamp: the sequencer wrote F or nothing", i)
	}

	require.Equal(t, types.PhaseActive, snap.Phase,
		"a roster ~1000 blocks apart must leave the escrow serving")
	require.Len(t, snap.Inferences, nonces)

	var finished int
	for _, rec := range snap.Inferences {
		if rec.Status == types.StatusFinished {
			finished++
		}
	}
	require.Equal(t, nonces-1, finished,
		"an executor's height gap must not strand an inference short of finish")
}
