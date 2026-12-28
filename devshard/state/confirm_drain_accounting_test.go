package state

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"

	"devshard/chainoracle/blocks/headertime"
	"devshard/heightsync"
	"devshard/types"
)

const (
	confirmDrainInitialBalance = uint64(1_000_000)
	confirmDrainReservation    = uint64(164)
	confirmDrainStartMs        = int64(50_000)
	confirmDrainEarlyMs        = int64(40_000)
)

func runConfirmDrainAccounting(t *testing.T, confirmMs, floorMs int64) (types.EscrowState, types.InferenceRecord) {
	t.Helper()
	return runVersionedConfirmDrainAccounting(t, "v6", "live", confirmMs, floorMs)
}

func runVersionedConfirmDrainAccounting(t *testing.T, version, mode string, confirmMs, floorMs int64) (types.EscrowState, types.InferenceRecord) {
	t.Helper()
	d := newVersionedFloorDriver(t, version, headertime.New(), 0)
	config := d.sm.Config()
	require.EqualValues(t, 1200, config.ExecutionTimeout)
	require.EqualValues(t, 1, config.TokenPrice)
	require.Zero(t, config.CreateDevshardFee)
	require.Zero(t, config.FeePerNonce)
	require.Equal(t, confirmDrainInitialBalance, d.sm.Balance())

	hash := []byte{0xaa}
	d.raiseStored(100, hash, confirmDrainStartMs)
	id := d.next()
	start := startTxWithTime(id, 100, hash, confirmDrainStartMs)
	start.GetStartInference().InputLength = 100
	start.GetStartInference().MaxTokens = 64
	d.applyStore(start)
	if confirmMs < confirmDrainStartMs {
		before := d.sm.SnapshotState()
		require.ErrorIs(t, d.apply(d.confirmWithTime(id, 100, hash, confirmMs)), types.ErrConfirmTimeBeforeStart)
		require.Equal(t, before, d.sm.SnapshotState(), "a rejected confirm must not change accounting or consume a nonce")
		confirmMs = confirmDrainStartMs
	}
	d.applyStore(d.confirmWithTime(id, 100, hash, confirmMs))
	record, ok := d.sm.GetInference(id)
	require.True(t, ok)
	require.Equal(t, types.StatusStarted, record.Status)
	require.Equal(t, confirmDrainStartMs, record.StartedAtTimeMs)
	require.Equal(t, confirmMs, record.ConfirmedAtTimeMs)
	// The oracle is 100 input tokens plus 64 reserved output tokens at price 1, without calling the production cost or timeout helpers.
	require.Equal(t, confirmDrainReservation, record.ReservedCost)
	require.Zero(t, record.ActualCost)
	require.Equal(t, confirmDrainInitialBalance-confirmDrainReservation, d.sm.Balance())

	d.raiseStored(200, []byte{0xbb}, floorMs)
	d.raiseStored(200+heightsync.SealDrainFloorLagBlocks, []byte{0xcc}, floorMs)
	if mode == "snapshot before drain" {
		restoreConfirmDrainSnapshot(t, d, version)
	}
	d.applyStore(txFinalize())
	for range len(d.hosts) {
		d.applyStore()
	}
	if mode == "replay" {
		pages, err := d.sm.inferenceStore.GetDiffs("escrow-1", 1, d.sm.LatestNonce())
		require.NoError(t, err)
		require.Len(t, pages, int(d.sm.LatestNonce()))
		replayed := newSMWithKeys(t, d.user, d.hosts, version, headertime.New(), 0)
		for _, page := range pages {
			root, err := replayed.ApplyLocalPersistedRecord(page)
			require.NoError(t, err)
			require.Equal(t, page.StateHash, root)
		}
		require.Equal(t, d.sm.SnapshotState(), replayed.SnapshotState())
		d.sm = replayed
	}

	st := d.sm.SnapshotState()
	require.Equal(t, types.PhaseSettlement, st.Phase)
	require.Empty(t, st.Inferences)
	sealed, ok := d.sm.LookupSealedInference(id)
	require.True(t, ok)
	require.Equal(t, confirmDrainReservation, sealed.ReservedCost)
	require.Equal(t, record.ExecutorSlot, sealed.ExecutorSlot)
	require.Zero(t, st.Fees)
	if mode == "snapshot after drain" {
		restoreConfirmDrainSnapshot(t, d, version)
		require.Equal(t, st, d.sm.SnapshotState())
	}
	return st, sealed
}

func restoreConfirmDrainSnapshot(t *testing.T, d *floorDriver, version string) {
	t.Helper()
	root, err := d.sm.ComputeStateRoot()
	require.NoError(t, err)
	floor, err := heightsync.FloorIndexFromProto(heightsync.FloorConfig{}, d.sm.ExportHeightSyncFloor())
	require.NoError(t, err)
	restored := newSMWithKeys(t, d.user, d.hosts, version, headertime.New(), 0)
	require.NoError(t, restored.RestoreStateWithFloor(d.sm.ExportState(), floor))
	restoredRoot, err := restored.ComputeStateRoot()
	require.NoError(t, err)
	require.Equal(t, root, restoredRoot)
	d.sm = restored
}

func assertConfirmDrainMoney(t *testing.T, st types.EscrowState, rec types.InferenceRecord, wantBalance, wantCost uint64, wantStatus types.InferenceStatus) {
	t.Helper()
	require.Equal(t, wantStatus, rec.Status)
	require.Equal(t, wantBalance, st.Balance)
	require.Equal(t, wantCost, rec.ActualCost)
	var totalCost uint64
	for slot, stats := range st.HostStats {
		if slot == rec.ExecutorSlot {
			require.Equal(t, wantCost, stats.Cost)
		} else {
			require.Zero(t, stats.Cost)
		}
		require.Zero(t, stats.Missed)
		totalCost += stats.Cost
	}
	require.Equal(t, wantCost, totalCost)
	require.Equal(t, confirmDrainInitialBalance, st.Balance+st.Fees+totalCost)
}

func TestDrainSettlement_RejectedEarlyConfirmRefundsBeforeExecutionDeadline(t *testing.T) {
	st, rec := runConfirmDrainAccounting(t, confirmDrainEarlyMs, confirmDrainStartMs)
	assertConfirmDrainMoney(t, st, rec, 1_000_000, 0, types.StatusTimedOut)
}

func TestDrainSettlement_RejectedEarlyConfirmDoesNotChangePayment(t *testing.T) {
	const floorMs int64 = 1_240_000
	early, earlyRec := runConfirmDrainAccounting(t, confirmDrainEarlyMs, floorMs)
	ordered, orderedRec := runConfirmDrainAccounting(t, confirmDrainStartMs, floorMs)

	assertConfirmDrainMoney(t, early, earlyRec, 1_000_000, 0, types.StatusTimedOut)
	assertConfirmDrainMoney(t, ordered, orderedRec, 1_000_000, 0, types.StatusTimedOut)
	require.Equal(t, ordered.Balance, early.Balance)
}

func TestDrainSettlement_ConfirmTimeOrderVersionsBoundariesAndRecovery(t *testing.T) {
	for _, version := range []string{"v6", "v7"} {
		for _, mode := range []string{"live", "replay", "snapshot before drain", "snapshot after drain"} {
			for _, confirmMs := range []int64{40_000, 50_000, 60_000} {
				for _, offsetMs := range []int64{-1, 0, 1} {
					t.Run(fmt.Sprintf("%s/%s/confirm=%d/edge%+dms", version, mode, confirmMs, offsetMs), func(t *testing.T) {
						st, rec := runVersionedConfirmDrainAccounting(t, version, mode, confirmMs, max(confirmMs, confirmDrainStartMs)+1_200_000+offsetMs)
						if offsetMs < 0 {
							assertConfirmDrainMoney(t, st, rec, 1_000_000, 0, types.StatusTimedOut)
						} else {
							assertConfirmDrainMoney(t, st, rec, 999_836, 164, types.StatusFinished)
						}
					})
				}
			}
		}
	}
}
