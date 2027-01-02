package state

import (
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// TestStampMismatchWarnsOncePerMapTime pins that a start carried while the map
// lacked its row warns once when the row fills, and is not re-checked (or
// re-warned) on later scans, even if the stored map time changes.
//
// Test flow:
//  1. Apply a start carried on a map miss so the id is pending.
//  2. Fill the row with a disagreeing time and scan; assert one warn.
//  3. Change the stored map time and scan again; assert the resolved id is not re-warned.
//  4. Scan a third time on the same map time; assert the dedup holds.
func TestStampMismatchWarnsOncePerMapTime(t *testing.T) {
	d, src := newHeaderTimeDriver(t)
	hash := []byte{0x75}
	d.raise(100, hash) // floor at 100 with no carried floor time

	const carried int64 = 9_000
	id := d.next()
	require.NoError(t, d.apply(startTxWithTime(id, 100, hash, carried))) // map empty: no apply-time mismatch, id pending

	var warns atomic.Int32
	d.sm.SetStampTimeMismatchHook(func(string, uint64, []byte, int64, int64) {
		warns.Add(1)
	})

	src.set(100, 5*time.Second) // stored map row 5000 disagrees with carried 9000
	d.sm.warnDeferredStampTimeMismatches()
	require.Equal(t, int32(1), warns.Load(), "the pending id's first fill warns once")

	src.set(100, 6*time.Second) // same height/hash, new map time 6000
	d.sm.warnDeferredStampTimeMismatches()
	require.Equal(t, int32(1), warns.Load(), "a resolved id is not re-checked on a later map-time change")

	d.sm.warnDeferredStampTimeMismatches()
	require.Equal(t, int32(1), warns.Load(), "a repeated scan of the same map time must stay deduped")
}

// TestConcurrentApplyAndScanDedupToOneWarn runs the apply-path emit (under
// sm.mu) and the deferred-scan emit (without sm.mu) against one physical
// mismatch key at the same time, asserting that the two paths collapse to one
// warning and that the shared dedup map has no data race.
//
// Test flow:
//  1. Apply a start carried on a map miss and store a disagreeing row.
//  2. Run 200 pairs of apply-path emits (under sm.mu) and deferred scans concurrently.
//  3. Assert the two emit paths collapsed to one warning without a data race.
func TestConcurrentApplyAndScanDedupToOneWarn(t *testing.T) {
	d, src := newHeaderTimeDriver(t)
	hash := []byte{0x76}
	d.raise(100, hash) // floor at 100 with no carried floor time

	const carried int64 = 9_000
	id := d.next()
	require.NoError(t, d.apply(startTxWithTime(id, 100, hash, carried))) // record in Inferences, map empty: no apply warn

	src.set(100, 5*time.Second) // stored map row 5000 disagrees with carried 9000

	var warns atomic.Int32
	d.sm.SetStampTimeMismatchHook(func(string, uint64, []byte, int64, int64) {
		warns.Add(1)
	})

	var wg sync.WaitGroup
	const iters = 200
	for i := 0; i < iters; i++ {
		wg.Add(2)
		go func() {
			defer wg.Done()
			// Apply-path emit: checkObservedStampTimeLocked runs under sm.mu.
			d.sm.mu.Lock()
			_ = d.sm.checkObservedStampTimeLocked("start", 100, hash, carried, id)
			d.sm.mu.Unlock()
		}()
		go func() {
			defer wg.Done()
			// Scanner emit: warnDeferredStampTimeMismatches releases sm.mu
			// before warning, so it contends with the apply path only on the
			// dedup map.
			d.sm.warnDeferredStampTimeMismatches()
		}()
	}
	wg.Wait()

	require.Equal(t, int32(1), warns.Load(), "apply and scan of one physical mismatch must collapse to one warning")
}
