package keeper_test

import (
	"testing"
	"time"

	codectypes "github.com/cosmos/cosmos-sdk/codec/types"
	"github.com/cosmos/cosmos-sdk/x/authz"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	keepertest "github.com/productscience/inference/testutil/keeper"
	"github.com/productscience/inference/x/inference/types"
)

// TestWarmKeyGrantExpirationBoundaryTable pins the authz expiration instant
// through the log (int64), settlement lookup, and seed skip. A grant is live
// at now == exp and expired only after that instant.
func TestWarmKeyGrantExpirationBoundaryTable(t *testing.T) {
	exp := time.Unix(100, 900_000_123).UTC()
	cases := []struct {
		name string
		now  time.Time
		live bool
	}{
		{"before expiration", exp.Add(-time.Nanosecond), true},
		{"at expiration", exp, true},
		{"after expiration", exp.Add(time.Nanosecond), false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Run("log", func(t *testing.T) {
				k, ctx := keepertest.InferenceKeeper(t)
				granter, grantee := warmKeyTestAddr(1), warmKeyTestAddr(2)
				ctx = ctx.WithBlockHeight(10).WithBlockTime(exp.Add(-time.Second))
				_, err := k.RecordWarmKeyGrant(ctx, granter, grantee, &exp)
				require.NoError(t, err)
				ctx = ctx.WithBlockHeight(11).WithBlockTime(tc.now)
				ended, err := k.RecordWarmKeyRevoke(ctx, granter, grantee)
				require.NoError(t, err)
				require.Equal(t, tc.live, ended)
			})
			t.Run("settlement", func(t *testing.T) {
				k, ctx, mocks := keepertest.InferenceKeeperReturningMocks(t)
				granter, grantee := warmKeyTestAddr(1), warmKeyTestAddr(2)
				ctx = ctx.WithBlockTime(tc.now)
				mocks.AuthzKeeper.EXPECT().Grants(gomock.Any(), gomock.Any()).Return(&authz.QueryGrantsResponse{
					Grants: []*authz.Grant{{Expiration: &exp}},
				}, nil)
				ok, err := k.HasWarmKeyGrant(ctx, granter.String(), grantee.String())
				require.NoError(t, err)
				require.Equal(t, tc.live, ok)
			})
			t.Run("seed", func(t *testing.T) {
				k, ctx := keepertest.InferenceKeeper(t)
				granter, grantee := warmKeyTestAddr(1), warmKeyTestAddr(2)
				ctx = ctx.WithBlockHeight(500).WithBlockTime(tc.now)
				authorization, err := codectypes.NewAnyWithValue(authz.NewGenericAuthorization(types.WarmKeyGrantMarkerTypeURL))
				require.NoError(t, err)
				warmKeySeedFixture(t, &k, ctx, map[string][]*authz.GrantAuthorization{
					granter.String(): {{Grantee: grantee.String(), Authorization: authorization, Expiration: &exp}},
				})
				n, err := k.SeedWarmKeyLog(ctx)
				require.NoError(t, err)
				entries, err := k.WarmKeyLogEntries(ctx, granter)
				require.NoError(t, err)
				if tc.live {
					require.Equal(t, 1, n)
					require.Len(t, entries, 1)
					require.Equal(t, exp.UnixNano(), entries[0].ExpiresAtUnix)
				} else {
					require.Equal(t, 0, n)
					require.Empty(t, entries)
				}
			})
		})
	}
}
