package event_listener

import (
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

const (
	markerCatchUpHeights = 1000
	markerEveryK         = 64
)

// TestHostEventFeed_HeadMarkerEvery64OrCaughtUp checks the marker write policy:
// catch up 1 000 heights with a 10 ms writeHead and require the marker
// write count to drop from 1 000 to ≤ 1 000/K + 1, while completeBoot
// still restores every committed height after a simulated crash at each
// K boundary.
func TestHostEventFeed_HeadMarkerEvery64OrCaughtUp(t *testing.T) {
	rpc := newFeedRPC()
	f, bo, _ := newTestFeed(t, rpc, defaultEpochs(), nil)
	_, _ = openFeedSQLite(t, f, "writer-m5")

	bo.updateStatus(1, true)
	require.False(t, f.walk(t.Context()))
	require.Equal(t, int64(1), f.emitted.Load())

	var writes atomic.Int32
	inner := f.writeHead
	f.writeHead = func(m headMarker) error {
		if m.Height > 1 {
			writes.Add(1)
			time.Sleep(10 * time.Millisecond)
		}
		return inner(m)
	}

	tip := int64(1 + markerCatchUpHeights)
	bo.updateStatus(tip, true)
	require.False(t, f.walk(t.Context()))
	require.Equal(t, tip, f.emitted.Load())
	require.LessOrEqual(t, int(writes.Load()), markerCatchUpHeights/markerEveryK+1,
		"catch-up of %d heights wrote the head marker %d times", markerCatchUpHeights, writes.Load())

	for crashAt := int64(markerEveryK); crashAt < markerCatchUpHeights; crashAt += markerEveryK {
		assertBootRestoresAfterCrash(t, crashAt)
	}
	assertBootRestoresAfterCrash(t, markerEveryK+1)
}

func assertBootRestoresAfterCrash(t *testing.T, crashAt int64) {
	t.Helper()
	rpc := newFeedRPC()
	f, bo, ring := newTestFeed(t, rpc, defaultEpochs(), nil)
	s, dir := openFeedSQLite(t, f, "writer-m5-crash")
	gen := ring.Generation()

	// Tip stays ahead of crashAt so the marker is due from the K policy,
	// not from catching up to the tip.
	tip := crashAt + int64(markerEveryK)
	bo.updateStatus(tip, true)
	f.emitted.Store(0)
	for h := int64(1); h <= crashAt; h++ {
		require.True(t, f.commitHeight(t.Context(), h, 1, heightRows(h, 1)), "commit height %d", h)
	}
	require.Equal(t, crashAt, f.emitted.Load())

	marker, hasMarker, err := readHeadMarker(markerPath(dir))
	require.NoError(t, err)
	require.True(t, hasMarker)
	require.LessOrEqual(t, marker.Height, crashAt)
	require.GreaterOrEqual(t, crashAt-marker.Height, int64(0))
	if crashAt%markerEveryK == 0 {
		require.Equal(t, crashAt, marker.Height)
	} else {
		require.Less(t, crashAt-marker.Height, int64(markerEveryK))
	}

	f2, _, ring2 := newTestFeed(t, rpc, defaultEpochs(), nil)
	f2.store = s
	f2.writer = s.Writer()
	f2.markerPath = markerPath(dir)
	f2.writeHead = func(m headMarker) error { return writeHeadMarkerFile(f2.markerPath, m) }
	bootHostEventFeed(t.Context(), f2)
	require.Equal(t, gen, ring2.Generation())
	require.Equal(t, crashAt, f2.emitted.Load())

	got := heightsOf(ringEvents(t, ring2))
	require.Len(t, got, int(crashAt))
	for i, h := range got {
		require.Equal(t, int64(i+1), h)
	}
	for h := int64(1); h <= crashAt; h++ {
		_, found, _, err := s.ResolveBlock(t.Context(), h)
		require.NoError(t, err)
		require.True(t, found, "store lost height %d after crash at %d", h, crashAt)
	}
}
