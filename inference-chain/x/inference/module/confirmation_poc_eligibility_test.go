package inference

import (
	"context"
	"errors"
	"testing"

	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/productscience/inference/testutil"
	"github.com/productscience/inference/x/inference/keeper"
	"github.com/productscience/inference/x/inference/types"
	"github.com/stretchr/testify/require"
)

func TestMaintenanceRecoveryRequiresMeasuredGenerationDuty(t *testing.T) {
	alpha := &types.ConfirmationPoCParams{AlphaThreshold: types.DecimalFromFloat(0.5)}
	require.True(t, qualifiesForMaintenanceRecovery(909, 2000, alpha), "exactly alpha")
	require.False(t, qualifiesForMaintenanceRecovery(908, 2000, alpha))
	require.False(t, qualifiesForMaintenanceRecovery(0, 2000, alpha))
	require.False(t, qualifiesForMaintenanceRecovery(100, 0, alpha))
	for _, disabled := range []*types.ConfirmationPoCParams{nil, {}, {AlphaThreshold: types.DecimalFromFloat(0)}} {
		require.True(t, qualifiesForMaintenanceRecovery(909, 1000, disabled))
		require.False(t, qualifiesForMaintenanceRecovery(908, 1000, disabled))
		require.False(t, qualifiesForMaintenanceRecovery(0, 1000, disabled))
	}
	require.False(t, qualifiesForMaintenanceRecovery(100, 100, &types.ConfirmationPoCParams{AlphaThreshold: types.DecimalFromFloat(-1)}))

	const host = "host"
	nodes := func(preserved, generating int64) []*types.ActiveParticipant {
		return []*types.ActiveParticipant{{
			Index: host, Models: []string{"m"},
			MlNodes: []*types.ModelMLNodes{{MlNodes: []*types.MLNodeInfo{
				{NodeId: "preserved", PocWeight: preserved},
				{NodeId: "generating", PocWeight: generating},
			}}},
		}}
	}
	snapshot := &types.PreservedNodesSnapshot{ModelPreservedNodes: []*types.ModelPreservedNodes{{
		ModelId: "m", Participants: []*types.ParticipantPreservedNodes{{ParticipantId: host, NodeIds: []string{"preserved"}}},
	}}}
	scales := []*types.ConfirmationWeightScale{{ModelId: "m", EffectiveCoefficient: types.DecimalFromFloat(0.5)}}
	preserved, expected := confirmationWeightsByAssignment(nodes(99, 3), snapshot, scales)
	require.Equal(t, int64(49), preserved[host])
	require.Equal(t, int64(1), expected[host])
	for _, tc := range []struct {
		generation int64
		pass       bool
	}{
		{0, false}, // preserved-only
		{1, false}, // one half-unit cannot become credit through cross-assignment rounding
		{2, true},  // the assigned generation duty is fulfilled
	} {
		_, measured := confirmationWeightsByAssignment(nodes(99, tc.generation), snapshot, scales)
		require.Equal(t, tc.pass, qualifiesForMaintenanceRecovery(measured[host], expected[host], alpha))
	}
}

func TestConfirmationMaintenanceEvaluationRetryAndVoid(t *testing.T) {
	for _, tc := range []struct {
		name    string
		recover bool
	}{
		{"successful retry", true}, {"void at normal clearance", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			am, k, ctx, collateral := maintenanceConfirmationApp(t)
			const trigger int64 = 2000
			const start int64 = 2036
			scheduleConfirmationMaintenance(t, k, ctx, 1800, start, 1)
			event := triggerMaintenanceConfirmation(t, am, k, ctx, trigger)
			require.NoError(t, k.ProcessMaintenanceTransitions(ctx.WithBlockHeight(start)))
			require.NoError(t, k.ProcessMaintenanceTransitions(ctx.WithBlockHeight(start+1)))
			event.Phase = types.ConfirmationPoCPhase_CONFIRMATION_POC_VALIDATION
			require.NoError(t, k.SetConfirmationPoCEvent(ctx, event))
			require.NoError(t, k.SetActiveConfirmationPoCEvent(ctx, event))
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

			oldLoad := loadChallengeSkipTargets
			t.Cleanup(func() { loadChallengeSkipTargets = oldLoad })
			loadChallengeSkipTargets = func(keeper.Keeper, context.Context, uint64) (map[string]struct{}, error) {
				return nil, errors.New("temporarily unreadable challenge exclusions")
			}
			require.ErrorContains(t, transition(completion), "evaluation pending")
			addr := sdk.MustAccAddressFromBech32(testutil.Executor)
			held := k.GetOrCreateMaintenanceState(ctx, addr)
			require.Equal(t, trigger, held.PendingConfirmationHeight)
			require.Zero(t, held.ExcusedWindowEndHeight)
			active, ok, err := k.GetActiveConfirmationPoCEvent(ctx)
			require.NoError(t, err)
			require.True(t, ok)
			require.Equal(t, types.ConfirmationPoCPhase_CONFIRMATION_POC_VALIDATION, active.Phase)
			_, ok, err = k.GetPoCValidationSnapshot(ctx, trigger)
			require.NoError(t, err)
			require.True(t, ok)
			if tc.recover {
				loadChallengeSkipTargets = oldLoad
				require.NoError(t, transition(completion+1))
				require.NoError(t, transition(completion+2))
			}
			require.NoError(t, transition(clearance))
			final := k.GetOrCreateMaintenanceState(ctx, addr)
			require.Zero(t, final.PendingConfirmationHeight)
			require.Equal(t, trigger, final.LastSettledConfirmationHeight)
			if tc.recover {
				require.Equal(t, start, final.ExcusedWindowEndHeight)
			} else {
				require.Zero(t, final.ExcusedWindowEndHeight)
			}
			stored, found, err := k.GetConfirmationPoCEvent(ctx, event.EpochIndex, event.EventSequence)
			require.NoError(t, err)
			require.True(t, found)
			require.Equal(t, types.ConfirmationPoCPhase_CONFIRMATION_POC_COMPLETED, stored.Phase)
			require.Equal(t, !tc.recover, stored.EvaluationVoided)
			_, found, err = k.GetPoCValidationSnapshot(ctx, trigger)
			require.NoError(t, err)
			require.False(t, found)
			_, activeNow, err := k.GetActiveConfirmationPoCEvent(ctx)
			require.NoError(t, err)
			require.False(t, activeNow)
			require.Zero(t, collateral.calls)
			requireUnchangedConfirmationWeightAndRatio(t, k, ctx)
		})
	}
}

func TestMaintenanceSpendsOnlyForAnEnforcedDuty(t *testing.T) {
	for _, tc := range []struct {
		name string
		used bool
	}{
		{"ordinary", true}, {"tracking", false}, {"challenge", false}, {"all preserved", false}, {"no snapshot", false},
		{"fractional duty reduces normal weight", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			am, k, ctx, _ := maintenanceConfirmationApp(t)
			scheduleConfirmationMaintenance(t, k, ctx, 1800, 2036, 1)
			event := triggerMaintenanceConfirmation(t, am, k, ctx, 2000)
			require.NoError(t, k.ProcessMaintenanceTransitions(ctx.WithBlockHeight(2036)))
			require.NoError(t, k.ProcessMaintenanceTransitions(ctx.WithBlockHeight(2037)))
			snap := types.PreservedNodesSnapshot{EpisodeAnchorHeight: event.TriggerHeight}
			switch tc.name {
			case "tracking":
				event.Recipe.Tracking = true
			case "challenge":
				require.NoError(t, k.SetPoCChallenge(ctx, types.PoCChallenge{
					EpochIndex: 2, Target: testutil.Executor, StartHeight: 1900,
				}))
			case "fractional duty reduces normal weight":
				group, found := k.GetEpochGroupData(ctx, 2, "")
				require.True(t, found)
				group.ConfirmationWeightScales[0].EffectiveCoefficient = types.DecimalFromFloat(0.5)
				k.SetEpochGroupData(ctx, group)
				participants, found := k.GetActiveParticipants(ctx, 2)
				require.True(t, found)
				// Combined measurement would be 1 unit. Each node in isolation
				// rounds to 0, so the ordinary evaluation would reduce weight.
				participants.Participants[0].MlNodes[0].MlNodes = []*types.MLNodeInfo{
					{NodeId: "n1", PocWeight: 1}, {NodeId: "n2", PocWeight: 1},
				}
				require.NoError(t, k.SetActiveParticipants(ctx, participants))
				fallthrough
			case "all preserved":
				snap.ModelPreservedNodes = []*types.ModelPreservedNodes{{
					ModelId: "m1", Participants: []*types.ParticipantPreservedNodes{{ParticipantId: testutil.Executor, NodeIds: []string{"n1"}}},
				}}
			case "no snapshot":
				require.NoError(t, k.DeletePoCValidationSnapshot(ctx, event.TriggerHeight))
			}
			require.NoError(t, k.SetPreservedNodesSnapshot(ctx, snap))
			require.NoError(t, am.updateConfirmationWeights(ctx.WithBlockHeight(2281), &event))
			addr := sdk.MustAccAddressFromBech32(testutil.Executor)
			state := k.GetOrCreateMaintenanceState(ctx, addr)
			require.Equal(t, event.TriggerHeight, state.LastSettledConfirmationHeight)
			require.Zero(t, state.PendingConfirmationHeight)
			require.Equal(t, tc.used, state.ExcusedWindowEndHeight > 0)
		})
	}
}
