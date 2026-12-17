package keeper

import (
	"context"

	"cosmossdk.io/collections"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/productscience/inference/x/inference/types"

	"github.com/cosmos/cosmos-sdk/x/group"
)

// FilterOutMaintenanceParticipants exposes the unexported method for tests.
func (k Keeper) FilterOutMaintenanceParticipants(ctx context.Context, members []*group.GroupMember) []*group.GroupMember {
	return k.filterOutMaintenanceParticipants(ctx, members)
}

// SetMaintenanceStateRawForTest injects an unreadable value for a lifecycle
// retry test. Production readers must not mistake it for a missing account.
func (k Keeper) SetMaintenanceStateRawForTest(ctx context.Context, addr sdk.AccAddress, value []byte) error {
	key, err := collections.EncodeKeyWithPrefix(types.MaintenanceStatesPrefix, sdk.AccAddressKey, addr)
	if err != nil {
		return err
	}
	return k.storeService.OpenKVStore(ctx).Set(key, value)
}
