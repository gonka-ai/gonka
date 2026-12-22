package keeper

import (
	"context"

	"cosmossdk.io/collections"
	"github.com/cosmos/cosmos-sdk/types/query"
	"github.com/productscience/inference/x/inference/types"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func (k Keeper) SettleAmountAll(ctx context.Context, req *types.QueryAllSettleAmountRequest) (*types.QueryAllSettleAmountResponse, error) {
	if req == nil {
		return nil, status.Error(codes.InvalidArgument, "invalid request")
	}

	// Historical heights before the upgrade use participant-only keys.
	migrated, err := k.LastSettledEpoch.Has(ctx)
	if err != nil {
		return nil, status.Error(codes.Internal, err.Error())
	}
	if migrated {
		return settlementPage(ctx, k.PendingPayouts, req.Pagination)
	}
	return settlementPage(ctx, k.SettleAmounts, req.Pagination)
}

func settlementPage[K any](ctx context.Context, rows collections.Map[K, types.SettleAmount], page *query.PageRequest) (*types.QueryAllSettleAmountResponse, error) {
	settleAmounts, pageRes, err := query.CollectionPaginate(ctx, rows, page,
		func(_ K, v types.SettleAmount) (types.SettleAmount, error) { return v, nil },
	)
	if err != nil {
		return nil, status.Error(codes.Internal, err.Error())
	}

	return &types.QueryAllSettleAmountResponse{SettleAmount: settleAmounts, Pagination: pageRes}, nil
}

func (k Keeper) SettleAmount(ctx context.Context, req *types.QueryGetSettleAmountRequest) (*types.QueryGetSettleAmountResponse, error) {
	if req == nil {
		return nil, status.Error(codes.InvalidArgument, "invalid request")
	}

	val, found := k.GetSettleAmount(
		ctx,
		req.Participant,
	)
	if !found {
		return nil, status.Error(codes.NotFound, "not found")
	}

	return &types.QueryGetSettleAmountResponse{SettleAmount: val}, nil
}
