package keeper

import (
	"context"
	"fmt"
	"math"

	"github.com/productscience/inference/x/inference/types"
)

// These are the only epoch fields used to derive two consecutive generation
// intervals. In particular, the frequency of the draw does not set a lower
// bound on the distance between them.
type maintenanceConfirmationTiming struct {
	generation, exchange, validationDelay, validationDuration, retention, grace int64
}

func maintenanceTiming(p *types.EpochParams) maintenanceConfirmationTiming {
	if p == nil {
		return maintenanceConfirmationTiming{}
	}
	grace := p.ConfirmationPoCGraceBlocks()
	if p.InferenceValidationCutoff < 0 {
		grace = 0 // invalid even though the phase helper clamps legacy values to one
	}
	return maintenanceConfirmationTiming{
		generation: p.PocStageDuration, exchange: p.PocExchangeDuration,
		validationDelay: p.PocValidationDelay, validationDuration: p.PocValidationDuration,
		retention: p.SetNewValidatorsDelay, grace: grace,
	}
}

func confirmationDrawEnabled(p types.Params) bool {
	return p.ConfirmationPocParams != nil && p.ConfirmationPocParams.ExpectedConfirmationsPerEpoch > 0
}

// A still-active event prevents a second draw. From the last block of its
// generation to the first possible block of the next generation there are
// exchange + validation delay + validation duration + retention + grace
// blocks. This distance is also the largest safe inclusive booking duration:
// touching both endpoints would require one more block.
func (p maintenanceConfirmationTiming) checkWindow(start int64, duration uint64) error {
	if p.generation <= 0 || p.exchange < 0 || p.validationDelay < 1 || p.validationDuration <= 0 || p.retention < 0 || p.grace < 1 {
		return fmt.Errorf("invalid confirmation timing for maintenance")
	}
	if duration == 0 {
		return types.ErrMaintenanceZeroDuration
	}
	if start < 0 || duration-1 > uint64(math.MaxInt64-start) {
		return types.ErrMaintenanceCompletionHeightOverflow
	}
	last := start + int64(duration-1)
	var maxDuration int64
	for _, blocks := range []int64{p.exchange, p.validationDelay, p.validationDuration, p.retention, p.grace} {
		if blocks > math.MaxInt64-maxDuration {
			return fmt.Errorf("confirmation timing exceeds block height range")
		}
		maxDuration += blocks
	}
	if duration > uint64(maxDuration) {
		return fmt.Errorf("%w: at most %d blocks can be protected by one confirmation exemption", types.ErrMaintenanceDurationExceeded, maxDuration)
	}

	// Bound the actual signed-height arithmetic through the following
	// generation even for a round triggered as late as the booked window.
	for _, blocks := range []int64{p.grace, p.generation - 1, maxDuration} {
		if blocks > math.MaxInt64-last {
			return types.ErrMaintenanceCompletionHeightOverflow
		}
		last += blocks
	}
	return nil
}

// CheckMaintenanceConfirmationDuration is shared by booking and its public
// schedulability query. Networks with the confirmation draw off keep their
// configured maintenance limit.
func (k Keeper) CheckMaintenanceConfirmationDuration(ctx context.Context, start int64, duration uint64) error {
	params, err := k.GetParams(ctx)
	if err != nil {
		return err
	}
	if !confirmationDrawEnabled(params) {
		return nil
	}
	return maintenanceTiming(params.EpochParams).checkWindow(start, duration)
}

// Live rounds use the current epoch params even after the maintenance overlap
// is snapshotted. Validate parameter writes before persisting them (including
// upgrades), so a change cannot invalidate a previously accepted booking.
func (k Keeper) checkMaintenanceTimingUpdate(ctx context.Context, old, next types.Params) error {
	wasEnabled, enabled := confirmationDrawEnabled(old), confirmationDrawEnabled(next)
	oldTiming, newTiming := maintenanceTiming(old.EpochParams), maintenanceTiming(next.EpochParams)
	changed := oldTiming != newTiming
	if !changed && (wasEnabled || !enabled) {
		return nil
	}
	event, inFlight, err := k.GetActiveConfirmationPoCEvent(ctx)
	if err != nil {
		return err
	}
	if !wasEnabled && !enabled && !inFlight {
		return nil
	}
	if changed && inFlight && len(event.MaintenanceReservationIds) > 0 {
		return fmt.Errorf("confirmation timing cannot change until the round with approved maintenance has cleared")
	}
	reservations, err := k.confirmationMaintenanceReservations(ctx)
	if err != nil {
		return err
	}
	for _, r := range reservations {
		// An in-flight round may already have captured its candidates under the
		// old generation length. An active window may already have overlapped
		// a previous generation. Avoid mixing two calendars in either case.
		if (changed && inFlight) || r.Status == types.MaintenanceReservationStatus_MAINTENANCE_RESERVATION_STATUS_ACTIVE {
			return fmt.Errorf("confirmation timing or activation must wait for maintenance reservation %d to finish", r.ReservationId)
		}
		if enabled {
			if err := newTiming.checkWindow(r.StartHeight, r.DurationBlocks); err != nil {
				return fmt.Errorf("confirmation settings conflict with approved maintenance reservation %d: %w", r.ReservationId, err)
			}
		}
	}
	return nil
}
