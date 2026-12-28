package inference

import (
	"context"
	"testing"

	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/stretchr/testify/require"

	"github.com/productscience/inference/testutil"
	"github.com/productscience/inference/x/inference/keeper"
	"github.com/productscience/inference/x/inference/types"
)

const (
	groupCapInitialModel = "model-initial"
	groupCapSecondModel  = "model-second"
)

type groupCapNoopBank struct{}

func (groupCapNoopBank) SendCoinsFromModuleToAccount(context.Context, string, sdk.AccAddress, sdk.Coins, string) error {
	return nil
}

func (groupCapNoopBank) SendCoinsFromModuleToModule(context.Context, string, string, sdk.Coins, string) error {
	return nil
}

func (groupCapNoopBank) SendCoinsFromAccountToModule(context.Context, sdk.AccAddress, string, sdk.Coins, string) error {
	return nil
}

func (groupCapNoopBank) MintCoins(context.Context, string, sdk.Coins, string) error {
	return nil
}

func (groupCapNoopBank) BurnCoins(context.Context, string, sdk.Coins, string) error {
	return nil
}

func (groupCapNoopBank) LogSubAccountTransaction(context.Context, string, string, string, sdk.Coin, string) {
}

type groupCapFormationMember struct {
	address string
	modelID string
	raw     int64
}

var groupCapFormationMembers = []groupCapFormationMember{
	{address: testutil.Validator, modelID: groupCapInitialModel, raw: 1000},
	{address: testutil.Validator2, modelID: groupCapInitialModel, raw: 900},
	{address: testutil.Executor, modelID: groupCapInitialModel, raw: 800},
	{address: testutil.Requester, modelID: groupCapSecondModel, raw: 600},
	{address: testutil.Executor2, modelID: groupCapSecondModel, raw: 500},
}

type groupCapFormation struct {
	keeper keeper.Keeper
	ctx    sdk.Context
	module AppModule
	params types.Params
	nextID uint64
}

func newGroupCapFormation(t *testing.T) *groupCapFormation {
	t.Helper()
	k, ctx, _ := newMinimalInferenceKeeperWithCollateral(t, noopCollateralKeeper{})
	k.BankKeeper = groupCapNoopBank{}
	addresses := make([]string, 0, len(groupCapFormationMembers))
	for _, member := range groupCapFormationMembers {
		addresses = append(addresses, member.address)
	}

	params, err := k.GetParams(ctx)
	require.NoError(t, err)
	params.PocParams.Models = []*types.PoCModelConfig{
		dynamicModel(groupCapInitialModel, nil, dec(1, 0), dec(1, 0), dec(1, 0), 5_000),
		dynamicModel(groupCapSecondModel, nil, dec(1, 0), dec(1, 0), dec(1, 0), 5_000),
	}
	params.DelegationParams = &types.DelegationParams{
		InitialModelId: groupCapInitialModel,
		WThreshold:     types.DecimalFromFloat(0),
		VMin:           0,
		CapFactor:      types.DecimalFromFloat(0.75),
	}
	params.CollateralParams.GracePeriodEndEpoch = 0
	params.CollateralParams.BaseWeightRatio = types.DecimalFromFloat(0.2)
	params.CollateralParams.CollateralPerWeightUnit = types.DecimalFromFloat(1)
	require.NoError(t, k.SetParams(ctx, params))

	genesisParams := types.DefaultGenesisOnlyParams()
	genesisParams.MaxIndividualPowerPercentage = types.DecimalFromFloat(0.30)
	require.NoError(t, k.SetGenesisOnlyParams(ctx, &genesisParams))

	k.SetModel(ctx, &types.Model{Id: groupCapInitialModel, ProposedBy: "genesis"})
	k.SetModel(ctx, &types.Model{Id: groupCapSecondModel, ProposedBy: "genesis"})
	for _, member := range groupCapFormationMembers {
		require.NoError(t, k.SetParticipant(ctx, types.Participant{
			Index:        member.address,
			Address:      member.address,
			Status:       types.ParticipantStatus_ACTIVE,
			ValidatorKey: "validator-key-" + member.address,
			InferenceUrl: "http://" + member.address,
		}))
	}

	return &groupCapFormation{
		keeper: k,
		ctx:    ctx,
		module: NewAppModule(nil, k, newFormationAccountKeeper(t, addresses...), nil, nil, nil),
		params: params,
		nextID: 100,
	}
}

func (f *groupCapFormation) setEpochData(t *testing.T, epoch uint64, finalWeights map[string]int64) {
	t.Helper()
	root := make([]*types.ValidationWeight, 0, len(groupCapFormationMembers))
	byModel := map[string][]*types.ValidationWeight{}
	for _, member := range groupCapFormationMembers {
		root = append(root, &types.ValidationWeight{
			MemberAddress:      member.address,
			Weight:             finalWeights[member.address],
			ConfirmationWeight: member.raw,
		})
		byModel[member.modelID] = append(byModel[member.modelID], &types.ValidationWeight{
			MemberAddress: member.address,
			Weight:        member.raw,
			MlNodes: []*types.MLNodeInfo{
				{NodeId: member.address + "-node", PocWeight: member.raw},
			},
		})
		require.NoError(t, f.keeper.SetRandomSeed(f.ctx, types.RandomSeed{
			Participant: member.address,
			EpochIndex:  epoch,
			Signature:   "seed-" + member.address,
		}))
	}
	f.nextID++
	f.keeper.SetEpochGroupData(f.ctx, types.EpochGroupData{
		EpochIndex:          epoch,
		EpochGroupId:        f.nextID,
		PocStartBlockHeight: epoch * 100,
		SubGroupModels:      []string{groupCapInitialModel, groupCapSecondModel},
		ValidationWeights:   root,
		ConfirmationWeightScales: []*types.ConfirmationWeightScale{
			{ModelId: groupCapInitialModel, WeightScaleFactor: types.DecimalFromFloat(1)},
			{ModelId: groupCapSecondModel, WeightScaleFactor: types.DecimalFromFloat(1)},
		},
	})
	for _, modelID := range []string{groupCapInitialModel, groupCapSecondModel} {
		f.nextID++
		f.keeper.SetEpochGroupData(f.ctx, types.EpochGroupData{
			EpochIndex:        epoch,
			EpochGroupId:      f.nextID,
			ModelId:           modelID,
			ValidationWeights: byModel[modelID],
		})
	}
}

func (f *groupCapFormation) form(t *testing.T, epoch uint64) map[string]*types.ActiveParticipant {
	t.Helper()
	require.NoError(t, f.keeper.SetEffectiveEpochIndex(f.ctx, epoch))
	require.NoError(t, f.keeper.SetEpoch(f.ctx, &types.Epoch{Index: epoch, PocStartBlockHeight: int64(epoch * 100)}))
	require.NoError(t, f.keeper.SetEpoch(f.ctx, &types.Epoch{Index: epoch + 1, PocStartBlockHeight: int64((epoch + 1) * 100)}))
	setFrozenCoefficientConfig(t, f.keeper, f.ctx, epoch+1, f.params.PocParams)

	require.NoError(t, f.module.onEndOfPoCValidationStage(f.ctx, int64(epoch*100+50), 1_000))

	stored, found := f.keeper.GetActiveParticipants(f.ctx, epoch+1)
	require.True(t, found)
	require.True(t, stored.PreCollateralWeightRecorded)
	byAddress := make(map[string]*types.ActiveParticipant, len(stored.Participants))
	for _, participant := range stored.Participants {
		byAddress[participant.Index] = participant
	}
	return byAddress
}

func groupCapFinalWeights(participants map[string]*types.ActiveParticipant) map[string]int64 {
	weights := make(map[string]int64, len(participants))
	for address, participant := range participants {
		weights[address] = participant.Weight
	}
	return weights
}

func groupCapSecondModelPreCollateral(participants map[string]*types.ActiveParticipant) int64 {
	total := int64(0)
	for _, member := range groupCapFormationMembers {
		if member.modelID == groupCapSecondModel {
			total += participants[member.address].PreCollateralWeight
		}
	}
	return total
}

func runGroupCapFormations(t *testing.T, keepRecordedBase bool) []map[string]*types.ActiveParticipant {
	t.Helper()
	f := newGroupCapFormation(t)
	initialFinal := map[string]int64{}
	for _, member := range groupCapFormationMembers {
		initialFinal[member.address] = member.raw / 5
	}
	f.setEpochData(t, 1, initialFinal)

	var results []map[string]*types.ActiveParticipant
	for epoch := uint64(1); epoch <= 3; epoch++ {
		formed := f.form(t, epoch)
		for address, participant := range formed {
			require.LessOrEqual(t, participant.Weight, participant.PreCollateralWeight, address)
		}
		results = append(results, formed)
		if !keepRecordedBase {
			stored, found := f.keeper.GetActiveParticipants(f.ctx, epoch+1)
			require.True(t, found)
			stored.PreCollateralWeightRecorded = false
			for _, participant := range stored.Participants {
				participant.PreCollateralWeight = 0
			}
			require.NoError(t, f.keeper.SetActiveParticipants(f.ctx, stored))
		}
		f.setEpochData(t, epoch+1, groupCapFinalWeights(formed))
	}
	return results
}

func TestEpochFormation_GroupCapNoLongerShrinksWithCollateral(t *testing.T) {
	legacy := runGroupCapFormations(t, false)
	fixed := runGroupCapFormations(t, true)

	secondModelRaw := int64(600 + 500)

	require.Equal(t, groupCapSecondModelPreCollateral(legacy[0]), groupCapSecondModelPreCollateral(fixed[0]))
	require.Less(t, groupCapSecondModelPreCollateral(fixed[0]), secondModelRaw)

	for i := 1; i < len(fixed); i++ {
		require.Less(t, groupCapSecondModelPreCollateral(legacy[i]), secondModelRaw/2, "legacy formation %d", i+1)
		require.Equal(t, secondModelRaw, groupCapSecondModelPreCollateral(fixed[i]), "fixed formation %d", i+1)
		for address, participant := range fixed[i] {
			require.Less(t, participant.Weight, participant.PreCollateralWeight, address)
		}
	}
}
