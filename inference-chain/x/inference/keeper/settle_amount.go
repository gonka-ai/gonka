package keeper

import (
	"context"
	"fmt"

	"cosmossdk.io/collections"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/productscience/inference/x/inference/types"
)

type payoutKey = collections.Pair[sdk.AccAddress, uint64]

// The single-host query returns the oldest unpaid epoch. SettleAmountAll
// exposes all epochs, with pagination.
func (k Keeper) GetSettleAmount(ctx context.Context, participant string) (types.SettleAmount, bool) {
	addr, err := sdk.AccAddressFromBech32(participant)
	if err != nil {
		return types.SettleAmount{}, false
	}
	it, err := k.PendingPayouts.Iterate(ctx, collections.NewPrefixedPairRange[sdk.AccAddress, uint64](addr))
	if err != nil {
		return types.SettleAmount{}, false
	}
	defer it.Close()
	if !it.Valid() {
		// Historical queries before the upgrade use the participant-only key.
		row, err := k.SettleAmounts.Get(ctx, addr)
		return row, err == nil
	}
	row, err := it.Value()
	return row, err == nil
}

func (k Keeper) recordPayout(ctx sdk.Context, row types.SettleAmount, batch *PayoutBatch) error {
	addr, err := sdk.AccAddressFromBech32(row.Participant)
	if err != nil {
		return err
	}
	if err := k.InsertPayout(ctx, addr, row, row.Participant); err != nil {
		return err
	}
	batch.Add(addr, row.EpochIndex)
	k.SafeLogSubAccountTransaction(ctx, types.ModuleName, row.Participant, types.SettleSubAccount, row.GetTotalCoins(), "awaiting payment")
	k.SafeLogSubAccountTransactionUint(ctx, row.Participant, types.ModuleName, types.OwedSubAccount, row.WorkCoins, "moved to settled")
	return nil
}

// InsertPayout records the recipient and attempts maintenance credit once.
// Call it inside the settlement or upgrade cache.
func (k Keeper) InsertPayout(ctx sdk.Context, addr sdk.AccAddress, row types.SettleAmount, defaultRecipient string) error {
	if row.Participant != addr.String() {
		return fmt.Errorf("invalid settlement for %s", addr)
	}
	key := collections.Join(addr, row.EpochIndex)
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
	if err := k.PendingPayouts.Set(ctx, key, row); err != nil {
		return err
	}
	// Maintenance credit is best effort. Its failure must not roll back epoch rewards.
	if err := k.grantMaintenanceCredit(ctx, addr, row.EpochIndex); err != nil {
		k.LogError("Error granting maintenance credit", types.Maintenance,
			"participant", row.Participant, "epoch", row.EpochIndex, "error", err)
	}
	return nil
}
