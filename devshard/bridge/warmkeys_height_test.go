package bridge

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
)

type heightWarmFetcher struct {
	fakeWarmKeyFetcher
	height int64
}

func (f *heightWarmFetcher) FetchWarmKeyLogWithHeight(ctx context.Context, cold string) ([]WarmKeyEntry, int64, error) {
	entries, err := f.FetchWarmKeyLog(ctx, cold)
	return entries, f.height, err
}

func TestWarmKeyHeightRequiresACompleteChainViewAndRetainsHistoricalEnds(t *testing.T) {
	blockTime := time.Unix(1000, 123)
	entry := WarmKeyEntry{Granter: "cold", Grantee: "warm", ID: 1, GrantedAtHeight: 90}
	fetch := &heightWarmFetcher{fakeWarmKeyFetcher: fakeWarmKeyFetcher{logs: map[string][]WarmKeyEntry{"cold": {entry}}}, height: 100}
	source := NewWarmKeyLogCopy(fetch, time.Hour)
	live, err := CheckWarmKeyAtHeight(source, "cold", "warm", 1, 100, blockTime)
	require.NoError(t, err)
	require.True(t, live)
	// A cached live entry or delivered event does not attest completeness at H+1.
	source.Apply(WarmKeyEntry{Granter: "cold", Grantee: "other", ID: 2, GrantedAtHeight: 101})
	_, err = CheckWarmKeyAtHeight(source, "cold", "warm", 1, 101, blockTime)
	require.ErrorIs(t, err, ErrWarmKeyViewBehind)
	entry.RevokedAtHeight = 110
	entry.End = "WARM_KEY_LOG_END_REVOKED"
	fetch.logs["cold"] = []WarmKeyEntry{entry}
	fetch.height = 115
	live, err = CheckWarmKeyAtHeight(source, "cold", "warm", 1, 105, blockTime)
	require.NoError(t, err)
	require.True(t, live, "later revoke must not erase earlier authorization")
	reads := fetch.fetches
	live, err = CheckWarmKeyAtHeight(source, "cold", "warm", 1, 110, blockTime)
	require.NoError(t, err)
	require.False(t, live)
	live, err = CheckWarmKeyAtHeight(source, "cold", "warm", 1, 105, blockTime)
	require.NoError(t, err)
	require.True(t, live)
	require.Equal(t, reads, fetch.fetches, "slots/keys at an already covered height share the full view")
	live, err = CheckWarmKeyAtHeight(source, "cold", "another", 1, 105, blockTime)
	require.NoError(t, err)
	require.False(t, live)
	live, err = CheckWarmKeyAtHeight(source, "cold", "warm", 1, 89, blockTime)
	require.NoError(t, err)
	require.False(t, live, "a future grant cannot authorize past diffs")
	fetch.height = 0
	_, err = CheckWarmKeyAtHeight(source, "cold", "warm", 1, 120, blockTime)
	require.ErrorIs(t, err, ErrWarmKeyViewBehind, "missing response height is not success")
}

func TestWarmKeyExpirationUsesAuthenticatedNanoseconds(t *testing.T) {
	at := time.Unix(1000, 123)
	grant := WarmKeyEntry{GrantedAtHeight: 90, ExpiresAtUnix: at.UnixNano()}
	require.True(t, grant.LiveAtHeight(100, at))
	require.False(t, grant.LiveAtHeight(100, at.Add(time.Nanosecond)))
	require.True(t, grant.LiveAtHeight(100, at.Add(-time.Nanosecond)))
	grant.RevokedAtHeight = 100
	require.False(t, grant.LiveAtHeight(100, at))
	require.True(t, grant.LiveAtHeight(99, at))
}

func TestGRPCBridgeExposesHeightAwareGrantSource(t *testing.T) {
	entry := WarmKeyEntry{Granter: "cold", Grantee: "warm", ID: 1, GrantedAtHeight: 90}
	fetch := &heightWarmFetcher{fakeWarmKeyFetcher: fakeWarmKeyFetcher{logs: map[string][]WarmKeyEntry{"cold": {entry}}}, height: 100}
	bridge := &GRPCBridge{warmKeys: NewWarmKeyLogCopy(fetch, time.Hour)}
	live, err := CheckWarmKeyAtHeight(bridge, "cold", "warm", 1, 100, time.Unix(1000, 0))
	require.NoError(t, err)
	require.True(t, live)
}

func TestWarmKeyEndEventPreservesHistoricalGrantFields(t *testing.T) {
	at := time.Unix(1000, 123)
	entry := WarmKeyEntry{Granter: "cold", Grantee: "warm", ID: 1, GrantedAtHeight: 100, ExpiresAtUnix: at.Add(time.Hour).UnixNano()}
	fetch := &heightWarmFetcher{fakeWarmKeyFetcher: fakeWarmKeyFetcher{logs: map[string][]WarmKeyEntry{"cold": {entry}}}, height: 100}
	source := NewWarmKeyLogCopy(fetch, time.Hour)
	live, err := CheckWarmKeyAtHeight(source, "cold", "warm", 1, 99, at)
	require.NoError(t, err)
	require.False(t, live)
	// Revoke events carry the end height, not the original grant height or expiration.
	source.Apply(WarmKeyEntry{Granter: "cold", Grantee: "warm", ID: 1, RevokedAtHeight: 101, End: "WARM_KEY_LOG_END_REVOKED"})
	live, err = CheckWarmKeyAtHeight(source, "cold", "warm", 1, 99, at)
	require.NoError(t, err)
	require.False(t, live, "an end event must not authorize a grant before it existed")
	live, err = CheckWarmKeyAtHeight(source, "cold", "warm", 1, 100, at)
	require.NoError(t, err)
	require.True(t, live, "historical validity survives the revoke")
	got, found, err := source.WarmKeyEntry("cold", 1)
	require.NoError(t, err)
	require.True(t, found)
	require.Equal(t, entry.GrantedAtHeight, got.GrantedAtHeight)
	require.Equal(t, entry.ExpiresAtUnix, got.ExpiresAtUnix)
	require.Equal(t, 1, fetch.count(), "a complete cached entry needs no extra query")
}

func TestWarmKeyUnknownEndMustLoadGrantBeforeHistoricalAuthorization(t *testing.T) {
	for _, queryAlreadyEnded := range []bool{false, true} {
		t.Run(fmt.Sprint(queryAlreadyEnded), func(t *testing.T) {
			old := WarmKeyEntry{Granter: "cold", Grantee: "old", ID: 1, GrantedAtHeight: 90}
			fetch := &heightWarmFetcher{fakeWarmKeyFetcher: fakeWarmKeyFetcher{logs: map[string][]WarmKeyEntry{"cold": {old}}}, height: 100}
			source := NewWarmKeyLogCopy(fetch, time.Hour)
			_, _, err := source.WarmKeyEntryAtHeight("cold", 1, 100)
			require.NoError(t, err)
			source.Apply(WarmKeyEntry{Granter: "cold", Grantee: "warm", ID: 2, RevokedAtHeight: 102, End: "WARM_KEY_LOG_END_REVOKED"})
			entry := WarmKeyEntry{Granter: "cold", Grantee: "warm", ID: 2, GrantedAtHeight: 101, ExpiresAtUnix: time.Unix(2000, 0).UnixNano()}
			fetch.height = 101
			if queryAlreadyEnded {
				entry.RevokedAtHeight, entry.End = 102, "WARM_KEY_LOG_END_REVOKED"
				fetch.height = 102
			}
			fetch.set("cold", old, entry)
			live, err := CheckWarmKeyAtHeight(source, "cold", "warm", 2, 99, time.Unix(1000, 0))
			require.NoError(t, err)
			require.False(t, live)
			require.Equal(t, 1, fetch.count(), "a legacy tombstone cannot override certified absence")
			live, err = CheckWarmKeyAtHeight(source, "cold", "warm", 2, 101, time.Unix(1000, 0))
			require.NoError(t, err)
			require.True(t, live)
			require.Equal(t, 2, fetch.count())
			got, found, err := source.WarmKeyEntry("cold", 2)
			require.NoError(t, err)
			require.True(t, found)
			require.True(t, got.Ended(), "an older query enriches the grant without reviving it")
			require.Equal(t, entry.GrantedAtHeight, got.GrantedAtHeight)
			require.Equal(t, entry.ExpiresAtUnix, got.ExpiresAtUnix)
		})
	}
}

func TestFullWarmKeyReadReplacesConflictingEventsAndKeepsNewerCoverage(t *testing.T) {
	at := time.Unix(1000, 100)
	fetch := &heightWarmFetcher{
		fakeWarmKeyFetcher: fakeWarmKeyFetcher{logs: map[string][]WarmKeyEntry{}},
		height:             100,
	}
	cache := NewWarmKeyLogCopy(fetch, time.Hour)
	_, err := cache.WarmKeyLogAtHeight("cold", 100)
	require.NoError(t, err)

	bad := WarmKeyEntry{Granter: "cold", Grantee: "bad", ID: 1, GrantedAtHeight: 101}
	later := WarmKeyEntry{Granter: "cold", Grantee: "later", ID: 2, GrantedAtHeight: 102}
	cache.Apply(bad)
	cache.Apply(later)
	cache.ApplyWarmKeyFeedPage(1, 0, []WarmKeyFeedEvent{{Height: 100},
		{Height: 101, Entry: &bad}, {Height: 101}, {Height: 102, Entry: &later}, {Height: 102}})
	// Reload independently of the feed, while it has moved ahead of the query.
	fetch.height = 101
	authoritative := WarmKeyEntry{Granter: "cold", Grantee: "actual", ID: 1, GrantedAtHeight: 101}
	fetch.set("cold", authoritative)
	require.NoError(t, cache.load("cold", false))
	current, err := cache.WarmKeyLogAtHeight("cold", 101)
	require.NoError(t, err)
	require.Equal(t, map[uint64]WarmKeyEntry{1: authoritative}, current)
	current, err = cache.WarmKeyLogAtHeight("cold", 102)
	require.NoError(t, err)
	require.Equal(t, map[uint64]WarmKeyEntry{1: authoritative, 2: later}, current)

	cache.ApplyWarmKeyFeedPage(1, 0, []WarmKeyFeedEvent{{Height: 104}})
	fetch.height = 104
	fetch.set("cold", authoritative)
	_, found, err := cache.WarmKeyEntryAtHeight("cold", 2, 104)
	require.NoError(t, err)
	require.False(t, found, "a gap forces a full read and forgets the conflicting feed row")

	cache.ApplyWarmKeyFeedPage(1, 0, []WarmKeyFeedEvent{{Height: 105}})
	live, err := CheckWarmKeyAtHeight(cache, "cold", "actual", 1, 105, at)
	require.NoError(t, err)
	require.True(t, live)
}

type delayedWarmKeyFetcher struct {
	heightWarmFetcher
	entered, release chan struct{}
}

func (f *delayedWarmKeyFetcher) FetchWarmKeyLogWithHeight(ctx context.Context, cold string) ([]WarmKeyEntry, int64, error) {
	entries, height, err := f.heightWarmFetcher.FetchWarmKeyLogWithHeight(ctx, cold)
	close(f.entered)
	<-f.release
	return entries, height, err
}

func TestWarmKeyResetInvalidatesAnInFlightFullRead(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		fetch := &delayedWarmKeyFetcher{
			heightWarmFetcher: heightWarmFetcher{height: 100},
			entered:           make(chan struct{}), release: make(chan struct{}),
		}
		cache := NewWarmKeyLogCopy(fetch, time.Hour)
		cache.after = nil
		done := make(chan error, 3)
		read := func() { _, err := cache.WarmKeyLogAtHeight("cold", 100); done <- err }
		go read()
		<-fetch.entered
		go read()
		synctest.Wait()
		cache.Reset()
		cache.ApplyWarmKeyFeedPage(2, 0, []WarmKeyFeedEvent{{Height: 100}, {Height: 101}})
		go read() // Joins the same stale fetch even though this reader started after Reset.
		synctest.Wait()
		close(fetch.release)
		for range 3 {
			err := <-done
			require.ErrorIs(t, err, ErrWarmKeyViewBehind)
			require.ErrorIs(t, err, errWarmKeyLogReset)
		}
		require.Equal(t, 1, fetch.count())
	})
}

func TestWarmKeyCoverageSurvivesJournalCompactionWithQueriesOffline(t *testing.T) {
	const baseline = int64(100)
	fetch := &heightWarmFetcher{
		fakeWarmKeyFetcher: fakeWarmKeyFetcher{logs: map[string][]WarmKeyEntry{}},
		height:             baseline,
	}
	cache := NewWarmKeyLogCopy(fetch, time.Hour)
	_, err := cache.WarmKeyLogAtHeight("cold", baseline)
	require.NoError(t, err)
	fetch.err = fmt.Errorf("direct grant query disabled")
	cache.ApplyWarmKeyFeedPage(1, 0, []WarmKeyFeedEvent{{Height: baseline}})

	at := time.Unix(1200, 456)
	granted := baseline + 1
	revoked := granted + warmKeyFeedWindow + 1
	replacement := revoked + 1
	for h := granted; h <= replacement+warmKeyFeedWindow+1; h++ {
		var page []WarmKeyFeedEvent
		switch h {
		case granted:
			page = append(page, WarmKeyFeedEvent{Height: h, Entry: &WarmKeyEntry{
				Granter: "cold", Grantee: "first", ID: 1, GrantedAtHeight: h, ExpiresAtUnix: at.UnixNano(),
			}})
		case revoked:
			page = append(page, WarmKeyFeedEvent{Height: h, Entry: &WarmKeyEntry{
				Granter: "cold", Grantee: "first", ID: 1, RevokedAtHeight: h, End: "WARM_KEY_LOG_END_REVOKED",
			}})
		case replacement:
			page = append(page, WarmKeyFeedEvent{Height: h, Entry: &WarmKeyEntry{
				Granter: "cold", Grantee: "second", ID: 2, GrantedAtHeight: h,
			}})
		}
		cache.ApplyWarmKeyFeedPage(1, 0, append(page, WarmKeyFeedEvent{Height: h}))
	}
	for _, tc := range []struct {
		key    string
		id     uint64
		height int64
		live   bool
	}{
		{"first", 1, baseline, false},
		{"first", 1, granted, true},
		{"first", 1, revoked - 1, true},
		{"first", 1, revoked, false},
		{"second", 2, replacement - 1, false},
		{"second", 2, replacement + warmKeyFeedWindow + 1, true},
	} {
		live, err := CheckWarmKeyAtHeight(cache, "cold", tc.key, tc.id, tc.height, at)
		require.NoError(t, err)
		require.Equal(t, tc.live, live, "height %d", tc.height)
	}
	require.Equal(t, 1, fetch.count())
}

func TestWarmKeyReadFinishingAfterCompactionKeepsOnlyLaterFeedChanges(t *testing.T) {
	stale := WarmKeyEntry{Granter: "cold", Grantee: "stale", ID: 1, GrantedAtHeight: 90}
	fetch := &heightWarmFetcher{fakeWarmKeyFetcher: fakeWarmKeyFetcher{logs: map[string][]WarmKeyEntry{"cold": {stale}}}, height: 100}
	cache := NewWarmKeyLogCopy(fetch, time.Hour)
	_, err := cache.WarmKeyLogAtHeight("cold", 100)
	require.NoError(t, err)

	authoritative := stale
	authoritative.Grantee = "authoritative"
	fetch.set("cold", authoritative)
	delayed := &delayedWarmKeyFetcher{
		heightWarmFetcher: heightWarmFetcher{fakeWarmKeyFetcher: fakeWarmKeyFetcher{logs: fetch.logs}, height: 100},
		entered:           make(chan struct{}), release: make(chan struct{}),
	}
	cache.fetch = delayed
	done := make(chan error, 1)
	go func() { done <- cache.load("cold", false) }()
	<-delayed.entered
	newGrant := WarmKeyEntry{Granter: "cold", Grantee: "new", ID: 2, GrantedAtHeight: 101}
	cache.ApplyWarmKeyFeedPage(1, 0, []WarmKeyFeedEvent{{Height: 100}, {Height: 101, Entry: &newGrant}, {Height: 101}})
	for h := int64(102); h <= 101+warmKeyFeedWindow; h++ {
		cache.ApplyWarmKeyFeedPage(1, 0, []WarmKeyFeedEvent{{Height: h}})
	}
	close(delayed.release)
	require.NoError(t, <-done)
	at100, err := cache.WarmKeyLogAtHeight("cold", 100)
	require.NoError(t, err)
	require.Equal(t, map[uint64]WarmKeyEntry{1: authoritative}, at100)
	latest, err := cache.WarmKeyLogAtHeight("cold", 101+warmKeyFeedWindow)
	require.NoError(t, err)
	require.Equal(t, map[uint64]WarmKeyEntry{1: authoritative, 2: newGrant}, latest)
	require.Equal(t, 1, delayed.count(), "verified coverage survived the delayed full read")
}

func TestWarmKeyCoverageDoesNotTrustMalformedOrMutatedFeedRows(t *testing.T) {
	fetch := &heightWarmFetcher{height: 10}
	cache := NewWarmKeyLogCopy(fetch, time.Hour)
	_, err := cache.WarmKeyLogAtHeight("cold", 10)
	require.NoError(t, err)
	grant := WarmKeyEntry{Granter: "cold", Grantee: "old", ID: 1, GrantedAtHeight: 11}
	cache.ApplyWarmKeyFeedPage(1, 10, []WarmKeyFeedEvent{{Height: 11, Entry: &grant}})
	grant.Grantee = "changed"
	cache.ApplyWarmKeyFeedPage(1, 0, []WarmKeyFeedEvent{{Height: 11}})
	got, ok, err := cache.WarmKeyEntryAtHeight("cold", 1, 11)
	require.NoError(t, err)
	require.True(t, ok)
	require.Equal(t, "old", got.Grantee)
	fetch.height = 12
	fetch.set("cold", WarmKeyEntry{Granter: "another", Grantee: "warm", ID: 1, GrantedAtHeight: 11})
	_, err = cache.WarmKeyLogAtHeight("cold", 12)
	require.ErrorIs(t, err, ErrWarmKeyViewBehind)
}

func TestMissingHeightWarnsOnceAndDoesNotConfirmTheLog(t *testing.T) {
	var out bytes.Buffer
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&out, nil)))
	t.Cleanup(func() { slog.SetDefault(old) })
	fetch := &heightWarmFetcher{height: 99}
	cache := NewWarmKeyLogCopy(fetch, time.Hour)
	_, err := cache.WarmKeyLogAtHeight("cold", 100)
	require.ErrorIs(t, err, ErrWarmKeyViewBehind)
	require.Empty(t, out.String(), "a node reporting an older height still sent a valid header")
	fetch.height = 0
	for range 2 {
		_, err = cache.WarmKeyLogAtHeight("cold", 100)
		require.ErrorIs(t, err, ErrWarmKeyViewBehind)
	}
	require.Equal(t, 1, strings.Count(out.String(), "x-cosmos-block-height"))
}
