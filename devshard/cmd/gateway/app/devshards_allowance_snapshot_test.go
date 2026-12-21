package app

import (
	"context"
	"testing"
	"testing/synctest"

	"github.com/stretchr/testify/require"

	"devshard/cmd/gateway/api"
	"devshard/cmd/gateway/config"
	"devshard/cmd/gateway/registry"
	"devshard/cmd/gateway/store"
	"devshard/types"
)

type allowanceByModelChain struct {
	settledChain
	allowances map[string]types.UsageAllowance
}

type publishAfterModelUpdate struct {
	store.Store
	listing *registry.Listing
	listed  store.DevshardRecord
}

func (c allowanceByModelChain) GetUsageAllowance(_ context.Context, _ uint64, model string) (types.UsageAllowance, error) {
	return c.allowances[model], nil
}

func (s publishAfterModelUpdate) UpsertDevshardUnlessParked(ctx context.Context, record store.DevshardRecord) (bool, error) {
	written, err := s.Store.UpsertDevshardUnlessParked(ctx, record)
	if err != nil || !written {
		return written, err
	}
	return written, addServing(ctx, s.listing, s.listed)
}

// Test flow:
//  1. List an active escrow before its first publication and give its two possible models different allowances.
//  2. Register the second model and let the earlier listing publish between the store update and the registration's own publication.
//  3. Assert the serving session retained the allowance of the model the scheduler can route.
func TestRouteAndAllowanceShareThePublishedModelSnapshot(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const (
			replacementModel   = "model-b"
			originalService    = 8
			replacementService = 16
			routePrefix        = "/devshard/v7"
		)
		fixture := newHeaderTimeFixture(t)
		original := fixture.rows[0]
		records := openedStore(t)
		require.NoError(t, records.UpsertDevshard(t.Context(), original))
		chain := allowanceByModelChain{
			settledChain: fixture.chain,
			allowances: map[string]types.UsageAllowance{
				original.Model:   {ServiceTokens: originalService},
				replacementModel: {ServiceTokens: replacementService},
			},
		}
		escrows := registry.New(registry.Deps{
			ServingSessions: servingSessions(records, fixture.storageRoot, chain, config.HeightSync{}, nil, nil, nil, routePrefix, nil, nil),
			Now:             fixedClock,
		})
		t.Cleanup(func() { require.NoError(t, escrows.Close()) })
		listing := escrows.Listing()
		defer listing.Close()
		rows, err := records.ListDevshards(t.Context())
		require.NoError(t, err)
		require.Len(t, rows, 1)
		operator := &operations{
			store:   publishAfterModelUpdate{Store: records, listing: listing, listed: rows[0]},
			escrows: escrows,
		}

		err = operator.AddDevshard(t.Context(), api.AddDevshardRequest{
			EscrowID:      original.EscrowID,
			PrivateKeyEnv: original.PrivateKeyEnv,
			Model:         replacementModel,
			Activate:      true,
		})

		require.NoError(t, err)
		route, routable := escrows.Routable(original.EscrowID)
		require.True(t, routable)
		session, published := escrows.RoutableSession(original.EscrowID)
		require.True(t, published)
		require.Contains(t, chain.allowances, route.Model)
		require.Equal(t, chain.allowances[route.Model], session.UsageAllowance(), "route model = %s", route.Model)
	})
}
