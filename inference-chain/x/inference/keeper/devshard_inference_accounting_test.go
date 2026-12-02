package keeper_test

import (
	"math"
	"testing"

	"github.com/productscience/inference/x/inference/keeper"
	"github.com/productscience/inference/x/inference/types"
	"github.com/stretchr/testify/require"
)

func TestVerifyDevshardSettlement_InferenceAccounting(t *testing.T) {
	keys, slots := generateDevshardKeys(t, 4)
	escrow := types.DevshardEscrow{Id: 1, Creator: "gonka1creator", Amount: 10000, Slots: slots, FeePerNonce: 7, CreateDevshardFee: 10}
	cases := []struct {
		name                            string
		version                         string
		assigned, missed, invalid, fees uint64
		missing                         bool
		want                            string
	}{
		{name: "service diffs do not count", assigned: 2, missed: 1, fees: 24},
		{name: "no starts", fees: 10},
		{name: "missing stats", assigned: 2, fees: 24, missing: true, want: "every slot"},
		{name: "too many assignments", assigned: 6, fees: 52, want: "upper bound"},
		{name: "miss exceeds actual starts", assigned: 2, missed: 3, fees: 24, want: "missed count"},
		{name: "invalid exceeds completed", assigned: 2, missed: 1, invalid: 2, fees: 24, want: "invalid count"},
		{name: "service fee rejected", assigned: 2, fees: 150, want: "fees do not match"},
		{name: "named build rejects service fee", version: "dev", assigned: 2, fees: 150, want: "fees do not match"},
		{name: "test build requires every slot", version: "testapp", assigned: 2, fees: 24, missing: true, want: "every slot"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			stats := []*types.DevshardSettlementHostStats{{SlotId: 0}, {SlotId: 1, AssignedInferences: tc.assigned, Missed: uint32(tc.missed), Invalid: uint32(tc.invalid)}, {SlotId: 2}, {SlotId: 3}}
			if tc.missing {
				stats = stats[:3]
			}
			version := tc.version
			if version == "" {
				version = types.DevshardInferenceAccountingVersion
			}
			msg := buildSettlementTestDataWithVersion(t, escrow, keys, stats, tc.fees, 20, version)
			err := keeper.VerifyDevshardSettlement(escrow, msg, testDevshardEscrowParams(), nil, nil)
			if tc.want != "" {
				require.ErrorContains(t, err, tc.want)
				return
			}
			require.NoError(t, err)
			if tc.assigned != 0 {
				msg.HostStats[1].AssignedInferences++
				require.ErrorContains(t, keeper.VerifyDevshardSettlement(escrow, msg, testDevshardEscrowParams(), nil, nil), "state_root mismatch")
			}
		})
	}
}

func TestVerifyDevshardSettlement_LegacyRejectsAssignedField(t *testing.T) {
	keys, slots := generateDevshardKeys(t, 4)
	escrow := types.DevshardEscrow{Id: 1, Creator: "gonka1creator", Amount: 10000, Slots: slots}
	stats := []*types.DevshardSettlementHostStats{{SlotId: 0}, {SlotId: 1}, {SlotId: 2}, {SlotId: 3}}
	msg := buildSettlementTestDataWithVersion(t, escrow, keys, stats, 0, 20, "v6")
	require.NoError(t, keeper.VerifyDevshardSettlement(escrow, msg, testDevshardEscrowParams(), nil, nil))
	msg.HostStats[1].AssignedInferences = 1
	require.ErrorContains(t, keeper.VerifyDevshardSettlement(escrow, msg, testDevshardEscrowParams(), nil, nil), "assigned_inferences requires")
}

func TestVerifyDevshardSettlement_InferenceFeeArithmeticLimits(t *testing.T) {
	keys, slots := generateDevshardKeys(t, 4)
	cases := []struct {
		name                                                string
		assigned, feePerInference, createFee, submittedFees uint64
		overflow                                            bool
	}{
		// The fee matches the wrapped uint64 result, so only explicit overflow checks reject these settlements.
		{name: "multiplication overflow", assigned: 2, feePerInference: 1 << 63, submittedFees: 0, overflow: true},
		{name: "creation fee addition overflow", assigned: 1, feePerInference: math.MaxUint64, createFee: 1, submittedFees: 0, overflow: true},
		{name: "largest valid product plus creation fee", assigned: 2, feePerInference: math.MaxUint64 / 2, createFee: 1, submittedFees: math.MaxUint64},
		{name: "largest valid fee sum", assigned: 1, feePerInference: math.MaxUint64 - 1, createFee: 1, submittedFees: math.MaxUint64},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			escrow := types.DevshardEscrow{
				Id: 1, Creator: "gonka1creator", Amount: math.MaxUint64, Slots: slots,
				FeePerNonce: tc.feePerInference, CreateDevshardFee: tc.createFee,
			}
			stats := []*types.DevshardSettlementHostStats{{SlotId: 0}, {SlotId: 1, AssignedInferences: tc.assigned}, {SlotId: 2}, {SlotId: 3}}
			msg := buildSettlementTestDataWithVersion(t, escrow, keys, stats, tc.submittedFees, 20, types.DevshardInferenceAccountingVersion)
			err := keeper.VerifyDevshardSettlement(escrow, msg, testDevshardEscrowParams(), nil, nil)
			if tc.overflow {
				require.ErrorContains(t, err, "fees do not match assigned inferences")
			} else {
				require.NoError(t, err)
			}
		})
	}
}
