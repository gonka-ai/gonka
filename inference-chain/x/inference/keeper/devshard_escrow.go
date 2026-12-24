package keeper

import (
	"context"
	"math"

	"cosmossdk.io/collections"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/productscience/inference/x/inference/types"
)

func (k Keeper) StoreDevshardEscrow(ctx context.Context, escrow *types.DevshardEscrow, nextID uint64) (uint64, error) {
	return k.storeDevshardEscrow(ctx, escrow, nextID, k.GetDevshardEscrowEpochCount(ctx, escrow.EpochIndex))
}

// storeDevshardEscrow takes the epoch escrow count the caller has already read.
func (k Keeper) storeDevshardEscrow(ctx context.Context, escrow *types.DevshardEscrow, nextID uint64, epochCount uint64) (uint64, error) {
	escrow.Id = nextID

	if err := k.DevshardEscrowCounter.Set(ctx, nextID); err != nil {
		return 0, err
	}
	if err := k.DevshardEscrows.Set(ctx, escrow.Id, *escrow); err != nil {
		return 0, err
	}
	if err := k.DevshardEscrowsByEpoch.Set(ctx, collections.Join(escrow.EpochIndex, escrow.Id), collections.NoValue{}); err != nil {
		return 0, err
	}
	if err := k.DevshardEscrowEpochCount.Set(ctx, escrow.EpochIndex, epochCount+1); err != nil {
		return 0, err
	}
	return escrow.Id, nil
}

func (k Keeper) GetDevshardEscrow(ctx context.Context, id uint64) (types.DevshardEscrow, bool) {
	v, err := k.DevshardEscrows.Get(ctx, id)
	if err != nil {
		return types.DevshardEscrow{}, false
	}
	return v, true
}

func (k Keeper) SetDevshardEscrow(ctx context.Context, escrow types.DevshardEscrow) error {
	return k.DevshardEscrows.Set(ctx, escrow.Id, escrow)
}

func (k Keeper) GetDevshardEscrowEpochCount(ctx context.Context, epochIndex uint64) uint64 {
	v, err := k.DevshardEscrowEpochCount.Get(ctx, epochIndex)
	if err != nil {
		return 0
	}
	return v
}

func (k Keeper) IncrementDevshardEscrowEpochCount(ctx context.Context, epochIndex uint64) error {
	count := k.GetDevshardEscrowEpochCount(ctx, epochIndex)
	return k.DevshardEscrowEpochCount.Set(ctx, epochIndex, count+1)
}

func (k Keeper) applyWorkCoinsBurn(ctx context.Context, gross map[string]uint64, rateBps uint32) (map[string]uint64, error) {
	if rateBps == 0 {
		return gross, nil
	}
	net, burn, err := CalculateWorkCoinsDistribution(gross, rateBps)
	if err != nil {
		return nil, err
	}
	if err := k.BurnModuleCoins(ctx, int64(burn), "devshard_work_coins"); err != nil {
		return nil, err
	}
	return net, nil
}

func (k Keeper) payDevshardParticipant(ctx context.Context, participant string, epoch, payout uint64, memo string) error {
	if payout > math.MaxInt64 {
		return types.ErrArithmeticOverflow
	}
	recipient, err := k.ResolveClaimRecipientAddress(ctx, participant, epoch)
	if err != nil {
		return err
	}
	// A blocked override would prevent settlement and the developer refund.
	if k.BankView.BlockedAddr(recipient) {
		recipient, err = sdk.AccAddressFromBech32(participant)
		if err != nil {
			return err
		}
	}
	coins, err := types.GetCoins(int64(payout))
	if err != nil {
		return err
	}
	return k.BankKeeper.SendCoinsFromModuleToAccount(ctx, types.ModuleName, recipient, coins, memo)
}
