package keeper

import (
	"context"
	"errors"
	"fmt"
	"math"
	"sort"
	"strings"

	cosmossdk_math "cosmossdk.io/math"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/productscience/inference/x/inference/types"
)

// Only accounting/storage failures are retried. Malformed reservations and
// impossible lifecycle transitions retain the existing terminal error behavior.
var errMaintenanceAccounting = errors.New("maintenance accounting unavailable")

// ProcessMaintenanceTransitions processes all maintenance lifecycle transitions
// scheduled for the exact current block height. Called from BeginBlock.
//
// Access pattern:
//  1. One prefix lookup for transition rows at the exact current block height
//  2. Iterate only the rows returned for that exact height
//  3. One direct reservation lookup per returned row
//  4. Apply transition (Scheduled->Active or Active->Completed)
//  5. Update the participant's MaintenanceState references
//  6. Delete consumed transition row
func (k Keeper) ProcessMaintenanceTransitions(ctx context.Context) error {
	sdkCtx := sdk.UnwrapSDKContext(ctx)
	blockHeight := sdkCtx.BlockHeight()

	// Always run, regardless of the MaintenanceEnabled flag. Transition rows
	// are keyed by exact block height — a flag flip mid-window would otherwise
	// strand the COMPLETE row at the scheduled height, leaving the reservation
	// in ACTIVE forever and (via state.ActiveReservationId) permanently
	// exempting the participant from slashing. The flag is interpreted as
	// "no new windows can be scheduled or activated"; in-flight windows wind
	// down through the normal state machine, and any SCHEDULED reservation
	// whose ACTIVATE fires after a disable gets canceled and refunded.
	mp := k.GetMaintenanceParams(ctx)

	// Collect transitions to process (we must not modify during iteration)
	type pendingTransition struct {
		reservationID  uint64
		transitionType uint32
	}
	var transitions []pendingTransition

	err := k.IterateMaintenanceTransitionsAtHeight(ctx, blockHeight, func(reservationID uint64, transitionType uint32) (bool, error) {
		transitions = append(transitions, pendingTransition{
			reservationID:  reservationID,
			transitionType: transitionType,
		})
		return false, nil
	})
	if err != nil {
		return fmt.Errorf("failed to iterate maintenance transitions at height %d: %w", blockHeight, err)
	}

	for _, t := range transitions {
		if err := k.processMaintenanceAlarm(sdkCtx, t.reservationID, types.MaintenanceTransitionType(t.transitionType), mp); err != nil {
			k.LogError("Failed to persist maintenance transition", types.Maintenance, "reservation_id", t.reservationID, "error", err)
		}
	}

	return nil
}

func (k Keeper) processMaintenanceAlarm(ctx sdk.Context, id uint64, action types.MaintenanceTransitionType, mp *types.MaintenanceParams) error {
	blockHeight := ctx.BlockHeight()
	cached, write := ctx.CacheContext()
	r, found := k.GetMaintenanceReservation(cached, id)
	var transitionErr error
	if !found {
		transitionErr = fmt.Errorf("reservation %d not found", id)
	} else {
		action, transitionErr = k.processMaintenanceWindow(cached, r, action, mp)
	}
	if transitionErr != nil {
		k.LogError("Failed maintenance transition", types.Maintenance, "reservation_id", id, "type", action, "error", transitionErr)
		// Discard partial writes. Move an accounting retry and consume the
		// old alarm atomically. There is at most one retry per reservation
		// per block and no scan of prior heights or reservation history.
		cached, write = ctx.CacheContext()
		if errors.Is(transitionErr, errMaintenanceAccounting) && blockHeight < math.MaxInt64 {
			if action == types.MaintenanceTransitionType_MAINTENANCE_TRANSITION_TYPE_COMPLETE && blockHeight == r.StartHeight+int64(r.DurationBlocks) {
				r.CompletionRetryEpoch, _ = k.GetEffectiveEpochIndex(ctx)
				if err := k.SetMaintenanceReservation(cached, r); err != nil {
					return err
				}
			}
			// A late activation would incorrectly attest that generation
			// blocks before the retry were protected. Cancel and refund,
			// even if part of the booked window still lies in the future.
			// A colliding COMPLETE is replaced by this single refund.
			if action == types.MaintenanceTransitionType_MAINTENANCE_TRANSITION_TYPE_ACTIVATE {
				action = types.MaintenanceTransitionType_MAINTENANCE_TRANSITION_TYPE_CANCEL
			}
			if err := k.SetMaintenanceTransition(cached, blockHeight+1, id, uint32(action)); err != nil {
				return err
			}
		}
	}
	if err := k.DeleteMaintenanceTransition(cached, blockHeight, id); err != nil {
		return err
	}
	write()
	return nil
}

func (k Keeper) processMaintenanceWindow(ctx sdk.Context, r types.MaintenanceReservation, action types.MaintenanceTransitionType, mp *types.MaintenanceParams) (types.MaintenanceTransitionType, error) {
	end, err := confirmationMaintenanceEnd(r)
	if err != nil {
		return action, err
	}
	if action == types.MaintenanceTransitionType_MAINTENANCE_TRANSITION_TYPE_ACTIVATE && (mp == nil || !mp.MaintenanceEnabled || ctx.BlockHeight() > r.StartHeight) {
		action = types.MaintenanceTransitionType_MAINTENANCE_TRANSITION_TYPE_CANCEL
	}
	switch action {
	case types.MaintenanceTransitionType_MAINTENANCE_TRANSITION_TYPE_ACTIVATE:
		return action, k.activateMaintenanceReservation(ctx, r, mp)
	case types.MaintenanceTransitionType_MAINTENANCE_TRANSITION_TYPE_CANCEL:
		reason := "maintenance_disabled"
		if ctx.BlockHeight() > r.StartHeight {
			reason = "activation_missed"
		}
		if ctx.BlockHeight() > end {
			reason = "window_expired"
		}
		return action, k.cancelUnactivatedMaintenance(ctx, r, reason)
	case types.MaintenanceTransitionType_MAINTENANCE_TRANSITION_TYPE_COMPLETE:
		return action, k.completeMaintenanceReservation(ctx, r)
	default:
		return action, fmt.Errorf("unknown maintenance transition type %d", action)
	}
}

// cancelUnactivatedMaintenance refunds exactly once, including when activation
// was deferred past the end or a disabled-window cancellation had to retry.
func (k Keeper) cancelUnactivatedMaintenance(ctx sdk.Context, r types.MaintenanceReservation, reason string) error {
	reservationID := r.ReservationId
	if r.Status != types.MaintenanceReservationStatus_MAINTENANCE_RESERVATION_STATUS_SCHEDULED {
		return fmt.Errorf("reservation %d is not in scheduled state (status=%d)", reservationID, r.Status)
	}

	r.Status = types.MaintenanceReservationStatus_MAINTENANCE_RESERVATION_STATUS_CANCELED
	if err := k.SetMaintenanceReservation(ctx, r); err != nil {
		return err
	}
	if err := k.MaintenanceScheduledIndex.Remove(ctx, reservationID); err != nil {
		return err
	}

	participantAddr, err := sdk.AccAddressFromBech32(r.Participant)
	if err != nil {
		return err
	}
	state, err := k.maintenanceStateForUpdate(ctx, participantAddr)
	if err != nil {
		return fmt.Errorf("%w: %w", errMaintenanceAccounting, err)
	}
	if err := k.releaseCanceledMaintenanceConfirmation(ctx, &state); err != nil {
		return fmt.Errorf("%w: %w", errMaintenanceAccounting, err)
	}
	state.CreditBlocks += r.DurationBlocks
	if mp := k.GetMaintenanceParams(ctx); mp != nil && state.CreditBlocks > mp.MaintenanceCreditCapBlocks {
		state.CreditBlocks = mp.MaintenanceCreditCapBlocks
	}
	state.ScheduledReservationId = 0
	if err := k.SetMaintenanceState(ctx, state); err != nil {
		return fmt.Errorf("%w: %w", errMaintenanceAccounting, err)
	}

	// Remove the future COMPLETE alarm. Mirrors the height arithmetic from
	// msg_server_schedule_maintenance.go where it was originally written.
	if r.DurationBlocks > uint64(math.MaxInt64) || r.StartHeight > math.MaxInt64-int64(r.DurationBlocks) {
		return fmt.Errorf("reservation %d has invalid start/duration that would overflow completion height", reservationID)
	}
	completeHeight := r.StartHeight + int64(r.DurationBlocks)
	if err := k.DeleteMaintenanceTransition(ctx, completeHeight, reservationID); err != nil {
		return fmt.Errorf("failed to delete orphan complete transition: %w", err)
	}

	k.LogInfo("Unactivated maintenance window canceled",
		types.Maintenance,
		"reservation_id", reservationID,
		"participant", r.Participant,
		"credit_refunded", r.DurationBlocks,
	)

	ctx.EventManager().EmitEvent(sdk.NewEvent(
		"maintenance_canceled",
		sdk.NewAttribute("reservation_id", fmt.Sprint(reservationID)),
		sdk.NewAttribute("participant", r.Participant),
		sdk.NewAttribute("credit_refunded", fmt.Sprint(r.DurationBlocks)),
		sdk.NewAttribute("reason", reason),
	))

	return nil
}

// activateMaintenanceReservation transitions a reservation from Scheduled to Active.
func (k Keeper) activateMaintenanceReservation(ctx sdk.Context, r types.MaintenanceReservation, mp *types.MaintenanceParams) error {
	reservationID := r.ReservationId
	if r.Status != types.MaintenanceReservationStatus_MAINTENANCE_RESERVATION_STATUS_SCHEDULED {
		return fmt.Errorf("reservation %d is not in scheduled state (status=%d)", reservationID, r.Status)
	}

	// Concurrency caps were enforced when the reservation was scheduled. Re-check
	// at activation time for visibility only: chain conditions (validator set,
	// other windows, governance params) may have changed in the interim. The
	// reservation still activates regardless; any breach is recorded as an
	// advisory ActivationWarning on the reservation and surfaced in the log.
	warning := k.checkActivationTimeConcurrency(ctx, r, mp)
	if warning != "" {
		r.ActivationWarning = warning
		k.LogInfo("Maintenance reservation activated with concurrency advisory warning",
			types.Maintenance, "reservation_id", reservationID, "warning", warning)
	}

	// Transition to Active
	r.Status = types.MaintenanceReservationStatus_MAINTENANCE_RESERVATION_STATUS_ACTIVE
	if err := k.SetMaintenanceReservation(ctx, r); err != nil {
		return err
	}

	// Add to the active index for O(A) MaintenanceActive query
	if err := k.MaintenanceActiveIndex.Set(ctx, reservationID); err != nil {
		return err
	}

	// Remove from scheduled index now that the reservation is active.
	if err := k.MaintenanceScheduledIndex.Remove(ctx, reservationID); err != nil {
		return err
	}

	// Update participant's MaintenanceState
	participantAddr, err := sdk.AccAddressFromBech32(r.Participant)
	if err != nil {
		return err
	}
	state, err := k.maintenanceStateForUpdate(ctx, participantAddr)
	if err != nil {
		return fmt.Errorf("%w: %w", errMaintenanceAccounting, err)
	}
	state.ActiveReservationId = reservationID
	state.ScheduledReservationId = 0

	// Mark the activation epoch as the start of the credit-suppression range.
	// LastMaintenanceEndEpoch is provisionally set to the same value and will be
	// overwritten at completion to reflect the true end epoch. While the window
	// is still ACTIVE, the active-reservation overlap check in GrantMaintenanceCredit
	// covers any in-progress epoch regardless of these fields.
	epochIndex, found := k.GetEffectiveEpochIndex(ctx)
	if found {
		state.LastMaintenanceEpoch = epochIndex
		state.LastMaintenanceEndEpoch = epochIndex
	}

	if err := k.SetMaintenanceState(ctx, state); err != nil {
		return fmt.Errorf("%w: %w", errMaintenanceAccounting, err)
	}

	k.LogInfo("Maintenance window activated",
		types.Maintenance,
		"reservation_id", reservationID,
		"participant", r.Participant,
		"start_height", r.StartHeight,
		"duration_blocks", r.DurationBlocks,
	)

	ctx.EventManager().EmitEvent(sdk.NewEvent(
		"maintenance_activated",
		sdk.NewAttribute("reservation_id", fmt.Sprint(reservationID)),
		sdk.NewAttribute("participant", r.Participant),
		sdk.NewAttribute("start_height", fmt.Sprint(r.StartHeight)),
		sdk.NewAttribute("duration_blocks", fmt.Sprint(r.DurationBlocks)),
	))

	return nil
}

// completeMaintenanceReservation transitions a reservation from Active to Completed.
func (k Keeper) completeMaintenanceReservation(ctx sdk.Context, r types.MaintenanceReservation) error {
	reservationID := r.ReservationId
	if r.Status != types.MaintenanceReservationStatus_MAINTENANCE_RESERVATION_STATUS_ACTIVE {
		return fmt.Errorf("reservation %d is not in active state (status=%d)", reservationID, r.Status)
	}

	// Transition to Completed
	r.Status = types.MaintenanceReservationStatus_MAINTENANCE_RESERVATION_STATUS_COMPLETED
	if err := k.SetMaintenanceReservation(ctx, r); err != nil {
		return err
	}

	// Remove from the active index
	if err := k.MaintenanceActiveIndex.Remove(ctx, reservationID); err != nil {
		return err
	}

	// Clear participant's active reservation reference and record the end
	// epoch so credit accrual stays suppressed for any past epoch the window
	// covered, even after the window has finished. Combined with the start
	// epoch written at activation, this defines a closed [start, end] range
	// over which GrantMaintenanceCredit will skip — preventing double-dip
	// when a multi-epoch maintenance ends and a delayed claim arrives for
	// one of the covered epochs.
	participantAddr, err := sdk.AccAddressFromBech32(r.Participant)
	if err != nil {
		return err
	}
	state, err := k.maintenanceStateForUpdate(ctx, participantAddr)
	if err != nil {
		return fmt.Errorf("%w: %w", errMaintenanceAccounting, err)
	}
	state.ActiveReservationId = 0
	if ctx.BlockHeight() > r.StartHeight+int64(r.DurationBlocks) {
		state.LastMaintenanceEndEpoch = max(state.LastMaintenanceEpoch, r.CompletionRetryEpoch)
	} else if epochIndex, found := k.GetEffectiveEpochIndex(ctx); found {
		state.LastMaintenanceEndEpoch = epochIndex
	}
	if err := k.SetMaintenanceState(ctx, state); err != nil {
		return fmt.Errorf("%w: %w", errMaintenanceAccounting, err)
	}

	k.LogInfo("Maintenance window completed",
		types.Maintenance,
		"reservation_id", reservationID,
		"participant", r.Participant,
	)

	ctx.EventManager().EmitEvent(sdk.NewEvent(
		"maintenance_completed",
		sdk.NewAttribute("reservation_id", fmt.Sprint(reservationID)),
		sdk.NewAttribute("participant", r.Participant),
	))

	return nil
}

// checkActivationTimeConcurrency re-checks concurrency caps at activation time.
// Returns a warning string if current caps would reject this reservation; empty string otherwise.
// The reservation still activates regardless — this is advisory only.
func (k Keeper) checkActivationTimeConcurrency(ctx context.Context, r types.MaintenanceReservation, mp *types.MaintenanceParams) string {
	endHeight := r.StartHeight + int64(r.DurationBlocks) - 1

	// Collect all active/scheduled reservations and check overlap
	reservations, err := k.collectActiveAndScheduledReservations(ctx)
	if err != nil {
		return ""
	}

	concurrentCount := uint32(0)
	concurrentPower := cosmossdk_math.ZeroInt()

	for _, other := range reservations {
		if other.ReservationId == r.ReservationId {
			continue // skip self
		}
		otherEnd := other.StartHeight + int64(other.DurationBlocks) - 1
		if other.StartHeight <= endHeight && otherEnd >= r.StartHeight {
			concurrentCount++
			otherAddr, addrErr := sdk.AccAddressFromBech32(other.Participant)
			if addrErr == nil {
				concurrentPower = concurrentPower.Add(k.getParticipantPower(ctx, otherAddr))
			}
		}
	}

	var warnings []string

	// Check count cap (including this reservation)
	if concurrentCount+1 > mp.MaintenanceMaxConcurrentValidators {
		warnings = append(warnings, fmt.Sprintf(
			"concurrent count %d exceeds cap %d", concurrentCount+1, mp.MaintenanceMaxConcurrentValidators))
	}

	// Check power cap (including this participant). All math is integer-only
	// (math.Int): any string persisted to state must be deterministic across
	// architectures, and the bps multiplication must not silently overflow.
	participantAddr, err := sdk.AccAddressFromBech32(r.Participant)
	if err != nil {
		return ""
	}
	participantPower := k.getParticipantPower(ctx, participantAddr)
	totalPower := k.getTotalConsensusPower(ctx)
	if totalPower.IsPositive() && mp.MaintenanceMaxConcurrentPowerBps > 0 {
		maxPower := totalPower.MulRaw(int64(mp.MaintenanceMaxConcurrentPowerBps)).QuoRaw(10000)
		used := concurrentPower.Add(participantPower)
		if used.GT(maxPower) {
			warnings = append(warnings, fmt.Sprintf(
				"concurrent power %s exceeds cap %s (cap_bps=%d total=%s)",
				used.String(), maxPower.String(),
				mp.MaintenanceMaxConcurrentPowerBps, totalPower.String()))
		}
	}

	if len(warnings) == 0 {
		return ""
	}
	// Sort to guarantee deterministic state writes across all validators.
	// concurrentPower is summed from a non-deterministic iteration order, but
	// the final sum is order-independent; the warnings slice itself is built
	// in a fixed order today, but sorting makes the determinism explicit and
	// future-proof against reordering of the checks above.
	sort.Strings(warnings)
	return "activation-time concurrency advisory: " + strings.Join(warnings, "; ")
}
