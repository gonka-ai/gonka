package state

import (
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// TestStampMismatchWarnsOncePerMapTime pins that a permanent stamp-time
// disagreement is warned once per distinct map time: changing the stored map
// time for the same height/hash is a new mismatch key and warns again, while a
// repeated scan of the same map time stays deduped.
func TestStampMismatchWarnsOncePerMapTime(t *testing.T) {
	d, src := newHeaderTimeDriver(t)
	hash := []byte{0x75}
	d.raise(100, hash) // floor at 100 with no carried floor time

	const carried int64 = 9_000
	id := d.next()
	require.NoError(t, d.apply(startTxWithTime(id, 100, hash, carried))) // map empty: no apply-time mismatch

	var warns atomic.Int32
	d.sm.SetStampTimeMismatchHook(func(string, uint64, []byte, int64, int64) {
		warns.Add(1)
	})

	src.set(100, 5*time.Second) // stored map row 5000 disagrees with carried 9000
	d.sm.warnDeferredStampTimeMismatches()
	require.Equal(t, int32(1), warns.Load(), "one map disagreement warns once")

	src.set(100, 6*time.Second) // same height/hash, new map time 6000
	d.sm.warnDeferredStampTimeMismatches()
	require.Equal(t, int32(2), warns.Load(), "a new map time is a new mismatch and warns again")

	d.sm.warnDeferredStampTimeMismatches()
	require.Equal(t, int32(2), warns.Load(), "a repeated scan of the same map time must stay deduped")
}

// TestConcurrentApplyAndScanDedupToOneWarn runs the apply-path emit (under
// sm.mu) and the deferred-scan emit (without sm.mu) against one physical
// mismatch key at the same time, asserting that the two paths collapse to one
// warning and that the shared dedup map has no data race.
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
