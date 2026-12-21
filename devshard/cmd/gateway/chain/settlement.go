package chain

import (
	"context"
	"errors"
	"fmt"
	"strconv"

	inferencetypes "github.com/productscience/inference/x/inference/types"
)

// ErrDevshardBusy means an escrow cannot be settled yet; registry raises it and escrow waits on it.
var ErrDevshardBusy = errors.New("devshard busy")

func (c *TxClient) validateSettlementAccounting(ctx context.Context, input *inferencetypes.MsgSettleDevshardEscrow, knownEscrow *EscrowInfo) error {
	escrow := knownEscrow
	if escrow == nil {
		fetched, found, err := c.transport.Escrow(ctx, input.EscrowId)
		if err != nil {
			return fmt.Errorf("read escrow %d before settlement: %w", input.EscrowId, err)
		}
		if !found {
			return fmt.Errorf("escrow %d not found", input.EscrowId)
		}
		escrow = &fetched
	} else if escrow.EscrowID != strconv.FormatUint(input.EscrowId, 10) {
		return fmt.Errorf("escrow %s does not match settlement escrow %d", escrow.EscrowID, input.EscrowId)
	}
	terms := inferencetypes.DevshardEscrow{
		Id: input.EscrowId, Amount: escrow.Balance, Slots: escrow.Slots,
		CreateDevshardFee: escrow.CreateDevshardFee, FeePerNonce: escrow.FeePerNonce,
	}
	if err := inferencetypes.ValidateDevshardSettlementAccounting(terms, input); err != nil {
		return fmt.Errorf("settlement accounting for escrow %d: %w", input.EscrowId, err)
	}
	return nil
}
