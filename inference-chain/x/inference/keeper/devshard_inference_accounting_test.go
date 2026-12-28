package keeper_test

import (
	"math"
	"testing"

	"github.com/productscience/inference/x/inference/keeper"
	"github.com/productscience/inference/x/inference/types"
	"github.com/stretchr/testify/require"
)

// Test flow:
//  1. Build signed settlements for supported numeric protocol versions with valid and invalid assignment statistics and fees.
//  2. Verify accepted cases and the expected slot, counter and fee validation errors.
//  3. Mutate an accepted settlement’s Assigned counter without resigning and verify its state root is rejected.
func TestVerifyDevshardSettlement_InferenceAccounting(t *testing.T) {
	keys, slots := generateDevshardKeys(t, 4)
	escrow := types.DevshardEscrow{Id: 1, Creator: "gonka1creator", Amount: 10000, Slots: slots, FeePerNonce: 7, CreateDevshardFee: 10}
	cases := []struct {
		name                            string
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
		{name: "per-diff fees rejected", assigned: 2, fees: 150, want: "fees do not match"},
	}
	for _, version := range []string{"v7", "v7.0.1", "v8"} {
		for _, tc := range cases {
			t.Run(version+"/"+tc.name, func(t *testing.T) {
				stats := []*types.DevshardSettlementHostStats{{SlotId: 0}, {SlotId: 1, Assigned: tc.assigned, Missed: uint32(tc.missed), Invalid: uint32(tc.invalid)}, {SlotId: 2}, {SlotId: 3}}
				if tc.missing {
					stats = stats[:3]
				}
				msg := buildSettlementTestDataWithVersion(t, escrow, keys, stats, tc.fees, 20, version)
				err := keeper.VerifyDevshardSettlement(escrow, msg, testDevshardEscrowParams(), nil, nil, types.DevshardPassCount_DEVSHARD_PASS_COUNT_DERIVED)
				if tc.want != "" {
					require.ErrorContains(t, err, tc.want)
					return
				}
				require.NoError(t, err)
				if tc.assigned != 0 {
					msg.HostStats[1].Assigned++
					require.ErrorContains(t, keeper.VerifyDevshardSettlement(escrow, msg, testDevshardEscrowParams(), nil, nil, types.DevshardPassCount_DEVSHARD_PASS_COUNT_DERIVED), "state_root mismatch")
				}
			})
		}
	}
}

// Test flow:
//  1. Verify a signed v6 settlement with zero Assigned counters.
//  2. Rebuild the signed settlement with a nonzero Assigned counter and verify the chain rejects it as requiring v7.
func TestVerifyDevshardSettlement_LegacyRejectsAssignedField(t *testing.T) {
	keys, slots := generateDevshardKeys(t, 4)
	escrow := types.DevshardEscrow{Id: 1, Creator: "gonka1creator", Amount: 10000, Slots: slots}
	stats := []*types.DevshardSettlementHostStats{{SlotId: 0}, {SlotId: 1}, {SlotId: 2}, {SlotId: 3}}
	msg := buildSettlementTestDataWithVersion(t, escrow, keys, stats, 0, 20, "v6")
	require.NoError(t, keeper.VerifyDevshardSettlement(escrow, msg, testDevshardEscrowParams(), nil, nil, types.DevshardPassCount_DEVSHARD_PASS_COUNT_DERIVED))
	stats[1].Assigned = 1
	msg = buildSettlementTestDataWithVersion(t, escrow, keys, stats, 0, 20, "v6")
	require.ErrorContains(t, keeper.VerifyDevshardSettlement(escrow, msg, testDevshardEscrowParams(), nil, nil, types.DevshardPassCount_DEVSHARD_PASS_COUNT_DERIVED), "requires devshard v7")
}

// Test flow:
//  1. Build v7 settlements at valid uint64 boundaries and overflow cases whose submitted fees match wrapped arithmetic.
//  2. Verify overflowing multiplication and addition are rejected while the largest representable totals are accepted.
func TestVerifyDevshardSettlement_InferenceFeeArithmeticLimits(t *testing.T) {
	keys, slots := generateDevshardKeys(t, 4)
	cases := []struct {
		name                                                string
		assigned, feePerInference, createFee, submittedFees uint64
		overflow                                            bool
	}{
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
			stats := []*types.DevshardSettlementHostStats{{SlotId: 0}, {SlotId: 1, Assigned: tc.assigned}, {SlotId: 2}, {SlotId: 3}}
			msg := buildSettlementTestDataWithVersion(t, escrow, keys, stats, tc.submittedFees, 20, "v7")
			err := keeper.VerifyDevshardSettlement(escrow, msg, testDevshardEscrowParams(), nil, nil, types.DevshardPassCount_DEVSHARD_PASS_COUNT_DERIVED)
			if tc.overflow {
				require.ErrorContains(t, err, "fees do not match assigned inferences")
			} else {
				require.NoError(t, err)
			}
		})
	}
}
