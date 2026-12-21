package keeper_test

import (
	"context"
	"fmt"
	"math"
	"testing"
	"time"

	"cosmossdk.io/collections"
	"github.com/cosmos/cosmos-sdk/codec"
	codectypes "github.com/cosmos/cosmos-sdk/codec/types"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/cosmos/cosmos-sdk/types/query"
	authz "github.com/cosmos/cosmos-sdk/x/authz"
	authzkeeper "github.com/cosmos/cosmos-sdk/x/authz/keeper"
	banktypes "github.com/cosmos/cosmos-sdk/x/bank/types"
	"github.com/cosmos/gogoproto/proto"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	keepertest "github.com/productscience/inference/testutil/keeper"
	"github.com/productscience/inference/x/inference/keeper"
	"github.com/productscience/inference/x/inference/types"
)

func warmKeyTestAddr(seed byte) sdk.AccAddress {
	b := make([]byte, 20)
	for i := range b {
		b[i] = seed
	}
	return sdk.AccAddress(b)
}

func eventsOfType(ctx sdk.Context, typ string) []sdk.Event {
	var out []sdk.Event
	for _, ev := range ctx.EventManager().Events() {
		if ev.Type == typ {
			out = append(out, ev)
		}
	}
	return out
}

type warmKeyQueries struct {
	types.AuthzKeeper
	read func(*authz.QueryGranterGrantsRequest) (*authz.QueryGranterGrantsResponse, error)
}

func (q warmKeyQueries) GranterGrants(_ context.Context, req *authz.QueryGranterGrantsRequest) (*authz.QueryGranterGrantsResponse, error) {
	return q.read(req)
}

func warmKeySeedFixture(t *testing.T, k *keeper.Keeper, ctx sdk.Context, grants map[string][]*authz.GrantAuthorization) {
	t.Helper()
	require.NoError(t, k.EffectiveEpochIndex.Set(ctx, 1))
	for owner := range grants {
		addr, err := sdk.AccAddressFromBech32(owner)
		require.NoError(t, err)
		require.NoError(t, k.ActiveParticipantsSet.Set(ctx, collections.Join(uint64(1), addr)))
	}
	k.AuthzKeeper = warmKeyQueries{read: func(req *authz.QueryGranterGrantsRequest) (*authz.QueryGranterGrantsResponse, error) {
		require.Contains(t, grants, req.Granter)
		return &authz.QueryGranterGrantsResponse{Grants: grants[req.Granter]}, nil
	}}
}

// Test flow:
//  1. Grant a warm key at height 100, grant the same pair again at height 120, revoke at height 150.
//  2. Assert the log holds entries 1 (replaced at 120) and 2 (revoked at 150), the live index follows, the
//     events carry the ids and ends, and a revoke of a pair with no live entry is a no-op.
func TestWarmKeyLogGrantReplaceRevoke(t *testing.T) {
	k, ctx := keepertest.InferenceKeeper(t)
	granter, grantee := warmKeyTestAddr(1), warmKeyTestAddr(2)
	expires := time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)

	ctx = ctx.WithBlockHeight(100)
	first, err := k.RecordWarmKeyGrant(ctx, granter, grantee, &expires)
	require.NoError(t, err)
	require.Equal(t, uint64(1), first.Id)
	require.Equal(t, int64(100), first.GrantedAtHeight)
	require.Equal(t, expires.UnixNano(), first.ExpiresAtUnix)
	require.Equal(t, types.WarmKeyLogEnd_WARM_KEY_LOG_END_NONE, first.End)

	ctx = ctx.WithBlockHeight(120)
	second, err := k.RecordWarmKeyGrant(ctx, granter, grantee, nil)
	require.NoError(t, err)
	require.Equal(t, uint64(2), second.Id)
	require.Zero(t, second.ExpiresAtUnix)

	entries, err := k.WarmKeyLogEntries(ctx, granter)
	require.NoError(t, err)
	require.Len(t, entries, 2)
	require.Equal(t, int64(120), entries[0].RevokedAtHeight)
	require.Equal(t, types.WarmKeyLogEnd_WARM_KEY_LOG_END_REPLACED, entries[0].End)
	require.Zero(t, entries[1].RevokedAtHeight)

	ctx = ctx.WithBlockHeight(150)
	ended, err := k.RecordWarmKeyRevoke(ctx, granter, grantee)
	require.NoError(t, err)
	require.True(t, ended)
	ended, err = k.RecordWarmKeyRevoke(ctx, granter, grantee)
	require.NoError(t, err)
	require.False(t, ended, "no live entry left to end")

	entries, err = k.WarmKeyLogEntries(ctx, granter)
	require.NoError(t, err)
	require.Equal(t, int64(150), entries[1].RevokedAtHeight)
	require.Equal(t, types.WarmKeyLogEnd_WARM_KEY_LOG_END_REVOKED, entries[1].End)

	granted := eventsOfType(ctx, keeper.EventTypeWarmKeyGranted)
	require.Len(t, granted, 2)
	revoked := eventsOfType(ctx, keeper.EventTypeWarmKeyRevoked)
	require.Len(t, revoked, 2)
	require.Equal(t, "1", attr(revoked[0], keeper.AttributeKeyWarmKeyGrantID))
	require.Equal(t, "WARM_KEY_LOG_END_REPLACED", attr(revoked[0], keeper.AttributeKeyWarmKeyEnd))
	require.Equal(t, "2", attr(revoked[1], keeper.AttributeKeyWarmKeyGrantID))
	require.Equal(t, "WARM_KEY_LOG_END_REVOKED", attr(revoked[1], keeper.AttributeKeyWarmKeyEnd))

	// A later grant of the same key starts at id 3: ids never go back.
	third, err := k.RecordWarmKeyGrant(ctx.WithBlockHeight(160), granter, grantee, nil)
	require.NoError(t, err)
	require.Equal(t, uint64(3), third.Id)
}

func attr(ev sdk.Event, key string) string {
	for _, a := range ev.Attributes {
		if a.Key == key {
			return a.Value
		}
	}
	return ""
}

// Test flow:
//  1. Grant a timed key, then grant it again after expiration without an expiry event.
//  2. Assert the historical entry is unchanged, no revoke is emitted, and the new grant gets the next id.
func TestWarmKeyLogGrantAfterExpirationKeepsHistory(t *testing.T) {
	k, ctx := keepertest.InferenceKeeper(t)
	granter, grantee := warmKeyTestAddr(1), warmKeyTestAddr(2)
	expires := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)

	ctx = ctx.WithBlockHeight(10).WithBlockTime(expires.Add(-time.Hour))
	first, err := k.RecordWarmKeyGrant(ctx, granter, grantee, &expires)
	require.NoError(t, err)
	ctx = ctx.WithBlockHeight(12).WithBlockTime(expires.Add(time.Second)).WithEventManager(sdk.NewEventManager())
	second, err := k.RecordWarmKeyGrant(ctx, granter, grantee, nil)
	require.NoError(t, err)
	require.Equal(t, first.Id+1, second.Id)
	entries, err := k.WarmKeyLogEntries(ctx, granter)
	require.NoError(t, err)
	require.Equal(t, []types.WarmKeyLogEntry{first, second}, entries)
	require.Empty(t, eventsOfType(ctx, keeper.EventTypeWarmKeyRevoked))
	id, err := k.WarmKeyLive.Get(ctx, collections.Join(granter, grantee))
	require.NoError(t, err)
	require.Equal(t, second.Id, id)
}

// Test flow:
//  1. Touch an expired pair through the revoke recorder without any intervening sweep.
//  2. Assert only its stale index row is removed; the historical grant and event stream stay unchanged.
func TestWarmKeyLogRevokeAfterExpirationClearsOnlyIndex(t *testing.T) {
	k, ctx := keepertest.InferenceKeeper(t)
	granter, grantee := warmKeyTestAddr(1), warmKeyTestAddr(2)
	expires := time.Unix(100, 0)
	ctx = ctx.WithBlockHeight(10).WithBlockTime(expires.Add(-time.Hour))
	first, err := k.RecordWarmKeyGrant(ctx, granter, grantee, &expires)
	require.NoError(t, err)
	ctx = ctx.WithBlockHeight(12).WithBlockTime(expires.Add(time.Second)).WithEventManager(sdk.NewEventManager())
	ended, err := k.RecordWarmKeyRevoke(ctx, granter, grantee)
	require.NoError(t, err)
	require.False(t, ended)
	found, err := k.WarmKeyLive.Has(ctx, collections.Join(granter, grantee))
	require.NoError(t, err)
	require.False(t, found)
	entries, err := k.WarmKeyLogEntries(ctx, granter)
	require.NoError(t, err)
	require.Equal(t, []types.WarmKeyLogEntry{first}, entries)
	require.Empty(t, ctx.EventManager().Events())
}

// Test flow:
//  1. Seed from an iterator that yields a marker grant, a grant of another message type, an expired marker grant
//     and a second marker grant of the same granter, at height 500.
//  2. Assert two entries are written with ids 1 and 2 at height 500, the others are skipped, and a second seed
//     writes nothing.
func TestWarmKeyLogSeedFromAuthzGrants(t *testing.T) {
	k, ctx := keepertest.InferenceKeeper(t)
	granter, a, b, c := warmKeyTestAddr(1), warmKeyTestAddr(2), warmKeyTestAddr(3), warmKeyTestAddr(4)
	now := time.Date(2026, 10, 16, 0, 0, 0, 0, time.UTC)
	ctx = ctx.WithBlockHeight(500).WithBlockTime(now)
	past, future := now.Add(-time.Hour), now.Add(24*time.Hour)

	grants := []struct {
		grantee sdk.AccAddress
		msg     string
		exp     *time.Time
	}{
		{a, types.WarmKeyGrantMarkerTypeURL, &future},
		{b, "/cosmos.bank.v1beta1.MsgSend", nil},
		{b, types.WarmKeyGrantMarkerTypeURL, &past},
		{c, types.WarmKeyGrantMarkerTypeURL, nil},
	}
	// The store hands grants out as the codec read them; the Any may or may
	// not carry a cached value, so both forms are fed in turn.
	var rows []*authz.GrantAuthorization
	for i, g := range grants {
		anyAuth, err := codectypes.NewAnyWithValue(authz.NewGenericAuthorization(g.msg))
		require.NoError(t, err)
		if i%2 == 1 {
			anyAuth = &codectypes.Any{TypeUrl: anyAuth.TypeUrl, Value: anyAuth.Value}
		}
		rows = append(rows, &authz.GrantAuthorization{Grantee: g.grantee.String(), Authorization: anyAuth, Expiration: g.exp})
	}
	other, err := codectypes.NewAnyWithValue(&banktypes.SendAuthorization{})
	require.NoError(t, err)
	rows = append(rows, &authz.GrantAuthorization{Grantee: warmKeyTestAddr(5).String(), Authorization: other})
	warmKeySeedFixture(t, &k, ctx, map[string][]*authz.GrantAuthorization{granter.String(): rows})

	n, err := k.SeedWarmKeyLog(ctx)
	require.NoError(t, err)
	require.Equal(t, 2, n)
	entries, err := k.WarmKeyLogEntries(ctx, granter)
	require.NoError(t, err)
	require.Len(t, entries, 2)
	require.Equal(t, a.String(), entries[0].Grantee)
	require.Equal(t, future.UnixNano(), entries[0].ExpiresAtUnix)
	require.Equal(t, c.String(), entries[1].Grantee)
	require.Equal(t, int64(500), entries[1].GrantedAtHeight)

	n, err = k.SeedWarmKeyLog(ctx)
	require.NoError(t, err)
	require.Zero(t, n, "a seeded log is left alone")
}

// Test flow:
//  1. Record two entries and query the log and single entries.
//  2. Assert the log query lists both in id order, the entry query returns the record, an unknown id is NotFound
//     and bad input is InvalidArgument.
func TestWarmKeyLogQueries(t *testing.T) {
	k, ctx := keepertest.InferenceKeeper(t)
	granter, grantee := warmKeyTestAddr(1), warmKeyTestAddr(2)
	ctx = ctx.WithBlockHeight(7)
	_, err := k.RecordWarmKeyGrant(ctx, granter, grantee, nil)
	require.NoError(t, err)
	_, err = k.RecordWarmKeyGrant(ctx, granter, grantee, nil)
	require.NoError(t, err)

	logResp, err := k.WarmKeyLog(ctx, &types.QueryWarmKeyLogRequest{Granter: granter.String()})
	require.NoError(t, err)
	require.Len(t, logResp.Entries, 2)
	require.Equal(t, uint64(1), logResp.Entries[0].Id)
	require.Equal(t, uint64(2), logResp.Entries[1].Id)

	entryResp, err := k.WarmKeyEntry(ctx, &types.QueryWarmKeyEntryRequest{Granter: granter.String(), Id: 1})
	require.NoError(t, err)
	require.Equal(t, types.WarmKeyLogEnd_WARM_KEY_LOG_END_REPLACED, entryResp.Entry.End)

	_, err = k.WarmKeyEntry(ctx, &types.QueryWarmKeyEntryRequest{Granter: granter.String(), Id: 3})
	require.Equal(t, codes.NotFound, status.Code(err))
	_, err = k.WarmKeyEntry(ctx, &types.QueryWarmKeyEntryRequest{Granter: "nope", Id: 1})
	require.Equal(t, codes.InvalidArgument, status.Code(err))
	_, err = k.WarmKeyEntry(ctx, &types.QueryWarmKeyEntryRequest{Granter: granter.String(), Id: 0})
	require.Equal(t, codes.InvalidArgument, status.Code(err))
	_, err = k.WarmKeyLog(ctx, nil)
	require.Equal(t, codes.InvalidArgument, status.Code(err))

	empty, err := k.WarmKeyLog(ctx, &types.QueryWarmKeyLogRequest{Granter: warmKeyTestAddr(9).String()})
	require.NoError(t, err)
	require.Empty(t, empty.Entries)
}

// Test flow:
//  1. Grant a key with a subsecond expiration and replace it one nanosecond before, at, and after expiration.
//  2. Assert exact nanosecond storage and the same expiry boundary used by devshard LiveAt.
func TestWarmKeyLogExpiryUnixNanoseconds(t *testing.T) {
	for _, delta := range []time.Duration{-time.Nanosecond, 0, time.Nanosecond} {
		t.Run(delta.String(), func(t *testing.T) {
			k, ctx := keepertest.InferenceKeeper(t)
			granter, grantee := warmKeyTestAddr(1), warmKeyTestAddr(2)
			expires := time.Unix(100, 900_000_123)
			ctx = ctx.WithBlockHeight(5).WithBlockTime(time.Unix(50, 0))
			entry, err := k.RecordWarmKeyGrant(ctx, granter, grantee, &expires)
			require.NoError(t, err)
			require.Equal(t, expires.UnixNano(), entry.ExpiresAtUnix)
			require.Equal(t, "100900000123", attr(eventsOfType(ctx, keeper.EventTypeWarmKeyGranted)[0], keeper.AttributeKeyWarmKeyExpiresAt))

			ctx = ctx.WithBlockHeight(6).WithBlockTime(expires.Add(delta))
			_, err = k.RecordWarmKeyGrant(ctx, granter, grantee, nil)
			require.NoError(t, err)
			entries, err := k.WarmKeyLogEntries(ctx, granter)
			require.NoError(t, err)
			if delta <= 0 {
				require.Equal(t, int64(6), entries[0].RevokedAtHeight)
				require.Equal(t, types.WarmKeyLogEnd_WARM_KEY_LOG_END_REPLACED, entries[0].End)
			} else {
				require.Zero(t, entries[0].RevokedAtHeight)
				require.Equal(t, types.WarmKeyLogEnd_WARM_KEY_LOG_END_NONE, entries[0].End)
			}
		})
	}
}

func TestWarmKeyLogExpiryRange(t *testing.T) {
	k, ctx := keepertest.InferenceKeeper(t)
	granter, grantee := warmKeyTestAddr(1), warmKeyTestAddr(2)
	ctx = ctx.WithBlockHeight(5).WithBlockTime(time.Unix(0, 0))
	max := time.Unix(0, math.MaxInt64)
	entry, err := k.RecordWarmKeyGrant(ctx, granter, grantee, &max)
	require.NoError(t, err)
	require.Equal(t, int64(math.MaxInt64), entry.ExpiresAtUnix)
	// Epoch-0 and earlier clamp to 1 ns so 0 stays "no expiration".
	epoch := time.Unix(0, 0)
	clamped, err := k.RecordWarmKeyGrant(ctx.WithBlockHeight(6), granter, grantee, &epoch)
	require.NoError(t, err)
	require.Equal(t, int64(1), clamped.ExpiresAtUnix)
	require.Equal(t, uint64(2), clamped.Id)

	belowMin := time.Unix(0, math.MinInt64).Add(-time.Nanosecond)
	early, err := k.RecordWarmKeyGrant(ctx.WithBlockHeight(7), granter, grantee, &belowMin)
	require.NoError(t, err)
	require.Equal(t, int64(1), early.ExpiresAtUnix)
	require.Equal(t, uint64(3), early.Id)

	// A new grant must replace the old one even when both map to the same timestamp.
	aboveMax := max.Add(time.Nanosecond)
	next, err := k.RecordWarmKeyGrant(ctx.WithBlockHeight(8), granter, grantee, &aboveMax)
	require.NoError(t, err)
	require.Equal(t, int64(math.MaxInt64), next.ExpiresAtUnix)
	require.Equal(t, uint64(4), next.Id)
	entries, err := k.WarmKeyLogEntries(ctx, granter)
	require.NoError(t, err)
	require.Equal(t, types.WarmKeyLogEnd_WARM_KEY_LOG_END_REPLACED, entries[0].End)
	require.Equal(t, types.WarmKeyLogEnd_WARM_KEY_LOG_END_REPLACED, entries[1].End)
	require.Equal(t, types.WarmKeyLogEnd_WARM_KEY_LOG_END_REPLACED, entries[2].End)
}

func TestWarmKeyLogSeedClampsFarFutureExpiration(t *testing.T) {
	k, ctx := keepertest.InferenceKeeper(t)
	ctx = ctx.WithBlockHeight(500).WithBlockTime(time.Date(2026, 11, 2, 0, 0, 0, 0, time.UTC))
	granter, grantee := warmKeyTestAddr(1), warmKeyTestAddr(2)
	expires := time.Date(9999, 12, 31, 0, 0, 0, 0, time.UTC)
	authorization, err := codectypes.NewAnyWithValue(authz.NewGenericAuthorization(types.WarmKeyGrantMarkerTypeURL))
	require.NoError(t, err)

	warmKeySeedFixture(t, &k, ctx, map[string][]*authz.GrantAuthorization{
		granter.String(): {
			{Grantee: grantee.String(), Authorization: authorization, Expiration: &expires},
			{Grantee: warmKeyTestAddr(3).String(), Authorization: authorization},
		},
	})
	n, err := k.SeedWarmKeyLog(ctx)
	require.NoError(t, err)
	require.Equal(t, 2, n)
	entries, err := k.WarmKeyLogEntries(ctx, granter)
	require.NoError(t, err)
	require.Len(t, entries, 2)
	require.Equal(t, grantee.String(), entries[0].Grantee)
	require.Equal(t, int64(math.MaxInt64), entries[0].ExpiresAtUnix)
	require.Equal(t, warmKeyTestAddr(3).String(), entries[1].Grantee)
	require.Zero(t, entries[1].ExpiresAtUnix)
	events := eventsOfType(ctx, keeper.EventTypeWarmKeyGranted)
	require.Len(t, events, 2)
	require.Equal(t, fmt.Sprint(int64(math.MaxInt64)), attr(events[0], keeper.AttributeKeyWarmKeyExpiresAt))
	require.Equal(t, "0", attr(events[1], keeper.AttributeKeyWarmKeyExpiresAt))
}

func TestWarmKeyLogSeedPreservesHistoryAndFillsMissingPairs(t *testing.T) {
	k, ctx := keepertest.InferenceKeeper(t)
	granter, other := warmKeyTestAddr(1), warmKeyTestAddr(2)
	active, expired, revoked := warmKeyTestAddr(3), warmKeyTestAddr(4), warmKeyTestAddr(5)
	now := time.Unix(100, 0)
	past := now.Add(-time.Nanosecond)
	ctx = ctx.WithBlockHeight(499).WithBlockTime(now.Add(-time.Minute))
	first, err := k.RecordWarmKeyGrant(ctx, granter, active, &now)
	require.NoError(t, err)
	second, err := k.RecordWarmKeyGrant(ctx, granter, expired, &past)
	require.NoError(t, err)
	_, err = k.RecordWarmKeyGrant(ctx, granter, revoked, nil)
	require.NoError(t, err)
	ok, err := k.RecordWarmKeyRevoke(ctx, granter, revoked)
	require.NoError(t, err)
	require.True(t, ok)

	ctx = ctx.WithBlockHeight(500).WithBlockTime(now).WithEventManager(sdk.NewEventManager())
	marker, err := codectypes.NewAnyWithValue(authz.NewGenericAuthorization(types.WarmKeyGrantMarkerTypeURL))
	require.NoError(t, err)
	warmKeySeedFixture(t, &k, ctx, map[string][]*authz.GrantAuthorization{
		granter.String(): {
			{Grantee: active.String(), Authorization: marker, Expiration: &now},
			{Grantee: expired.String(), Authorization: marker},
			{Grantee: revoked.String(), Authorization: marker},
		},
		other.String(): {{Grantee: active.String(), Authorization: marker}},
	})

	n, err := k.SeedWarmKeyLog(ctx)
	require.NoError(t, err)
	require.Equal(t, 3, n)
	n, err = k.SeedWarmKeyLog(ctx)
	require.NoError(t, err)
	require.Zero(t, n)
	require.Len(t, eventsOfType(ctx, keeper.EventTypeWarmKeyGranted), 3)
	require.Empty(t, eventsOfType(ctx, keeper.EventTypeWarmKeyRevoked))

	entries, err := k.WarmKeyLogEntries(ctx, granter)
	require.NoError(t, err)
	require.Len(t, entries, 5)
	require.Equal(t, first, entries[0])
	require.Equal(t, second, entries[1])
	require.Equal(t, types.WarmKeyLogEnd_WARM_KEY_LOG_END_REVOKED, entries[2].End)
	require.Equal(t, expired.String(), entries[3].Grantee)
	require.Equal(t, revoked.String(), entries[4].Grantee)
	next, err := k.WarmKeyLogNextID.Get(ctx, granter)
	require.NoError(t, err)
	require.Equal(t, uint64(6), next)
	id, err := k.WarmKeyLive.Get(ctx, collections.Join(other, active))
	require.NoError(t, err)
	require.Equal(t, uint64(1), id)
}

func TestWarmKeyLogExpirationIsNotAnEvent(t *testing.T) {
	k, ctx := keepertest.InferenceKeeper(t)
	granter, timed, forever := warmKeyTestAddr(1), warmKeyTestAddr(2), warmKeyTestAddr(3)
	expires := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)

	ctx = ctx.WithBlockHeight(10).WithBlockTime(expires.Add(-time.Hour))
	_, err := k.RecordWarmKeyGrant(ctx, granter, timed, &expires)
	require.NoError(t, err)
	_, err = k.RecordWarmKeyGrant(ctx, granter, forever, &expires)
	require.NoError(t, err)

	ctx = ctx.WithBlockHeight(12).WithBlockTime(expires.Add(time.Nanosecond))
	entries, err := k.WarmKeyLogEntries(ctx, granter)
	require.NoError(t, err)
	require.Equal(t, expires.UnixNano(), entries[0].ExpiresAtUnix)
	require.Zero(t, entries[0].RevokedAtHeight)
	require.Equal(t, types.WarmKeyLogEnd_WARM_KEY_LOG_END_NONE, entries[0].End)
	require.Empty(t, eventsOfType(ctx, keeper.EventTypeWarmKeyRevoked))

	next, err := k.RecordWarmKeyGrant(ctx, granter, timed, nil)
	require.NoError(t, err)
	require.Equal(t, uint64(3), next.Id)
	entries, err = k.WarmKeyLogEntries(ctx, granter)
	require.NoError(t, err)
	require.Equal(t, types.WarmKeyLogEnd_WARM_KEY_LOG_END_NONE, entries[0].End)
	require.Zero(t, entries[0].RevokedAtHeight)
	require.Equal(t, uint64(3), entries[2].Id)
	require.Empty(t, eventsOfType(ctx, keeper.EventTypeWarmKeyRevoked))

	ended, err := k.RecordWarmKeyRevoke(ctx, granter, forever)
	require.NoError(t, err)
	require.False(t, ended)
	entries, err = k.WarmKeyLogEntries(ctx, granter)
	require.NoError(t, err)
	require.Equal(t, types.WarmKeyLogEnd_WARM_KEY_LOG_END_NONE, entries[1].End)
	require.Empty(t, eventsOfType(ctx, keeper.EventTypeWarmKeyRevoked))
}

func TestWarmKeyLogExpirationMatchesAuthzBoundary(t *testing.T) {
	k, ctx := keepertest.InferenceKeeper(t)
	granter := warmKeyTestAddr(1)
	early, exact, later := warmKeyTestAddr(2), warmKeyTestAddr(3), warmKeyTestAddr(4)
	base := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
	expires := base.Add(900 * time.Millisecond)

	ctx = ctx.WithBlockHeight(10).WithBlockTime(base.Add(100 * time.Millisecond))
	first, err := k.RecordWarmKeyGrant(ctx, granter, early, &expires)
	require.NoError(t, err)
	require.Equal(t, expires.UnixNano(), first.ExpiresAtUnix)
	granted := eventsOfType(ctx, keeper.EventTypeWarmKeyGranted)
	require.Equal(t, fmt.Sprint(expires.UnixNano()), attr(granted[0], keeper.AttributeKeyWarmKeyExpiresAt))

	ctx = ctx.WithBlockHeight(11).WithBlockTime(base.Add(100 * time.Millisecond))
	_, err = k.RecordWarmKeyGrant(ctx, granter, early, nil)
	require.NoError(t, err)
	entries, err := k.WarmKeyLogEntries(ctx, granter)
	require.NoError(t, err)
	require.Equal(t, types.WarmKeyLogEnd_WARM_KEY_LOG_END_REPLACED, entries[0].End)

	ctx = ctx.WithBlockHeight(12).WithBlockTime(expires)
	_, err = k.RecordWarmKeyGrant(ctx, granter, exact, &expires)
	require.NoError(t, err)
	ended, err := k.RecordWarmKeyRevoke(ctx, granter, exact)
	require.NoError(t, err)
	require.True(t, ended)

	ctx = ctx.WithBlockHeight(13).WithBlockTime(expires)
	_, err = k.RecordWarmKeyGrant(ctx, granter, later, &expires)
	require.NoError(t, err)
	ctx = ctx.WithBlockHeight(14).WithBlockTime(expires.Add(time.Nanosecond))
	_, err = k.RecordWarmKeyGrant(ctx, granter, later, nil)
	require.NoError(t, err)
	entries, err = k.WarmKeyLogEntries(ctx, granter)
	require.NoError(t, err)
	require.Equal(t, types.WarmKeyLogEnd_WARM_KEY_LOG_END_NONE, entries[len(entries)-2].End)
	require.Zero(t, entries[len(entries)-2].RevokedAtHeight)
	require.Equal(t, later.String(), entries[len(entries)-2].Grantee)
}

func TestWarmKeyLogSeedIgnoresDeveloperStats(t *testing.T) {
	k, ctx := keepertest.InferenceKeeper(t)
	granter, grantee := warmKeyTestAddr(1), warmKeyTestAddr(2)
	now := time.Date(2026, 10, 16, 0, 0, 0, 0, time.UTC)
	ctx = ctx.WithBlockHeight(500).WithBlockTime(now)

	require.NoError(t, k.SetDeveloperStats(ctx, types.Inference{
		InferenceId:          "inf-stats",
		RequestedBy:          granter.String(),
		EpochId:              1,
		Status:               types.InferenceStatus_FINISHED,
		Model:                "model",
		PromptTokenCount:     1,
		CompletionTokenCount: 1,
		StartBlockTimestamp:  now.UnixMilli(),
		ActualCost:           1,
	}))

	future := now.Add(24 * time.Hour)
	anyAuth, err := codectypes.NewAnyWithValue(authz.NewGenericAuthorization(types.WarmKeyGrantMarkerTypeURL))
	require.NoError(t, err)
	warmKeySeedFixture(t, &k, ctx, map[string][]*authz.GrantAuthorization{
		granter.String(): {{Grantee: grantee.String(), Authorization: anyAuth, Expiration: &future}},
	})

	n, err := k.SeedWarmKeyLog(ctx)
	require.NoError(t, err)
	require.Equal(t, 1, n)
	entries, err := k.WarmKeyLogEntries(ctx, granter)
	require.NoError(t, err)
	require.Len(t, entries, 1)
	require.Equal(t, grantee.String(), entries[0].Grantee)

	stats, found := k.GetDevelopersStatsByEpoch(ctx, granter.String(), 1)
	require.True(t, found)
	require.Equal(t, []string{"inf-stats"}, stats.InferenceIds)
}

func TestWarmKeyLogSeedKeepsGrantAtExpirationBoundary(t *testing.T) {
	k, ctx := keepertest.InferenceKeeper(t)
	now := time.Unix(100, 900_000_123)
	ctx = ctx.WithBlockHeight(500).WithBlockTime(now)
	granter, grantee := warmKeyTestAddr(1), warmKeyTestAddr(2)
	authorization, err := codectypes.NewAnyWithValue(authz.NewGenericAuthorization(types.WarmKeyGrantMarkerTypeURL))
	require.NoError(t, err)
	warmKeySeedFixture(t, &k, ctx, map[string][]*authz.GrantAuthorization{
		granter.String(): {{Grantee: grantee.String(), Authorization: authorization, Expiration: &now}},
	})
	n, err := k.SeedWarmKeyLog(ctx)
	require.NoError(t, err)
	require.Equal(t, 1, n)
	entries, err := k.WarmKeyLogEntries(ctx, granter)
	require.NoError(t, err)
	require.Len(t, entries, 1)
	require.Equal(t, now.UnixNano(), entries[0].ExpiresAtUnix)
}

func TestWarmKeyLogSeedOnlyJoiningParticipantsAndReconcileAfterLastPage(t *testing.T) {
	k, ctx := keepertest.InferenceKeeper(t)
	ctx = ctx.WithBlockHeight(500).WithBlockTime(time.Unix(100, 0))
	staying, returning, leaving := warmKeyTestAddr(1), warmKeyTestAddr(2), warmKeyTestAddr(3)
	kept, missing, added := warmKeyTestAddr(4), warmKeyTestAddr(5), warmKeyTestAddr(6)
	for _, addr := range []sdk.AccAddress{staying, leaving} {
		require.NoError(t, k.ActiveParticipantsSet.Set(ctx, collections.Join(uint64(8), addr)))
	}
	for _, addr := range []sdk.AccAddress{staying, returning} {
		require.NoError(t, k.ActiveParticipantsSet.Set(ctx, collections.Join(uint64(9), addr)))
	}
	first, err := k.RecordWarmKeyGrant(ctx, returning, kept, nil)
	require.NoError(t, err)
	_, err = k.RecordWarmKeyGrant(ctx, returning, missing, nil)
	require.NoError(t, err)
	marker, err := codectypes.NewAnyWithValue(authz.NewGenericAuthorization(types.WarmKeyGrantMarkerTypeURL))
	require.NoError(t, err)
	ctx = ctx.WithBlockHeight(600).WithEventManager(sdk.NewEventManager())
	calls := 0
	k.AuthzKeeper = warmKeyQueries{read: func(req *authz.QueryGranterGrantsRequest) (*authz.QueryGranterGrantsResponse, error) {
		require.Equal(t, returning.String(), req.Granter)
		require.Positive(t, req.Pagination.Limit)
		require.False(t, req.Pagination.CountTotal)
		calls++
		switch calls {
		case 1:
			require.Empty(t, req.Pagination.Key)
			return &authz.QueryGranterGrantsResponse{
				Grants:     []*authz.GrantAuthorization{{Grantee: added.String(), Authorization: marker}},
				Pagination: &query.PageResponse{NextKey: []byte("next")},
			}, nil
		case 2:
			require.Equal(t, []byte("next"), req.Pagination.Key)
			return &authz.QueryGranterGrantsResponse{
				Grants: []*authz.GrantAuthorization{{Grantee: kept.String(), Authorization: marker}},
			}, nil
		default:
			t.Fatal("unexpected authz query")
			return nil, nil
		}
	}}
	n, err := k.SeedNewWarmKeys(ctx, 8)
	require.NoError(t, err)
	require.Equal(t, 2, calls)
	require.Equal(t, 1, n)
	log, err := k.WarmKeyLogEntries(ctx, returning)
	require.NoError(t, err)
	require.Len(t, log, 3)
	require.Equal(t, first, log[0])
	require.Equal(t, types.WarmKeyLogEnd_WARM_KEY_LOG_END_REVOKED, log[1].End)
	require.Equal(t, int64(600), log[1].RevokedAtHeight)
	require.Equal(t, added.String(), log[2].Grantee)
	require.Len(t, eventsOfType(ctx, keeper.EventTypeWarmKeyRevoked), 1)
}

// testWarmKeyMarkerAuthorization is a non-Generic authz.Authorization whose
// MsgTypeURL is the warm-key marker. The chain registers no such type today;
// the test registers it so hook and seed can be fed the same grant.
type testWarmKeyMarkerAuthorization struct{}

func (m *testWarmKeyMarkerAuthorization) Reset()         { *m = testWarmKeyMarkerAuthorization{} }
func (m *testWarmKeyMarkerAuthorization) String() string { return "testWarmKeyMarkerAuthorization" }
func (m *testWarmKeyMarkerAuthorization) ProtoMessage()  {}
func (m *testWarmKeyMarkerAuthorization) XXX_MessageName() string {
	return "inference.test.WarmKeyMarkerAuthorization"
}
func (m *testWarmKeyMarkerAuthorization) Marshal() ([]byte, error) { return []byte{}, nil }
func (m *testWarmKeyMarkerAuthorization) Unmarshal([]byte) error   { return nil }
func (m *testWarmKeyMarkerAuthorization) MsgTypeURL() string {
	return types.WarmKeyGrantMarkerTypeURL
}
func (m *testWarmKeyMarkerAuthorization) Accept(context.Context, sdk.Msg) (authz.AcceptResponse, error) {
	return authz.AcceptResponse{Accept: true}, nil
}
func (m *testWarmKeyMarkerAuthorization) ValidateBasic() error { return nil }

func registerWarmKeyTestAuthorization(t *testing.T, cdc codec.BinaryCodec) {
	t.Helper()
	registry, ok := cdc.(interface {
		InterfaceRegistry() codectypes.InterfaceRegistry
	})
	require.True(t, ok, "keeper codec must expose an interface registry")
	registry.InterfaceRegistry().RegisterImplementations((*authz.Authorization)(nil), &testWarmKeyMarkerAuthorization{})
}

// Test flow:
//  1. Register a test-only Authorization that returns the marker URL, then for a Generic marker grant
//     and for that custom type: record the grant through the hook and seed the joining participant.
//  2. Assert one live entry remains after both, so seed uses the same marker predicate as the hook.
func TestWarmKeyLogHookAndSeedAgreeOnMarkerGrant(t *testing.T) {
	for _, tc := range []struct {
		name string
		auth authz.Authorization
	}{
		{name: "generic", auth: authz.NewGenericAuthorization(types.WarmKeyGrantMarkerTypeURL)},
		{name: "custom marker authorization", auth: &testWarmKeyMarkerAuthorization{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			k, ctx := keepertest.InferenceKeeper(t)
			registerWarmKeyTestAuthorization(t, k.Codec())
			granter, grantee := warmKeyTestAddr(1), warmKeyTestAddr(2)
			ctx = ctx.WithBlockHeight(500).WithBlockTime(time.Unix(100, 0))
			require.NoError(t, k.EffectiveEpochIndex.Set(ctx, 1))
			require.NoError(t, k.ActiveParticipantsSet.Set(ctx, collections.Join(uint64(2), granter)))

			msg, ok := tc.auth.(proto.Message)
			require.True(t, ok)
			require.Equal(t, types.WarmKeyGrantMarkerTypeURL, tc.auth.MsgTypeURL())
			require.NoError(t, k.WarmKeyGrantHookHandlers().AfterGrantSaved(ctx, authzkeeper.GrantSavedEvent{
				Granter:    granter,
				Grantee:    grantee,
				MsgTypeURL: tc.auth.MsgTypeURL(),
				Current:    authz.Grant{},
			}))
			live, err := k.WarmKeyLive.Get(ctx, collections.Join(granter, grantee))
			require.NoError(t, err)
			require.Equal(t, uint64(1), live)

			anyAuth, err := codectypes.NewAnyWithValue(msg)
			require.NoError(t, err)
			k.AuthzKeeper = warmKeyQueries{read: func(req *authz.QueryGranterGrantsRequest) (*authz.QueryGranterGrantsResponse, error) {
				require.Equal(t, granter.String(), req.Granter)
				return &authz.QueryGranterGrantsResponse{
					Grants: []*authz.GrantAuthorization{{
						Granter:       granter.String(),
						Grantee:       grantee.String(),
						Authorization: anyAuth,
					}},
				}, nil
			}}

			n, err := k.SeedNewWarmKeys(ctx, 1)
			require.NoError(t, err)
			require.Zero(t, n, "the hook already recorded the grant")

			entries, err := k.WarmKeyLogEntries(ctx, granter)
			require.NoError(t, err)
			require.Len(t, entries, 1)
			require.Equal(t, grantee.String(), entries[0].Grantee)
			require.Equal(t, types.WarmKeyLogEnd_WARM_KEY_LOG_END_NONE, entries[0].End)
			require.Zero(t, entries[0].RevokedAtHeight)
			id, err := k.WarmKeyLive.Get(ctx, collections.Join(granter, grantee))
			require.NoError(t, err)
			require.Equal(t, uint64(1), id)
			require.Empty(t, eventsOfType(ctx, keeper.EventTypeWarmKeyRevoked))
		})
	}
}

func TestWarmKeyLogIncompleteGrantReadDoesNotRevoke(t *testing.T) {
	k, ctx := keepertest.InferenceKeeper(t)
	ctx = ctx.WithBlockHeight(500)
	owner, key := warmKeyTestAddr(1), warmKeyTestAddr(2)
	require.NoError(t, k.ActiveParticipantsSet.Set(ctx, collections.Join(uint64(2), owner)))
	entry, err := k.RecordWarmKeyGrant(ctx, owner, key, nil)
	require.NoError(t, err)
	k.AuthzKeeper = warmKeyQueries{read: func(req *authz.QueryGranterGrantsRequest) (*authz.QueryGranterGrantsResponse, error) {
		if len(req.Pagination.Key) == 0 {
			return &authz.QueryGranterGrantsResponse{Pagination: &query.PageResponse{NextKey: []byte("next")}}, nil
		}
		return nil, context.Canceled
	}}
	_, err = k.SeedNewWarmKeys(ctx, 1)
	require.ErrorIs(t, err, context.Canceled)
	entries, err := k.WarmKeyLogEntries(ctx, owner)
	require.NoError(t, err)
	require.Equal(t, []types.WarmKeyLogEntry{entry}, entries)
	require.Empty(t, eventsOfType(ctx, keeper.EventTypeWarmKeyRevoked))
}
