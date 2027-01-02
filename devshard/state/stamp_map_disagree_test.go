package state

import (
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"

	"devshard/chainoracle/blocks/headertime"
	"devshard/heightsync"
	"devshard/types"
)

// mapRowReader is a storedHeaderReader whose one StoredAt answer is fixed by a
// test, so a corpus row can be served from sm.headerTimes. HeaderTimeMs exists
// only to satisfy HeaderTimeSource, the type of StateMachine.headerTimes; the
// warning paths never call it. The scanner/apply call site takes the row and
// the found flag directly instead of reading a map.
type mapRowReader struct {
	row   headertime.Record
	found bool
}

func (r mapRowReader) StoredAt(uint64) (headertime.Record, bool) {
	return r.row, r.found
}

func (r mapRowReader) HeaderTimeMs(uint64, []byte) (int64, error) {
	return 0, types.ErrHeaderPending
}

// mapDisagreeCase is one row of the shared map-disagree corpus: what StoredAt
// returns (found, row time/hash) and the carried stamp (hash, time), plus the
// expected warn/no-warn classification. A miss is modelled as an unfound zero
// row, which the shared predicate also classifies as no-warn.
type mapDisagreeCase struct {
	name      string
	found     bool
	mapHash   []byte
	mapMs     int64
	stampHash []byte
	stampMs   int64
	wantWarn  bool
}

func mapDisagreeCases() []mapDisagreeCase {
	h1 := []byte{0x01}
	h2 := []byte{0x02}
	return []mapDisagreeCase{
		{name: "miss", found: false, mapHash: nil, mapMs: 0, stampHash: h1, stampMs: 9_000, wantWarn: false},
		{name: "zero map time", found: true, mapHash: h1, mapMs: 0, stampHash: h1, stampMs: 9_000, wantWarn: false},
		{name: "both hashes differ", found: true, mapHash: h1, mapMs: 5_000, stampHash: h2, stampMs: 9_000, wantWarn: false},
		{name: "carried hash empty", found: true, mapHash: h1, mapMs: 5_000, stampHash: nil, stampMs: 9_000, wantWarn: true},
		{name: "map hash empty", found: true, mapHash: nil, mapMs: 5_000, stampHash: h1, stampMs: 9_000, wantWarn: true},
		{name: "both hashes empty", found: true, mapHash: nil, mapMs: 5_000, stampHash: nil, stampMs: 9_000, wantWarn: true},
		{name: "hashes equal, time differs", found: true, mapHash: h1, mapMs: 5_000, stampHash: h1, stampMs: 9_000, wantWarn: true},
		{name: "hashes equal, time equal", found: true, mapHash: h1, mapMs: 5_000, stampHash: h1, stampMs: 5_000, wantWarn: false},
		{name: "both hashes empty, time equal", found: true, mapHash: nil, mapMs: 5_000, stampHash: nil, stampMs: 5_000, wantWarn: false},
		{name: "carried hash empty, time equal", found: true, mapHash: h1, mapMs: 5_000, stampHash: nil, stampMs: 5_000, wantWarn: false},
		{name: "both hashes differ, time equal", found: true, mapHash: h1, mapMs: 5_000, stampHash: h2, stampMs: 5_000, wantWarn: false},
	}
}

// TestMapRowDisagrees pins the shared predicate's classification of the whole
// corpus directly, independent of either warning call site.
//
// Test flow:
//  1. Build the shared map-disagree corpus (miss, zero time, hash pairs, equal and differing times).
//  2. Classify each row directly with mapRowDisagrees.
//  3. Assert the warn/no-warn verdict of every row.
func TestMapRowDisagrees(t *testing.T) {
	for _, c := range mapDisagreeCases() {
		c := c
		t.Run(c.name, func(t *testing.T) {
			row := headertime.Record{TimeMs: c.mapMs, Hash: c.mapHash}
			require.Equal(t, c.wantWarn, mapRowDisagrees(row, c.stampHash, c.stampMs))
		})
	}
}

// TestWarnStampVersusMapSharesDisagreePredicate feeds the shared corpus through
// the scanner/apply call site (warnStampVersusMap) and asserts its warn/no-warn
// decision matches the shared predicate. If the call site ever re-implements
// the comparison independently and drifts, a row here changes classification
// and the test fails.
//
// Test flow:
//  1. Feed every corpus row (row and found flag) through warnStampVersusMap with a counting hook.
//  2. Assert the warn count matches the shared predicate's classification.
func TestWarnStampVersusMapSharesDisagreePredicate(t *testing.T) {
	sm, _ := newTestSM(t, fourHosts(t), 1_000_000)
	for i, c := range mapDisagreeCases() {
		c := c
		i := i
		t.Run(c.name, func(t *testing.T) {
			var warns atomic.Int32
			hook := func(string, uint64, []byte, int64, int64) { warns.Add(1) }
			src := mapRowReader{row: headertime.Record{TimeMs: c.mapMs, Hash: c.mapHash}, found: c.found}
			sm.warnStampVersusMap(src.row, src.found, "start", uint64(i+1), c.stampHash, c.stampMs, "escrow-1", hook, 0)
			require.Equal(t, wantWarnCount(c.wantWarn), warns.Load())
		})
	}
}

// TestWarnFloorTimeAgainstMapSharesDisagreePredicate feeds the same corpus
// through the floor-read call site (warnFloorTimeAgainstMapLocked) and asserts
// its warn/no-warn decision matches the shared predicate. The floor site uses a
// distinct message and emit path (L1), but its classification must stay
// identical to the scanner/apply site.
//
// Test flow:
//  1. Serve each corpus row from sm.headerTimes through mapRowReader.
//  2. Call warnFloorTimeAgainstMapLocked with a floor point carrying the row's stamp.
//  3. Assert the floor site's classification stays identical to the scanner/apply site.
func TestWarnFloorTimeAgainstMapSharesDisagreePredicate(t *testing.T) {
	sm, _ := newTestSM(t, fourHosts(t), 1_000_000)
	for i, c := range mapDisagreeCases() {
		c := c
		i := i
		t.Run(c.name, func(t *testing.T) {
			var warns atomic.Int32
			sm.SetStampTimeMismatchHook(func(string, uint64, []byte, int64, int64) { warns.Add(1) })
			sm.headerTimes = mapRowReader{row: headertime.Record{TimeMs: c.mapMs, Hash: c.mapHash}, found: c.found}
			p := heightsync.FloorPoint{Height: uint64(i + 1), Hash: c.stampHash, TimeMs: c.stampMs}
			sm.warnFloorTimeAgainstMapLocked(p)
			require.Equal(t, wantWarnCount(c.wantWarn), warns.Load())
		})
	}
}

func wantWarnCount(want bool) int32 {
	if want {
		return 1
	}
	return 0
}
