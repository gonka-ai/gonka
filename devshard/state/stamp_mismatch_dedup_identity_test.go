package state

import (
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
//
// Test flow:
//  1. Start two inferences at the same block with the same carried time while the map lacks the row.
//  2. Seed the row with a disagreeing time.
//  3. Assert both inferences warn independently through the hook.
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

	warns := make(chan struct{}, 2)
	d.sm.SetStampTimeMismatchHook(func(string, uint64, []byte, int64, int64) {
		select {
		case warns <- struct{}{}:
		default:
		}
	})
	require.NoError(t, src.Seed(100, hash, 5_000))
	for i := 0; i < 2; i++ {
		select {
		case <-warns:
		case <-time.After(2 * time.Second):
			t.Fatalf("only %d of 2 inference mismatches warned", i)
		}
	}
}
