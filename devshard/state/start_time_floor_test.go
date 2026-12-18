package state

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"common/chainoracle/blocks"
	"devshard/chainoracle/blocks/headertime"
	"devshard/types"
)

// startOnTimedFloor raises the floor to height 100 at floorAt, applies a start that copies it and is dated startAt, and returns the start's id.
func startOnTimedFloor(t *testing.T, d *floorDriver, floorAt, startAt time.Time) uint64 {
	t.Helper()
	hash := []byte{0xaa}
	d.raiseWithTime(100, hash, floorAt.UnixMilli())
	id := d.next()
	require.NoError(t, d.apply(startTxWithTime(id, 100, hash, startAt.UnixMilli())))
	return id
}

func startedAtMs(t *testing.T, d *floorDriver, id uint64) int64 {
	t.Helper()
	record, tracked := d.sm.GetInference(id)
	require.True(t, tracked)
	return record.StartedAtTimeMs
}

// Test flow:
//  1. Apply a start that copies the floor and is dated one hour before it.
//  2. Assert the record takes the floor's time.
//  3. Assert the refusal is not due and the proof window is open.
func TestAStartDatedBeforeItsFloorTakesTheFloorsTime(t *testing.T) {
	floorAt := time.Now()
	d := newVersionedFloorDriver(t, "v7", nil, 0)

	id := startOnTimedFloor(t, d, floorAt, floorAt.Add(-time.Hour))

	require.Equal(t, floorAt.UnixMilli(), startedAtMs(t, d, id))
	require.ErrorIs(t, d.sm.TimeoutDue(id, types.TimeoutReason_TIMEOUT_REASON_REFUSED), types.ErrTimeoutNotDue)
	require.False(t, d.sm.RefusalProofClosed(id), "a backdated start must not skip the executor call")
}

// Test flow:
//  1. Apply a start that copies the floor and is dated five seconds after it.
//  2. Assert the record keeps the start's own time.
func TestAStartDatedAfterItsFloorKeepsItsOwnTime(t *testing.T) {
	floorAt := time.Now()
	startAt := floorAt.Add(5 * time.Second)
	d := newVersionedFloorDriver(t, "v7", nil, 0)

	id := startOnTimedFloor(t, d, floorAt, startAt)

	require.Equal(t, startAt.UnixMilli(), startedAtMs(t, d, id))
}

// Test flow:
//  1. Build two replicas whose header maps disagree about the floor block's time, one of them holding no row.
//  2. Apply the same backdated start on both.
//  3. Assert both record the carried floor time.
func TestABackdatedStartIsRaisedTheSameOnEveryReplica(t *testing.T) {
	floorAt := time.Now()
	skewed := headertime.New()
	skewed.Observe(blocks.HashOnlyHeader(100, floorAt.Add(-2*time.Hour), "test-chain", []byte{0xaa}), headertime.OriginChain, true)
	for _, headers := range []HeaderTimeSource{skewed, headertime.New()} {
		d := newVersionedFloorDriver(t, "v7", headers, 0)

		id := startOnTimedFloor(t, d, floorAt, floorAt.Add(-time.Hour))

		require.Equal(t, floorAt.UnixMilli(), startedAtMs(t, d, id))
	}
}

const startTimeWarning = "start is not dated at the floor it copies"

// Test flow:
//  1. Apply a start that copies the floor and is dated before it, then one dated after it.
//  2. Assert each warns once with both signed times, the recorded time and where the floor time came from.
func TestAStartDatedAwayFromItsFloorIsWarnedWithBothTimes(t *testing.T) {
	floorAt := time.Now()
	for _, testCase := range []struct {
		name     string
		startAt  time.Time
		recorded time.Time
	}{
		{name: "earlier is raised to the floor", startAt: floorAt.Add(-time.Hour), recorded: floorAt},
		{name: "later is kept", startAt: floorAt.Add(time.Hour), recorded: floorAt.Add(time.Hour)},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			d := newVersionedFloorDriver(t, "v7", nil, 0)
			captured := captureLogs(t)

			id := startOnTimedFloor(t, d, floorAt, testCase.startAt)

			warnings := captured.warningsSaying(startTimeWarning)
			require.Len(t, warnings, 1)
			fields := warnings[0].fields
			require.Equal(t, id, fields["inference_id"])
			require.Equal(t, id, fields["nonce"])
			require.Equal(t, testCase.startAt.UnixMilli(), fields["start_time_ms"])
			require.Equal(t, floorAt.UnixMilli(), fields["floor_time_ms"])
			require.Equal(t, testCase.recorded.UnixMilli(), fields["recorded_time_ms"])
			point, known := d.sm.HeightSyncFloorPointAsOf(id)
			require.True(t, known)
			require.Equal(t, point.Nonce, fields["floor_nonce"])
			require.EqualValues(t, point.Author, fields["floor_author_slot"])
		})
	}
}

// Test flow:
//  1. Apply a start dated exactly at the floor it copies.
//  2. Assert nothing was warned.
func TestAStartDatedAtItsFloorIsNotWarned(t *testing.T) {
	floorAt := time.Now()
	d := newVersionedFloorDriver(t, "v7", nil, 0)
	captured := captureLogs(t)

	startOnTimedFloor(t, d, floorAt, floorAt)

	require.Empty(t, captured.warningsSaying(startTimeWarning))
}
