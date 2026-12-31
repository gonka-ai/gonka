package state

import (
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"devshard/chainoracle/blocks/headertime"
)

// TestTwoSameBlockInferencesWarnIndependently pins that two distinct
// inferences which start at the same block (height, hash) with the same
// carried stamp time each produce their own mismatch warning when the later
// map fill disagrees. The dedup key must carry the record identity, so the
// two records never collapse into a single warning.
func TestTwoSameBlockInferencesWarnIndependently(t *testing.T) {
	d := newFloorDriver(t)
	src := headertime.New()
	d.sm.SetHeaderTimes(src)
	hash := []byte{0x76}
	d.raiseWithTime(100, hash, 5_000)

	id1 := d.next()
	require.NoError(t, d.apply(startTxWithTime(id1, 100, hash, 9_000)))
	id2 := d.next()
	require.NoError(t, d.apply(startTxWithTime(id2, 100, hash, 9_000)))

	var warns atomic.Int32
	d.sm.SetStampTimeMismatchHook(func(string, uint64, []byte, int64, int64) { warns.Add(1) })
	require.NoError(t, src.Seed(100, hash, 5_000))
	require.Eventually(t, func() bool { return warns.Load() == 2 }, 2*time.Second, time.Millisecond, "each inference mismatch must warn once")
}
