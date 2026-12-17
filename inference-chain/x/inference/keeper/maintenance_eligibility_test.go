package keeper_test

import (
	"testing"

	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/productscience/inference/testutil/sample"
	"github.com/productscience/inference/x/inference/types"
	"github.com/stretchr/testify/require"
)

func TestMaintenanceEligibilityLegacyAndReplay(t *testing.T) {
	for _, tracked := range []bool{false, true} {
		name := "in flight before upgrade"
		if tracked {
			name = "in flight after upgrade"
		}
		t.Run(name, func(t *testing.T) {
			k, ms, ctx := setupMaintenanceTest(t)
			participant := sample.AccAddress()
			addr := sdk.MustAccAddressFromBech32(participant)
			registerParticipant(t, k, ctx, participant)
			grantCredit(t, k, ctx, participant, 120)
			booked, err := ms.ScheduleMaintenance(ctx, &types.MsgScheduleMaintenance{
				Creator: participant, Participant: participant, StartHeight: 500, DurationBlocks: 10,
			})
			require.NoError(t, err)
			event := types.ConfirmationPoCEvent{EpochIndex: 2, TriggerHeight: 480, GenerationStartHeight: 482,
				Phase: types.ConfirmationPoCPhase_CONFIRMATION_POC_VALIDATION, MaintenanceReservationIds: []uint64{booked.ReservationId}}
			if tracked {
				require.NoError(t, k.TrackMaintenanceConfirmation(ctx, &event))
			}
			require.NoError(t, k.SetActiveConfirmationPoCEvent(ctx, event))
			require.NoError(t, k.ProcessMaintenanceTransitions(ctx.WithBlockHeight(500)))
			require.NoError(t, k.ProcessMaintenanceTransitions(ctx.WithBlockHeight(510)))

			next := &types.MsgScheduleMaintenance{Creator: participant, Participant: participant, StartHeight: 900, DurationBlocks: 10}
			at := ctx.WithBlockHeight(520)
			availability := func() bool {
				t.Helper()
				q, err := k.MaintenanceSchedulability(at, &types.QueryMaintenanceSchedulabilityRequest{Participant: participant, StartHeight: next.StartHeight, DurationBlocks: next.DurationBlocks})
				require.NoError(t, err)
				return q.Schedulable
			}
			require.False(t, availability())
			_, err = ms.ScheduleMaintenance(at, next)
			require.ErrorIs(t, err, types.ErrMaintenanceConfirmationPending)
			outcome := map[string]struct{}{participant: {}}
			require.NoError(t, k.SettleMaintenanceConfirmation(at, &event, outcome, nil))
			require.NoError(t, k.ClearActiveConfirmationPoCEvent(ctx))
			state := k.GetOrCreateMaintenanceState(ctx, addr)
			require.Equal(t, int64(509), state.ExcusedWindowEndHeight)
			require.Zero(t, state.PendingConfirmationHeight)
			require.False(t, availability())
			_, err = ms.ScheduleMaintenance(at, next)
			require.ErrorIs(t, err, types.ErrMaintenanceMeasurementRequired)

			// Neither an old result nor a distinct round whose measurement began
			// inside the excused window establishes an independent pass.
			for _, older := range []types.ConfirmationPoCEvent{
				{TriggerHeight: 479, GenerationStartHeight: 520},
				{TriggerHeight: 505, GenerationStartHeight: 509},
			} {
				require.NoError(t, k.SettleMaintenanceConfirmation(at, &older, nil, outcome))
				require.False(t, availability())
			}
			independent := types.ConfirmationPoCEvent{EpochIndex: 3, TriggerHeight: 515, GenerationStartHeight: 517}
			require.NoError(t, k.SettleMaintenanceConfirmation(at, &independent, nil, outcome))
			// Replayed capture, exemption and restoration leave the restored
			// allowance unchanged across the epoch boundary.
			require.NoError(t, k.TrackMaintenanceConfirmation(at, &event))
			require.NoError(t, k.SettleMaintenanceConfirmation(at, &event, outcome, nil))
			require.NoError(t, k.SettleMaintenanceConfirmation(at, &independent, nil, outcome))
			require.True(t, availability())
			_, err = ms.ScheduleMaintenance(at, next)
			require.NoError(t, err)
			require.Equal(t, uint64(100), k.GetOrCreateMaintenanceState(ctx, addr).CreditBlocks)
		})
	}
}

func TestMaintenanceEligibilityCanceledOrUnused(t *testing.T) {
	for _, cancel := range []bool{false, true} {
		name := "unused at evaluation"
		if cancel {
			name = "disabled before activation"
		}
		t.Run(name, func(t *testing.T) {
			k, ms, ctx := setupMaintenanceTest(t)
			participant := sample.AccAddress()
			registerParticipant(t, k, ctx, participant)
			grantCredit(t, k, ctx, participant, 100)
			first, err := ms.ScheduleMaintenance(ctx, &types.MsgScheduleMaintenance{Creator: participant, Participant: participant, StartHeight: 500, DurationBlocks: 1})
			require.NoError(t, err)
			event := types.ConfirmationPoCEvent{TriggerHeight: 480, GenerationStartHeight: 482, MaintenanceReservationIds: []uint64{first.ReservationId}}
			require.NoError(t, k.TrackMaintenanceConfirmation(ctx, &event))
			require.NoError(t, k.SetActiveConfirmationPoCEvent(ctx, event))
			params, err := k.GetParams(ctx)
			require.NoError(t, err)
			if cancel {
				params.MaintenanceParams.MaintenanceEnabled = false
				require.NoError(t, k.SetParams(ctx, params))
			}
			require.NoError(t, k.ProcessMaintenanceTransitions(ctx.WithBlockHeight(500)))
			if cancel {
				params.MaintenanceParams.MaintenanceEnabled = true
				require.NoError(t, k.SetParams(ctx, params))
			} else {
				require.NoError(t, k.ProcessMaintenanceTransitions(ctx.WithBlockHeight(501)))
				require.NoError(t, k.SettleMaintenanceConfirmation(ctx, &event, nil, nil))
			}
			addr := sdk.MustAccAddressFromBech32(participant)
			state := k.GetOrCreateMaintenanceState(ctx, addr)
			require.Zero(t, state.PendingConfirmationHeight)
			require.Zero(t, state.ExcusedWindowEndHeight)
			_, err = ms.ScheduleMaintenance(ctx.WithBlockHeight(510), &types.MsgScheduleMaintenance{Creator: participant, Participant: participant, StartHeight: 800, DurationBlocks: 1})
			require.NoError(t, err)
		})
	}
}

func TestVoidedMaintenanceConfirmationCanReleaseWithoutReservation(t *testing.T) {
	k, _, ctx := setupMaintenanceTest(t)
	participant := sample.AccAddress()
	addr := sdk.MustAccAddressFromBech32(participant)
	require.NoError(t, k.SetMaintenanceReservation(ctx, types.MaintenanceReservation{
		ReservationId: 1, Participant: participant, StartHeight: 500, DurationBlocks: 10,
		Status: types.MaintenanceReservationStatus_MAINTENANCE_RESERVATION_STATUS_COMPLETED,
	}))
	require.NoError(t, k.SetMaintenanceState(ctx, types.MaintenanceState{Participant: participant, ExcusedWindowEndHeight: 300}))
	event := types.ConfirmationPoCEvent{TriggerHeight: 480, MaintenanceReservationIds: []uint64{1}}
	require.NoError(t, k.TrackMaintenanceConfirmation(ctx, &event))
	require.Equal(t, []string{participant}, event.MaintenanceConfirmationParticipants)
	require.NoError(t, k.MaintenanceReservations.Remove(ctx, 1))
	event.EvaluationVoided = true
	require.Error(t, k.SettleMaintenanceConfirmation(ctx, &event, nil, map[string]struct{}{participant: {}}))
	require.NoError(t, k.SettleMaintenanceConfirmation(ctx, &event, nil, nil))
	state := k.GetOrCreateMaintenanceState(ctx, addr)
	require.Zero(t, state.PendingConfirmationHeight)
	require.Equal(t, int64(300), state.ExcusedWindowEndHeight)
}

func TestMaintenanceLifecycleFailureDoesNotPartiallyActivate(t *testing.T) {
	k, _, ctx := setupMaintenanceTest(t)
	// A malformed imported row fails after the transition has attempted to
	// update the reservation and indexes but before it can update its owner.
	r := types.MaintenanceReservation{
		ReservationId: 1, Participant: "invalid-participant", StartHeight: 150, DurationBlocks: 1,
		Status: types.MaintenanceReservationStatus_MAINTENANCE_RESERVATION_STATUS_SCHEDULED,
	}
	require.NoError(t, k.SetMaintenanceReservation(ctx, r))
	require.NoError(t, k.MaintenanceScheduledIndex.Set(ctx, r.ReservationId))
	require.NoError(t, k.SetMaintenanceTransition(ctx, r.StartHeight, r.ReservationId, uint32(types.MaintenanceTransitionType_MAINTENANCE_TRANSITION_TYPE_ACTIVATE)))
	require.NoError(t, k.ProcessMaintenanceTransitions(ctx.WithBlockHeight(r.StartHeight)))
	after, ok := k.GetMaintenanceReservation(ctx, r.ReservationId)
	require.True(t, ok)
	require.Equal(t, r.Status, after.Status)
	scheduled, err := k.MaintenanceScheduledIndex.Has(ctx, r.ReservationId)
	require.NoError(t, err)
	require.True(t, scheduled)
	active, err := k.MaintenanceActiveIndex.Has(ctx, r.ReservationId)
	require.NoError(t, err)
	require.False(t, active)
}

func TestMaintenanceLifecycleRetryActivation(t *testing.T) {
	for _, tc := range []struct {
		name     string
		duration uint64
		disabled bool
	}{
		{"missed first generation block while window is still open", 3, false},
		{"one block window expires before retry", 1, false},
		{"disable decision survives re-enable before retry", 3, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			k, ms, ctx := setupMaintenanceTest(t)
			participant := sample.AccAddress()
			addr := sdk.MustAccAddressFromBech32(participant)
			registerParticipant(t, k, ctx, participant)
			grantCredit(t, k, ctx, participant, 100)
			win, err := ms.ScheduleMaintenance(ctx, &types.MsgScheduleMaintenance{Creator: participant, Participant: participant, StartHeight: 500, DurationBlocks: tc.duration})
			require.NoError(t, err)
			state, ok := k.GetMaintenanceState(ctx, addr)
			require.True(t, ok)
			if tc.disabled {
				params, err := k.GetParams(ctx)
				require.NoError(t, err)
				params.MaintenanceParams.MaintenanceEnabled = false
				require.NoError(t, k.SetParams(ctx, params))
			}
			require.NoError(t, k.SetMaintenanceStateRawForTest(ctx, addr, []byte{0xff}))
			require.NoError(t, k.ProcessMaintenanceTransitions(ctx.WithBlockHeight(500)))
			r, ok := k.GetMaintenanceReservation(ctx, win.ReservationId)
			require.True(t, ok)
			require.Equal(t, types.MaintenanceReservationStatus_MAINTENANCE_RESERVATION_STATUS_SCHEDULED, r.Status)
			require.NoError(t, k.SetMaintenanceState(ctx, state))
			if tc.disabled {
				params, err := k.GetParams(ctx)
				require.NoError(t, err)
				params.MaintenanceParams.MaintenanceEnabled = true
				require.NoError(t, k.SetParams(ctx, params))
			}
			require.NoError(t, k.ProcessMaintenanceTransitions(ctx.WithBlockHeight(501)))
			r, ok = k.GetMaintenanceReservation(ctx, win.ReservationId)
			require.True(t, ok)
			require.Equal(t, types.MaintenanceReservationStatus_MAINTENANCE_RESERVATION_STATUS_CANCELED, r.Status)
			// A round snapshot shared only the first block of the promised
			// window; a later retry must not retroactively excuse that round.
			params, err := k.GetParams(ctx)
			require.NoError(t, err)
			event := types.ConfirmationPoCEvent{TriggerHeight: 501 - params.EpochParams.PocStageDuration - params.EpochParams.ConfirmationPoCGraceBlocks(), GenerationStartHeight: 501 - params.EpochParams.PocStageDuration, MaintenanceReservationIds: []uint64{win.ReservationId}}
			excused, err := k.MaintenanceAddressesForConfirmation(ctx, &event)
			require.NoError(t, err)
			require.NotContains(t, excused, participant)
			require.NoError(t, k.ProcessMaintenanceTransitions(ctx.WithBlockHeight(501)))
			require.NoError(t, k.ProcessMaintenanceTransitions(ctx.WithBlockHeight(500+int64(tc.duration))))
			final, ok := k.GetMaintenanceState(ctx, addr)
			require.True(t, ok)
			require.Zero(t, final.ScheduledReservationId)
			require.Zero(t, final.ActiveReservationId)
			require.Equal(t, uint64(100), final.CreditBlocks)
		})
	}
}

func TestMaintenanceLifecycleRetryCompletionEndsProtectionOnTime(t *testing.T) {
	k, ms, ctx := setupMaintenanceTest(t)
	participant := sample.AccAddress()
	addr := sdk.MustAccAddressFromBech32(participant)
	registerParticipant(t, k, ctx, participant)
	grantCredit(t, k, ctx, participant, 100)
	win, err := ms.ScheduleMaintenance(ctx, &types.MsgScheduleMaintenance{Creator: participant, Participant: participant, StartHeight: 500, DurationBlocks: 1})
	require.NoError(t, err)
	require.NoError(t, k.SetEffectiveEpochIndex(ctx, 7))
	require.NoError(t, k.ProcessMaintenanceTransitions(ctx.WithBlockHeight(500)))
	state, ok := k.GetMaintenanceState(ctx, addr)
	require.True(t, ok)
	require.NoError(t, k.SetMaintenanceStateRawForTest(ctx, addr, []byte{0xff}))
	require.NoError(t, k.ProcessMaintenanceTransitions(ctx.WithBlockHeight(501)))
	require.NoError(t, k.SetMaintenanceState(ctx, state))
	require.False(t, k.IsParticipantInActiveMaintenance(ctx.WithBlockHeight(501), addr))
	require.NotContains(t, k.CollectActiveMaintenanceAddresses(ctx.WithBlockHeight(501)), participant)
	require.NoError(t, k.SetEffectiveEpochIndex(ctx, 8))
	require.NoError(t, k.ProcessMaintenanceTransitions(ctx.WithBlockHeight(502)))
	after, ok := k.GetMaintenanceState(ctx, addr)
	require.True(t, ok)
	require.Zero(t, after.ActiveReservationId)
	require.Equal(t, uint64(7), after.LastMaintenanceEndEpoch)
	r, ok := k.GetMaintenanceReservation(ctx, win.ReservationId)
	require.True(t, ok)
	require.Equal(t, types.MaintenanceReservationStatus_MAINTENANCE_RESERVATION_STATUS_COMPLETED, r.Status)
}

func TestMaintenanceCancellationRetriesUnreadableConfirmationCandidate(t *testing.T) {
	k, ms, ctx := setupMaintenanceTest(t)
	participant := sample.AccAddress()
	addr := sdk.MustAccAddressFromBech32(participant)
	registerParticipant(t, k, ctx, participant)
	grantCredit(t, k, ctx, participant, 100)
	win, err := ms.ScheduleMaintenance(ctx, &types.MsgScheduleMaintenance{Creator: participant, Participant: participant, StartHeight: 500, DurationBlocks: 1})
	require.NoError(t, err)
	other := types.MaintenanceReservation{Participant: sample.AccAddress(), ReservationId: win.ReservationId + 1, StartHeight: 500, DurationBlocks: 1, Status: types.MaintenanceReservationStatus_MAINTENANCE_RESERVATION_STATUS_SCHEDULED}
	require.NoError(t, k.SetMaintenanceReservation(ctx, other))
	event := types.ConfirmationPoCEvent{TriggerHeight: 480, GenerationStartHeight: 482, MaintenanceReservationIds: []uint64{win.ReservationId, other.ReservationId}}
	require.NoError(t, k.TrackMaintenanceConfirmation(ctx, &event))
	require.NoError(t, k.SetActiveConfirmationPoCEvent(ctx, event))
	params, err := k.GetParams(ctx)
	require.NoError(t, err)
	params.MaintenanceParams.MaintenanceEnabled = false
	require.NoError(t, k.SetParams(ctx, params))

	require.NoError(t, k.MaintenanceReservations.Remove(ctx, other.ReservationId))
	require.NoError(t, k.ProcessMaintenanceTransitions(ctx.WithBlockHeight(500)))
	before, ok := k.GetMaintenanceState(ctx, addr)
	require.True(t, ok)
	require.Equal(t, uint64(99), before.CreditBlocks)
	require.Equal(t, win.ReservationId, before.ScheduledReservationId)
	require.Equal(t, int64(480), before.PendingConfirmationHeight)
	require.NoError(t, k.SetMaintenanceReservation(ctx, other))
	require.NoError(t, k.ProcessMaintenanceTransitions(ctx.WithBlockHeight(501)))
	require.NoError(t, k.ProcessMaintenanceTransitions(ctx.WithBlockHeight(501)))
	after, ok := k.GetMaintenanceState(ctx, addr)
	require.True(t, ok)
	require.Equal(t, uint64(100), after.CreditBlocks)
	require.Zero(t, after.ScheduledReservationId)
	require.Zero(t, after.PendingConfirmationHeight)
}
