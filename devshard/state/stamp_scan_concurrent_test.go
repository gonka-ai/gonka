package state

import (
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"devshard/chainoracle/blocks/headertime"
)

// blockingStoredAtSource wraps a shared header-time source and blocks every
// StoredAt call until unblocked, so a test can hold several deferred stamp
// scans inside the map call while it checks that the state lock is free. Each
// call that reaches the park drops one token into entered.
type blockingStoredAtSource struct {
	*headertime.Source
	entered     chan struct{}
	release     chan struct{}
	releaseOnce sync.Once
}

func newBlockingStoredAtSource(src *headertime.Source) *blockingStoredAtSource {
	return &blockingStoredAtSource{
		Source:  src,
		entered: make(chan struct{}, 64),
		release: make(chan struct{}),
	}
}

func (b *blockingStoredAtSource) StoredAt(height uint64) (headertime.Record, bool) {
	select {
	case b.entered <- struct{}{}:
	default:
	}
	<-b.release
	return b.Source.StoredAt(height)
}

func (b *blockingStoredAtSource) unblock() {
	b.releaseOnce.Do(func() { close(b.release) })
}

// waitBlockedScans waits for want StoredAt calls to reach the park.
func waitBlockedScans(t *testing.T, b *blockingStoredAtSource, want int) {
	t.Helper()
	for i := 0; i < want; i++ {
		select {
		case <-b.entered:
		case <-time.After(2 * time.Second):
			t.Fatalf("only %d of %d parked StoredAt calls arrived", i, want)
		}
	}
}

// TestStampScanReleasesLockUnderConcurrentStores pins the deferred stamp-scan
// contract at N-session scale: several machines share one header map, and
// concurrent stores wake every machine's scan inline on the storing
// goroutines. Each scan must copy what it needs under RLock and release the
// state lock before the map call, so a writer taking sm.mu.Lock (such as
// PrepareInferenceFn's compose) is never blocked behind the map lookups.
//
// Test flow:
//  1. Build three machines sharing one header map, each with a carried start on an empty map, and swap in the blocking source.
//  2. Store the row from concurrent goroutines, which wake every machine's scan inline; hold the scans inside StoredAt.
//  3. Assert each machine's sm.mu can still be taken while its scan is parked.
//  4. Unblock the scans and assert every store succeeded.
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
