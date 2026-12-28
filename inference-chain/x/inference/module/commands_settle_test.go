package inference

import (
	"testing"

	"github.com/cosmos/cosmos-sdk/client"
	"github.com/productscience/inference/x/inference/types"
	"github.com/stretchr/testify/require"
)

func TestValidateManualSettlementAccounting_RejectsFeeMismatch(t *testing.T) {
	escrow := &types.DevshardEscrow{
		Id: 7, Amount: 10000, Slots: []string{"a", "b", "c", "d"},
		CreateDevshardFee: 10, FeePerNonce: 7,
	}
	msg := &types.MsgSettleDevshardEscrow{
		EscrowId: 7, StateRootAndProtocolVersion: "v7", Nonce: 20, Fees: 25,
		HostStats: []*types.DevshardSettlementHostStats{{SlotId: 0}, {SlotId: 1, Assigned: 2}, {SlotId: 2}, {SlotId: 3}},
	}
	err := validateManualSettlementAccounting(escrow, true, msg)
	require.ErrorContains(t, err, "fees do not match")

	msg.Fees = 24
	require.NoError(t, validateManualSettlementAccounting(escrow, true, msg))
}

func TestPreflightManualSettlement_OfflineSkipsQuery(t *testing.T) {
	err := preflightManualSettlement(t.Context(), client.Context{Offline: true}, &types.MsgSettleDevshardEscrow{EscrowId: 1})
	require.NoError(t, err)
}
