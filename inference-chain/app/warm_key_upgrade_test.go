package app_test

import (
	"encoding/binary"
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
	"github.com/productscience/inference/x/inference"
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

func warmKeyGrantAddr(id uint16) sdk.AccAddress {
	addr := make(sdk.AccAddress, 20)
	binary.BigEndian.PutUint16(addr, id)
	return addr
}

func TestWarmKeySeedAndRefreshMLOpsPermissions(t *testing.T) {
	testApp := createTestApp(t)
	k := testApp.InferenceKeeper
	ctx := warmKeyCtx(testApp).WithBlockHeight(500)
	owner := warmKeyGrantAddr(500)
	expires := ctx.BlockTime().Add(365 * 24 * time.Hour)
	savePermissions := func(key sdk.AccAddress) {
		t.Helper()
		for _, msg := range inference.InferenceOperationKeyPerms {
			grant := authz.NewGenericAuthorization(sdk.MsgTypeURL(msg))
			require.NoError(t, testApp.AuthzKeeper.SaveGrant(ctx, key, owner, grant, &expires))
		}
	}
	legacy := authz.NewGenericAuthorization(inferencetypes.LegacyMsgStartInferenceTypeURL)
	keys := make([]sdk.AccAddress, keeper.MaxLiveWarmKeysPerParticipant)
	for i := range keys {
		keys[i] = warmKeyGrantAddr(uint16(i + 1))
		savePermissions(keys[i])
		require.NoError(t, testApp.AuthzKeeper.SaveGrant(ctx, keys[i], owner, legacy, &expires))
	}
	markWarmKeyParticipant(t, testApp, ctx, owner)
	n, err := k.SeedWarmKeyLog(ctx)
	require.NoError(t, err)
	require.Equal(t, len(keys), n)

	// The CLI resends all authz grants even when only the fee allowance ran out.
	for _, key := range keys {
		savePermissions(key)
	}
	savePermissions(keys[0])
	entries, err := k.WarmKeyLogEntries(ctx, owner)
	require.NoError(t, err)
	require.Len(t, entries, 2*len(keys)+1)
	require.Equal(t, keys[0].String(), entries[len(entries)-1].Grantee)
}

// Test flow:
//  1. Save ten marker grants before selection and leave room for four entries in the current epoch.
//  2. Check that seeding stops at the participant's remaining quota without failing the block.
//  3. Activate the next epoch and reissue the first skipped grant through the authz hook.
func TestWarmKeySeedRespectsEpochLimit(t *testing.T) {
	const pendingGrants = 10
	const remaining = 4
	const seedHeight = 500
	testApp := createTestApp(t)
	k := testApp.InferenceKeeper
	ctx := warmKeyCtx(testApp).WithBlockHeight(seedHeight)
	epoch, err := k.EffectiveEpochIndex.Get(ctx)
	require.NoError(t, err)
	owner := warmKeyGrantAddr(pendingGrants + 1)
	marker := authz.NewGenericAuthorization(inferencetypes.WarmKeyGrantMarkerTypeURL)
	for id := uint16(1); id <= pendingGrants; id++ {
		require.NoError(t, testApp.AuthzKeeper.SaveGrant(ctx, warmKeyGrantAddr(id), owner, marker, nil))
	}
	require.Empty(t, warmKeyEntries(t, testApp, owner))
	used := uint64(keeper.MaxWarmKeyGrantsPerEpoch - remaining)
	require.NoError(t, k.WarmKeyUsage.Set(ctx, owner, collections.Join(epoch, used)))
	require.NoError(t, k.ActiveParticipantsSet.Set(ctx, collections.Join(epoch+1, owner)))

	ctx = ctx.WithEventManager(sdk.NewEventManager())
	imported, err := k.SeedNewWarmKeys(ctx, epoch)
	require.NoError(t, err)
	require.Equal(t, remaining, imported)
	entries := warmKeyEntries(t, testApp, owner)
	require.Len(t, entries, remaining)
	for index, entry := range entries {
		require.Equal(t, warmKeyGrantAddr(uint16(index+1)).String(), entry.Grantee)
	}
	usage, err := k.WarmKeyUsage.Get(ctx, owner)
	require.NoError(t, err)
	require.Equal(t, collections.Join(epoch, uint64(keeper.MaxWarmKeyGrantsPerEpoch)), usage)
	limited := sdk.NewEvent("warm_key_seed_limited", sdk.NewAttribute(keeper.AttributeKeyWarmKeyGranter, owner.String()))
	require.Contains(t, ctx.EventManager().Events(), limited)

	require.NoError(t, k.SetEffectiveEpochIndex(ctx, epoch+1))
	ctx = ctx.WithBlockHeight(seedHeight + 1)
	skipped := warmKeyGrantAddr(remaining + 1)
	require.NoError(t, testApp.AuthzKeeper.SaveGrant(ctx, skipped, owner, marker, nil))
	entries = warmKeyEntries(t, testApp, owner)
	require.Len(t, entries, remaining+1)
	require.Equal(t, skipped.String(), entries[remaining].Grantee)
	usage, err = k.WarmKeyUsage.Get(ctx, owner)
	require.NoError(t, err)
	require.Equal(t, collections.Join(epoch+1, uint64(1)), usage)
}

func TestWarmKeyPartialSeedPreservesKnownGrantAndAllowsReissue(t *testing.T) {
	testApp := createTestApp(t)
	k := testApp.InferenceKeeper
	ctx := warmKeyCtx(testApp).WithBlockHeight(500)
	epoch, err := k.EffectiveEpochIndex.Get(ctx)
	require.NoError(t, err)
	owner, last, late, kept := warmKeyGrantAddr(500), warmKeyGrantAddr(400), warmKeyGrantAddr(401), warmKeyGrantAddr(402)
	gone := warmKeyGrantAddr(403)
	marker := authz.NewGenericAuthorization(inferencetypes.WarmKeyGrantMarkerTypeURL)
	other := authz.NewGenericAuthorization("/cosmos.bank.v1beta1.MsgSend")
	for i := uint16(1); i < 400; i++ {
		require.NoError(t, testApp.AuthzKeeper.SaveGrant(ctx, warmKeyGrantAddr(i), owner, other, nil))
	}
	for _, key := range []sdk.AccAddress{last, late, kept} {
		require.NoError(t, testApp.AuthzKeeper.SaveGrant(ctx, key, owner, marker, nil))
	}
	first, err := k.RecordWarmKeyGrant(ctx, owner, kept, nil)
	require.NoError(t, err)
	missing, err := k.RecordWarmKeyGrant(ctx, owner, gone, nil)
	require.NoError(t, err)
	require.NoError(t, k.ActiveParticipantsSet.Set(ctx, collections.Join(epoch+1, owner)))
	n, err := k.SeedNewWarmKeys(ctx, epoch)
	require.NoError(t, err)
	require.Equal(t, 1, n)
	events := ctx.EventManager().Events()
	require.Equal(t, "warm_key_seed_limited", events[len(events)-1].Type)
	entries, err := k.WarmKeyLogEntries(ctx, owner)
	require.NoError(t, err)
	require.Len(t, entries, 3)
	require.Equal(t, first, entries[0])
	require.Equal(t, missing.Id, entries[1].Id)
	require.Equal(t, inferencetypes.WarmKeyLogEnd_WARM_KEY_LOG_END_REVOKED, entries[1].End)
	require.Equal(t, ctx.BlockHeight(), entries[1].RevokedAtHeight)
	live, err := k.WarmKeyLive.Has(ctx, collections.Join(owner, gone))
	require.NoError(t, err)
	require.False(t, live)
	require.Equal(t, last.String(), entries[2].Grantee)

	ctx = ctx.WithBlockHeight(501)
	require.NoError(t, testApp.AuthzKeeper.SaveGrant(ctx, late, owner, marker, nil))
	entries, err = k.WarmKeyLogEntries(ctx, owner)
	require.NoError(t, err)
	require.Len(t, entries, 4)
	require.Equal(t, first, entries[0])
	require.Equal(t, late.String(), entries[3].Grantee)
	require.EqualValues(t, 501, entries[3].GrantedAtHeight)
}
