package state

import (
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"

	"devshard/chainoracle/blocks/headertime"
)

// TestInFlightScanDoesNotEmitAfterClose pins that a deferred stamp scan already
// inside its target loop when Close runs does not emit a mismatch warning, log
// line, or hook call, and does not recreate the cleared dedup map, after Close
// returns.
//
// Test flow:
//  1. Carry a start on an empty map, then store a disagreeing row and hold the scan inside StoredAt.
//  2. Close the machine while the scan is parked, then unblock it.
//  3. Assert no hook fired and the cleared dedup map was not recreated.
func TestInFlightScanDoesNotEmitAfterClose(t *testing.T) {
	src := headertime.New()
	d := newFloorDriver(t)
	d.sm.headerTimes = src // direct assignment: no watch, apply reads the empty map

	hash := []byte{0x7a}
	d.raise(100, hash)

	const carried int64 = 9_000
	id := d.next()
	require.NoError(t, d.apply(startTxWithTime(id, 100, hash, carried))) // empty map: no apply-time mismatch

	require.NoError(t, src.Seed(100, hash, 5_000)) // stored row 5000 disagrees with carried 9000

	// The deferred scan reads through the blocking wrapper, so it can be held
	// inside StoredAt while Close races it.
	wrap := newBlockingStoredAtSource(src)
	d.sm.headerTimes = wrap

	var warns atomic.Int32
	d.sm.SetStampTimeMismatchHook(func(string, uint64, []byte, int64, int64) {
		warns.Add(1)
	})

	scanDone := make(chan struct{})
	go func() {
		defer close(scanDone)
		d.sm.warnDeferredStampTimeMismatches()
	}()

	waitBlockedScans(t, wrap, 1)

	d.sm.Close()

	wrap.unblock()
	<-scanDone

	require.Zero(t, warns.Load(), "an in-flight scan must not emit a mismatch warning after Close")

	d.sm.stampMismatchMu.Lock()
	warned := d.sm.stampMismatchWarned
	d.sm.stampMismatchMu.Unlock()
	require.Nil(t, warned, "Close must leave the dedup map nil; the in-flight scan must not recreate it")
}
