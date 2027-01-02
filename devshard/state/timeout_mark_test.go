package state

import (
	"math"
	"math/big"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"devshard/heightsync"
	"devshard/internal/testutil"
	"devshard/signing"
	"devshard/types"
)

const (
	blockTimeNowMs     = int64(10 * 24 * time.Hour / time.Millisecond)
	floorHeightForTest = uint64(100)
)

type fixedBlockTime int64

func (f fixedBlockTime) HeaderTimeMs(uint64, []byte) (int64, error) { return int64(f), nil }

func newMachineAtBlockTime(tb testing.TB, nowMs int64, records map[uint64]*types.InferenceRecord) *StateMachine {
	tb.Helper()
	hosts := []*signing.Secp256k1Signer{testutil.MustGenerateKey(tb), testutil.MustGenerateKey(tb)}
	user := testutil.MustGenerateKey(tb)
	group := testutil.MakeGroup(hosts)
	configuration := testutil.DefaultConfig(len(hosts))
	store := testutil.MustMemoryStore(tb, "escrow-1", user.Address(), configuration, group, 1_000_000)
	machine, err := NewStateMachine("escrow-1", configuration, group, 1_000_000, user.Address(), signing.NewSecp256k1Verifier(), store)
	require.NoError(tb, err)
	machine.headerTimes = fixedBlockTime(nowMs)
	machine.mu.Lock()
	machine.heightSyncFloor.Observe(0, []heightsync.FloorClaim{{Signer: 1, Height: floorHeightForTest, Hash: []byte{0x01}, TimeMs: nowMs}})
	for id, record := range records {
		machine.state.Inferences[id] = record
	}
	machine.mu.Unlock()
	return machine
}

func startedConfirmedAt(confirmedAtTimeMs int64) *types.InferenceRecord {
	return &types.InferenceRecord{Status: types.StatusStarted, ConfirmedAtTimeMs: confirmedAtTimeMs}
}

// Test flow:
//  1. Compute the execution and refusal marks of a started and a pending record.
//  2. Put the floor one millisecond before each mark, then on it.
//  3. Assert TimeoutDue refuses the vote before the mark and accepts it on the mark.
func TestTimeoutMarkIsWhereTimeoutDueOpens(t *testing.T) {
	anchor := blockTimeNowMs - time.Hour.Milliseconds()
	records := map[uint64]*types.InferenceRecord{
		1: {Status: types.StatusStarted, ConfirmedAtTimeMs: anchor},
		2: {Status: types.StatusPending, StartedAtTimeMs: anchor},
	}
	config := newMachineAtBlockTime(t, blockTimeNowMs, nil).Config()
	cases := []struct {
		id     uint64
		reason types.TimeoutReason
	}{
		{1, types.TimeoutReason_TIMEOUT_REASON_EXECUTION},
		{2, types.TimeoutReason_TIMEOUT_REASON_REFUSED},
	}
	for _, c := range cases {
		mark, err := TimeoutMarkMs(records[c.id], config, c.reason)
		require.NoError(t, err)

		early := newMachineAtBlockTime(t, mark-1, records)
		require.ErrorIs(t, early.TimeoutDue(c.id, c.reason), types.ErrTimeoutNotDue, "one millisecond before the mark")

		onMark := newMachineAtBlockTime(t, mark, records)
		require.NoError(t, onMark.TimeoutDue(c.id, c.reason), "on the mark")
	}
}

// Test flow:
//  1. Build started records on both sides of their marks at a known block time.
//  2. Read each record's mark.
//  3. Assert the floor has reached exactly the record past its window and the one on it, not the one a millisecond short.
func TestTimeoutMarkIsReachedExactlyAtTheWindowEdge(t *testing.T) {
	config := newMachineAtBlockTime(t, blockTimeNowMs, nil).Config()
	window := secondsToMs(config.ExecutionTimeout)
	records := map[uint64]*types.InferenceRecord{
		1: startedConfirmedAt(blockTimeNowMs - window - 1),
		2: startedConfirmedAt(blockTimeNowMs - window),
		3: startedConfirmedAt(blockTimeNowMs - window + 1),
	}

	var reached []uint64
	for _, id := range []uint64{1, 2, 3} {
		mark, err := TimeoutMarkMs(records[id], config, types.TimeoutReason_TIMEOUT_REASON_EXECUTION)
		require.NoError(t, err)
		if blockTimeNowMs >= mark {
			reached = append(reached, id)
		}
	}

	require.Equal(t, []uint64{1, 2}, reached)
}

// Test flow:
//  1. Ask for marks of a record with no anchor, a record in the wrong status, and a saturated window.
//  2. Assert the unanchored record is unarmed, the wrong status is rejected, and the saturated mark does not wrap.
func TestTimeoutMarkRejectsWhatTheProtocolCannotTimeOut(t *testing.T) {
	config := newMachineAtBlockTime(t, blockTimeNowMs, nil).Config()

	_, err := TimeoutMarkMs(&types.InferenceRecord{Status: types.StatusStarted}, config, types.TimeoutReason_TIMEOUT_REASON_EXECUTION)
	require.ErrorIs(t, err, types.ErrTimeoutNotArmed)

	_, err = TimeoutMarkMs(&types.InferenceRecord{Status: types.StatusPending, StartedAtTimeMs: 1}, config, types.TimeoutReason_TIMEOUT_REASON_EXECUTION)
	require.ErrorIs(t, err, types.ErrInvalidTimeoutReason)

	config.ExecutionTimeout = math.MaxInt64
	mark, err := TimeoutMarkMs(startedConfirmedAt(blockTimeNowMs), config, types.TimeoutReason_TIMEOUT_REASON_EXECUTION)
	require.NoError(t, err)
	require.Equal(t, int64(math.MaxInt64), mark)
}

// Test flow:
//  1. Read the timeout floor of a machine at a known block time, then of one whose header time is unknown.
//  2. Assert the first is that block time and the second is an error, not zero.
func TestTimeoutFloorIsTheBlockTimeTimeoutDueReads(t *testing.T) {
	floor, err := newMachineAtBlockTime(t, blockTimeNowMs, nil).TimeoutFloorMs()
	require.NoError(t, err)
	require.Equal(t, blockTimeNowMs, floor)

	_, err = newMachineAtBlockTime(t, 0, nil).TimeoutFloorMs()
	require.ErrorIs(t, err, types.ErrFloorTimeMissing)
}

// Test flow:
//  1. Compute the refusal proof mark of a pending record and the refusal mark it extends.
//  2. Assert the proof mark is the refusal mark plus the proof window, and saturates at MaxInt64 when the sum overflows.
func TestRefusalProofMarkExtendsTheRefusalMarkByTheProofWindow(t *testing.T) {
	anchor := blockTimeNowMs - time.Hour.Milliseconds()
	rec := &types.InferenceRecord{Status: types.StatusPending, StartedAtTimeMs: anchor}
	config := newMachineAtBlockTime(t, blockTimeNowMs, nil).Config()

	refusalMark, err := TimeoutMarkMs(rec, config, types.TimeoutReason_TIMEOUT_REASON_REFUSED)
	require.NoError(t, err)
	proofMark, err := RefusalProofMarkMs(rec, config)
	require.NoError(t, err)
	require.Equal(t, refusalMark+secondsToMs(types.RefusalProofWindowSeconds), proofMark)

	config.RefusalTimeout = math.MaxInt64 / 1000
	saturated, err := RefusalProofMarkMs(rec, config)
	require.NoError(t, err)
	require.Equal(t, int64(math.MaxInt64), saturated)
}

// Test flow:
//  1. Put a pending record's proof mark one millisecond ahead of the floor, then on it.
//  2. Assert RefusalProofClosed is false before the mark and true on it, so every verifier with the journal agrees.
//  3. Assert a record with no anchor never closes, because the mark is unarmed and the proof window never opens.
func TestRefusalProofClosesOnTheFloorAndNeverForAnUnarmedRecord(t *testing.T) {
	anchor := blockTimeNowMs - time.Hour.Milliseconds()
	armed := &types.InferenceRecord{Status: types.StatusPending, StartedAtTimeMs: anchor}
	unarmed := &types.InferenceRecord{Status: types.StatusPending, StartedAtTimeMs: 0}
	config := newMachineAtBlockTime(t, blockTimeNowMs, nil).Config()
	proofMark, err := RefusalProofMarkMs(armed, config)
	require.NoError(t, err)

	before := newMachineAtBlockTime(t, proofMark-1, map[uint64]*types.InferenceRecord{1: armed})
	require.False(t, before.RefusalProofClosed(1), "one millisecond before the proof mark")

	onMark := newMachineAtBlockTime(t, proofMark, map[uint64]*types.InferenceRecord{1: armed})
	require.True(t, onMark.RefusalProofClosed(1))

	neverArmed := newMachineAtBlockTime(t, blockTimeNowMs, map[uint64]*types.InferenceRecord{2: unarmed})
	require.False(t, neverArmed.RefusalProofClosed(2), "an unarmed record never closes the proof window")
}

// Test flow:
//  1. Place a confirm time and a start time around the point where adding the windows passes the int64 bound.
//  2. Compute the timeout mark and the refusal proof mark.
//  3. Assert each equals the math/big sum, held at the int64 bound.
func TestTimeoutMarksSaturateAtTheInt64Bound(t *testing.T) {
	config := types.SessionConfig{RefusalTimeout: 60, ExecutionTimeout: 1200}
	clamped := func(terms ...int64) int64 {
		sum := new(big.Int)
		for _, term := range terms {
			sum.Add(sum, big.NewInt(term))
		}
		if !sum.IsInt64() {
			return math.MaxInt64
		}
		return sum.Int64()
	}
	proofWindowMs := secondsToMs(types.RefusalProofWindowSeconds)
	for _, below := range []int64{0, 1, 59_999, 60_000, 60_001, 1_199_999, 1_200_000, 1_200_001, 60_000 + proofWindowMs, 60_001 + proofWindowMs} {
		anchor := math.MaxInt64 - below

		execution, err := TimeoutMarkMs(startedConfirmedAt(anchor), config, types.TimeoutReason_TIMEOUT_REASON_EXECUTION)
		require.NoError(t, err)
		require.Equal(t, clamped(anchor, 1_200_000), execution, "%d below the bound", below)

		proof, err := RefusalProofMarkMs(&types.InferenceRecord{Status: types.StatusPending, StartedAtTimeMs: anchor}, config)
		require.NoError(t, err)
		require.Equal(t, clamped(anchor, 60_000, proofWindowMs), proof, "%d below the bound", below)
	}
}
