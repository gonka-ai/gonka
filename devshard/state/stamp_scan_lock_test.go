package state

import (
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"devshard/chainoracle/blocks/headertime"
)

// blockingHeaderTimes blocks inside StoredAt so a test can observe whether the
// caller still holds sm.mu while it asks the header map for a row.
type blockingHeaderTimes struct {
	*headerTimes
	entered chan struct{}
	release chan struct{}
	once    sync.Once
}

func newBlockingHeaderTimes() *blockingHeaderTimes {
	return &blockingHeaderTimes{
		headerTimes: newHeaderTimes(),
		entered:     make(chan struct{}),
		release:     make(chan struct{}),
	}
}

func (b *blockingHeaderTimes) StoredAt(height uint64) (headertime.Record, bool) {
	b.once.Do(func() { close(b.entered) })
	<-b.release
	return b.headerTimes.StoredAt(height)
}

// TestWarnDeferredStampScanReleasesStateLockDuringMapCalls pins the V7 fix:
// the deferred stamp scan must copy what it needs under RLock and release the
// state lock before calling StoredAt, so a writer taking sm.mu.Lock (such as
// PrepareInferenceFn's compose) is not blocked behind the map calls.
func TestWarnDeferredStampScanReleasesStateLockDuringMapCalls(t *testing.T) {
	d := newFloorDriver(t)
	d.sm.SetHeaderTimes(headertime.New())
	hash := []byte{0x61}
	d.raiseWithTime(100, hash, 1_000)
	id := d.next()
	require.NoError(t, d.apply(startTxWithTime(id, 100, hash, 1_000)))

	src := newBlockingHeaderTimes()
	d.sm.SetHeaderTimes(src)

	done := make(chan struct{})
	go func() {
		defer close(done)
		d.sm.warnDeferredStampTimeMismatches()
	}()

	select {
	case <-src.entered:
	case <-time.After(2 * time.Second):
		t.Fatal("scanner never called StoredAt")
	}

	locked := make(chan struct{})
	go func() {
		d.sm.mu.Lock()
		close(locked)
		d.sm.mu.Unlock()
	}()
	select {
	case <-locked:
	case <-time.After(2 * time.Second):
		close(src.release)
		t.Fatal("sm.mu.Lock blocked while the stamp scan was inside StoredAt; the scanner must release RLock before map calls")
	}
	close(src.release)
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("scanner did not finish after StoredAt released")
	}
}

// TestDeferredStampMismatchWarnsOnce pins that one permanent mismatch is
// reported once, not again on every later scan.
func TestDeferredStampMismatchWarnsOnce(t *testing.T) {
	src := headertime.New()
	d := newFloorDriver(t)
	d.sm.SetHeaderTimes(src)
	hash := []byte{0x62}
	d.raise(100, hash)
	const carried int64 = 7_000
	id := d.next()
	require.NoError(t, d.apply(startTxWithTime(id, 100, hash, carried)))

	var warns atomic.Int32
	d.sm.SetStampTimeMismatchHook(func(leg string, _ uint64, _ []byte, stampMs, mapMs int64) {
		warns.Add(1)
		require.Equal(t, carried, stampMs)
		require.Equal(t, int64(9_000), mapMs)
	})
	require.NoError(t, src.Seed(100, hash, 9_000))
	require.Eventually(t, func() bool { return warns.Load() == 1 }, 2*time.Second, time.Millisecond, "deferred map disagree warns once")
	d.sm.warnDeferredStampTimeMismatches()
	require.Equal(t, int32(1), warns.Load(), "a repeated scan must not log the same permanent mismatch again")
}

// TestStateMachineCloseCancelsStampWatch pins that a closed machine stops
// scanning on later header stores instead of leaking its listener on the
// shared header map.
func TestStateMachineCloseCancelsStampWatch(t *testing.T) {
	src := headertime.New()
	d := newFloorDriver(t)
	d.sm.SetHeaderTimes(src)
	hash := []byte{0x63}
	d.raise(100, hash)
	id := d.next()
	require.NoError(t, d.apply(startTxWithTime(id, 100, hash, 7_000)))

	var warns atomic.Int32
	d.sm.SetStampTimeMismatchHook(func(string, uint64, []byte, int64, int64) {
		warns.Add(1)
	})

	d.sm.Close()
	d.sm.Close() // idempotent
	require.NoError(t, src.Seed(100, hash, 9_000))
	require.Zero(t, warns.Load(), "a closed machine must not scan on later header stores")
}

// TestStampScanRunsOffHeaderStore pins that a header store only schedules the
// deferred scan; the store returns without waiting for StoredAt, and the scan
// runs on its own goroutine and still emits its warning.
func TestStampScanRunsOffHeaderStore(t *testing.T) {
	src := headertime.New()
	d := newFloorDriver(t)
	d.sm.SetHeaderTimes(src)
	hash := []byte{0x70}
	d.raiseWithTime(100, hash, 5_000)
	id := d.next()
	require.NoError(t, d.apply(startTxWithTime(id, 100, hash, 9_000)))

	wrap := newBlockingStoredAtSource(src)
	d.sm.SetHeaderTimes(wrap)
	var warns atomic.Int32
	d.sm.SetStampTimeMismatchHook(func(string, uint64, []byte, int64, int64) {
		warns.Add(1)
	})

	done := make(chan error, 1)
	go func() { done <- src.Seed(100, hash, 5_000) }()
	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(time.Second):
		t.Fatal("header store blocked on the deferred stamp scan")
	}

	waitBlockedScans(t, wrap, 1)
	wrap.unblock()
	require.Eventually(t, func() bool { return warns.Load() == 1 }, 2*time.Second, time.Millisecond,
		"background stamp scan must emit its warning")
}
