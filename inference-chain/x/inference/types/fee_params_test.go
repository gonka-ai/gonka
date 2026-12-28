package types_test

import (
	"testing"

	sdk "github.com/cosmos/cosmos-sdk/types"
	banktypes "github.com/cosmos/cosmos-sdk/x/bank/types"
	"github.com/stretchr/testify/require"

	collateraltypes "github.com/productscience/inference/x/collateral/types"
	"github.com/productscience/inference/x/inference/types"
)

func TestFeeParamsValidate(t *testing.T) {
	fp := types.DefaultFeeParams()
	require.NoError(t, fp.Validate())

	fp.EnabledFeeGroups = []string{"epoc"}
	require.Error(t, fp.Validate())

	fp = types.DefaultFeeParams()
	fp.Groups[0].Base.PeriodType = "weekly"
	require.Error(t, fp.Validate())

	fp = types.DefaultFeeParams()
	dup := *fp.Groups[0].Msgs[0]
	fp.Groups[0].Msgs = append(fp.Groups[0].Msgs, &dup)
	require.Error(t, fp.Validate())

	fp = types.DefaultFeeParams()
	fp.Groups[0].Msgs[0].GetStoredDelta().Items = "not_a_field"
	require.Error(t, fp.Validate())

	fp = types.DefaultFeeParams()
	fp.Groups = nil
	fp.EnabledFeeGroups = []string{types.FeeGroupEpoch}
	require.Error(t, fp.Validate(), "enabled group must have a groups[] row")

	fp = types.DefaultFeeParams()
	fp.Groups[0].Msgs[0].TypeUrl = sdk.MsgTypeURL(&types.MsgSubmitNewParticipant{})
	require.Error(t, fp.Validate(), "rule type must belong to the compiled group")

	fp = types.DefaultFeeParams()
	fp.Groups[0].Msgs[0].Base.PeriodType = types.PeriodTypeEpoch
	require.Error(t, fp.Validate(), "nonzero StoreCommit base must be poc/1")

	fp = types.DefaultFeeParams()
	fp.Groups[0].Msgs[0].Base.PeriodLength = 2
	require.Error(t, fp.Validate(), "nonzero StoreCommit base must be period_length=1")

	fp = types.DefaultFeeParams()
	fp.Groups[0].Msgs[0].Func = &types.MsgGasRule_RepeatedLen{
		RepeatedLen: &types.RepeatedLenParams{GasPerUnit: 1, Field: "entries"},
	}
	require.Error(t, fp.Validate(), "StoreCommit cannot use repeated_len")

	fp = types.DefaultFeeParams()
	fp.Groups[0].Msgs[1].Func = &types.MsgGasRule_StoredDelta{
		StoredDelta: &types.StoredDeltaParams{
			GasPerUnit: 1, Items: "new_or_modified", ValueField: "id",
		},
	}
	require.Error(t, fp.Validate(), "HardwareDiff cannot use stored_delta")

	fp = types.DefaultFeeParams()
	fp.Groups[0].Msgs[0].GetStoredDelta().ValueField = "model_id"
	require.Error(t, fp.Validate(), "stored_delta value_field must be unsigned int")

	fp = types.DefaultFeeParams()
	fp.Groups[0].Msgs = append(fp.Groups[0].Msgs, &types.MsgGasRule{
		TypeUrl: sdk.MsgTypeURL(&types.MsgSubmitPocValidationsV2{}),
		Func: &types.MsgGasRule_RepeatedLen{
			RepeatedLen: &types.RepeatedLenParams{GasPerUnit: 10, Field: "creator"},
		},
	})
	require.Error(t, fp.Validate(), "repeated_len on a scalar field must be rejected")

	fp = types.DefaultFeeParams()
	fp.Groups[0].Msgs[0].Func = &types.MsgGasRule_StoredBytes{
		StoredBytes: &types.StoredBytesParams{GasPerUnit: 1},
	}
	require.Error(t, fp.Validate(), "StoreCommit cannot use stored_bytes")

	fp = types.DefaultFeeParams()
	fp.Groups[0].Msgs = append(fp.Groups[0].Msgs, &types.MsgGasRule{
		TypeUrl: sdk.MsgTypeURL(&types.MsgSubmitPocValidationsV2{}),
		Func: &types.MsgGasRule_RepeatedLen{
			RepeatedLen: &types.RepeatedLenParams{GasPerUnit: 10, Field: "validations"},
		},
	})
	require.NoError(t, fp.Validate(), "repeated_len on validations is allowed")

	fp = types.DefaultFeeParams()
	fp.Groups[0].Msgs[0].Base.Gas = types.MaxPeriodBaseGas + 1
	require.Error(t, fp.Validate(), "period base gas must be capped")

	fp = types.DefaultFeeParams()
	fp.Groups[0].Msgs[0].GetStoredDelta().GasPerUnit = types.MaxGasPerUnit + 1
	require.Error(t, fp.Validate(), "stored_delta gas_per_unit must be capped")

	fp = types.DefaultFeeParams()
	fp.Groups[0].Msgs[1].GetStoredBytes().GasPerUnit = types.MaxGasPerUnit + 1
	require.Error(t, fp.Validate(), "stored_bytes gas_per_unit must be capped")

	fp = types.DefaultFeeParams()
	appendStoreCommitStatic(fp, 0)
	require.NoError(t, fp.Validate(), "zero static gas stays valid")

	fp = types.DefaultFeeParams()
	appendStoreCommitStatic(fp, 1)
	appendStoreCommitStatic(fp, 1)
	require.Error(t, fp.Validate(), "a second static rule for StoreCommit is rejected")

	fp = types.DefaultFeeParams()
	appendStoreCommitStatic(fp, 1)
	for _, rule := range fp.Groups[0].Msgs {
		if rule.GetStatic() != nil && rule.TypeUrl == sdk.MsgTypeURL(&types.MsgPoCV2StoreCommit{}) {
			rule.Base = &types.PeriodBase{Gas: 1, PeriodType: types.PeriodTypePoc, PeriodLength: 1}
		}
	}
	require.Error(t, fp.Validate(), "StoreCommit static rule must not add a second period base")

	fp = types.DefaultFeeParams()
	fp.Groups = append(fp.Groups, &types.FeeGroup{
		Name: types.FeeGroupOnboarding,
		Msgs: []*types.MsgGasRule{{
			TypeUrl: sdk.MsgTypeURL(&types.MsgSubmitNewParticipant{}),
			Func: &types.MsgGasRule_Static{
				Static: &types.StaticParams{Gas: types.NewParticipantGas},
			},
		}},
	})
	require.NoError(t, fp.Validate())

	fp = types.DefaultFeeParams()
	appendStoreCommitStatic(fp, types.MaxPeriodBaseGas+1)
	require.Error(t, fp.Validate(), "static.gas must be capped")

	fp = types.DefaultFeeParams()
	fp.Groups[0].Msgs[1].GetStoredBytes().Unit = "gb"
	require.Error(t, fp.Validate(), "stored_bytes.unit must be b|kb|mb")

	fp = types.DefaultFeeParams()
	fp.Groups[0].Msgs[0].Base.PeriodLength = 0
	require.NoError(t, fp.Validate(), "omitted period_length is valid (resolved as 1)")
	require.Equal(t, uint64(0), fp.Groups[0].Msgs[0].Base.PeriodLength, "Validate must not rewrite governance message contents")

	fp = types.DefaultFeeParams()
	fp.GroupByName(types.FeeGroupWasm).MaxGas = 0
	require.ErrorContains(t, fp.Validate(), `groups["wasm"].max_gas`, "wasm max_gas cannot be zero")

	fp = types.DefaultFeeParams()
	fp.GroupByName(types.FeeGroupWasm).MaxGas = types.MaxGroupGas + 1
	require.ErrorContains(t, fp.Validate(), `groups["wasm"].max_gas`, "wasm max_gas cannot exceed the safety maximum")

	fp = types.DefaultFeeParams()
	fp.GroupByName(types.FeeGroupIBC).MaxGas = 0
	require.ErrorContains(t, fp.Validate(), `groups["ibc"].max_gas`, "ibc max_gas cannot be zero")

	fp = types.DefaultFeeParams()
	fp.GroupByName(types.FeeGroupEpoch).MaxGas = 1
	require.NoError(t, fp.Validate(), "any group may set max_gas")
	fp.GroupByName(types.FeeGroupCosmos).MaxGas = 1
	require.NoError(t, fp.Validate(), "any group may set max_gas")
	fp.GroupByName(types.FeeGroupCosmos).MaxGas = types.MaxGroupGas + 1
	require.ErrorContains(t, fp.Validate(), `groups["cosmos"].max_gas`, "no max_gas may exceed the safety maximum")

	fp = types.DefaultFeeParams()
	fp.Groups = append(fp.Groups, &types.FeeGroup{Name: types.FeeGroupVesting, MinGasPrice: 1, MaxGas: 1_500_000})
	require.NoError(t, fp.Validate(), "vesting may set max_gas")
}

func TestRepeatedFieldLen(t *testing.T) {
	msg := &types.MsgSubmitPocValidationsV2{
		Validations: []*types.PoCValidationEntryV2{{}, {}},
	}
	n, ok := types.RepeatedFieldLen(msg, "validations")
	require.True(t, ok)
	require.Equal(t, uint64(2), n)

	_, ok = types.RepeatedFieldLen(msg, "creator")
	require.False(t, ok, "scalar field is not repeated")

	_, ok = types.RepeatedFieldLen(msg, "missing")
	require.False(t, ok)
}

func TestFeeGroupOf(t *testing.T) {
	require.Equal(t, types.FeeGroupEpoch, types.FeeGroupOf(&types.MsgPoCV2StoreCommit{}))
	require.Equal(t, types.FeeGroupEpoch, types.FeeGroupOf(&types.MsgSubmitHardwareDiff{}))
	require.Equal(t, types.FeeGroupEpoch, types.FeeGroupOf(&collateraltypes.MsgDepositCollateral{}))
	require.Equal(t, types.FeeGroupOnboarding, types.FeeGroupOf(&types.MsgSubmitNewParticipant{}))
	require.Equal(t, types.FeeGroupCosmos, types.FeeGroupOf(&banktypes.MsgSend{}))
	require.Equal(t, types.FeeGroupGovernance, types.FeeGroupOf(&types.MsgUpdateParams{}))
	require.Equal(t, types.FeeGroupEpoch, types.FeeGroupOf(&types.MsgSetClaimRecipients{}))
	require.Equal(t, types.FeeGroupEpoch, types.FeeGroupOf(&types.MsgSubmitUnitOfComputePriceProposal{}))
	require.Equal(t, types.FeeGroupGovernance, types.CompiledFeeGroupForTypeURL("/cosmos.gov.v1.MsgVote"))
	require.Equal(t, types.FeeGroupCosmos, types.CompiledFeeGroupForTypeURL("/cosmos.bank.v1beta1.MsgSend"))
	require.Equal(t, types.FeeGroupVesting, types.CompiledFeeGroupForTypeURL("/cosmos.vesting.v1beta1.MsgCreateVestingAccount"))
	require.Equal(t, types.FeeGroupVesting, types.CompiledFeeGroupForTypeURL("/cosmos.vesting.v1beta1.MsgCreatePermanentLockedAccount"))
	require.Equal(t, types.FeeGroupVesting, types.CompiledFeeGroupForTypeURL("/cosmos.vesting.v1beta1.MsgCreatePeriodicVestingAccount"))
	require.Equal(t, "", types.FeeGroupOf(&types.MsgSubmitPocBatch{}))
}

func TestIsNetworkDuty(t *testing.T) {
	require.True(t, types.IsNetworkDuty(&types.MsgSubmitPocBatch{}))
	require.True(t, types.IsNetworkDuty(&types.MsgSubmitSeed{}))
	require.False(t, types.IsNetworkDuty(&types.MsgSettleDevshardEscrow{}))
	require.False(t, types.IsNetworkDuty(&types.MsgPoCV2StoreCommit{}))
	require.False(t, types.IsNetworkDuty(&types.MsgSubmitHardwareDiff{}))
	require.False(t, types.IsNetworkDuty(&banktypes.MsgSend{}))
}

func TestDefaultFeeParamsTree(t *testing.T) {
	fp := types.DefaultFeeParams()
	require.Equal(t, []string{types.FeeGroupEpoch, types.FeeGroupCosmos}, fp.EnabledFeeGroups)
	// WASM and IBC carry a ceiling in the default tree, with no price, and
	// are not enabled. A chain started from it accepts their transactions.
	require.NoError(t, fp.Validate())
	for _, name := range []string{types.FeeGroupWasm, types.FeeGroupIBC} {
		group := fp.GroupByName(name)
		require.NotNil(t, group, name)
		require.Equal(t, types.MaxGroupGas, group.MaxGas, name)
		require.Zero(t, group.MinGasPrice, name)
		require.False(t, fp.IsGroupEnabled(name), name)
	}
	g, rule := fp.RuleForTypeURL(sdk.MsgTypeURL(&types.MsgPoCV2StoreCommit{}))
	require.NotNil(t, g)
	require.Equal(t, types.FeeGroupEpoch, g.Name)
	require.NotNil(t, rule.GetStoredDelta())
	require.Equal(t, uint64(100), rule.GetStoredDelta().GasPerUnit)
	require.Equal(t, uint64(100_000), types.StoreCommitGasPerNewKey)
	require.Equal(t, uint64(500_000), rule.Base.Gas)
	_, rules := fp.RulesForTypeURL(sdk.MsgTypeURL(&types.MsgPoCV2StoreCommit{}))
	require.Len(t, rules, 1)
	require.Nil(t, rules[0].GetStatic())
	_, hdRule := fp.RuleForTypeURL(sdk.MsgTypeURL(&types.MsgSubmitHardwareDiff{}))
	require.NotNil(t, hdRule.GetStoredBytes())
	require.Equal(t, uint64(100), hdRule.GetStoredBytes().GasPerUnit)
	require.Equal(t, types.StoredBytesUnitKB, hdRule.GetStoredBytes().Unit)
}

func TestStoredBytesUnitSize(t *testing.T) {
	sz, ok := types.StoredBytesUnitSize("")
	require.True(t, ok)
	require.Equal(t, uint64(1), sz)
	sz, ok = types.StoredBytesUnitSize("b")
	require.True(t, ok)
	require.Equal(t, uint64(1), sz)
	sz, ok = types.StoredBytesUnitSize("kb")
	require.True(t, ok)
	require.Equal(t, uint64(1000), sz)
	sz, ok = types.StoredBytesUnitSize("mb")
	require.True(t, ok)
	require.Equal(t, uint64(1_000_000), sz)
	_, ok = types.StoredBytesUnitSize("gb")
	require.False(t, ok)
}

func TestStoredDeltaParamsRoundtrip(t *testing.T) {
	orig := &types.StoredDeltaParams{
		GasPerUnit:  100,
		Items:       "entries",
		ValueField:  "count",
		IdField:     "model_id",
		ScopeFields: []string{"poc_stage_start_block_height"},
	}
	bz, err := orig.Marshal()
	require.NoError(t, err)
	var got types.StoredDeltaParams
	require.NoError(t, got.Unmarshal(bz))
	require.True(t, orig.Equal(&got))
}

func appendStoreCommitStatic(fp *types.FeeParams, gas uint64) *types.StaticParams {
	rule := &types.MsgGasRule{
		TypeUrl: sdk.MsgTypeURL(&types.MsgPoCV2StoreCommit{}),
		Func: &types.MsgGasRule_Static{
			Static: &types.StaticParams{Gas: gas},
		},
	}
	fp.Groups[0].Msgs = append(fp.Groups[0].Msgs, rule)
	return rule.GetStatic()
}

func TestStoredBytesParamsRoundtripUnit(t *testing.T) {
	orig := &types.StoredBytesParams{GasPerUnit: 100, Unit: types.StoredBytesUnitKB}
	bz, err := orig.Marshal()
	require.NoError(t, err)
	var got types.StoredBytesParams
	require.NoError(t, got.Unmarshal(bz))
	require.True(t, orig.Equal(&got))
}

func TestClampFeeTreeSafetyLimits(t *testing.T) {
	fp := types.DefaultFeeParams()
	require.False(t, types.ClampFeeTreeSafetyLimits(fp))

	fp.BaseValidationGas = types.MaxPeriodBaseGas + 9
	fp.GasPerPocCount = types.MaxGasPerUnit + 8
	fp.Groups[0].Msgs[0].Base.Gas = types.MaxPeriodBaseGas + 7
	fp.Groups[0].Msgs[0].GetStoredDelta().GasPerUnit = types.MaxGasPerUnit + 6
	staticGas := appendStoreCommitStatic(fp, types.MaxPeriodBaseGas+4)
	fp.Groups[0].Msgs[1].GetStoredBytes().GasPerUnit = types.MaxGasPerUnit + 5
	require.True(t, types.ClampFeeTreeSafetyLimits(fp))
	require.Equal(t, types.MaxPeriodBaseGas, fp.BaseValidationGas)
	require.Equal(t, types.MaxGasPerUnit, fp.GasPerPocCount)
	require.Equal(t, types.MaxPeriodBaseGas, fp.Groups[0].Msgs[0].Base.Gas)
	require.Equal(t, types.MaxGasPerUnit, fp.Groups[0].Msgs[0].GetStoredDelta().GasPerUnit)
	require.Equal(t, types.MaxPeriodBaseGas, staticGas.Gas)
	require.Equal(t, types.MaxGasPerUnit, fp.Groups[0].Msgs[1].GetStoredBytes().GasPerUnit)
	require.NoError(t, fp.Validate())
}
