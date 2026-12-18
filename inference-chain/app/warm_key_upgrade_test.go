package app_test

import (
	"testing"
	"time"

	"cosmossdk.io/collections"
	"github.com/cosmos/cosmos-sdk/crypto/keys/secp256k1"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/cosmos/cosmos-sdk/x/authz"
	upgradetypes "github.com/cosmos/cosmos-sdk/x/upgrade/types"
	"github.com/productscience/inference/app/upgrades/v0_2_18"
	inferencetypes "github.com/productscience/inference/x/inference/types"
	"github.com/stretchr/testify/require"
)

// Test the actual release handler and registered 15 -> 16 migration, rather
// than calling SeedWarmKeyLog directly.
func TestWarmKeyLogV7ChainUpgrade(t *testing.T) {
	t.Run("empty log", func(t *testing.T) { testWarmKeyLogV7ChainUpgrade(t, false) })
	t.Run("hook ran before migration", func(t *testing.T) { testWarmKeyLogV7ChainUpgrade(t, true) })
}

func testWarmKeyLogV7ChainUpgrade(t *testing.T, withHook bool) {
	testApp := createTestApp(t)
	now := time.Now().UTC()
	expiration := now.Add(time.Hour)
	ctx := warmKeyCtx(testApp).WithBlockHeight(500).WithBlockTime(now)
	granter := sdk.AccAddress(secp256k1.GenPrivKey().PubKey().Address())
	warm := sdk.AccAddress(secp256k1.GenPrivKey().PubKey().Address())
	other := sdk.AccAddress(secp256k1.GenPrivKey().PubKey().Address())
	require.NoError(t, testApp.AuthzKeeper.SaveGrant(ctx, warm, granter, authz.NewGenericAuthorization(inferencetypes.WarmKeyGrantMarkerTypeURL), &expiration))
	require.NoError(t, testApp.AuthzKeeper.SaveGrant(ctx, other, granter, authz.NewGenericAuthorization("/cosmos.bank.v1beta1.MsgSend"), nil))
	// Clear entries written by the hooks during setup to emulate the
	// pre-upgrade store, which had no warm-key collections.
	require.NoError(t, testApp.InferenceKeeper.WarmKeyLogEntriesMap.Clear(ctx, nil))
	require.NoError(t, testApp.InferenceKeeper.WarmKeyLive.Clear(ctx, nil))
	require.NoError(t, testApp.InferenceKeeper.WarmKeyLogNextID.Clear(ctx, nil))
	// A hook can record another key for the same granter before migration.
	// Its existing ID and height must survive the backfill.
	var before []inferencetypes.WarmKeyLogEntry
	if withHook {
		early := sdk.AccAddress(secp256k1.GenPrivKey().PubKey().Address())
		require.NoError(t, testApp.AuthzKeeper.SaveGrant(ctx.WithBlockHeight(499), early, granter, authz.NewGenericAuthorization(inferencetypes.WarmKeyGrantMarkerTypeURL), nil))
		var err error
		before, err = testApp.InferenceKeeper.WarmKeyLogEntries(ctx, granter)
		require.NoError(t, err)
		require.Len(t, before, 1)
	}
	from := testApp.ModuleManager.GetVersionMap()
	from[inferencetypes.ModuleName] = 15
	handler := v0_2_18.CreateUpgradeHandler(
		testApp.ModuleManager,
		testApp.Configurator(),
		testApp.InferenceKeeper,
		testApp.IBCKeeper.ChannelKeeper,
		testApp.BankKeeper,
		testApp.DistrKeeper,
	)
	to, err := handler(ctx, upgradetypes.Plan{Name: v0_2_18.UpgradeName, Height: 500}, from)
	require.NoError(t, err)
	require.Equal(t, uint64(16), to[inferencetypes.ModuleName])
	entries, err := testApp.InferenceKeeper.WarmKeyLogEntries(ctx, granter)
	require.NoError(t, err)
	require.Len(t, entries, len(before)+1)
	if withHook {
		require.Equal(t, before[0], entries[0])
	}
	seeded := entries[len(before)]
	require.Equal(t, warm.String(), seeded.Grantee)
	require.Equal(t, int64(500), seeded.GrantedAtHeight)
	require.Equal(t, expiration.UnixNano(), seeded.ExpiresAtUnix)
	require.Equal(t, uint64(len(before)+1), seeded.Id)
	liveID, err := testApp.InferenceKeeper.WarmKeyLive.Get(ctx, collections.Join(granter, warm))
	require.NoError(t, err)
	require.Equal(t, seeded.Id, liveID)
	_, err = handler(ctx, upgradetypes.Plan{Name: v0_2_18.UpgradeName, Height: 500}, to)
	require.NoError(t, err)
	after, err := testApp.InferenceKeeper.WarmKeyLogEntries(ctx, granter)
	require.NoError(t, err)
	require.Equal(t, entries, after)
}
