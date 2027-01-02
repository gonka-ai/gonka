package state

import (
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// TestFloorMismatchWarnLoggedOnce pins that a permanent carried-floor-time
// mismatch is logged once, not on every floor read. The bespoke "claimed
// floor time disagrees with the header map" line is emitted inside the dedup
// window, so two reads of the same floor point produce a single line.
//
// Test flow:
//  1. Stamp the floor with a carried time and store a disagreeing row at the same height.
//  2. Read the floor point twice under sm.mu with state logs captured.
//  3. Assert the bespoke mismatch line was logged exactly once.
func TestFloorMismatchWarnLoggedOnce(t *testing.T) {
	d, src := newHeaderTimeDriver(t)
	hash := []byte{0x71}
	carried := time.Hour.Milliseconds()
	d.raiseWithTime(100, hash, carried)
	src.set(100, 2*time.Hour)

	logs := captureStateLogs(t)
	asOf := d.sm.LatestNonce() + 1
	for i := 0; i < 2; i++ {
		d.sm.mu.Lock()
		p, err := d.sm.floorPointLocked(asOf)
		require.NoError(t, err)
		_, err = d.sm.floorTimeMsLocked(p)
		d.sm.mu.Unlock()
		require.NoError(t, err)
	}
	got := strings.Count(logs.String(), "claimed floor time disagrees with the header map")
	require.Equal(t, 1, got, "permanent floor mismatch must be logged once, got %d", got)
}
