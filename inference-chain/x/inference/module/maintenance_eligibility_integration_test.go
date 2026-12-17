package inference

import (
	"testing"

	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/productscience/inference/testutil"
	"github.com/productscience/inference/x/inference/keeper"
	"github.com/productscience/inference/x/inference/types"
	"github.com/stretchr/testify/require"
)

// Exercise both public booking paths with disjoint dates and sufficient credit.
func TestMaintenanceSecondBookingAfterIndependentConfirmation(t *testing.T) {
	am, k, ctx, collateral := maintenanceConfirmationApp(t)
	host, found := k.GetParticipant(ctx, testutil.Executor)
	require.True(t, found)
	host.ValidatorKey = "test-validator-key"
	require.NoError(t, k.SetParticipant(ctx, host))
	server := keeper.NewMsgServerImpl(k)
	addr := sdk.MustAccAddressFromBech32(testutil.Executor)
	msg := &types.MsgScheduleMaintenance{
		Creator: testutil.Executor, Participant: testutil.Executor, StartHeight: 4000, DurationBlocks: 10,
	}
	checkBooking := func(height int64, available bool) {
		t.Helper()
		at := ctx.WithBlockHeight(height)
		answer, err := k.MaintenanceSchedulability(at, &types.QueryMaintenanceSchedulabilityRequest{
			Participant: msg.Participant, StartHeight: msg.StartHeight, DurationBlocks: msg.DurationBlocks,
		})
		require.NoError(t, err)
		require.Equal(t, available, answer.Schedulable, "at %d: %s", height, answer.RejectionReason)
		before := k.GetOrCreateMaintenanceState(at, addr).CreditBlocks
		_, err = server.ScheduleMaintenance(at, msg)
		if available {
			require.NoError(t, err)
			require.Equal(t, before-msg.DurationBlocks, k.GetOrCreateMaintenanceState(at, addr).CreditBlocks)
		} else {
			require.Error(t, err)
			require.Equal(t, err.Error(), answer.RejectionReason)
			require.Equal(t, before, k.GetOrCreateMaintenanceState(at, addr).CreditBlocks)
		}
	}
	first := scheduleConfirmationMaintenance(t, k, ctx, 1800, 1999, 39)
	checkBooking(1801, false)
	require.NoError(t, k.ProcessMaintenanceTransitions(ctx.WithBlockHeight(1999)))
	checkBooking(1999, false)
	waived := triggerMaintenanceConfirmation(t, am, k, ctx, 2000)
	require.Equal(t, []uint64{first}, waived.MaintenanceReservationIds)
	require.NoError(t, k.ProcessMaintenanceTransitions(ctx.WithBlockHeight(2038)))
	checkBooking(2038, false)
	require.NoError(t, am.updateConfirmationWeights(ctx.WithBlockHeight(2281), &waived))
	requireUnchangedConfirmationWeightAndRatio(t, k, ctx)
	require.Zero(t, collateral.calls)
	require.NoError(t, k.ClearActiveConfirmationPoCEvent(ctx))
	checkBooking(2401, false)

	// Supply the host's commitment and the validator's reading for the assigned model.
	measured := triggerMaintenanceConfirmation(t, am, k, ctx, 2500)
	require.Empty(t, measured.MaintenanceReservationIds)
	require.NoError(t, k.SetPreservedNodesSnapshot(ctx, types.PreservedNodesSnapshot{EpisodeAnchorHeight: measured.TriggerHeight}))
	snapshot, found, err := k.GetPoCValidationSnapshot(ctx, measured.TriggerHeight)
	require.NoError(t, err)
	require.True(t, found)
	snapshot.TotalNetworkWeight = 100
	require.NoError(t, k.SetPoCValidationSnapshot(ctx, snapshot))
	require.NoError(t, k.SetRandomSeed(ctx, types.RandomSeed{Participant: testutil.Executor, EpochIndex: measured.EpochIndex, Signature: "test-seed"}))
	require.NoError(t, k.SetPoCV2StoreCommit(ctx, types.PoCV2StoreCommit{
		ParticipantAddress: testutil.Executor, PocStageStartBlockHeight: measured.TriggerHeight,
		ModelId: "m1", Count: 100, RootHash: make([]byte, 32), CommitBlockHeight: measured.GenerationStartHeight,
	}))
	require.NoError(t, k.SetMLNodeWeightDistribution(ctx, types.MLNodeWeightDistribution{
		ParticipantAddress: testutil.Executor, PocStageStartBlockHeight: measured.TriggerHeight, ModelId: "m1",
		Weights: []*types.MLNodeWeight{{NodeId: "n1", Weight: 100}},
	}))
	require.NoError(t, k.SetPocValidationV2(ctx, types.PoCValidationV2{
		ParticipantAddress: testutil.Executor, ValidatorParticipantAddress: testutil.Validator,
		PocStageStartBlockHeight: measured.TriggerHeight, ValidatedWeight: 100, ModelId: "m1",
	}))
	require.NoError(t, am.updateConfirmationWeights(ctx.WithBlockHeight(2781), &measured))
	p, ok := k.GetParticipant(ctx, testutil.Executor)
	require.True(t, ok)
	requireRatioEqual(t, p.CurrentEpochStats.ConfirmationPoCRatio, 1, 1)
	require.NoError(t, k.ClearActiveConfirmationPoCEvent(ctx))
	checkBooking(2901, true)
}

func TestMaintenanceWindowCannotCoverTwoConfirmationRounds(t *testing.T) {
	am, k, ctx, _ := maintenanceConfirmationApp(t)
	params, err := k.GetParams(ctx)
	require.NoError(t, err)
	// A governance-configured maximum above the safe duration must not let a
	// single booking cover the last block of one round and the first of the next.
	params.MaintenanceParams.MaintenanceMaxWindowBlocks = 400
	require.NoError(t, k.SetParams(ctx, params))
	const start int64 = 2036
	at := ctx.WithBlockHeight(1800)
	schedulable, err := k.MaintenanceSchedulability(at, &types.QueryMaintenanceSchedulabilityRequest{
		Participant: testutil.Executor, StartHeight: start, DurationBlocks: 368,
	})
	require.NoError(t, err)
	require.False(t, schedulable.Schedulable)
	_, err = keeper.NewMsgServerImpl(k).ScheduleMaintenance(at, &types.MsgScheduleMaintenance{
		Creator: testutil.Executor, Participant: testutil.Executor, StartHeight: start, DurationBlocks: 368,
	})
	require.ErrorIs(t, err, types.ErrMaintenanceDurationExceeded)
	require.Equal(t, err.Error(), schedulable.RejectionReason)

	id := scheduleConfirmationMaintenance(t, k, ctx, 1800, start, 367)
	first := triggerMaintenanceConfirmation(t, am, k, ctx, 2000)
	require.Equal(t, []uint64{id}, first.MaintenanceReservationIds)
	epoch, ok := k.GetEffectiveEpoch(ctx)
	require.True(t, ok)
	timing := params.EpochParams
	ec := types.NewEpochContext(*epoch, *timing)
	transition := func(height int64) {
		t.Helper()
		require.NoError(t, am.handleConfirmationPoCPhaseTransitions(ctx.WithBlockHeight(height), height, &ec, timing))
	}

	transition(first.GenerationStartHeight)
	require.Equal(t, start, first.GetGenerationEnd(timing))
	require.NoError(t, k.ProcessMaintenanceTransitions(ctx.WithBlockHeight(start)))
	transition(first.GetValidationStart(timing))
	// Supply the same enforced model snapshot as the fixture after the
	// phase transition captures validator availability from the mock app.
	require.NoError(t, k.SetPoCValidationSnapshot(ctx, types.PoCValidationSnapshot{
		PocStageStartHeight: first.TriggerHeight,
		ModelVotingPowers: []*types.ModelVotingPowers{{
			ModelId: "m1", VotingPowers: []*types.VotingPowerEntry{{Address: testutil.Validator, VotingPower: 100}},
		}},
	}))
	completion := first.GetValidationEnd(timing) + 1
	transition(completion)
	earliestNext := completion + timing.SetNewValidatorsDelay
	transition(earliestNext - 1)
	_, active, err := k.GetActiveConfirmationPoCEvent(ctx)
	require.NoError(t, err)
	require.True(t, active)
	transition(earliestNext)
	second := triggerMaintenanceConfirmation(t, am, k, ctx, earliestNext)
	require.Equal(t, start+367, second.GenerationStartHeight)
	require.Empty(t, second.MaintenanceReservationIds)
	require.NoError(t, k.ProcessMaintenanceTransitions(ctx.WithBlockHeight(second.GenerationStartHeight)))
}
