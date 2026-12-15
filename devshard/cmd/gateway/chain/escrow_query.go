package chain

import (
	"context"
	"fmt"
	"strconv"
	"strings"
)

// EscrowInfo is the escrow as the gateway reads it. See README.md, "The gRPC transport".
type EscrowInfo struct {
	EscrowID   string
	Balance    uint64
	EpochIndex uint64
	Settled    bool
	Creator    string
	ModelID    string
	// Slots holds the on-chain owner address of each slot, indexed by slot id. The settlement pre-check recovers every slot signature and compares it against Slots[i] -- the same rule the chain applies when it verifies the settle.
	Slots []string
}

// GetEscrow reports found=false only when the chain says the escrow is absent. See README.md, "The gRPC transport".
func (c *TxClient) GetEscrow(ctx context.Context, escrowID string) (EscrowInfo, bool, error) {
	numericID, err := strconv.ParseUint(strings.TrimSpace(escrowID), 10, 64)
	if err != nil {
		return EscrowInfo{}, false, fmt.Errorf("escrow id %q is not a number: %w", escrowID, err)
	}
	return c.transport.Escrow(ctx, numericID)
}

// WarmKeyGrantees reads the validator's current warm-key grantees from the chain, uncached. See README.md, "The gRPC transport".
func (c *TxClient) WarmKeyGrantees(ctx context.Context, granter string) ([]string, error) {
	return c.transport.WarmKeyGrantees(ctx, strings.TrimSpace(granter))
}
