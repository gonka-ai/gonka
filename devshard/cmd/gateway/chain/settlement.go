package chain

import (
	"context"
	"errors"
	"fmt"

	inferencetypes "github.com/productscience/inference/x/inference/types"

	"devshard/gatewayprotocol/settlement"
	"devshard/gatewayprotocol/settlementwire"
)

// ErrDevshardBusy means an escrow cannot be settled yet; registry raises it and escrow waits on it.
var ErrDevshardBusy = errors.New("devshard busy")

func (c *TxClient) validateSettlementAccounting(ctx context.Context, settler string, input settlement.Message) error {
	escrow, found, err := c.transport.Escrow(ctx, input.EscrowID)
	if err != nil {
		return fmt.Errorf("read escrow %d before settlement: %w", input.EscrowID, err)
	}
	if !found {
		return fmt.Errorf("escrow %d not found", input.EscrowID)
	}
	terms := inferencetypes.DevshardEscrow{
		Id: input.EscrowID, Amount: escrow.Balance, Slots: escrow.Slots,
		CreateDevshardFee: escrow.CreateDevshardFee, FeePerNonce: escrow.FeePerNonce,
	}
	if err := inferencetypes.ValidateDevshardSettlementAccounting(terms, settlementwire.ToProto(settler, input)); err != nil {
		return fmt.Errorf("settlement accounting for escrow %d: %w", input.EscrowID, err)
	}
	return nil
}
