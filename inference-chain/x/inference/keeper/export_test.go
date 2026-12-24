package keeper

import (
	"context"

	"cosmossdk.io/collections"
	"cosmossdk.io/log/v2"
	"github.com/cosmos/cosmos-sdk/runtime"
	"github.com/cosmos/cosmos-sdk/store/v2/prefix"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/productscience/inference/x/inference/calculations"
	"github.com/productscience/inference/x/inference/types"
)

// GetMustBeValidatedInferencesForTesting exposes the unexported handler method
// for direct unit testing of validation-sampling overflow behaviour.
func GetMustBeValidatedInferencesForTesting(ms types.MsgServer, ctx sdk.Context, msg *types.MsgClaimRewards) ([]string, error) {
	return ms.(*msgServer).getMustBeValidatedInferences(ctx, msg)
}

func CheckPoCV2StoreCommitRecheckOverlapForTesting(k Keeper, ctx sdk.Context, msg *types.MsgPoCV2StoreCommit) error {
	return k.checkPoCV2StoreCommitRecheckOverlap(ctx, msg)
}

func (k *Keeper) SetLoggerForTesting(logger log.Logger) {
	k.logger = logger
}

func SetRawStoreBytesForTesting(k Keeper, ctx context.Context, key, bz []byte) error {
	return k.storeService.OpenKVStore(ctx).Set(key, bz)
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

func SetInferenceRawBytesForTesting(k Keeper, ctx sdk.Context, id string, bz []byte) error {
	key, err := collections.EncodeKeyWithPrefix(types.InferencesPrefix, collections.StringKey, id)
	if err != nil {
		return err
	}
	return k.storeService.OpenKVStore(ctx).Set(key, bz)
}

// PruneEpochZeroInferencesForTesting runs the epoch-0 pass alone with remove in place of
// Inferences.Remove.
func PruneEpochZeroInferencesForTesting(k Keeper, ctx sdk.Context, currentEpochIndex int64, remove func(ctx context.Context, id string) error) error {
	params, err := k.GetParams(ctx)
	if err != nil {
		return err
	}
	p := k.GetEpochZeroInferencePruner(params)
	p.remove = remove
	return p.prune(ctx, k, currentEpochIndex, nil)
}

func (k Keeper) RemoveFromEpochGroupsForTesting(ctx sdk.Context, participant *types.Participant, reason calculations.ParticipantStatusReason) error {
	return k.removeFromEpochGroups(ctx, participant, reason)
}

func SetLoggerForTesting(k *Keeper, l log.Logger) { k.logger = l }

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

func RawParamsForTesting(k Keeper, ctx sdk.Context) []byte {
	return runtime.KVStoreAdapter(k.storeService.OpenKVStore(ctx)).Get(types.ParamsKey)
}

func SetRawParamsForTesting(k Keeper, ctx sdk.Context, bz []byte) {
	runtime.KVStoreAdapter(k.storeService.OpenKVStore(ctx)).Set(types.ParamsKey, bz)
}

func (k Keeper) SetRawDevshardEscrowForTest(ctx context.Context, id uint64, data []byte) error {
	key, err := collections.EncodeKeyWithPrefix(types.DevshardEscrowsPrefix, collections.Uint64Key, id)
	if err != nil {
		return err
	}
	return k.storeService.OpenKVStore(ctx).Set(key, data)
}
