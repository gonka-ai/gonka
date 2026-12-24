package app_test

import (
	"strings"
	"testing"
	"time"

	"cosmossdk.io/collections"
	"github.com/cosmos/cosmos-sdk/crypto/keys/secp256k1"
	"github.com/cosmos/cosmos-sdk/runtime"
	storetypes "github.com/cosmos/cosmos-sdk/store/v2/types"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/cosmos/cosmos-sdk/x/authz"
	upgradetypes "github.com/cosmos/cosmos-sdk/x/upgrade/types"
	ibctransfertypes "github.com/cosmos/ibc-go/v11/modules/apps/transfer/types"
	ibcexported "github.com/cosmos/ibc-go/v11/modules/core/exported"
	"github.com/productscience/inference/app/upgrades/v0_2_18"
	"github.com/productscience/inference/x/inference/keeper"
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
	slashless := strings.TrimPrefix(inferencetypes.WarmKeyGrantMarkerTypeURL, "/")
	require.NoError(t, testApp.AuthzKeeper.SaveGrant(ctx, other, granter, authz.NewGenericAuthorization(slashless), nil))
	outsider := sdk.AccAddress(secp256k1.GenPrivKey().PubKey().Address())
	require.NoError(t, testApp.AuthzKeeper.SaveGrant(ctx, warm, outsider, authz.NewGenericAuthorization(inferencetypes.WarmKeyGrantMarkerTypeURL), nil))
	// The grants predate selection, so neither has a journal entry.
	markWarmKeyParticipant(t, testApp, ctx, granter)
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
		runtime.NewKVStoreService(testApp.GetKey(ibcexported.StoreKey)),
		runtime.NewKVStoreService(testApp.GetKey(ibctransfertypes.StoreKey)),
		testApp.BankKeeper,
		testApp.DistrKeeper,
		testApp.InferenceKeeper,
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
	ignored, err := testApp.InferenceKeeper.WarmKeyLogEntries(ctx, outsider)
	require.NoError(t, err)
	require.Empty(t, ignored)
	after, err := testApp.InferenceKeeper.WarmKeyLogEntries(ctx, granter)
	require.NoError(t, err)
	require.Equal(t, entries, after)
}

func TestWarmKeyLogUpgradeLimitsExistingGrants(t *testing.T) {
	testApp := createTestApp(t)
	k := testApp.InferenceKeeper
	ctx := warmKeyCtx(testApp).WithBlockHeight(500)
	epoch, err := k.EffectiveEpochIndex.Get(ctx)
	require.NoError(t, err)
	owner := sdk.AccAddress(secp256k1.GenPrivKey().PubKey().Address())
	marker := authz.NewGenericAuthorization(inferencetypes.WarmKeyGrantMarkerTypeURL)
	for i := 1; i <= keeper.MaxLiveWarmKeysPerParticipant+1; i++ {
		grantee := make(sdk.AccAddress, 20)
		grantee[0] = byte(i)
		require.NoError(t, testApp.AuthzKeeper.SaveGrant(ctx, grantee, owner, marker, nil))
	}
	require.NoError(t, k.ActiveParticipantsSet.Set(ctx, collections.Join(epoch+1, owner)))
	n, err := k.SeedWarmKeyLog(ctx)
	require.NoError(t, err)
	require.Equal(t, keeper.MaxLiveWarmKeysPerParticipant, n)
	entries, err := k.WarmKeyLogEntries(ctx, owner)
	require.NoError(t, err)
	require.Len(t, entries, keeper.MaxLiveWarmKeysPerParticipant)
	events := ctx.EventManager().Events()
	require.Equal(t, "warm_key_seed_limited", events[len(events)-1].Type)
	for i, entry := range entries {
		grantee := make(sdk.AccAddress, 20)
		grantee[0] = byte(i + 1)
		require.Equal(t, grantee.String(), entry.Grantee)
		require.Equal(t, uint64(i+1), entry.Id)
	}
}

func TestWarmKeyLogUpgradeGasIgnoresUnrelatedGrants(t *testing.T) {
	testApp := createTestApp(t)
	ctx := warmKeyCtx(testApp).WithBlockHeight(500)
	participant := sdk.AccAddress(secp256k1.GenPrivKey().PubKey().Address())
	grantee := sdk.AccAddress(secp256k1.GenPrivKey().PubKey().Address())
	marker := authz.NewGenericAuthorization(inferencetypes.WarmKeyGrantMarkerTypeURL)
	require.NoError(t, testApp.AuthzKeeper.SaveGrant(ctx, grantee, participant, marker, nil))
	markWarmKeyParticipant(t, testApp, ctx, participant)

	// Discard each backfill so both runs read and write the same participant.
	measure := func() uint64 {
		cached, _ := ctx.CacheContext()
		cached = cached.WithGasMeter(storetypes.NewInfiniteGasMeter())
		n, err := testApp.InferenceKeeper.SeedWarmKeyLog(cached)
		require.NoError(t, err)
		require.Equal(t, 1, n)
		return cached.GasMeter().GasConsumed()
	}
	baseline := measure()
	require.Positive(t, baseline)
	for i := 1; i <= 200; i++ {
		outsider := make(sdk.AccAddress, 20)
		outsider[0] = byte(i)
		require.NoError(t, testApp.AuthzKeeper.SaveGrant(ctx, grantee, outsider, marker, nil))
		require.NoError(t, testApp.AuthzKeeper.SaveGrant(ctx, grantee, outsider, authz.NewGenericAuthorization("/cosmos.bank.v1beta1.MsgSend"), nil))
	}
	withUnrelated := measure()
	t.Logf("seed gas before and after 400 unrelated grants: %d / %d", baseline, withUnrelated)
	require.Equal(t, baseline, withUnrelated)
}

func TestWarmKeyPartialSeedPreservesKnownGrantAndAllowsReissue(t *testing.T) {
	testApp := createTestApp(t)
	k := testApp.InferenceKeeper
	ctx := warmKeyCtx(testApp).WithBlockHeight(500)
	epoch, err := k.EffectiveEpochIndex.Get(ctx)
	require.NoError(t, err)
	addr := func(b byte) sdk.AccAddress {
		a := make(sdk.AccAddress, 20)
		a[0] = b
		return a
	}
	owner, kept, late := addr(250), addr(210), addr(211)
	marker := authz.NewGenericAuthorization(inferencetypes.WarmKeyGrantMarkerTypeURL)
	other := authz.NewGenericAuthorization("/cosmos.bank.v1beta1.MsgSend")
	for i := 1; i <= 200; i++ {
		require.NoError(t, testApp.AuthzKeeper.SaveGrant(ctx, addr(byte(i)), owner, other, nil))
	}
	for _, key := range []sdk.AccAddress{kept, late} {
		require.NoError(t, testApp.AuthzKeeper.SaveGrant(ctx, key, owner, marker, nil))
	}
	first, err := k.RecordWarmKeyGrant(ctx, owner, kept, nil)
	require.NoError(t, err)
	require.NoError(t, k.ActiveParticipantsSet.Set(ctx, collections.Join(epoch+1, owner)))
	n, err := k.SeedNewWarmKeys(ctx, epoch)
	require.NoError(t, err)
	require.Zero(t, n)
	events := ctx.EventManager().Events()
	require.Equal(t, "warm_key_seed_limited", events[len(events)-1].Type)
	entries, err := k.WarmKeyLogEntries(ctx, owner)
	require.NoError(t, err)
	require.Equal(t, []inferencetypes.WarmKeyLogEntry{first}, entries)

	ctx = ctx.WithBlockHeight(501)
	require.NoError(t, testApp.AuthzKeeper.SaveGrant(ctx, late, owner, marker, nil))
	entries, err = k.WarmKeyLogEntries(ctx, owner)
	require.NoError(t, err)
	require.Len(t, entries, 2)
	require.Equal(t, first, entries[0])
	require.Equal(t, late.String(), entries[1].Grantee)
	require.EqualValues(t, 501, entries[1].GrantedAtHeight)
}
