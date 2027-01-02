package state

import (
	"sync"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"

	"devshard/chainoracle/blocks/headertime"
	"devshard/types"
)

// countingWatchSource records how many deferred stamp-scan watchers are
// registered on it, so a test can assert a closed machine holds none.
type countingWatchSource struct {
	mu        sync.Mutex
	listeners int
}

func (c *countingWatchSource) HeaderTimeMs(uint64, []byte) (int64, error) {
	return 0, types.ErrHeaderPending
}

func (c *countingWatchSource) Watch(func()) func() {
	c.mu.Lock()
	c.listeners++
	c.mu.Unlock()
	var once sync.Once
	return func() {
		once.Do(func() {
			c.mu.Lock()
			c.listeners--
			c.mu.Unlock()
		})
	}
}

func (c *countingWatchSource) listenerCount() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.listeners
}

// TestStampWatchClosedMachineStaysClosed pins that a machine closed once stays
// closed: a later SetHeaderTimes must not re-register the deferred stamp-scan
// watch, so a disagreeing header store after Close does not warn again.
//
// Test flow:
//  1. Arm the watch on one map and close the machine.
//  2. Arm SetHeaderTimes on a second map and apply a carried start on a miss.
//  3. Seed a disagreeing row and assert the closed machine does not warn.
func TestStampWatchClosedMachineStaysClosed(t *testing.T) {
	d := newFloorDriver(t)
	src1 := headertime.New()
	d.sm.SetHeaderTimes(src1)
	d.sm.Close()

	src2 := headertime.New()
	d.sm.SetHeaderTimes(src2)
	hash := []byte{0x74}
	d.raise(100, hash)
	id := d.next()
	require.NoError(t, d.apply(startTxWithTime(id, 100, hash, 7_000)))

	var warns atomic.Int32
	d.sm.SetStampTimeMismatchHook(func(string, uint64, []byte, int64, int64) {
		warns.Add(1)
	})
	require.NoError(t, src2.Seed(100, hash, 9_000))
	require.Zero(t, warns.Load(), "a closed machine must stay closed after SetHeaderTimes")
}

// TestStampWatchCloseConcurrentSetHeaderTimesStaysClosed races Close against
// SetHeaderTimes and asserts the watch is never left registered, whichever
// order the two land in.
//
// Test flow:
//  1. Arm the counting watch source on a fresh machine.
//  2. Race Close against SetHeaderTimes fifty times.
//  3. Assert no watch listener was ever left registered.
func TestStampWatchCloseConcurrentSetHeaderTimesStaysClosed(t *testing.T) {
	for i := 0; i < 50; i++ {
		d := newFloorDriver(t)
		src := &countingWatchSource{}
		d.sm.SetHeaderTimes(src)

		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			d.sm.Close()
		}()
		go func() {
			defer wg.Done()
			d.sm.SetHeaderTimes(src)
		}()
		wg.Wait()

		require.Zero(t, src.listenerCount(), "a closed machine must not retain a watch listener")
	}
}
