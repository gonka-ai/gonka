package keeper

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"

	"cosmossdk.io/collections"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/productscience/inference/x/inference/types"
)

// Every successful assessment settles its reservations atomically. Only a
// voided round can clear the active slot while a participant's hold remains.
// Resolve that hold when the account is used again, retaining any older debt.
func (k Keeper) reconcilePastMaintenanceHold(ctx context.Context, state *types.MaintenanceState, beforeHeight int64) error {
	pending := state.PendingConfirmationHeight
	if pending == 0 || pending >= beforeHeight {
		return nil
	}
	active, found, err := k.GetActiveConfirmationPoCEvent(ctx)
	if err != nil {
		return err
	}
	if found && active.TriggerHeight <= pending {
		return nil
	}
	state.LastSettledConfirmationHeight = max(state.LastSettledConfirmationHeight, pending)
	state.PendingConfirmationHeight = 0
	return nil
}

// The ordinary reservation pointers hold the participant's one allowance from
// booking through completion. A snapshotted round and an actual exemption
// extend that hold through evaluation and a subsequent measured pass.
func (k Keeper) checkMaintenanceBookingEligibility(ctx context.Context, addr sdk.AccAddress, start int64, duration uint64) (types.MaintenanceState, error) {
	state, err := k.maintenanceStateForUpdate(ctx, addr)
	if err != nil {
		return state, err
	}
	if err := k.reconcilePastMaintenanceHold(ctx, &state, sdk.UnwrapSDKContext(ctx).BlockHeight()); err != nil {
		return state, err
	}
	switch {
	case state.ScheduledReservationId != 0:
		return state, types.ErrMaintenanceAlreadyScheduled
	case state.ActiveReservationId != 0:
		return state, types.ErrMaintenanceWindowActive
	case state.PendingConfirmationHeight != 0:
		return state, types.ErrMaintenanceConfirmationPending
	case state.ExcusedWindowEndHeight != 0:
		return state, types.ErrMaintenanceMeasurementRequired
	}
	// An event already in flight at upgrade did not write per-participant
	// holds. Its bounded snapshot protects completed windows until settlement.
	event, found, err := k.GetActiveConfirmationPoCEvent(ctx)
	if err != nil {
		return state, err
	}
	if found && len(event.MaintenanceConfirmationParticipants) == 0 && event.Phase != types.ConfirmationPoCPhase_CONFIRMATION_POC_COMPLETED &&
		event.TriggerHeight > state.LastSettledConfirmationHeight {
		captured, err := k.hasOutstandingMaintenanceCandidate(ctx, event, state.Participant)
		if err != nil {
			return state, err
		}
		if captured {
			return state, types.ErrMaintenanceConfirmationPending
		}
	}
	return state, k.CheckMaintenanceConfirmationDuration(ctx, start, duration)
}

// hasOutstandingMaintenanceCandidate also handles two pre-upgrade windows
// for the same participant. Canceling one must not unlock the other.
func (k Keeper) hasOutstandingMaintenanceCandidate(ctx context.Context, event *types.ConfirmationPoCEvent, participant string) (bool, error) {
	if len(event.MaintenanceReservationIds) > maxMaintenanceIterationLimit {
		return false, fmt.Errorf("invalid maintenance confirmation snapshot size %d", len(event.MaintenanceReservationIds))
	}
	for _, id := range event.MaintenanceReservationIds {
		r, err := k.MaintenanceReservations.Get(ctx, id)
		if err != nil {
			return false, err
		}
		if r.Participant == participant && r.Status != types.MaintenanceReservationStatus_MAINTENANCE_RESERVATION_STATUS_CANCELED {
			return true, nil
		}
	}
	return false, nil
}

// Cancellation already persisted the canceled reservation in this transaction.
// A preactivation cancellation cannot spend a maintenance exemption.
func (k Keeper) releaseCanceledMaintenanceConfirmation(ctx context.Context, state *types.MaintenanceState) error {
	if err := k.reconcilePastMaintenanceHold(ctx, state, sdk.UnwrapSDKContext(ctx).BlockHeight()); err != nil {
		return err
	}
	if state.PendingConfirmationHeight == 0 {
		return nil
	}
	event, found, err := k.GetActiveConfirmationPoCEvent(ctx)
	if err != nil {
		return err
	}
	if !found || event.TriggerHeight != state.PendingConfirmationHeight {
		return fmt.Errorf("pending maintenance confirmation %d has no matching active event", state.PendingConfirmationHeight)
	}
	captured, err := k.hasOutstandingMaintenanceCandidate(ctx, event, state.Participant)
	if err == nil && !captured {
		state.LastSettledConfirmationHeight = max(state.LastSettledConfirmationHeight, state.PendingConfirmationHeight)
		state.PendingConfirmationHeight = 0
	}
	return err
}

// A legacy participant may have both an active and a scheduled window already
// in the snapshot. Track settlement once and keep the latest actually covered
// end height if several honored windows belong to the same participant.
func (k Keeper) maintenanceConfirmationCandidates(ctx context.Context, event *types.ConfirmationPoCEvent) (map[string]int64, error) {
	if len(event.MaintenanceReservationIds) > maxMaintenanceIterationLimit {
		return nil, fmt.Errorf("invalid maintenance confirmation snapshot size %d", len(event.MaintenanceReservationIds))
	}
	endByAddress := make(map[string]int64, len(event.MaintenanceReservationIds))
	for _, id := range event.MaintenanceReservationIds {
		reservation, err := k.MaintenanceReservations.Get(ctx, id)
		if err != nil {
			return nil, fmt.Errorf("read maintenance confirmation reservation %d: %w", id, err)
		}
		var end int64
		switch reservation.Status {
		case types.MaintenanceReservationStatus_MAINTENANCE_RESERVATION_STATUS_ACTIVE, types.MaintenanceReservationStatus_MAINTENANCE_RESERVATION_STATUS_COMPLETED:
			end, err = confirmationMaintenanceEnd(reservation)
			if err != nil {
				return nil, err
			}
		}
		endByAddress[reservation.Participant] = max(endByAddress[reservation.Participant], end)
	}
	return endByAddress, nil
}

// TrackMaintenanceConfirmation runs in the same cached context as the trigger.
// The event snapshot is the authoritative link from each hold to its booking.
func (k Keeper) TrackMaintenanceConfirmation(ctx context.Context, event *types.ConfirmationPoCEvent) error {
	candidates, err := k.maintenanceConfirmationCandidates(ctx, event)
	if err != nil {
		return err
	}
	participants := slices.Sorted(maps.Keys(candidates))
	for _, participant := range participants {
		addr, err := sdk.AccAddressFromBech32(participant)
		if err != nil {
			return err
		}
		state, err := k.maintenanceStateForUpdate(ctx, addr)
		if err != nil {
			return err
		}
		if err := k.reconcilePastMaintenanceHold(ctx, &state, event.TriggerHeight); err != nil {
			return err
		}
		if event.TriggerHeight <= state.LastSettledConfirmationHeight || state.PendingConfirmationHeight == event.TriggerHeight {
			continue
		}
		if state.PendingConfirmationHeight != 0 {
			return fmt.Errorf("participant %s still awaits maintenance confirmation at %d", participant, state.PendingConfirmationHeight)
		}
		state.PendingConfirmationHeight = event.TriggerHeight
		if err := k.SetMaintenanceState(ctx, state); err != nil {
			return err
		}
	}
	event.MaintenanceConfirmationParticipants = participants
	return nil
}

// SettleMaintenanceConfirmation runs atomically with confirmation adjudication.
// Only an exemption actually used by an enforced round spends eligibility.
// Only a later, independent pass supported by that round's own measurements
// restores it. Untouched participants need no history or new state rows.
func (k Keeper) SettleMaintenanceConfirmation(ctx context.Context, event *types.ConfirmationPoCEvent, excused, measuredPass map[string]struct{}) error {
	participants := event.MaintenanceConfirmationParticipants
	if len(participants) > maxMaintenanceIterationLimit {
		return fmt.Errorf("invalid number of pending maintenance participants: %d", len(participants))
	}
	var candidates map[string]int64
	if event.EvaluationVoided {
		if len(excused) != 0 || len(measuredPass) != 0 {
			return fmt.Errorf("voided confirmation %d cannot excuse or qualify a participant", event.TriggerHeight)
		}
		// A legacy snapshot has no pending writes to clear. New events can
		// release their holds from the participant index even if a reservation
		// or validation input is unreadable. This preserves older debts.
	} else if len(excused) != 0 || (len(participants) == 0 && len(event.MaintenanceReservationIds) > 0) {
		var err error
		candidates, err = k.maintenanceConfirmationCandidates(ctx, event)
		if err != nil {
			return err
		}
		participants = slices.Sorted(maps.Keys(candidates))
	}
	for _, participant := range participants {
		addr, err := sdk.AccAddressFromBech32(participant)
		if err != nil {
			return err
		}
		state, err := k.maintenanceStateForUpdate(ctx, addr)
		if err != nil {
			return err
		}
		if err := k.reconcilePastMaintenanceHold(ctx, &state, event.TriggerHeight); err != nil {
			return err
		}
		if event.TriggerHeight <= state.LastSettledConfirmationHeight {
			continue
		}
		if state.PendingConfirmationHeight != 0 && state.PendingConfirmationHeight != event.TriggerHeight {
			return fmt.Errorf("maintenance settlement height %d differs from pending height %d for %s", event.TriggerHeight, state.PendingConfirmationHeight, participant)
		}
		state.PendingConfirmationHeight = 0
		state.LastSettledConfirmationHeight = event.TriggerHeight
		if _, used := excused[participant]; used {
			end := candidates[participant]
			if end <= 0 {
				return fmt.Errorf("excused participant %s has no honored reservation", participant)
			}
			state.ExcusedWindowEndHeight = max(state.ExcusedWindowEndHeight, end)
		}
		if err := k.SetMaintenanceState(ctx, state); err != nil {
			return err
		}
	}
	for _, participant := range slices.Sorted(maps.Keys(measuredPass)) {
		addr, err := sdk.AccAddressFromBech32(participant)
		if err != nil {
			return err
		}
		state, err := k.MaintenanceStates.Get(ctx, addr)
		if errors.Is(err, collections.ErrNotFound) {
			continue
		}
		if err != nil {
			return err
		}
		if err := k.reconcilePastMaintenanceHold(ctx, &state, event.TriggerHeight); err != nil {
			return err
		}
		if state.ExcusedWindowEndHeight == 0 || event.GenerationStartHeight <= state.ExcusedWindowEndHeight ||
			event.TriggerHeight <= state.LastSettledConfirmationHeight || state.PendingConfirmationHeight != 0 {
			continue
		}
		state.ExcusedWindowEndHeight = 0
		state.LastSettledConfirmationHeight = event.TriggerHeight
		if err := k.SetMaintenanceState(ctx, state); err != nil {
			return err
		}
	}
	return nil
}
