package keeper

import (
	"context"

	"cosmossdk.io/collections"
	"cosmossdk.io/store/prefix"
	"github.com/cosmos/cosmos-sdk/runtime"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/productscience/inference/x/inference/calculations"
	"github.com/productscience/inference/x/inference/types"
)

func CheckPoCV2StoreCommitRecheckOverlapForTesting(k Keeper, ctx sdk.Context, msg *types.MsgPoCV2StoreCommit) error {
	return k.checkPoCV2StoreCommitRecheckOverlap(ctx, msg)
}

func SetPoCV2StoreCommitRawBytesForTesting(k Keeper, ctx sdk.Context, startHeight int64, addr sdk.AccAddress, modelID string, bz []byte) error {
	pk := pocV2StoreCommitKey(startHeight, addr, modelID)
	keyBz, err := collections.EncodeKeyWithPrefix(
		types.PoCV2StoreCommitPrefix,
		collections.TripleKeyCodec(collections.Int64Key, sdk.AccAddressKey, collections.StringKey),
		pk,
	)
	if err != nil {
		return err
	}
	return k.storeService.OpenKVStore(ctx).Set(keyBz, bz)
}

// SetConfirmationCleanupFailAfterForTest fails the Nth confirmation-prefix
// removal. The hook clears itself when it fires.
func SetConfirmationCleanupFailAfterForTest(n int) {
	confirmationCleanupFailAfter = n
}

func (k Keeper) RemoveFromEpochGroupsForTesting(ctx sdk.Context, participant *types.Participant, reason calculations.ParticipantStatusReason) error {
	return k.removeFromEpochGroups(ctx, participant, reason)
}

// PlantActiveParticipantsForTest writes an active-participant record without
// the cache address check, so a test can store a legacy invalid index.
func PlantActiveParticipantsForTest(k Keeper, ctx context.Context, record types.ActiveParticipants) error {
	storeAdapter := runtime.KVStoreAdapter(k.storeService.OpenKVStore(ctx))
	store := prefix.NewStore(storeAdapter, []byte{})
	bz, err := k.cdc.Marshal(&record)
	if err != nil {
		return err
	}
	store.Set(types.ActiveParticipantsFullKey(record.EpochId), bz)
	return nil
}

func (k Keeper) GrantMaintenanceCredit(ctx context.Context, participant string, epoch uint64) error {
	addr, err := sdk.AccAddressFromBech32(participant)
	if err != nil {
		return err
	}
	amount, err := k.earnedMaintenanceCredit(ctx, addr, epoch)
	if err != nil {
		return err
	}
	return k.applyMaintenanceCredit(ctx, addr, amount)
}

const PayoutBatchSizeForTest = payoutBatchSize

func (k Keeper) InsertPayoutForTest(ctx sdk.Context, row types.SettleAmount) error {
	params, err := k.GetParams(ctx)
	if err != nil {
		return err
	}
	return k.insertPayout(ctx, sdk.MustAccAddressFromBech32(row.Participant), row, params)
}
