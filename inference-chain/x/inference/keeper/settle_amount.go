package keeper

import (
	"context"
	"fmt"

	"cosmossdk.io/collections"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/productscience/inference/x/inference/types"
)

type payoutKey = collections.Pair[uint64, sdk.AccAddress]

// The single-host query returns the oldest unpaid epoch. SettleAmountAll
// exposes all epochs, with pagination.
func (k Keeper) GetSettleAmount(ctx context.Context, participant string) (types.SettleAmount, bool) {
	addr, err := sdk.AccAddressFromBech32(participant)
	if err != nil {
		return types.SettleAmount{}, false
	}
	it, err := k.PayoutsByHost.Iterate(ctx, collections.NewPrefixedPairRange[sdk.AccAddress, uint64](addr))
	if err != nil {
		return types.SettleAmount{}, false
	}
	defer it.Close()
	if !it.Valid() {
		// Historical queries before the upgrade use the participant-only key.
		row, err := k.SettleAmounts.Get(ctx, addr)
		return row, err == nil
	}
	key, err := it.Key()
	if err != nil {
		return types.SettleAmount{}, false
	}
	row, err := k.PendingPayouts.Get(ctx, collections.Join(key.K2(), addr))
	return row, err == nil
}

func (k Keeper) recordPayout(ctx sdk.Context, row types.SettleAmount) error {
	addr, err := sdk.AccAddressFromBech32(row.Participant)
	if err != nil {
		return err
	}
	if err := k.insertPayout(ctx, addr, row, row.Participant); err != nil {
		return err
	}
	k.SafeLogSubAccountTransaction(ctx, types.ModuleName, row.Participant, types.SettleSubAccount, row.GetTotalCoins(), "awaiting payment")
	k.SafeLogSubAccountTransactionUint(ctx, row.Participant, types.ModuleName, types.OwedSubAccount, row.WorkCoins, "moved to settled")
	return nil
}

// Called inside the settlement or migration cache. Snapshot the recipient
// before overrides are pruned. Earn maintenance credit once, independent of retries.
func (k Keeper) insertPayout(ctx sdk.Context, addr sdk.AccAddress, row types.SettleAmount, defaultRecipient string) error {
	if row.Participant != addr.String() {
		return fmt.Errorf("invalid settlement for %s", addr)
	}
	key := collections.Join(row.EpochIndex, addr)
	exists, err := k.PendingPayouts.Has(ctx, key)
	if err != nil {
		return err
	}
	if exists {
		return fmt.Errorf("duplicate payment for %s epoch %d", addr, row.EpochIndex)
	}
	recipient, override, err := k.GetClaimRecipientForEpoch(ctx, addr, row.EpochIndex)
	if err != nil {
		return err
	}
	if !override {
		recipient = defaultRecipient
	}
	row.Recipient = recipient
	if err := k.grantMaintenanceCredit(ctx, addr, row.EpochIndex); err != nil {
		return err
	}
	if err = k.PendingPayouts.Set(ctx, key, row); err != nil {
		return err
	}
	return k.PayoutsByHost.Set(ctx, collections.Join(addr, row.EpochIndex))
}
