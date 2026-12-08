package v0_2_17

import (
	"context"

	sdk "github.com/cosmos/cosmos-sdk/types"

	"github.com/productscience/inference/x/inference/keeper"
	"github.com/productscience/inference/x/inference/types"
)

// mainnetChainID is the only chain whose epoch numbers below name the
// untrusted records.
const mainnetChainID = "gonka-mainnet"

// Epochs whose pending inbound records are voided at this upgrade.
//
// The unbacked WGNK mint of the 2026-11-18 bridge incident is in Ethereum
// block 26443631. On mainnet every pending record of epochs 462 and 463 was
// burned after it, and every pending record of epochs 319, 418 and 461 before
// it, so the epoch is an exact boundary. Epoch 312 holds records with fake
// receipts (contract 0x…01, block numbers Ethereum has not reached) voted by
// one account only.
var (
	bridgeIncidentEpochs       = []uint64{462, 463}
	bridgeInvalidReceiptEpochs = []uint64{312}
)

const (
	bridgeIncidentVoidReason       = "bridge incident 2026-11-18"
	bridgeInvalidReceiptVoidReason = "invalid receipt"
)

// voidUntrustedBridgeTransactions must run before BackfillBridgePendingIndex.
// Records it voids are never indexed, so the re-check that follows completes
// only the records left pending before the incident. Other chains are left
// alone: the same epoch numbers name different records there.
func voidUntrustedBridgeTransactions(ctx context.Context, k keeper.Keeper) error {
	if chainID := sdk.UnwrapSDKContext(ctx).ChainID(); chainID != mainnetChainID {
		k.LogInfo("bridge void skipped off mainnet", types.Upgrades, "chain_id", chainID)
		return nil
	}
	incident, err := k.VoidPendingBridgeTransactions(ctx, bridgeIncidentEpochs, bridgeIncidentVoidReason)
	if err != nil {
		return err
	}
	invalid, err := k.VoidPendingBridgeTransactions(ctx, bridgeInvalidReceiptEpochs, bridgeInvalidReceiptVoidReason)
	if err != nil {
		return err
	}
	k.LogInfo("voided untrusted bridge transactions", types.Upgrades,
		"incident", incident, "invalid_receipt", invalid)
	return nil
}
