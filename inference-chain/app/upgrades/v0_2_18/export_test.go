package v0_2_18

import (
	corestore "cosmossdk.io/core/store"

	sdk "github.com/cosmos/cosmos-sdk/types"
)

// The handler's IBC preparation steps, exposed so that the app test in package
// v0_2_18_test can run them one at a time.

func ReopenUpgradingChannelsForTesting(ctx sdk.Context, keeper ChannelVersionKeeper, ibcStore corestore.KVStoreService) error {
	return reopenUpgradingChannels(ctx, keeper, ibcStore, discardLogger{})
}

func UnwrapICS29ChannelVersionsForTesting(ctx sdk.Context, keeper ChannelVersionKeeper) {
	unwrapICS29ChannelVersions(ctx, keeper, discardLogger{})
}

func DropUnconvertibleDenomTracesForTesting(ctx sdk.Context, transferStore corestore.KVStoreService) {
	dropUnconvertibleDenomTraces(ctx, transferStore, discardLogger{})
}
