package state

import (
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"devshard/chainoracle/blocks/headertime"
	"devshard/types"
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
//
// Test flow:
//  1. Put an agreeing row at the shared height and start 100 inferences whose rows are present.
//  2. Start one more inference whose row is missing, so exactly one id is pending.
//  3. Run the scan and assert StoredAt was called only for the pending id plus the floor.
//  4. Fill the pending row with a disagreeing time, scan, assert one warn; scan again and assert the resolved id costs no StoredAt calls.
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
//
// Test flow:
//  1. Raise the floor while the header map is empty.
//  2. Apply a start carrying a stamp.
//  3. Assert no warn fired and the inference id is tracked as pending.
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
//
// Test flow:
//  1. Apply a start carried while the map lacks its row, so the id is pending.
//  2. Fill the row with a disagreeing time and run the scan.
//  3. Assert one warn fired and the id was removed from the pending set.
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
//
// Test flow:
//  1. Put a disagreeing row at the start height before applying.
//  2. Apply the start carrying a different time.
//  3. Assert the warn fired at apply and the id was not tracked.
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
//
// Test flow:
//  1. Set the map's retention floor above the start height.
//  2. Apply a start carried on a map miss below that floor.
//  3. Assert the id was not queued for the deferred scan.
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
//
// Test flow:
//  1. Apply a start carried on a map miss so the id is pending.
//  2. Delete the record from Inferences.
//  3. Run the scan and assert the pending id was cleaned.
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

// TestDeferredStampIDWaitsForEveryLegRow pins that a pending record with a
// present start row and a delayed confirm row stays pending until the confirm
// row arrives, then warns for it and resolves the id.
//
// Test flow:
//  1. Insert a record carrying both legs with its id tracked; the start row is present and agreeing, the confirm row missing.
//  2. Run the scan and assert no warn and the id stays pending.
//  3. Fill the confirm row with a disagreeing time and scan again.
//  4. Assert one confirm warn and the id resolved.
func TestDeferredStampIDWaitsForEveryLegRow(t *testing.T) {
	d, src := newHeaderTimeDriver(t)
	startHash := []byte{0x78}
	confirmHash := []byte{0x79}
	d.raise(100, startHash)
	const carried int64 = 9_000
	src.set(100, time.Duration(carried)*time.Millisecond) // start row present and agreeing

	id := d.next()
	d.sm.mu.Lock()
	d.sm.state.Inferences[id] = &types.InferenceRecord{
		StartedAtHeight:      100,
		StartedAtBlockHash:   startHash,
		StartedAtTimeMs:      carried,
		ConfirmedAtHeight:    101,
		ConfirmedAtBlockHash: confirmHash,
		ConfirmedAtTimeMs:    carried,
	}
	d.sm.deferredStampIDs = map[uint64]struct{}{id: {}}
	d.sm.mu.Unlock()

	var warns atomic.Int32
	d.sm.SetStampTimeMismatchHook(func(string, uint64, []byte, int64, int64) { warns.Add(1) })
	d.sm.warnDeferredStampTimeMismatches()
	require.Zero(t, warns.Load(), "a missing confirm row must not warn yet")
	require.True(t, deferredStampIDPending(d.sm, id), "the id must stay pending while the confirm row is missing")

	src.set(101, time.Duration(carried+1000)*time.Millisecond)
	d.sm.warnDeferredStampTimeMismatches()
	require.Equal(t, int32(1), warns.Load(), "the filled confirm row warns once")
	require.False(t, deferredStampIDPending(d.sm, id), "the id resolves once every leg row is present")
}

// TestDeferredStampIDConfirmLegQueuedThenWarns covers the apply order for a
// confirm: checkObservedStampTimeLocked queues the id before the record's
// confirm fields are filled, and the scan warns once the confirm row arrives.
func TestDeferredStampIDConfirmLegQueuedThenWarns(t *testing.T) {
	d, src := newHeaderTimeDriver(t)
	startHash := []byte{0x7a}
	confirmHash := []byte{0x7b}
	d.raise(100, startHash)
	const carried int64 = 9_000
	src.set(100, time.Duration(carried)*time.Millisecond)

	id := d.next()
	rec := &types.InferenceRecord{
		StartedAtHeight:    100,
		StartedAtBlockHash: startHash,
		StartedAtTimeMs:    carried,
	}
	d.sm.mu.Lock()
	d.sm.state.Inferences[id] = rec
	require.NoError(t, d.sm.checkObservedStampTimeLocked("confirm", 101, confirmHash, carried+1000, id))
	rec.ConfirmedAtHeight = 101
	rec.ConfirmedAtBlockHash = confirmHash
	rec.ConfirmedAtTimeMs = carried + 1000
	d.sm.mu.Unlock()
	require.True(t, deferredStampIDPending(d.sm, id), "the confirm map miss must queue the id")

	var warns atomic.Int32
	d.sm.SetStampTimeMismatchHook(func(string, uint64, []byte, int64, int64) { warns.Add(1) })
	d.sm.warnDeferredStampTimeMismatches()
	require.Zero(t, warns.Load(), "confirm row still missing: no warn")
	require.True(t, deferredStampIDPending(d.sm, id), "start row present must not resolve the confirm miss")

	src.set(101, time.Duration(carried)*time.Millisecond)
	d.sm.warnDeferredStampTimeMismatches()
	require.Equal(t, int32(1), warns.Load(), "arrived confirm row warns once")
	require.False(t, deferredStampIDPending(d.sm, id), "id resolves after the confirm row arrives")
}

// parkingStoredAtSource wraps a header map and parks the first StoredAt call
// at one height until released, so a test can hold a scan inside the map call
// while the main goroutine applies another leg of the same record.
type parkingStoredAtSource struct {
	*headerTimes
	parkHeight  uint64
	parked      chan struct{}
	release     chan struct{}
	parkOnce    sync.Once
	releaseOnce sync.Once
}

func (p *parkingStoredAtSource) StoredAt(height uint64) (headertime.Record, bool) {
	if height == p.parkHeight {
		p.parkOnce.Do(func() { close(p.parked) })
		<-p.release
	}
	return p.headerTimes.StoredAt(height)
}

// TestDeferredStampIDKeptWhenConfirmLegAppliedMidScan pins the mid-scan leg the
// resolution pass must not lose: a confirm leg applied while a scan is parked
// inside the start leg's StoredAt call joins the record after the scan
// snapshotted its targets, so a present start row must not resolve the id
// before the confirm row is checked.
//
// Test flow:
//  1. Carry a start stamp on a map miss so the id is tracked, swap in a map
//     that parks at the start height, and hold one scan inside StoredAt.
//  2. Apply the confirm leg on the main goroutine (map miss, record gains the
//     confirm stamp) while the parked scan holds no state lock.
//  3. Fill the start row with an agreeing time and let the scan finish.
//  4. Assert the id stays tracked, then fill the confirm row with a
//     disagreeing time and assert the delayed mismatch warns once and the id
//     resolves.
func TestDeferredStampIDKeptWhenConfirmLegAppliedMidScan(t *testing.T) {
	d, src := newHeaderTimeDriver(t)
	startHash := []byte{0x7e}
	confirmHash := []byte{0x7f}
	d.raise(100, startHash)
	const carried int64 = 9_000

	id := d.next()
	require.NoError(t, d.apply(startTxWithTime(id, 100, startHash, carried)))
	require.True(t, deferredStampIDPending(d.sm, id), "a start carried on a map miss must be tracked")

	park := &parkingStoredAtSource{headerTimes: src, parkHeight: 100, parked: make(chan struct{}), release: make(chan struct{})}
	d.sm.headerTimes = park

	var warns atomic.Int32
	d.sm.SetStampTimeMismatchHook(func(string, uint64, []byte, int64, int64) { warns.Add(1) })

	done := make(chan struct{})
	go func() {
		defer close(done)
		d.sm.warnDeferredStampTimeMismatches()
	}()
	select {
	case <-park.parked:
	case <-time.After(2 * time.Second):
		t.Fatal("the scan never reached the start leg's StoredAt call")
	}

	d.sm.mu.Lock()
	rec := d.sm.state.Inferences[id]
	require.NotNil(t, rec)
	require.NoError(t, d.sm.checkObservedStampTimeLocked("confirm", 101, confirmHash, carried+1000, id))
	rec.ConfirmedAtHeight = 101
	rec.ConfirmedAtBlockHash = confirmHash
	rec.ConfirmedAtTimeMs = carried + 1000
	d.sm.mu.Unlock()

	src.set(100, time.Duration(carried)*time.Millisecond)
	park.releaseOnce.Do(func() { close(park.release) })
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("the scan did not finish")
	}

	require.True(t, deferredStampIDPending(d.sm, id),
		"a confirm leg applied mid-scan must keep the id tracked until its row is checked")

	src.set(101, time.Duration(carried)*time.Millisecond)
	d.sm.warnDeferredStampTimeMismatches()
	require.Equal(t, int32(1), warns.Load(), "the delayed confirm mismatch warns once")
	require.False(t, deferredStampIDPending(d.sm, id), "the id resolves once the confirm row is checked")
}
