package state

import (
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"devshard/chainoracle/blocks/headertime"
)

// blockingStoredAtSource wraps a shared header-time source and blocks every
// StoredAt call until unblocked, so a test can hold several deferred stamp
// scans inside the map call while it checks that the state lock is free.
type blockingStoredAtSource struct {
	*headertime.Source
	blocked     atomic.Int32 // scans currently inside StoredAt
	entered     chan struct{}
	release     chan struct{}
	once        sync.Once
	releaseOnce sync.Once
}

func newBlockingStoredAtSource(src *headertime.Source) *blockingStoredAtSource {
	return &blockingStoredAtSource{
		Source:  src,
		entered: make(chan struct{}),
		release: make(chan struct{}),
	}
}

func (b *blockingStoredAtSource) StoredAt(height uint64) (headertime.Record, bool) {
	b.once.Do(func() { close(b.entered) })
	b.blocked.Add(1)
	defer b.blocked.Add(-1)
	<-b.release
	return b.Source.StoredAt(height)
}

func (b *blockingStoredAtSource) unblock() {
	b.releaseOnce.Do(func() { close(b.release) })
}

func waitBlockedScans(t *testing.T, b *blockingStoredAtSource, want int32) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for b.blocked.Load() < want {
		if time.Now().After(deadline) {
			t.Fatalf("only %d of %d deferred scans reached StoredAt", b.blocked.Load(), want)
		}
		time.Sleep(time.Millisecond)
	}
}

// TestStampScanReleasesLockUnderConcurrentStores pins the deferred stamp-scan
// contract at N-session scale: several machines share one header map, and
// concurrent stores wake every machine's scan inline on the storing
// goroutines. Each scan must copy what it needs under RLock and release the
// state lock before the map call, so a writer taking sm.mu.Lock (such as
// PrepareInferenceFn's compose) is never blocked behind the map lookups.
func TestStampScanReleasesLockUnderConcurrentStores(t *testing.T) {
	src := headertime.New()
	wrap := newBlockingStoredAtSource(src)

	const machines = 3
	hash := []byte{0x71}
	drivers := make([]*floorDriver, machines)
	for i := 0; i < machines; i++ {
		d := newFloorDriver(t)
		d.sm.SetHeaderTimes(src) // apply phase reads the real map (never blocks)
		d.raiseWithTime(100, hash, 1_000)
		id := d.next()
		require.NoError(t, d.apply(startTxWithTime(id, 100, hash, 1_000)))
		d.sm.SetHeaderTimes(wrap) // scan phase blocks inside StoredAt
		drivers[i] = d
	}

	var wg sync.WaitGroup
	storeErrs := make([]error, machines)
	for i := 0; i < machines; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			storeErrs[i] = src.Seed(100, hash, 9_000)
		}(i)
	}
	t.Cleanup(func() {
		wrap.unblock()
		wg.Wait()
		for _, d := range drivers {
			d.sm.Close()
		}
	})

	// Hold every machine's scan inside StoredAt before checking the writers.
	waitBlockedScans(t, wrap, machines)

	for i, d := range drivers {
		locked := make(chan struct{})
		go func(sm *StateMachine) {
			sm.mu.Lock()
			close(locked)
			sm.mu.Unlock()
		}(d.sm)
		select {
		case <-locked:
		case <-time.After(2 * time.Second):
			t.Fatalf("machine %d: sm.mu.Lock blocked while a deferred scan was inside StoredAt", i)
		}
	}

	wrap.unblock()
	wg.Wait()
	for i, err := range storeErrs {
		require.NoErrorf(t, err, "store %d", i)
	}
}
