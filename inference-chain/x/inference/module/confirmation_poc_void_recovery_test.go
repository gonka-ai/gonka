package inference

import (
	"testing"

	"cosmossdk.io/collections"
	storetypes "cosmossdk.io/store/types"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/productscience/inference/testutil"
	"github.com/productscience/inference/x/inference/keeper"
	"github.com/productscience/inference/x/inference/types"
	"github.com/stretchr/testify/require"
)

func TestVoidWithUnreadableBookingStateLeavesDrawAvailable(t *testing.T) {
	for _, tc := range []struct {
		name        string
		earlierDebt int64
	}{
		{"unused allowance becomes available", 0}, {"earlier exemption still needs a pass", 1500},
	} {
		t.Run(tc.name, func(t *testing.T) {
			am, k, ctx, _ := maintenanceConfirmationApp(t)
			addr := sdk.MustAccAddressFromBech32(testutil.Executor)
			scheduleConfirmationMaintenance(t, k, ctx, 1800, 2036, 1)
			event := triggerMaintenanceConfirmation(t, am, k, ctx, 2000)
			event.Phase = types.ConfirmationPoCPhase_CONFIRMATION_POC_VALIDATION
			require.NoError(t, k.SetConfirmationPoCEvent(ctx, event))
			require.NoError(t, k.SetActiveConfirmationPoCEvent(ctx, event))
			require.NoError(t, k.ProcessMaintenanceTransitions(ctx.WithBlockHeight(2036)))
			require.NoError(t, k.ProcessMaintenanceTransitions(ctx.WithBlockHeight(2037)))
			state := k.GetOrCreateMaintenanceState(ctx, addr)
			require.Equal(t, event.TriggerHeight, state.PendingConfirmationHeight)
			state.ExcusedWindowEndHeight = tc.earlierDebt
			require.NoError(t, k.SetMaintenanceState(ctx, state))

			// Change just one account's encoded allowance, preserving all draw
			// state and the resolver's durable list of captured participants.
			key, err := collections.EncodeKeyWithPrefix(types.MaintenanceStatesPrefix.Bytes(), sdk.AccAddressKey, addr)
			require.NoError(t, err)
			raw := ctx.MultiStore().(interface{ GetStoreByName(string) storetypes.Store }).GetStoreByName(types.StoreKey).(storetypes.KVStore)
			raw.Set(key, []byte{0xff})
			_, err = k.MaintenanceStates.Get(ctx, addr)
			require.Error(t, err)

			params, err := k.GetParams(ctx)
			require.NoError(t, err)
			epoch, ok := k.GetEffectiveEpoch(ctx)
			require.True(t, ok)
			ec := types.NewEpochContext(*epoch, *params.EpochParams)
			completion := event.GetValidationEnd(params.EpochParams) + 1
			clearance := completion + params.EpochParams.SetNewValidatorsDelay
			transition := func(height int64) error {
				return am.handleConfirmationPoCPhaseTransitions(ctx.WithBlockHeight(height), height, &ec, params.EpochParams)
			}
			require.ErrorContains(t, transition(completion), "evaluation pending")
			require.NoError(t, transition(clearance))
			stored, found, err := k.GetConfirmationPoCEvent(ctx, event.EpochIndex, event.EventSequence)
			require.NoError(t, err)
			require.True(t, found)
			require.True(t, stored.EvaluationVoided)
			require.Equal(t, types.ConfirmationPoCPhase_CONFIRMATION_POC_COMPLETED, stored.Phase)
			// A succeeding draw is possible at the usual time, even before repair.
			next := triggerMaintenanceConfirmation(t, am, k, ctx, clearance)
			require.Greater(t, next.TriggerHeight, event.TriggerHeight)
			require.Empty(t, next.MaintenanceReservationIds)

			// Repair the original record without erasing its pending mark or earlier debt.
			require.NoError(t, k.SetMaintenanceState(ctx, state))
			at := ctx.WithBlockHeight(clearance + 1)
			view, err := k.MaintenanceStatus(at, &types.QueryMaintenanceStatusRequest{Participant: testutil.Executor})
			require.NoError(t, err)
			require.Zero(t, view.State.PendingConfirmationHeight)
			require.Equal(t, event.TriggerHeight, view.State.LastSettledConfirmationHeight)
			require.Equal(t, tc.earlierDebt, view.State.ExcusedWindowEndHeight)
			q, err := k.MaintenanceSchedulability(at, &types.QueryMaintenanceSchedulabilityRequest{
				Participant: testutil.Executor, StartHeight: 4000, DurationBlocks: 1,
			})
			require.NoError(t, err)
			require.Equal(t, tc.earlierDebt == 0, q.Schedulable)
			_, err = keeper.NewMsgServerImpl(k).ScheduleMaintenance(at, &types.MsgScheduleMaintenance{
				Creator: testutil.Executor, Participant: testutil.Executor, StartHeight: 4000, DurationBlocks: 1,
			})
			if tc.earlierDebt == 0 {
				require.NoError(t, err)
				require.Zero(t, k.GetOrCreateMaintenanceState(ctx, addr).PendingConfirmationHeight)
			} else {
				require.ErrorIs(t, err, types.ErrMaintenanceMeasurementRequired)
			}
		})
	}
}
