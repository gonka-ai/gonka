package state

import (
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"

	"devshard/chainoracle/blocks/headertime"
)

// TestApplyAndDeferredMismatchWarnOnce pins that an apply-time mismatch and the
// same mismatch found by the later deferred scan collapse to one warning: the
// apply leg "start" and the scanner leg "started_at:<id>" describe one physical
// mismatch and must not both fire the hook.
//
// Test flow:
//  1. Store a disagreeing row before the start, so the apply path warns immediately.
//  2. Apply the start carrying a different time and assert one warn.
//  3. Run the deferred scan and assert the same physical mismatch does not warn again.
func TestApplyAndDeferredMismatchWarnOnce(t *testing.T) {
	src := headertime.New()
	require.NoError(t, src.Seed(100, []byte{0x73}, 5_000))
	d := newFloorDriver(t)
	d.sm.SetHeaderTimes(src)
	hash := []byte{0x73}
	d.raiseWithTime(100, hash, 5_000)
	const carried int64 = 9_000
	id := d.next()

	var warns atomic.Int32
	d.sm.SetStampTimeMismatchHook(func(string, uint64, []byte, int64, int64) {
		warns.Add(1)
	})
	require.NoError(t, d.apply(startTxWithTime(id, 100, hash, carried)))
	require.Equal(t, int32(1), warns.Load(), "apply keeps a carried time that disagrees with the map")
	d.sm.warnDeferredStampTimeMismatches()
	require.Equal(t, int32(1), warns.Load(), "the deferred scan must not warn the same mismatch again")
}
