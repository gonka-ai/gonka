package keeper_test

import (
	"math"
	"testing"

	"github.com/productscience/inference/x/inference/types"
	"github.com/stretchr/testify/require"
)

func TestMaintenanceConfirmationDurations(t *testing.T) {
	k, _, ctx := setupMaintenanceTest(t)
	params, err := k.GetParams(ctx)
	require.NoError(t, err)
	params.ConfirmationPocParams.ExpectedConfirmationsPerEpoch = 4
	p := params.EpochParams
	p.PocStageDuration, p.PocExchangeDuration = 35, 0
	p.PocValidationDelay, p.PocValidationDuration = 5, 240
	p.SetNewValidatorsDelay, p.InferenceValidationCutoff = 120, 2
	require.NoError(t, k.SetParams(ctx, params))

	// Construct the earliest possible second generation using the same event
	// timing helpers that the module uses for transitions and clearance.
	first := types.ConfirmationPoCEvent{GenerationStartHeight: 100 + p.ConfirmationPoCGraceBlocks()}
	secondStart := first.GetValidationEnd(p) + 1 + p.SetNewValidatorsDelay + p.ConfirmationPoCGraceBlocks()
	lastFirst := first.GetGenerationEnd(p)
	require.Equal(t, int64(368), secondStart-lastFirst+1)
	require.NoError(t, k.CheckMaintenanceConfirmationDuration(ctx, lastFirst, 367))
	require.ErrorIs(t, k.CheckMaintenanceConfirmationDuration(ctx, lastFirst, 368), types.ErrMaintenanceDurationExceeded)

	p.PocExchangeDuration, p.PocValidationDelay, p.PocValidationDuration = 0, 1, 1
	p.SetNewValidatorsDelay, p.InferenceValidationCutoff = 0, 0
	require.NoError(t, k.SetParams(ctx, params))
	require.NoError(t, k.CheckMaintenanceConfirmationDuration(ctx, 100, 3))
	require.ErrorIs(t, k.CheckMaintenanceConfirmationDuration(ctx, 100, 4), types.ErrMaintenanceDurationExceeded)
	require.ErrorIs(t, k.CheckMaintenanceConfirmationDuration(ctx, math.MaxInt64-1, 1), types.ErrMaintenanceCompletionHeightOverflow)

	p.PocValidationDelay = 0 // A partially populated legacy config cannot define a bound.
	require.NoError(t, k.SetParams(ctx, params))
	require.ErrorContains(t, k.CheckMaintenanceConfirmationDuration(ctx, 100, 1), "invalid confirmation timing")
	p.PocValidationDelay = math.MaxInt64
	require.NoError(t, k.SetParams(ctx, params))
	require.ErrorContains(t, k.CheckMaintenanceConfirmationDuration(ctx, 100, 1), "exceeds block height range")

	params.ConfirmationPocParams.ExpectedConfirmationsPerEpoch = 0
	require.NoError(t, k.SetParams(ctx, params))
	require.NoError(t, k.CheckMaintenanceConfirmationDuration(ctx, 100, 200))
}

func TestMaintenanceConfirmationTimingProtectsAcceptedWindows(t *testing.T) {
	k, _, ctx := setupMaintenanceTest(t)
	params, err := k.GetParams(ctx)
	require.NoError(t, err)
	params.EpochParams.PocValidationDuration = 300
	params.ConfirmationPocParams.ExpectedConfirmationsPerEpoch = 4
	require.NoError(t, k.SetParams(ctx, params))
	reservation := types.MaintenanceReservation{
		ReservationId: 1, StartHeight: 750, DurationBlocks: 200,
		Status: types.MaintenanceReservationStatus_MAINTENANCE_RESERVATION_STATUS_SCHEDULED,
	}
	require.NoError(t, k.SetMaintenanceReservation(ctx, reservation))
	require.NoError(t, k.MaintenanceScheduledIndex.Set(ctx, reservation.ReservationId))

	// Lowering the advertised maximum concerns future bookings. It must not
	// hide the actual approved duration during a subsequent timing update.
	params.MaintenanceParams.MaintenanceMaxWindowBlocks = 1
	require.NoError(t, k.SetParams(ctx, params))
	params.EpochParams.PocValidationDuration = 4
	require.ErrorIs(t, k.SetParams(ctx, params), types.ErrMaintenanceDurationExceeded)
	unchanged, err := k.GetParams(ctx)
	require.NoError(t, err)
	require.Equal(t, int64(300), unchanged.EpochParams.PocValidationDuration)
	params.EpochParams.PocValidationDuration = 301
	require.NoError(t, k.SetParams(ctx, params)) // safe, before the booking enters a round

	require.NoError(t, k.MaintenanceScheduledIndex.Remove(ctx, reservation.ReservationId))
	reservation.Status = types.MaintenanceReservationStatus_MAINTENANCE_RESERVATION_STATUS_ACTIVE
	require.NoError(t, k.SetMaintenanceReservation(ctx, reservation))
	require.NoError(t, k.MaintenanceActiveIndex.Set(ctx, reservation.ReservationId))
	params.EpochParams.InferenceValidationCutoff = 1 // equivalent to zero for CPoC grace
	require.NoError(t, k.SetParams(ctx, params))
	params.EpochParams.InferenceValidationCutoff = 2
	require.ErrorContains(t, k.SetParams(ctx, params), "must wait for maintenance reservation")
	require.NoError(t, k.MaintenanceActiveIndex.Remove(ctx, reservation.ReservationId))
	require.NoError(t, k.SetActiveConfirmationPoCEvent(ctx, types.ConfirmationPoCEvent{
		TriggerHeight: 700, MaintenanceReservationIds: []uint64{reservation.ReservationId},
	}))
	require.ErrorContains(t, k.SetParams(ctx, params), "round with approved maintenance")

	// Disabling the draw pauses its event. It cannot be used to change
	// the calendar underneath the saved candidate list before resuming.
	paused, err := k.GetParams(ctx)
	require.NoError(t, err)
	paused.ConfirmationPocParams.ExpectedConfirmationsPerEpoch = 0
	require.NoError(t, k.SetParams(ctx, paused))
	paused.EpochParams.InferenceValidationCutoff = 2
	require.ErrorContains(t, k.SetParams(ctx, paused), "round with approved maintenance")
	paused.EpochParams.InferenceValidationCutoff = 1
	paused.ConfirmationPocParams.ExpectedConfirmationsPerEpoch = 4
	require.NoError(t, k.SetParams(ctx, paused))
	require.NoError(t, k.ClearActiveConfirmationPoCEvent(ctx))
	require.NoError(t, k.SetParams(ctx, params))
}

func TestEnablingConfirmationWithOutstandingMaintenance(t *testing.T) {
	k, _, ctx := setupMaintenanceTest(t)
	params, err := k.GetParams(ctx)
	require.NoError(t, err)
	require.Zero(t, params.ConfirmationPocParams.ExpectedConfirmationsPerEpoch)
	r := types.MaintenanceReservation{ReservationId: 1, StartHeight: 1000, DurationBlocks: 200,
		Status: types.MaintenanceReservationStatus_MAINTENANCE_RESERVATION_STATUS_SCHEDULED}
	require.NoError(t, k.CheckMaintenanceConfirmationDuration(ctx, r.StartHeight, r.DurationBlocks))
	require.NoError(t, k.SetMaintenanceReservation(ctx, r))
	require.NoError(t, k.MaintenanceScheduledIndex.Set(ctx, r.ReservationId))

	params.ConfirmationPocParams.ExpectedConfirmationsPerEpoch = 4
	require.ErrorIs(t, k.SetParams(ctx, params), types.ErrMaintenanceDurationExceeded)
	unchanged, err := k.GetParams(ctx)
	require.NoError(t, err)
	require.Zero(t, unchanged.ConfirmationPocParams.ExpectedConfirmationsPerEpoch)
	params.EpochParams.PocValidationDuration = 240
	require.NoError(t, k.SetParams(ctx, params))
}
