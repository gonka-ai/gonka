package types_test

import (
	"math"
	"testing"

	"github.com/productscience/inference/x/inference/types"
	"github.com/stretchr/testify/require"
)

// Test flow:
//  1. Build escrow and settlement pairs covering valid and zero-Start accounting, malformed slots, counter bounds, defaults, overflow and legacy rules.
//  2. Run the shared accounting validator and verify each acceptance or expected rejection.
//  3. Verify a nil settlement is rejected.
func TestValidateDevshardSettlementAccounting(t *testing.T) {
	for _, tc := range []struct {
		name   string
		mutate func(*types.DevshardEscrow, *types.MsgSettleDevshardEscrow)
		want   string
	}{
		{name: "valid"},
		{name: "zero starts", mutate: func(_ *types.DevshardEscrow, msg *types.MsgSettleDevshardEscrow) {
			msg.HostStats[1].Assigned, msg.Fees = 0, 10
		}},
		{name: "missing slot", mutate: func(_ *types.DevshardEscrow, msg *types.MsgSettleDevshardEscrow) { msg.HostStats = msg.HostStats[:3] }, want: "every slot"},
		{name: "duplicate slot", mutate: func(_ *types.DevshardEscrow, msg *types.MsgSettleDevshardEscrow) { msg.HostStats[3].SlotId = 1 }, want: "duplicate host_stats"},
		{name: "unsorted slots", mutate: func(_ *types.DevshardEscrow, msg *types.MsgSettleDevshardEscrow) {
			msg.HostStats[0], msg.HostStats[1] = msg.HostStats[1], msg.HostStats[0]
		}, want: "strictly increasing"},
		{name: "out of range slot", mutate: func(_ *types.DevshardEscrow, msg *types.MsgSettleDevshardEscrow) { msg.HostStats[3].SlotId = 4 }, want: "out of range"},
		{name: "nil stats", mutate: func(_ *types.DevshardEscrow, msg *types.MsgSettleDevshardEscrow) { msg.HostStats[3] = nil }, want: "nil host stats"},
		{name: "no slots", mutate: func(escrow *types.DevshardEscrow, _ *types.MsgSettleDevshardEscrow) { escrow.Slots = nil }, want: "no slots"},
		{name: "missing version", mutate: func(_ *types.DevshardEscrow, msg *types.MsgSettleDevshardEscrow) {
			msg.StateRootAndProtocolVersion = ""
		}, want: "version is required"},
		{name: "routing bound", mutate: func(_ *types.DevshardEscrow, msg *types.MsgSettleDevshardEscrow) {
			msg.HostStats[1].Assigned, msg.Fees = 6, 52
		}, want: "routing upper bound"},
		{name: "missed bound", mutate: func(_ *types.DevshardEscrow, msg *types.MsgSettleDevshardEscrow) { msg.HostStats[1].Missed = 3 }, want: "missed count"},
		{name: "invalid bound", mutate: func(_ *types.DevshardEscrow, msg *types.MsgSettleDevshardEscrow) {
			msg.HostStats[1].Missed, msg.HostStats[1].Invalid = 1, 2
		}, want: "invalid count"},
		{name: "wrong fee", mutate: func(_ *types.DevshardEscrow, msg *types.MsgSettleDevshardEscrow) { msg.Fees++ }, want: "fees do not match"},
		{name: "cost overflow", mutate: func(_ *types.DevshardEscrow, msg *types.MsgSettleDevshardEscrow) {
			msg.HostStats[0].Cost, msg.HostStats[1].Cost = math.MaxUint64, 1
		}, want: "total cost overflow"},
		{name: "debit overflow", mutate: func(_ *types.DevshardEscrow, msg *types.MsgSettleDevshardEscrow) {
			msg.HostStats[0].Cost = math.MaxUint64
		}, want: "cost plus fees overflow"},
		{name: "debit exceeds amount", mutate: func(_ *types.DevshardEscrow, msg *types.MsgSettleDevshardEscrow) { msg.HostStats[0].Cost = 10000 }, want: "exceeds escrow amount"},
		{name: "fee product overflow", mutate: func(escrow *types.DevshardEscrow, msg *types.MsgSettleDevshardEscrow) {
			escrow.FeePerNonce, msg.Fees = 1<<63, 10
		}, want: "fees do not match"},
		{name: "creation fee overflow", mutate: func(escrow *types.DevshardEscrow, msg *types.MsgSettleDevshardEscrow) {
			escrow.CreateDevshardFee, escrow.FeePerNonce, msg.Fees = math.MaxUint64, 1, 1
		}, want: "fees do not match"},
		{name: "largest valid debit", mutate: func(escrow *types.DevshardEscrow, msg *types.MsgSettleDevshardEscrow) {
			escrow.Amount, escrow.CreateDevshardFee, escrow.FeePerNonce, msg.Fees = math.MaxUint64, 1, math.MaxUint64/2, math.MaxUint64
		}},
		{name: "default fees", mutate: func(escrow *types.DevshardEscrow, msg *types.MsgSettleDevshardEscrow) {
			escrow.Amount, escrow.CreateDevshardFee, escrow.FeePerNonce, msg.Fees = 100000, 0, 0, 12000
		}},
		{name: "legacy sparse stats", mutate: func(_ *types.DevshardEscrow, msg *types.MsgSettleDevshardEscrow) {
			msg.StateRootAndProtocolVersion, msg.Fees, msg.HostStats[1].Assigned = "v6", 73, 0
			msg.HostStats = msg.HostStats[:2]
		}},
		{name: "legacy rejects assigned", mutate: func(_ *types.DevshardEscrow, msg *types.MsgSettleDevshardEscrow) {
			msg.StateRootAndProtocolVersion = "v6"
		}, want: "requires devshard v7"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			escrow := types.DevshardEscrow{Amount: 10000, Slots: []string{"a", "b", "c", "d"}, CreateDevshardFee: 10, FeePerNonce: 7}
			msg := &types.MsgSettleDevshardEscrow{
				StateRootAndProtocolVersion: "v7", Nonce: 20, Fees: 24,
				HostStats: []*types.DevshardSettlementHostStats{{SlotId: 0}, {SlotId: 1, Assigned: 2}, {SlotId: 2}, {SlotId: 3}},
			}
			if tc.mutate != nil {
				tc.mutate(&escrow, msg)
			}
			err := types.ValidateDevshardSettlementAccounting(escrow, msg)
			if tc.want != "" {
				require.ErrorContains(t, err, tc.want)
			} else {
				require.NoError(t, err)
			}
		})
	}
	require.ErrorContains(t, types.ValidateDevshardSettlementAccounting(types.DevshardEscrow{}, nil), "settlement is required")
}
