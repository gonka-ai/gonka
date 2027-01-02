package state

import (
	"testing"

	"github.com/stretchr/testify/require"

	"devshard/chainoracle/blocks/headertime"
)

// seedMismatchWarnedKey raises a floor at height 100 with a carried time of
// 5000, applies a start that carries 9000 against the stored map time of 5000,
// and runs one deferred scan so the mismatch is recorded in the dedup map. It
// returns the driver and the header source.
func seedMismatchWarnedKey(t *testing.T) (*floorDriver, *headertime.Source) {
	t.Helper()
	src := headertime.New()
	require.NoError(t, src.Seed(100, []byte{0x75}, 5_000))
	d := newFloorDriver(t)
	d.sm.SetHeaderTimes(src)
	hash := []byte{0x75}
	d.raiseWithTime(100, hash, 5_000)
	id := d.next()
	require.NoError(t, d.apply(startTxWithTime(id, 100, hash, 9_000)))
	d.sm.SetStampTimeMismatchHook(func(string, uint64, []byte, int64, int64) {})
	d.sm.warnDeferredStampTimeMismatches()
	d.sm.stampMismatchMu.Lock()
	n := len(d.sm.stampMismatchWarned)
	d.sm.stampMismatchMu.Unlock()
	require.NotZero(t, n, "setup must insert a mismatch warning key")
	return d, src
}

// TestStampMismatchWarnedPrunedBelowFloor pins that a mismatch dedup key whose
// height has dropped below the header retention floor is removed, so the map
// stays bounded to the live retention window.
func TestStampMismatchWarnedPrunedBelowFloor(t *testing.T) {
	d, src := seedMismatchWarnedKey(t)
	src.SetFloorHeight(101)
	d.sm.warnDeferredStampTimeMismatches()
	d.sm.stampMismatchMu.Lock()
	n := len(d.sm.stampMismatchWarned)
	d.sm.stampMismatchMu.Unlock()
	require.Zero(t, n, "mismatch dedup map must be pruned below the header floor")
}

// TestStampMismatchWarnedClearedOnClose pins that closing the state machine
// releases every retained mismatch dedup key.
func TestStampMismatchWarnedClearedOnClose(t *testing.T) {
	d, _ := seedMismatchWarnedKey(t)
	d.sm.Close()
	d.sm.stampMismatchMu.Lock()
	n := len(d.sm.stampMismatchWarned)
	d.sm.stampMismatchMu.Unlock()
	require.Zero(t, n, "Close must clear the mismatch dedup map")
}

// TestStampMismatchWarnedKeptWithinFloor pins that a mismatch whose height is
// still at or above the retention floor is not pruned, so a repeat of the same
// mismatch inside the window still warns once.
func TestStampMismatchWarnedKeptWithinFloor(t *testing.T) {
	d, src := seedMismatchWarnedKey(t)
	src.SetFloorHeight(100)
	d.sm.warnDeferredStampTimeMismatches()
	d.sm.stampMismatchMu.Lock()
	n := len(d.sm.stampMismatchWarned)
	d.sm.stampMismatchMu.Unlock()
	require.NotZero(t, n, "a mismatch at the retention floor must not be pruned")
}
