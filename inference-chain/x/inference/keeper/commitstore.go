package keeper

import (
	"context"
	cosmosstore "github.com/cosmos/cosmos-sdk/store/v2"
	types2 "github.com/cosmos/cosmos-sdk/types"
	"github.com/productscience/inference/x/inference/types"
)

func (k Keeper) GetCommitMultiStore(ctx context.Context) {
	sdkContext := types2.UnwrapSDKContext(ctx)
	multiStore := sdkContext.MultiStore()

	commitMultiStore := multiStore.(cosmosstore.CommitMultiStore)
	k.LogInfo("CommitMultiStore", types.System, "commitMultiStore", commitMultiStore)
}
