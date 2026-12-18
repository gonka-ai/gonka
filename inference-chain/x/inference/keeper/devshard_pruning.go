package keeper

import (
	"context"
	"errors"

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

	amountByAddr := make(map[string]uint64)
	order := make([]string, 0, len(escrow.Slots))
	for _, addr := range escrow.Slots {
		if _, seen := amountByAddr[addr]; !seen {
			order = append(order, addr)
		}
		amountByAddr[addr] += share
	}

	payouts, err := k.applyWorkCoinsBurn(ctx, amountByAddr, rateBps)
	if err != nil {
		return err
	}
	for _, addr := range order {
		if payouts[addr] == 0 {
			continue
		}
		recipient, err := k.ResolveClaimRecipientAddress(ctx, addr, escrow.EpochIndex)
		if err != nil {
			return err
		}
		coins, err := types.GetCoins(int64(payouts[addr]))
		if err != nil {
			return err
		}
		if err := k.BankKeeper.SendCoinsFromModuleToAccount(ctx, types.ModuleName, recipient, coins, "devshard_escrow_unsettled_distribution"); err != nil {
			return err
		}
	}
	return nil
}

// PruneDevshard retries failed payments on the next scan.
func (k Keeper) PruneDevshard(ctx context.Context, currentEpoch int64, rateBps uint32) error {
	state, err := k.PruningState.Get(ctx)
	if err != nil {
		return err
	}
	end := currentEpoch - int64(DevshardPruningThreshold)
	if end <= state.DevshardPrunedEpoch {
		return nil
	}

	// Freeze the scan range so new epochs cannot delay a retry.
	if state.DevshardScanEnd != 0 {
		end = int64(state.DevshardScanEnd)
	}
	cursor := collections.Join(state.DevshardScanEpoch, state.DevshardScanId)
	rng := new(collections.Range[collections.Pair[uint64, uint64]]).StartExclusive(cursor).
		EndExclusive(collections.Join(uint64(end+1), uint64(0)))
	iter, err := k.DevshardEscrowsByEpoch.Iterate(ctx, rng)
	if err != nil {
		return err
	}
	keys := make([]collections.Pair[uint64, uint64], 0, DevshardPruningMax)
	for ; iter.Valid() && int64(len(keys)) < DevshardPruningMax; iter.Next() {
		key, err := iter.Key()
		if err != nil {
			iter.Close()
			return err
		}
		keys = append(keys, key)
	}
	more := iter.Valid()
	if err := iter.Close(); err != nil {
		return err
	}

	// Only a scan from the beginning proves that earlier epochs are empty.
	if state.DevshardScanId == 0 {
		through := min(end, state.DevshardPrunedEpoch+DevshardPruningMax)
		if len(keys) > 0 {
			through = min(through, int64(keys[0].K1())-1)
		}
		for epoch := state.DevshardPrunedEpoch + 1; epoch <= through; epoch++ {
			stats := collections.NewPrefixedPairRange[uint64, sdk.AccAddress](uint64(epoch))
			if err := k.DevshardHostEpochStatsMap.Clear(ctx, stats); err != nil {
				return err
			}
			if err := k.DevshardEscrowEpochCount.Remove(ctx, uint64(epoch)); err != nil {
				return err
			}
			state.DevshardPrunedEpoch = epoch
		}
	}
	for _, key := range keys {
		if err := k.pruneDevshardEscrow(ctx, key, rateBps); err != nil {
			k.LogError("DevShard escrow retained for retry", types.Pruning, "escrow_id", key.K2(), "error", err)
		}
	}
	state.DevshardScanEpoch, state.DevshardScanId, state.DevshardScanEnd = 0, 0, 0
	if more {
		state.DevshardScanEnd = uint64(end)
		last := keys[len(keys)-1]
		state.DevshardScanEpoch, state.DevshardScanId = last.K1(), last.K2()
	}
	return k.PruningState.Set(ctx, state)
}

func (k Keeper) pruneDevshardEscrow(ctx context.Context, key collections.Pair[uint64, uint64], rateBps uint32) error {
	cache, commit := sdk.UnwrapSDKContext(ctx).CacheContext()
	escrow, err := k.DevshardEscrows.Get(cache, key.K2())
	if err != nil && !errors.Is(err, collections.ErrNotFound) {
		return err
	}
	if err == nil && !escrow.Settled {
		if err := k.distributeUnsettledEscrow(cache, escrow, rateBps); err != nil {
			return err
		}
	}
	if err := k.DevshardEscrows.Remove(cache, key.K2()); err != nil {
		return err
	}
	if err := k.DevshardEscrowsByEpoch.Remove(cache, key); err != nil {
		return err
	}
	commit()
	return nil
}
