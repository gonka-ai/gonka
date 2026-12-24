package keeper

import (
	"context"
	"errors"
	"fmt"

	"cosmossdk.io/collections"
	sdk "github.com/cosmos/cosmos-sdk/types"

	"github.com/productscience/inference/x/inference/types"
)

const DevshardPruningThreshold = uint64(2)
const DevshardPruningMax = int64(100)

// The division remainder stays in the module account.
func (k Keeper) distributeUnsettledEscrow(ctx context.Context, escrow types.DevshardEscrow, rateBps uint32) error {
	slotCount := uint64(len(escrow.Slots))
	if slotCount == 0 {
		return nil
	}

	share := escrow.Amount / slotCount
	if share == 0 {
		return nil
	}

	grossByAddr := make(map[string]uint64)
	participants := make([]string, 0, len(escrow.Slots))
	for _, addr := range escrow.Slots {
		if _, seen := grossByAddr[addr]; !seen {
			participants = append(participants, addr)
		}
		grossByAddr[addr] += share
	}

	netByAddr, err := k.applyWorkCoinsBurn(ctx, grossByAddr, rateBps)
	if err != nil {
		return err
	}
	for _, addr := range participants {
		payout := netByAddr[addr]
		if payout == 0 {
			continue
		}
		if err := k.payDevshardParticipant(ctx, addr, escrow.EpochIndex, payout, "devshard_escrow_unsettled_distribution"); err != nil {
			return fmt.Errorf("pay participant %s for epoch %d: %w", addr, escrow.EpochIndex, err)
		}
	}
	return nil
}

func (k Keeper) pruneDevshardEscrow(ctx context.Context, key collections.Pair[uint64, uint64], rateBps uint32) error {
	// Discard cached changes and retain the escrow for recovery.
	keepEscrow := func(err error) error {
		k.LogError("DevShard escrow pruning failed", types.Pruning, "escrow_id", key.K2(), "error", err)
		return k.DevshardEscrowsByEpoch.Remove(ctx, key)
	}

	cache, commit := sdk.UnwrapSDKContext(ctx).CacheContext()
	escrow, err := k.loadDevshardEscrow(cache, key.K2())
	if err != nil && !errors.Is(err, collections.ErrNotFound) {
		return keepEscrow(err)
	}
	if err == nil && !escrow.Settled {
		if err := k.distributeUnsettledEscrow(cache, escrow, rateBps); err != nil {
			return keepEscrow(err)
		}
	}
	if err := k.DevshardEscrows.Remove(cache, key.K2()); err != nil {
		return keepEscrow(err)
	}
	if err := k.DevshardSettledEscrows.Remove(cache, key.K2()); err != nil {
		return keepEscrow(err)
	}
	if err := k.DevshardEscrowsByEpoch.Remove(cache, key); err != nil {
		return err
	}
	commit()
	return nil
}
