package state

import (
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"devshard/chainoracle/blocks/headertime"
)

// countingStoredAtReader wraps a header map and counts StoredAt calls so a test
// can assert the deferred scan touches only the pending ids plus the floor, not
// every live inference.
type countingStoredAtReader struct {
	*headerTimes
	n atomic.Int64
}

func (c *countingStoredAtReader) StoredAt(height uint64) (headertime.Record, bool) {
	c.n.Add(1)
	return c.headerTimes.StoredAt(height)
}

// TestDeferredScanStoredAtScalesWithPendingIdsNotLive pins the deferred scan's
// cost to the number of missed rows, not live records: a map of many live
// inferences whose start row was present at apply must not be walked on a later
// header store. One carried-but-missing start is the only record the scan
// touches (plus the floor), and once its row fills and it warns once, the next
// scan does no StoredAt for it.
func TestDeferredScanStoredAtScalesWithPendingIdsNotLive(t *testing.T) {
	d, src := newHeaderTimeDriver(t)
	counting := &countingStoredAtReader{headerTimes: src}
	d.sm.headerTimes = counting

	const carried int64 = 9_000
	hash := []byte{0x71}
	src.set(100, time.Duration(carried)*time.Millisecond) // present row agrees with the carried start
	d.raise(100, hash)

	// Many live records whose start at 100 agrees with the present row.
	for i := 0; i < 100; i++ {
		id := d.next()
		require.NoError(t, d.apply(startTxWithTime(id, 100, hash, carried)))
	}

	// One record whose start at 101 is carried while the map still lacks 101.
	hash2 := []byte{0x72}
	d.raise(101, hash2)
	pendingID := d.next()
	require.NoError(t, d.apply(startTxWithTime(pendingID, 101, hash2, carried)))

	counting.n.Store(0)
	d.sm.warnDeferredStampTimeMismatches()
	require.LessOrEqual(t, counting.n.Load(), int64(4),
		"scan must touch only the pending id (+ floor), not every live record")

	// Fill the pending row with a disagreeing time: the scan warns once and
	// resolves the id.
	var warns atomic.Int32
	d.sm.SetStampTimeMismatchHook(func(string, uint64, []byte, int64, int64) { warns.Add(1) })
	src.set(101, time.Duration(carried+1000)*time.Millisecond)
	counting.n.Store(0)
	d.sm.warnDeferredStampTimeMismatches()
	require.Equal(t, int32(1), warns.Load(), "the filled pending id warns once")

	counting.n.Store(0)
	d.sm.warnDeferredStampTimeMismatches()
	require.Equal(t, int64(0), counting.n.Load(), "a resolved id must not be re-checked")
}

// deferredStampIDPending reports whether id is still in the pending set,
// reading under sm.mu so the helper is safe under -race.
func deferredStampIDPending(sm *StateMachine, id uint64) bool {
	sm.mu.RLock()
	defer sm.mu.RUnlock()
	_, ok := sm.deferredStampIDs[id]
	return ok
}

// TestDeferredStampIDQueuedOnApplyMiss pins that a start carried while the map
// lacks its row is tracked for the deferred scan and does not warn at apply.
func TestDeferredStampIDQueuedOnApplyMiss(t *testing.T) {
	d, _ := newHeaderTimeDriver(t)
	hash := []byte{0x73}
	d.raise(100, hash) // floor at 100, map empty
	const carried int64 = 9_000

	var warns atomic.Int32
	d.sm.SetStampTimeMismatchHook(func(string, uint64, []byte, int64, int64) { warns.Add(1) })
	id := d.next()
	require.NoError(t, d.apply(startTxWithTime(id, 100, hash, carried)))
	require.Zero(t, warns.Load(), "a map miss at apply must not warn")
	require.True(t, deferredStampIDPending(d.sm, id), "a start carried on a map miss must be tracked")
}

// TestDeferredStampIDResolvedByFill pins that once the pending row fills and
// disagrees, the scan warns once and removes the id.
func TestDeferredStampIDResolvedByFill(t *testing.T) {
	d, src := newHeaderTimeDriver(t)
	hash := []byte{0x74}
	d.raise(100, hash)
	const carried int64 = 9_000
	id := d.next()
	require.NoError(t, d.apply(startTxWithTime(id, 100, hash, carried)))

	var warns atomic.Int32
	d.sm.SetStampTimeMismatchHook(func(string, uint64, []byte, int64, int64) { warns.Add(1) })
	src.set(100, time.Duration(carried+1000)*time.Millisecond) // disagreeing row
	d.sm.warnDeferredStampTimeMismatches()
	require.Equal(t, int32(1), warns.Load(), "the filled row warns once")
	require.False(t, deferredStampIDPending(d.sm, id), "the resolved id must be removed")
}

// TestDeferredStampIDNotTrackedWhenRowPresent pins that a row already present
// at apply keeps the immediate compare/warn and is not deferred.
func TestDeferredStampIDNotTrackedWhenRowPresent(t *testing.T) {
	d, src := newHeaderTimeDriver(t)
	hash := []byte{0x75}
	src.set(100, time.Duration(5000)*time.Millisecond)
	d.raise(100, hash)
	const carried int64 = 9_000

	var warns atomic.Int32
	d.sm.SetStampTimeMismatchHook(func(string, uint64, []byte, int64, int64) { warns.Add(1) })
	id := d.next()
	require.NoError(t, d.apply(startTxWithTime(id, 100, hash, carried)))
	require.Equal(t, int32(1), warns.Load(), "a disagreeing present row warns at apply")
	require.False(t, deferredStampIDPending(d.sm, id), "a row present at apply must not be tracked")
}

// TestDeferredStampIDBelowFloorNotQueued pins that a map miss below the header
// retention floor is not queued for the deferred scan.
func TestDeferredStampIDBelowFloorNotQueued(t *testing.T) {
	src := headertime.New()
	src.SetFloorHeight(60) // retention floor 60
	d := newFloorDriver(t)
	d.sm.SetHeaderTimes(src)
	hash := []byte{0x76}
	d.raiseWithTime(50, hash, 1_000)

	id := d.next()
	require.NoError(t, d.apply(startTxWithTime(id, 50, hash, 1_100)))
	require.False(t, deferredStampIDPending(d.sm, id), "a miss below the retention floor must not be queued")
}

// TestDeferredStampIDCleanedWhenRecordGone pins that a pending id whose record
// left Inferences (sealed/evicted) is cleaned up on the next scan.
func TestDeferredStampIDCleanedWhenRecordGone(t *testing.T) {
	d, _ := newHeaderTimeDriver(t)
	hash := []byte{0x77}
	d.raise(100, hash)
	const carried int64 = 9_000
	id := d.next()
	require.NoError(t, d.apply(startTxWithTime(id, 100, hash, carried))) // map miss -> pending
	require.True(t, deferredStampIDPending(d.sm, id))

	d.sm.mu.Lock()
	delete(d.sm.state.Inferences, id)
	d.sm.mu.Unlock()

	d.sm.warnDeferredStampTimeMismatches()
	require.False(t, deferredStampIDPending(d.sm, id), "a record gone from Inferences must be cleaned from the pending set")
}
