package v0_2_17

import (
	"testing"

	wasmtypes "github.com/CosmWasm/wasmd/x/wasm/types"
	sdk "github.com/cosmos/cosmos-sdk/types"
	icacontrollertypes "github.com/cosmos/ibc-go/v11/modules/apps/27-interchain-accounts/controller/types"
	ibctransfertypes "github.com/cosmos/ibc-go/v11/modules/apps/transfer/types"
	clienttypes "github.com/cosmos/ibc-go/v11/modules/core/02-client/types"
	channeltypes "github.com/cosmos/ibc-go/v11/modules/core/04-channel/types"
	"github.com/stretchr/testify/require"

	keepertest "github.com/productscience/inference/testutil/keeper"
	"github.com/productscience/inference/x/inference/types"
)

func TestEnsureGroupGasCeilings_AddsWasmAndIbc(t *testing.T) {
	k, ctx := keepertest.InferenceKeeper(t)
	params, err := k.GetParams(ctx)
	require.NoError(t, err)
	kept := make([]*types.FeeGroup, 0, 2)
	for _, group := range params.FeeParams.Groups {
		if group.Name == types.FeeGroupEpoch || group.Name == types.FeeGroupCosmos {
			group.MaxGas = 50
			kept = append(kept, group)
		}
	}
	params.FeeParams.Groups = kept
	params.FeeParams.EnabledFeeGroups = []string{types.FeeGroupEpoch, types.FeeGroupCosmos}
	require.NoError(t, k.SetParams(ctx, params))

	require.NoError(t, ensureGroupGasCeilings(ctx, k))
	require.NoError(t, ensureGroupGasCeilings(ctx, k))
	require.NoError(t, enableWasmFeeGroup(ctx, k))
	require.NoError(t, enableIbcFeeGroup(ctx, k))
	require.NoError(t, enableIbcFeeGroup(ctx, k))

	updated, err := k.GetParams(ctx)
	require.NoError(t, err)
	require.Equal(t, []string{types.FeeGroupEpoch, types.FeeGroupCosmos, types.FeeGroupWasm, types.FeeGroupIBC}, updated.FeeParams.EnabledFeeGroups)
	wasm := updated.FeeParams.GroupByName(types.FeeGroupWasm)
	ibc := updated.FeeParams.GroupByName(types.FeeGroupIBC)
	require.Equal(t, types.MaxGroupGas, wasm.MaxGas)
	require.Equal(t, uint64(wasmMinGasPriceNgonka), wasm.MinGasPrice)
	require.Equal(t, types.MaxGroupGas, ibc.MaxGas)
	require.Equal(t, uint64(ibcMinGasPriceNgonka), ibc.MinGasPrice)
	for _, group := range updated.FeeParams.Groups {
		if types.IsRequiredCappedFeeGroup(group.Name) {
			continue
		}
		require.Zero(t, group.MaxGas, group.Name)
	}
	require.NoError(t, updated.FeeParams.Validate())
}

func TestUpgradeName(t *testing.T) {
	require.Equal(t, "v0.2.17", UpgradeName)
}

func TestUpdateEpochFeeGroup_WritesActivationPrice(t *testing.T) {
	k, ctx := keepertest.InferenceKeeper(t)
	params, err := k.GetParams(ctx)
	require.NoError(t, err)
	fp := types.DefaultFeeParams()
	storeURL := sdk.MsgTypeURL(&types.MsgPoCV2StoreCommit{})
	kept := make([]*types.MsgGasRule, 0, len(fp.Groups[0].Msgs))
	for _, rule := range fp.Groups[0].Msgs {
		if rule.TypeUrl == storeURL && rule.GetStatic() != nil {
			continue
		}
		kept = append(kept, rule)
	}
	fp.Groups[0].Msgs = kept
	params.FeeParams = fp
	require.NoError(t, k.SetParams(ctx, params))

	require.NoError(t, updateEpochFeeGroup(ctx, k))

	updated, err := k.GetParams(ctx)
	require.NoError(t, err)
	_, rules := updated.FeeParams.RulesForTypeURL(storeURL)
	var delta *types.MsgGasRule
	var static *types.StaticParams
	for _, rule := range rules {
		if rule.GetStoredDelta() != nil {
			delta = rule
		}
		if s := rule.GetStatic(); s != nil {
			static = s
			require.Nil(t, rule.Base)
		}
	}
	require.NotNil(t, delta)
	require.NotNil(t, static)
	require.Equal(t, types.StoreCommitGasPerNewKey, static.Gas)
	require.Equal(t, uint64(100), delta.GetStoredDelta().GasPerUnit)
	require.Equal(t, uint64(500_000), delta.Base.Gas)
	require.NoError(t, updated.FeeParams.Validate())
}

func TestEnableOnboardingFeeGroup_TurnsOnGroupAndCreationGas(t *testing.T) {
	k, ctx := keepertest.InferenceKeeper(t)
	params, err := k.GetParams(ctx)
	require.NoError(t, err)
	params.FeeParams = types.DefaultFeeParams()
	require.NoError(t, k.SetParams(ctx, params))

	require.NoError(t, enableOnboardingFeeGroup(ctx, k))
	require.NoError(t, enableOnboardingFeeGroup(ctx, k))

	updated, err := k.GetParams(ctx)
	require.NoError(t, err)
	require.Contains(t, updated.FeeParams.EnabledFeeGroups, types.FeeGroupOnboarding)
	group := updated.FeeParams.GroupByName(types.FeeGroupOnboarding)
	require.NotNil(t, group)
	require.Equal(t, uint64(1), group.MinGasPrice)
	_, rule := updated.FeeParams.RuleForTypeURL(sdk.MsgTypeURL(&types.MsgSubmitNewParticipant{}))
	require.NotNil(t, rule)
	require.Equal(t, types.NewParticipantGas, rule.GetStatic().GetGas())
	require.Equal(t, uint64(1), updated.FeeParams.EnabledPayingPrice([]sdk.Msg{&types.MsgSubmitNewParticipant{}}, types.IsNetworkDuty))
	_, rules := updated.FeeParams.RulesForTypeURL(sdk.MsgTypeURL(&types.MsgPoCV2StoreCommit{}))
	var staticGas, base uint64
	for _, rule := range rules {
		if s := rule.GetStatic(); s != nil {
			staticGas = s.Gas
		}
		if rule.GetStoredDelta() != nil && rule.Base != nil {
			base = rule.Base.Gas
		}
	}
	require.Equal(t, uint64(500_000), base)
	require.Equal(t, uint64(0), staticGas)
}

func TestEnableDevshardFeeGroup_PricesAllThreeMessages(t *testing.T) {
	k, ctx := keepertest.InferenceKeeper(t)
	params, err := k.GetParams(ctx)
	require.NoError(t, err)
	params.FeeParams = types.DefaultFeeParams()
	require.NoError(t, k.SetParams(ctx, params))

	settle := []sdk.Msg{&types.MsgSettleDevshardEscrow{}}
	require.False(t, types.IsNetworkDuty(settle[0]))
	require.Equal(t, uint64(0), params.FeeParams.EnabledPayingPrice(settle, types.IsNetworkDuty))

	require.NoError(t, enableDevshardFeeGroup(ctx, k))
	require.NoError(t, enableDevshardFeeGroup(ctx, k))

	updated, err := k.GetParams(ctx)
	require.NoError(t, err)
	require.Equal(t, []string{types.FeeGroupEpoch, types.FeeGroupCosmos, types.FeeGroupDevshard}, updated.FeeParams.EnabledFeeGroups)
	group := updated.FeeParams.GroupByName(types.FeeGroupDevshard)
	require.NotNil(t, group)
	require.Equal(t, devshardMinGasPriceNgonka, group.MinGasPrice)
	require.Equal(t, uint64(0), group.MaxGas)
	for _, msg := range []sdk.Msg{
		&types.MsgCreateDevshardEscrow{},
		&types.MsgSettleDevshardEscrow{},
		&types.MsgSetDevshardRequestsEnabled{},
	} {
		require.Equal(t, devshardMinGasPriceNgonka,
			updated.FeeParams.EnabledPayingPrice([]sdk.Msg{msg}, types.IsNetworkDuty), sdk.MsgTypeURL(msg))
	}
}

func TestEnableDevshardFeeGroup_KeepsExistingPrice(t *testing.T) {
	k, ctx := keepertest.InferenceKeeper(t)
	params, err := k.GetParams(ctx)
	require.NoError(t, err)
	fp := types.DefaultFeeParams()
	fp.Groups = append(fp.Groups, &types.FeeGroup{Name: types.FeeGroupDevshard, MinGasPrice: 7})
	params.FeeParams = fp
	require.NoError(t, k.SetParams(ctx, params))

	require.NoError(t, enableDevshardFeeGroup(ctx, k))

	updated, err := k.GetParams(ctx)
	require.NoError(t, err)
	require.Contains(t, updated.FeeParams.EnabledFeeGroups, types.FeeGroupDevshard)
	require.Equal(t, uint64(7), updated.FeeParams.GroupByName(types.FeeGroupDevshard).MinGasPrice)
}

func TestEnableWasmFeeGroup_AddsWasmBesideExistingGroups(t *testing.T) {
	k, ctx := keepertest.InferenceKeeper(t)
	params, err := k.GetParams(ctx)
	require.NoError(t, err)
	params.FeeParams = types.DefaultFeeParams()
	require.NoError(t, k.SetParams(ctx, params))

	require.NoError(t, enableWasmFeeGroup(ctx, k))

	updated, err := k.GetParams(ctx)
	require.NoError(t, err)
	require.Equal(t, []string{types.FeeGroupEpoch, types.FeeGroupCosmos, types.FeeGroupWasm}, updated.FeeParams.EnabledFeeGroups)
	require.Equal(t, uint64(1), updated.FeeParams.GroupByName(types.FeeGroupEpoch).MinGasPrice)
	require.Equal(t, uint64(1), updated.FeeParams.GroupByName(types.FeeGroupCosmos).MinGasPrice)
	require.Equal(t, uint64(wasmMinGasPriceNgonka), updated.FeeParams.GroupByName(types.FeeGroupWasm).MinGasPrice)
	require.NoError(t, updated.FeeParams.Validate())

	for _, msg := range []sdk.Msg{
		&wasmtypes.MsgStoreCode{},
		&wasmtypes.MsgInstantiateContract{},
		&wasmtypes.MsgExecuteContract{},
		&wasmtypes.MsgMigrateContract{},
	} {
		require.Equal(t, uint64(wasmMinGasPriceNgonka), updated.FeeParams.EnabledPayingPrice([]sdk.Msg{msg}, types.IsNetworkDuty))
	}
	require.Equal(t, uint64(1), updated.FeeParams.EnabledPayingPrice([]sdk.Msg{&types.MsgPoCV2StoreCommit{}}, types.IsNetworkDuty))
}

// A group with a block budget and no price lets one zero-fee transaction take
// the budget every block. The upgrade must leave IBC priced.
func TestEnableIbcFeeGroup_PricesIbcMessages(t *testing.T) {
	k, ctx := keepertest.InferenceKeeper(t)
	params, err := k.GetParams(ctx)
	require.NoError(t, err)
	params.FeeParams = types.DefaultFeeParams()
	require.NoError(t, k.SetParams(ctx, params))

	require.NoError(t, ensureGroupGasCeilings(ctx, k))
	require.NoError(t, enableIbcFeeGroup(ctx, k))
	require.NoError(t, enableIbcFeeGroup(ctx, k))

	updated, err := k.GetParams(ctx)
	require.NoError(t, err)
	require.Equal(t, []string{types.FeeGroupEpoch, types.FeeGroupCosmos, types.FeeGroupIBC}, updated.FeeParams.EnabledFeeGroups)
	ibc := updated.FeeParams.GroupByName(types.FeeGroupIBC)
	require.Equal(t, uint64(ibcMinGasPriceNgonka), ibc.MinGasPrice)
	require.Equal(t, types.MaxGroupGas, ibc.MaxGas)
	require.NoError(t, updated.FeeParams.Validate())

	for _, msg := range []sdk.Msg{
		&ibctransfertypes.MsgTransfer{},
		&channeltypes.MsgRecvPacket{},
		&channeltypes.MsgAcknowledgement{},
		&clienttypes.MsgUpdateClient{},
		&icacontrollertypes.MsgSendTx{},
	} {
		require.Equal(t, uint64(ibcMinGasPriceNgonka), updated.FeeParams.EnabledPayingPrice([]sdk.Msg{msg}, types.IsNetworkDuty), sdk.MsgTypeURL(msg))
	}
}

func TestEnableIbcFeeGroup_KeepsExistingPrice(t *testing.T) {
	k, ctx := keepertest.InferenceKeeper(t)
	params, err := k.GetParams(ctx)
	require.NoError(t, err)
	fp := types.DefaultFeeParams()
	fp.GroupByName(types.FeeGroupIBC).MinGasPrice = 7
	params.FeeParams = fp
	require.NoError(t, k.SetParams(ctx, params))

	require.NoError(t, enableIbcFeeGroup(ctx, k))

	updated, err := k.GetParams(ctx)
	require.NoError(t, err)
	require.Contains(t, updated.FeeParams.EnabledFeeGroups, types.FeeGroupIBC)
	require.Equal(t, uint64(7), updated.FeeParams.GroupByName(types.FeeGroupIBC).MinGasPrice)
}

func TestEnableWasmFeeGroup_IdempotentAndKeepsExistingPrice(t *testing.T) {
	k, ctx := keepertest.InferenceKeeper(t)
	params, err := k.GetParams(ctx)
	require.NoError(t, err)
	fp := types.DefaultFeeParams()
	fp.GroupByName(types.FeeGroupWasm).MinGasPrice = 4
	fp.EnabledFeeGroups = append(fp.EnabledFeeGroups, types.FeeGroupWasm)
	params.FeeParams = fp
	require.NoError(t, k.SetParams(ctx, params))

	require.NoError(t, enableWasmFeeGroup(ctx, k))
	require.NoError(t, enableWasmFeeGroup(ctx, k))

	updated, err := k.GetParams(ctx)
	require.NoError(t, err)
	require.Equal(t, []string{types.FeeGroupEpoch, types.FeeGroupCosmos, types.FeeGroupWasm}, updated.FeeParams.EnabledFeeGroups)
	require.Equal(t, uint64(4), updated.FeeParams.GroupByName(types.FeeGroupWasm).MinGasPrice)
}

func TestEnableWasmFeeGroup_NilParamsGetsDefaultsPlusWasm(t *testing.T) {
	k, ctx := keepertest.InferenceKeeper(t)
	params, err := k.GetParams(ctx)
	require.NoError(t, err)
	params.FeeParams = nil
	require.NoError(t, k.SetParams(ctx, params))

	require.NoError(t, enableWasmFeeGroup(ctx, k))

	updated, err := k.GetParams(ctx)
	require.NoError(t, err)
	require.Equal(t, []string{types.FeeGroupEpoch, types.FeeGroupCosmos, types.FeeGroupWasm}, updated.FeeParams.EnabledFeeGroups)
	require.Equal(t, uint64(wasmMinGasPriceNgonka), updated.FeeParams.GroupByName(types.FeeGroupWasm).MinGasPrice)
	require.NoError(t, updated.FeeParams.Validate())
}

func TestMigrateEpochValidationParams(t *testing.T) {
	k, ctx, _ := keepertest.InferenceKeeperReturningMocks(t)
	params, err := k.GetParams(ctx)
	require.NoError(t, err)
	params.EpochValidationParams = nil
	require.NoError(t, k.SetParams(ctx, params))

	require.NoError(t, migrateEpochValidationParams(ctx, k))

	got, err := k.GetParams(ctx)
	require.NoError(t, err)
	require.Equal(t, types.DefaultEpochValidationParams(), got.EpochValidationParams)

	got.EpochValidationParams.MaxValidationsPerMessage = 64
	require.NoError(t, k.SetParams(ctx, got))
	require.NoError(t, migrateEpochValidationParams(ctx, k))
	again, err := k.GetParams(ctx)
	require.NoError(t, err)
	require.Equal(t, uint32(64), again.EpochValidationParams.MaxValidationsPerMessage)
	require.Equal(t, types.DefaultMinEpochAcceptanceWeight, again.EpochValidationParams.MinEpochAcceptanceWeight)
}

func TestMigrateEpochValidationParams_FillsMissingAcceptanceFloor(t *testing.T) {
	k, ctx, _ := keepertest.InferenceKeeperReturningMocks(t)
	params, err := k.GetParams(ctx)
	require.NoError(t, err)
	params.EpochValidationParams = &types.EpochValidationParams{
		MaxPositiveDistributionRows: 32,
		MaxValidationsPerMessage:    16,
	}
	require.NoError(t, k.SetParams(ctx, params))

	require.NoError(t, migrateEpochValidationParams(ctx, k))

	got, err := k.GetParams(ctx)
	require.NoError(t, err)
	require.Equal(t, uint32(32), got.EpochValidationParams.MaxPositiveDistributionRows)
	require.Equal(t, uint32(16), got.EpochValidationParams.MaxValidationsPerMessage)
	require.Equal(t, types.DefaultMinEpochAcceptanceWeight, got.EpochValidationParams.MinEpochAcceptanceWeight)

	got.EpochValidationParams.MinEpochAcceptanceWeight = 25
	require.NoError(t, k.SetParams(ctx, got))
	require.NoError(t, migrateEpochValidationParams(ctx, k))
	again, err := k.GetParams(ctx)
	require.NoError(t, err)
	require.Equal(t, int64(25), again.EpochValidationParams.MinEpochAcceptanceWeight)
	require.Equal(t, uint32(32), again.EpochValidationParams.MaxPositiveDistributionRows)
}

// A post-v0.2.16 model keeps seq_len and stat_test, stores the controller on
// the model, and has a cleared weight_scale_factor. v0.2.17 moves both onto
// one PREFILL block and leaves the scheme selector alone.
func TestMigratePocSchemeBlocksFromDynamicCoefficient(t *testing.T) {
	k, ctx, _ := keepertest.InferenceKeeperReturningMocks(t)
	params, err := k.GetParams(ctx)
	require.NoError(t, err)
	stat := &types.PoCStatTestParams{DistThreshold: types.DecimalFromFloat(0.41)}
	coefficient := &types.DynamicCoefficientModelConfig{
		CoeffMin:           &types.Decimal{Value: 15, Exponent: -1},
		CoeffMax:           &types.Decimal{Value: 15, Exponent: -1},
		RelativeDifficulty: &types.Decimal{Value: 1, Exponent: 0},
		TargetShareBps:     10000,
	}
	params.PocParams.PocScheme = types.PocScheme_POC_SCHEME_PREFILL
	params.PocParams.DynamicCoefficientParams = &types.DynamicCoefficientParams{
		TargetZoneBps:     500,
		StepMin:           types.DecimalFromFloat(0.005),
		StepMax:           types.DecimalFromFloat(0.05),
		BootstrapStepMax:  types.DecimalFromFloat(0.25),
		BootstrapShareBps: 100,
	}
	params.PocParams.Models = []*types.PoCModelConfig{{
		ModelId:            "model-a",
		SeqLen:             128,
		StatTest:           stat,
		PenaltyStartEpoch:  4,
		DynamicCoefficient: coefficient,
	}}
	require.NoError(t, k.SetParams(ctx, params))

	require.NoError(t, migratePocSchemeBlocks(ctx, k))

	got, err := k.GetParams(ctx)
	require.NoError(t, err)
	require.Equal(t, types.PocScheme_POC_SCHEME_PREFILL, got.PocParams.PocScheme)
	model := got.PocParams.Models[0]
	require.Equal(t, int64(0), model.SeqLen)
	require.Nil(t, model.StatTest)
	require.Nil(t, model.WeightScaleFactor)
	require.Nil(t, model.DynamicCoefficient)
	require.Equal(t, uint64(4), model.PenaltyStartEpoch)
	require.Len(t, model.Schemes, 2)
	block := model.Schemes[0]
	require.Equal(t, types.PocScheme_POC_SCHEME_PREFILL, block.Scheme)
	require.Equal(t, int64(128), block.SeqLen)
	require.Equal(t, int64(0), block.DecodeSteps)
	require.Equal(t, stat.DistThreshold, block.StatTest.DistThreshold)
	require.Equal(t, "0.010000000000000000", decimalString(t, block.StatTest.PValueThreshold))
	require.Equal(t, coefficient, block.DynamicCoefficient)
	require.NoError(t, got.Validate())
}

// Flat pre-decode params have no dynamic controller. The recipe moves onto the
// PREFILL block and the static weight_scale_factor stays on the model.
func TestMigratePocSchemeBlocksFromFlatWeight(t *testing.T) {
	k, ctx, _ := keepertest.InferenceKeeperReturningMocks(t)
	params, err := k.GetParams(ctx)
	require.NoError(t, err)
	weight := types.DecimalFromFloat(1.5)
	params.PocParams.DynamicCoefficientParams = nil
	params.PocParams.Models = []*types.PoCModelConfig{{
		ModelId:           "model-a",
		SeqLen:            128,
		WeightScaleFactor: weight,
	}}
	require.NoError(t, k.SetParams(ctx, params))

	require.NoError(t, migratePocSchemeBlocks(ctx, k))

	got, err := k.GetParams(ctx)
	require.NoError(t, err)
	model := got.PocParams.Models[0]
	require.Equal(t, weight, model.WeightScaleFactor)
	require.Nil(t, model.DynamicCoefficient)
	require.Equal(t, int64(0), model.SeqLen)
	require.Len(t, model.Schemes, 2)
	require.Nil(t, model.Schemes[0].DynamicCoefficient)
	require.Equal(t, int64(128), model.Schemes[0].SeqLen)
	require.NoError(t, got.Validate())
}

func TestMigratePocSchemeBlocksRejectsMissingRecipe(t *testing.T) {
	k, ctx, _ := keepertest.InferenceKeeperReturningMocks(t)
	params, err := k.GetParams(ctx)
	require.NoError(t, err)
	params.PocParams.DynamicCoefficientParams = nil
	params.PocParams.Models = []*types.PoCModelConfig{{
		ModelId:           "model-a",
		WeightScaleFactor: types.DecimalFromFloat(1),
	}}
	require.NoError(t, k.SetParams(ctx, params))

	err = migratePocSchemeBlocks(ctx, k)
	require.Error(t, err)
	require.Contains(t, err.Error(), "invalid prefill seq_len")

	got, getErr := k.GetParams(ctx)
	require.NoError(t, getErr)
	require.Empty(t, got.PocParams.Models[0].Schemes)
}

func TestPostV016ParamsRoundTripModelCoefficient(t *testing.T) {
	stat := &types.PoCStatTestParams{DistThreshold: types.DecimalFromFloat(0.41)}
	coefficient := &types.DynamicCoefficientModelConfig{
		CoeffMin:           &types.Decimal{Value: 15, Exponent: -1},
		CoeffMax:           &types.Decimal{Value: 15, Exponent: -1},
		RelativeDifficulty: &types.Decimal{Value: 1, Exponent: 0},
		TargetShareBps:     10000,
	}
	src := &types.PocParams{
		Models: []*types.PoCModelConfig{{
			ModelId:            "model-a",
			SeqLen:             128,
			StatTest:           stat,
			DynamicCoefficient: coefficient,
		}},
		DynamicCoefficientParams: &types.DynamicCoefficientParams{
			TargetZoneBps:     500,
			StepMin:           types.DecimalFromFloat(0.005),
			StepMax:           types.DecimalFromFloat(0.05),
			BootstrapStepMax:  types.DecimalFromFloat(0.25),
			BootstrapShareBps: 100,
		},
	}
	bz, err := src.Marshal()
	require.NoError(t, err)

	var decoded types.PocParams
	require.NoError(t, decoded.Unmarshal(bz))
	require.Equal(t, int64(128), decoded.Models[0].SeqLen)
	require.Equal(t, coefficient, decoded.Models[0].DynamicCoefficient)
	require.Empty(t, decoded.Models[0].Schemes)
	require.NotNil(t, decoded.DynamicCoefficientParams)
}

func TestMigratePocSchemeBlocksInstallsDecodeConfig(t *testing.T) {
	k, ctx, _ := keepertest.InferenceKeeperReturningMocks(t)
	params, err := k.GetParams(ctx)
	require.NoError(t, err)
	cases := []struct {
		id, minimum, maximum, difficulty, tau string
		share                                 uint32
	}{
		{"MiniMaxAI/MiniMax-M2.7", "0.302400000000000000", "0.302400000000000000", "1.000000000000000000", "0.039500000000000000", 3334},
		{"deepseek-ai/DeepSeek-V4-Flash-0731", "0.201246191645400000", "0.672672000000000000", "1.925925925925000000", "0.027000000000000000", 3333},
		{"zai-org/GLM-5.3-Flash", "0.810962376237000000", "1.911804631578600000", "5.473684210526000000", "0.017000000000000000", 3333},
	}
	params.PocParams.Models = nil
	params.PocParams.PocScheme = types.PocScheme_POC_SCHEME_PREFILL
	for _, tc := range cases {
		params.PocParams.Models = append(params.PocParams.Models, &types.PoCModelConfig{
			ModelId: tc.id, SeqLen: 1024, StatTest: types.DefaultPoCStatTestParams(),
			DynamicCoefficient: &types.DynamicCoefficientModelConfig{
				CoeffMin: types.DecimalFromFloat(1), CoeffMax: types.DecimalFromFloat(2),
				RelativeDifficulty: types.DecimalFromFloat(1), TargetShareBps: tc.share,
			},
		})
	}
	require.NoError(t, k.SetParams(ctx, params))
	require.NoError(t, migratePocSchemeBlocks(ctx, k))
	got, err := k.GetParams(ctx)
	require.NoError(t, err)
	require.NoError(t, got.Validate())
	require.Equal(t, types.PocScheme_POC_SCHEME_PREFILL, got.PocParams.PocScheme)
	for i, tc := range cases {
		model := got.PocParams.Models[i]
		prefill, ok := model.SchemeParams(types.PocScheme_POC_SCHEME_PREFILL)
		require.True(t, ok)
		require.Equal(t, params.PocParams.Models[i].DynamicCoefficient, prefill.DynamicCoefficient)
		require.Equal(t, params.PocParams.Models[i].StatTest.DistThreshold, prefill.StatTest.DistThreshold)
		require.Equal(t, params.PocParams.Models[i].StatTest.PMismatch, prefill.StatTest.PMismatch)
		require.Equal(t, "0.010000000000000000", decimalString(t, prefill.StatTest.PValueThreshold))
		decode, ok := model.SchemeParams(types.PocScheme_POC_SCHEME_DECODE)
		require.True(t, ok)
		require.Equal(t, int64(256), decode.SeqLen)
		require.Equal(t, int64(256), decode.DecodeSteps)
		for _, value := range []struct {
			got  *types.Decimal
			want string
		}{
			{decode.StatTest.DistThreshold, tc.tau},
			{decode.StatTest.PMismatch, "0.100000000000000000"},
			{decode.StatTest.PValueThreshold, "0.010000000000000000"},
			{decode.DynamicCoefficient.CoeffMin, tc.minimum},
			{decode.DynamicCoefficient.CoeffMax, tc.maximum},
			{decode.DynamicCoefficient.RelativeDifficulty, tc.difficulty},
		} {
			actual, err := value.got.ToLegacyDec()
			require.NoError(t, err)
			require.Equal(t, value.want, actual.String(), tc.id)
		}
		require.Equal(t, tc.share, decode.DynamicCoefficient.TargetShareBps)
	}
}

func decimalString(t *testing.T, value *types.Decimal) string {
	t.Helper()
	actual, err := value.ToLegacyDec()
	require.NoError(t, err)
	return actual.String()
}
