package inference

import (
	"context"
	"testing"

	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/stretchr/testify/require"

	"github.com/productscience/inference/testutil"
	"github.com/productscience/inference/x/inference/types"
)

type confirmationRound struct {
	submittedWeights       map[string]int64
	isValidated            bool
	preservedMembers       []string
	mostlyPreservedMembers []string
	challengedMembers      []string
	raisedAlpha            float64
}

// Test flow:
//  1. Epoch 1 has a veteran (weight 100, all model-a voting power) and a delegator (weight 49), each with a large and a small node. Every case runs without a model limit and with credit scales 1 and 0.5.
//  2. Run the confirmation PoC rounds of the case. A void round must leave members, weights and ratios as they were.
//  3. Run the next PoC: voting powers come from the live group, a newcomer submits nonces and the veteran votes them valid.
//  4. Form epoch 2. It must succeed and seat the newcomer.
//  5. Check which rounds were void, why, and which members were still active after them.
func TestConfirmationPoC_NextEpochFormsAfterEveryMemberFails(t *testing.T) {
	t.Run("no model limit", func(t *testing.T) { testNextEpochFormsAfterEveryMemberFails(t, nil) })
	t.Run("credit scale 1", func(t *testing.T) { testNextEpochFormsAfterEveryMemberFails(t, dec(1, 0)) })
	t.Run("credit scale 0.5", func(t *testing.T) { testNextEpochFormsAfterEveryMemberFails(t, dec(5, -1)) })
}

func testNextEpochFormsAfterEveryMemberFails(t *testing.T, creditScale *types.Decimal) {
	const veteran, delegator = testutil.Validator, testutil.Validator2
	const veteranWeight, delegatorWeight, newcomerWeight = int64(100), int64(49), int64(100)
	fullWeights := map[string]int64{veteran: veteranWeight, delegator: delegatorWeight}
	veteranPasses := confirmationRound{submittedWeights: map[string]int64{veteran: veteranWeight}, isValidated: true}
	delegatorPasses := confirmationRound{submittedWeights: map[string]int64{delegator: delegatorWeight}, isValidated: true}
	lowWeights := map[string]int64{veteran: veteranWeight / 10, delegator: delegatorWeight / 10}
	lowVeteranFullDelegator := map[string]int64{veteran: veteranWeight / 10, delegator: delegatorWeight}
	delegatorLowWeight := map[string]int64{delegator: delegatorWeight / 10}
	partialVeteranLowDelegator := map[string]int64{veteran: veteranWeight * 3 / 10, delegator: delegatorWeight / 10}
	veteranSmallNodeWeight := map[string]int64{veteran: smallNodeWeight(veteranWeight)}
	reducedWeights := map[string]int64{veteran: veteranWeight * 6 / 10, delegator: delegatorWeight * 6 / 10}

	for _, testCase := range []struct {
		name              string
		rounds            []confirmationRound
		wantVoidReasons   []string
		wantActiveMembers []string
	}{
		{
			name:              "one member fails",
			rounds:            []confirmationRound{veteranPasses},
			wantVoidReasons:   []string{confirmationNotVoid},
			wantActiveMembers: []string{veteran},
		},
		{
			name:              "every member is preserved",
			rounds:            []confirmationRound{{preservedMembers: []string{veteran, delegator}}},
			wantVoidReasons:   []string{confirmationNotVoid},
			wantActiveMembers: []string{veteran, delegator},
		},
		{
			name:              "nobody submits nonces",
			rounds:            []confirmationRound{{}},
			wantVoidReasons:   []string{confirmationVoidNoAcceptedWeight},
			wantActiveMembers: []string{veteran, delegator},
		},
		{
			name:              "nobody validates",
			rounds:            []confirmationRound{{submittedWeights: fullWeights}},
			wantVoidReasons:   []string{confirmationVoidNoAcceptedWeight},
			wantActiveMembers: []string{veteran, delegator},
		},
		{
			name:              "each member is preserved in one of two empty rounds",
			rounds:            []confirmationRound{{preservedMembers: []string{veteran}}, {preservedMembers: []string{delegator}}},
			wantVoidReasons:   []string{confirmationVoidNoAcceptedWeight, confirmationVoidNoAcceptedWeight},
			wantActiveMembers: []string{veteran, delegator},
		},
		{
			name:              "every member falls below alpha",
			rounds:            []confirmationRound{{submittedWeights: lowWeights, isValidated: true}},
			wantVoidReasons:   []string{confirmationVoidNoPassingMember},
			wantActiveMembers: []string{veteran, delegator},
		},
		{
			name: "every member repeats a reading that a raised alpha no longer accepts",
			rounds: []confirmationRound{
				{submittedWeights: reducedWeights, isValidated: true},
				{submittedWeights: reducedWeights, isValidated: true, raisedAlpha: 0.9},
			},
			wantVoidReasons:   []string{confirmationNotVoid, confirmationVoidNoPassingMember},
			wantActiveMembers: []string{veteran, delegator},
		},
		{
			name:              "every member falls below alpha except a challenged one",
			rounds:            []confirmationRound{{submittedWeights: lowVeteranFullDelegator, isValidated: true, challengedMembers: []string{delegator}}},
			wantVoidReasons:   []string{confirmationVoidNoPassingMember},
			wantActiveMembers: []string{veteran, delegator},
		},
		{
			name:              "every measured member falls below alpha while another member is preserved",
			rounds:            []confirmationRound{{submittedWeights: delegatorLowWeight, isValidated: true, preservedMembers: []string{veteran}}},
			wantVoidReasons:   []string{confirmationVoidNoPassingMember},
			wantActiveMembers: []string{veteran, delegator},
		},
		{
			name:              "every measured member falls below alpha while a preserved one also submits nonces",
			rounds:            []confirmationRound{{submittedWeights: partialVeteranLowDelegator, isValidated: true, preservedMembers: []string{veteran}}},
			wantVoidReasons:   []string{confirmationVoidNoPassingMember},
			wantActiveMembers: []string{veteran, delegator},
		},
		{
			name:              "every member falls below alpha on its measured nodes while one is mostly preserved",
			rounds:            []confirmationRound{{submittedWeights: lowWeights, isValidated: true, mostlyPreservedMembers: []string{veteran}}},
			wantVoidReasons:   []string{confirmationVoidNoPassingMember},
			wantActiveMembers: []string{veteran, delegator},
		},
		{
			name:              "one member fails while a mostly preserved one passes on its measured node",
			rounds:            []confirmationRound{{submittedWeights: veteranSmallNodeWeight, isValidated: true, mostlyPreservedMembers: []string{veteran}}},
			wantVoidReasons:   []string{confirmationNotVoid},
			wantActiveMembers: []string{veteran},
		},
		{
			name:              "the last member fails while a removed member passes",
			rounds:            []confirmationRound{veteranPasses, delegatorPasses},
			wantVoidReasons:   []string{confirmationNotVoid, confirmationVoidNoAcceptedWeight},
			wantActiveMembers: []string{veteran},
		},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			fixture := newFormationRecoveryFixture(t, noopCollateralKeeper{}, 0, 2)
			fixture.enableConfirmationPoC(t, fullWeights, creditScale)

			voidReasons := []string{}
			for sequence, round := range testCase.rounds {
				before := fixture.confirmationState(t)
				voidReason := fixture.runConfirmationRound(t, uint64(sequence), round)
				if voidReason != confirmationNotVoid {
					require.Equal(t, before, fixture.confirmationState(t))
				}
				voidReasons = append(voidReasons, voidReason)
			}
			activeMembers := []string{}
			for _, participant := range fixture.confirmationState(t).participants {
				if participant.Status == types.ParticipantStatus_ACTIVE {
					activeMembers = append(activeMembers, participant.Index)
				}
			}

			fixture.addFreshPoC(t, newcomerWeight)
			pocStart := fixture.upcomingEpoch.PocStartBlockHeight
			require.NoError(t, fixture.keeper.DeletePoCValidationSnapshot(fixture.ctx, pocStart))
			fixture.module.captureValidationSnapshot(fixture.ctx, pocStart, pocStart, "regular PoC")
			require.NoError(t, fixture.module.onEndOfPoCValidationStage(fixture.ctx, 250, 1_000))
			formed, found := fixture.keeper.GetActiveParticipants(fixture.ctx, fixture.upcomingEpoch.Index)
			require.True(t, found)
			require.Len(t, formed.Participants, 1)
			require.Equal(t, fixture.newcomer, formed.Participants[0].Index)

			require.Equal(t, testCase.wantVoidReasons, voidReasons)
			require.Equal(t, testCase.wantActiveMembers, activeMembers)
		})
	}
}

func (f *formationRecoveryFixture) enableConfirmationPoC(t *testing.T, weights map[string]int64, creditScale *types.Decimal) {
	t.Helper()
	f.setAlphaThreshold(t, 0.5)
	require.NoError(t, f.keeper.PrecomputeSPRTValues(f.ctx))
	f.keeper.BankKeeper = noopBookkeepingBankKeeper{}
	f.module.keeper.BankKeeper = noopBookkeepingBankKeeper{}

	rootGroup, found := f.keeper.GetEpochGroupData(f.ctx, f.currentEpoch.Index, "")
	require.True(t, found)
	rootGroup.ConfirmationWeightScales[0].CreditScale = creditScale
	active := types.ActiveParticipants{EpochId: f.currentEpoch.Index, CapWeightApplied: true}
	for _, member := range rootGroup.ValidationWeights {
		participant := &types.ActiveParticipant{
			Index:   member.MemberAddress,
			Models:  []string{f.modelID},
			MlNodes: []*types.ModelMLNodes{{MlNodes: confirmationNodes(member.MemberAddress, weights[member.MemberAddress])}},
		}
		credit := types.ConfirmationWeightOfParticipant(participant, rootGroup.ConfirmationWeightScales)
		participant.Weight, participant.CapWeight = credit, credit
		member.Weight, member.ConfirmationWeight = credit, credit
		active.Participants = append(active.Participants, participant)
	}
	f.keeper.SetEpochGroupData(f.ctx, rootGroup)
	require.NoError(t, f.keeper.SetActiveParticipants(f.ctx, active))
}

func (f *formationRecoveryFixture) setAlphaThreshold(t *testing.T, alpha float64) {
	t.Helper()
	params, err := f.keeper.GetParams(f.ctx)
	require.NoError(t, err)
	params.ConfirmationPocParams.AlphaThreshold = types.DecimalFromFloat(alpha)
	require.NoError(t, f.keeper.SetParams(f.ctx, params))
}

func (f *formationRecoveryFixture) runConfirmationRound(t *testing.T, sequence uint64, round confirmationRound) string {
	t.Helper()
	triggerHeight := f.currentEpoch.PocStartBlockHeight + 50 + int64(sequence)
	eventContext := f.ctx.WithBlockHeight(triggerHeight).WithEventManager(sdk.NewEventManager())
	if round.raisedAlpha > 0 {
		f.setAlphaThreshold(t, round.raisedAlpha)
	}
	for _, address := range round.challengedMembers {
		require.NoError(t, f.keeper.SetPoCChallenge(eventContext, types.PoCChallenge{EpochIndex: f.currentEpoch.Index, Target: address}))
	}
	preservedNodes := &types.ModelPreservedNodes{ModelId: f.modelID}
	for _, address := range round.preservedMembers {
		preservedNodes.Participants = append(preservedNodes.Participants, &types.ParticipantPreservedNodes{
			ParticipantId: address,
			NodeIds:       []string{largeNodeID(address), smallNodeID(address)},
		})
	}
	for _, address := range round.mostlyPreservedMembers {
		preservedNodes.Participants = append(preservedNodes.Participants, &types.ParticipantPreservedNodes{
			ParticipantId: address,
			NodeIds:       []string{largeNodeID(address)},
		})
	}
	require.NoError(t, f.keeper.SetPreservedNodesSnapshot(eventContext, types.PreservedNodesSnapshot{
		EpisodeAnchorHeight: triggerHeight,
		ModelPreservedNodes: []*types.ModelPreservedNodes{preservedNodes},
	}))
	f.module.captureConfirmationValidationSnapshot(eventContext, triggerHeight, triggerHeight)
	for address, weight := range round.submittedWeights {
		require.NoError(t, f.keeper.SetPoCV2StoreCommit(eventContext, types.PoCV2StoreCommit{
			ParticipantAddress:       address,
			PocStageStartBlockHeight: triggerHeight,
			Count:                    uint32(weight),
			ModelId:                  f.modelID,
		}))
		require.NoError(t, f.keeper.SetMLNodeWeightDistribution(eventContext, types.MLNodeWeightDistribution{
			ParticipantAddress:       address,
			PocStageStartBlockHeight: triggerHeight,
			ModelId:                  f.modelID,
			Weights:                  []*types.MLNodeWeight{{NodeId: smallNodeID(address), Weight: uint32(weight)}},
		}))
		if round.isValidated {
			require.NoError(t, f.keeper.SetPocValidationV2(eventContext, types.PoCValidationV2{
				ParticipantAddress:          address,
				ValidatorParticipantAddress: f.veteran,
				PocStageStartBlockHeight:    triggerHeight,
				ValidatedWeight:             weight,
				ModelId:                     f.modelID,
			}))
		}
	}

	require.NoError(t, f.module.updateConfirmationWeights(eventContext, &types.ConfirmationPoCEvent{
		EpochIndex:    f.currentEpoch.Index,
		EventSequence: sequence,
		TriggerHeight: triggerHeight,
		Phase:         types.ConfirmationPoCPhase_CONFIRMATION_POC_COMPLETED,
	}))

	for _, event := range eventContext.EventManager().Events() {
		if event.Type == confirmationVoidedEventType {
			reason, found := event.GetAttribute(confirmationVoidedReasonAttribute)
			require.True(t, found)
			return reason.Value
		}
	}
	return confirmationNotVoid
}

type confirmationState struct {
	rootGroup    types.EpochGroupData
	liveMembers  map[string]bool
	participants []types.Participant
}

func (f *formationRecoveryFixture) confirmationState(t *testing.T) confirmationState {
	t.Helper()
	rootGroup, liveMembers, err := f.keeper.GetRootGroupDataWithLiveMembers(f.ctx)
	require.NoError(t, err)
	return confirmationState{
		rootGroup:    rootGroup,
		liveMembers:  liveMembers,
		participants: f.keeper.GetParticipants(f.ctx, []string{f.veteran, f.delegator}),
	}
}

func confirmationNodes(address string, weight int64) []*types.MLNodeInfo {
	return []*types.MLNodeInfo{
		{NodeId: largeNodeID(address), PocWeight: weight - smallNodeWeight(weight)},
		{NodeId: smallNodeID(address), PocWeight: smallNodeWeight(weight)},
	}
}

func smallNodeWeight(weight int64) int64 {
	return weight * 4 / 10
}

func largeNodeID(address string) string {
	return address + "-large-node"
}

func smallNodeID(address string) string {
	return address + "-small-node"
}

type noopBookkeepingBankKeeper struct {
	types.BookkeepingBankKeeper
}

func (noopBookkeepingBankKeeper) MintCoins(context.Context, string, sdk.Coins, string) error {
	return nil
}

func (noopBookkeepingBankKeeper) SendCoinsFromModuleToModule(context.Context, string, string, sdk.Coins, string) error {
	return nil
}

func (noopBookkeepingBankKeeper) LogSubAccountTransaction(context.Context, string, string, string, sdk.Coin, string) {
}
