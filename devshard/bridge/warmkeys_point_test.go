package bridge

import (
	"context"
	"testing"
	"time"

	"common/chain"
	inferencetypes "github.com/productscience/inference/x/inference/types"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
)

func TestWarmKeyPointReadDoesNotCopyLongLog(t *testing.T) {
	const last = 16384
	rows := make([]WarmKeyEntry, last)
	for i := range rows {
		rows[i] = WarmKeyEntry{Granter: "cold", ID: uint64(i + 1), Grantee: "warm", GrantedAtHeight: 90, ExpiresAtUnix: 123}
	}
	fetch := &heightWarmFetcher{fakeWarmKeyFetcher: fakeWarmKeyFetcher{logs: map[string][]WarmKeyEntry{"cold": rows}}, height: 100}
	c := NewWarmKeyLogCopy(fetch, time.Hour)
	_, err := c.WarmKeyLogAtHeight("cold", 100)
	require.NoError(t, err)
	c.ApplyWarmKeyFeedPage(1, 100, []WarmKeyFeedEvent{
		{Height: 101, Entry: &WarmKeyEntry{Granter: "other", ID: last, RevokedAtHeight: 101, End: "REVOKED"}},
		{Height: 101, Entry: &WarmKeyEntry{Granter: "cold", ID: 1, RevokedAtHeight: 101, End: "REVOKED"}},
		{Height: 101},
		{Height: 102, Entry: &WarmKeyEntry{Granter: "cold", ID: last, RevokedAtHeight: 102, End: "REPLACED"}},
		{Height: 102},
	})
	var entry WarmKeyEntry
	var found bool
	allocs := testing.AllocsPerRun(30, func() {
		entry, found, err = c.WarmKeyEntryAtHeight("cold", last, 102)
	})
	require.NoError(t, err)
	require.True(t, found)
	want := rows[last-1]
	want.RevokedAtHeight, want.End = 102, "REPLACED"
	require.Equal(t, want, entry)
	require.Zero(t, allocs)
	entry, found, err = c.WarmKeyEntryAtHeight("cold", last, 101)
	require.NoError(t, err)
	require.True(t, found)
	require.Equal(t, rows[last-1], entry)
	require.Equal(t, 1, fetch.fetches)
}

type pointQueryClient struct {
	chain.InferenceClient
	headers []string
	reads   int
}

func (q *pointQueryClient) WarmKeyEntry(_ context.Context, req *inferencetypes.QueryWarmKeyEntryRequest, opts ...grpc.CallOption) (*inferencetypes.QueryWarmKeyEntryResponse, error) {
	q.reads++
	setWarmHeader(opts, q.headers)
	return &inferencetypes.QueryWarmKeyEntryResponse{Entry: &inferencetypes.WarmKeyLogEntry{
		Granter: req.Granter, Grantee: "warm", Id: req.Id, GrantedAtHeight: 95,
	}}, nil
}

func TestWarmKeyPointQueryRequiresItsOwnHeightAfterReset(t *testing.T) {
	client := &pointQueryClient{}
	c := NewWarmKeyLogCopy(NewChainWarmKeyFetcher(client), time.Hour)
	for _, headers := range [][]string{nil, {"invalid"}, {"99"}, {"100", "100"}} {
		client.headers = headers
		_, _, err := c.WarmKeyEntryAtHeight("cold", 1, 100)
		require.ErrorIs(t, err, ErrWarmKeyViewBehind)
	}
	client.headers = []string{"100"}
	entry, ok, err := c.WarmKeyEntryAtHeight("cold", 1, 100)
	require.NoError(t, err)
	require.True(t, ok)
	require.Equal(t, "warm", entry.Grantee)
	require.False(t, c.coverageLocked(c.granters["cold"], 100), "one grant cannot establish full log coverage")
	reads := client.reads
	c.ApplyWarmKeyFeedPage(1, 100, []WarmKeyFeedEvent{
		{Height: 101, Entry: &WarmKeyEntry{Granter: "cold", ID: 1, RevokedAtHeight: 101, End: "REVOKED"}}, {Height: 101},
	})
	entry, ok, err = c.WarmKeyEntryAtHeight("cold", 1, 101)
	require.NoError(t, err)
	require.True(t, ok)
	require.True(t, entry.Ended())
	require.Equal(t, reads, client.reads)
	c.Reset()
	_, _, err = c.WarmKeyEntryAtHeight("cold", 1, 101)
	require.ErrorIs(t, err, ErrWarmKeyViewBehind)
	require.Equal(t, reads+1, client.reads)
}

type pointWarmFetcher struct{ heightWarmFetcher }

func (f *pointWarmFetcher) FetchWarmKeyEntryWithHeight(ctx context.Context, cold string, id uint64) (WarmKeyEntry, bool, int64, error) {
	entry, found, err := f.FetchWarmKeyEntry(ctx, cold, id)
	return entry, found, f.height, err
}

func TestWarmKeyPointRecoversGrantOmittedBeforeLaterRevocation(t *testing.T) {
	fetch := &pointWarmFetcher{}
	fetch.height = 100
	cache := NewWarmKeyLogCopy(fetch, time.Hour)
	src := &GRPCBridge{warmKeys: cache}
	_, err := src.WarmKeyLogAtHeight("cold", 100)
	require.NoError(t, err)
	before := WarmKeyRevision(src, "cold")
	fetch.height = 102
	row := WarmKeyEntry{Granter: "cold", Grantee: "new", ID: 2, GrantedAtHeight: 101, RevokedAtHeight: 102, End: "REVOKED"}
	fetch.set("cold", row)
	cache.ApplyWarmKeyFeedPage(1, 100, []WarmKeyFeedEvent{
		{Height: 101}, // closed without the grant
		{Height: 102, Entry: &WarmKeyEntry{Granter: "cold", ID: 2, RevokedAtHeight: 102, End: "REVOKED"}},
		{Height: 102},
	})
	_, found, err := src.WarmKeyEntryAtHeight("cold", 2, 100)
	require.NoError(t, err)
	require.False(t, found)
	require.Equal(t, 1, fetch.count(), "the full read established absence at 100")
	current, found, err := src.WarmKeyEntryAtHeight("cold", 2, 101)
	require.NoError(t, err)
	require.True(t, found)
	require.False(t, current.Ended())
	require.Equal(t, 2, fetch.count())
	require.Greater(t, WarmKeyRevision(src, "cold"), before)
	legacy, ok, err := cache.WarmKeyEntry("cold", 2)
	require.NoError(t, err)
	require.True(t, ok)
	require.Equal(t, row, legacy)
	require.Equal(t, 2, fetch.count(), "the point also updated the live cache")

	fetch.height = 100
	_, err = cache.WarmKeyLogAtHeight("cold", 101)
	require.ErrorIs(t, err, ErrWarmKeyViewBehind, "a lagging full read cannot restore the broken baseline")
	fetch.height = 102
	entries, err := cache.WarmKeyLogAtHeight("cold", 101)
	require.NoError(t, err)
	require.Equal(t, current, entries[2])
	require.Equal(t, 3, fetch.granterFetches("cold"))
}

func TestWarmKeyPointInvalidatesEarlierViewOfMissingReplacement(t *testing.T) {
	fetch := &pointWarmFetcher{}
	fetch.height = 100
	old := WarmKeyEntry{Granter: "cold", Grantee: "warm", ID: 1, GrantedAtHeight: 95}
	fetch.set("cold", old)
	cache := NewWarmKeyLogCopy(fetch, time.Hour)
	_, _, err := cache.WarmKeyEntryAtHeight("cold", 1, 100)
	require.NoError(t, err)
	rev := WarmKeyRevision(cache, "cold")

	// Both events of the replacement are missing. The first point alone
	// cannot tell that the BLOCK marker is incomplete.
	cache.ApplyWarmKeyFeedPage(1, 100, []WarmKeyFeedEvent{{Height: 101}})
	first, found, err := cache.WarmKeyEntryAtHeight("cold", 1, 101)
	require.NoError(t, err)
	require.True(t, found)
	require.False(t, first.Ended())
	old.RevokedAtHeight, old.End = 101, "REPLACED"
	next := WarmKeyEntry{Granter: "cold", Grantee: "warm", ID: 2, GrantedAtHeight: 101}
	fetch.height = 101
	fetch.set("cold", old, next)
	current, found, err := cache.WarmKeyEntryAtHeight("cold", 2, 101)
	require.NoError(t, err)
	require.True(t, found)
	require.Equal(t, next, current)
	newRev := WarmKeyRevision(cache, "cold")
	require.Greater(t, newRev, rev)
	require.Zero(t, WarmKeyRevision(cache, "other"))
	first, found, err = cache.WarmKeyEntryAtHeight("cold", 1, 101)
	require.NoError(t, err)
	require.True(t, found)
	require.Equal(t, old, first)
	require.Equal(t, newRev, WarmKeyRevision(cache, "cold"))
	require.Equal(t, 3, fetch.count())
	cache.Reset()
	require.Greater(t, WarmKeyRevision(cache, "cold"), newRev)
}

func TestWarmKeyPointMissRequiresAuthoritativeHeight(t *testing.T) {
	for _, tc := range []struct {
		name     string
		point    []string
		full     []string
		empty    bool
		wantFull int
		behind   bool
	}{
		{name: "not found with height", point: []string{"100"}},
		{name: "empty response with height", point: []string{"100"}, empty: true},
		{name: "not found without height", full: []string{"100"}, wantFull: 1},
		{name: "stale point response", point: []string{"99"}, behind: true},
		{name: "stale fallback", full: []string{"99"}, wantFull: 1, behind: true},
		{name: "missing both heights", wantFull: 1, behind: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := &pointMissClient{point: tc.point, full: tc.full, empty: tc.empty}
			cache := NewWarmKeyLogCopy(NewChainWarmKeyFetcher(client), time.Hour)
			_, ok, err := cache.WarmKeyEntryAtHeight("cold", 1, 100)
			if tc.behind {
				require.ErrorIs(t, err, ErrWarmKeyViewBehind)
			} else {
				require.NoError(t, err)
			}
			require.False(t, ok)
			require.Equal(t, tc.wantFull, client.fullReads)
		})
	}
}

type pointMissClient struct {
	chain.InferenceClient
	point, full []string
	empty       bool
	fullReads   int
}

func (q *pointMissClient) WarmKeyEntry(_ context.Context, _ *inferencetypes.QueryWarmKeyEntryRequest, opts ...grpc.CallOption) (*inferencetypes.QueryWarmKeyEntryResponse, error) {
	setWarmHeader(opts, q.point)
	if q.empty {
		return &inferencetypes.QueryWarmKeyEntryResponse{}, nil
	}
	return nil, status.Error(codes.NotFound, "absent")
}

func (q *pointMissClient) WarmKeyLog(_ context.Context, _ *inferencetypes.QueryWarmKeyLogRequest, opts ...grpc.CallOption) (*inferencetypes.QueryWarmKeyLogResponse, error) {
	q.fullReads++
	setWarmHeader(opts, q.full)
	return &inferencetypes.QueryWarmKeyLogResponse{}, nil
}

func setWarmHeader(opts []grpc.CallOption, headers []string) {
	for _, opt := range opts {
		if header, ok := opt.(grpc.HeaderCallOption); ok {
			*header.HeaderAddr = metadata.MD{"x-cosmos-block-height": headers}
		}
	}
}

func TestWarmKeyPointSurvivesOlderFullResponse(t *testing.T) {
	fetch := &pointWarmFetcher{}
	fetch.height = 101
	row := WarmKeyEntry{Granter: "cold", Grantee: "old", ID: 1, GrantedAtHeight: 95, RevokedAtHeight: 101, End: "REVOKED"}
	fetch.set("cold", row)
	cache := NewWarmKeyLogCopy(fetch, time.Hour)
	_, _, err := cache.WarmKeyEntryAtHeight("cold", 1, 101)
	require.NoError(t, err)
	cache.ApplyWarmKeyFeedPage(1, 100, []WarmKeyFeedEvent{{Height: 101}})

	fetch.height = 100
	earlier, _ := row.atHeight(100)
	fetch.set("cold", earlier)
	_, err = cache.WarmKeyLogAtHeight("cold", 100)
	require.NoError(t, err)
	got, ok, err := cache.WarmKeyEntryAtHeight("cold", 1, 101)
	require.NoError(t, err)
	require.True(t, ok)
	require.Equal(t, row, got)
	require.Equal(t, 2, fetch.count())
}

func TestWarmKeyPointCompactionDoesNotRefetchLiveKeys(t *testing.T) {
	fetch := &pointWarmFetcher{}
	fetch.height = 100
	live := WarmKeyEntry{Granter: "cold", Grantee: "warm", ID: 1, GrantedAtHeight: 98}
	ending := WarmKeyEntry{Granter: "cold", Grantee: "second", ID: 2, GrantedAtHeight: 99}
	fetch.set("cold", live, ending)
	cache := NewWarmKeyLogCopy(fetch, time.Hour)
	for _, id := range []uint64{1, 2} {
		_, _, err := cache.WarmKeyEntryAtHeight("cold", id, 100)
		require.NoError(t, err)
	}
	fetch.setErr(ErrChainUnavailable)
	cache.ApplyWarmKeyFeedPage(1, 100, []WarmKeyFeedEvent{{Height: 101}})
	for h := int64(102); h <= 102+2*warmKeyFeedWindow; h++ {
		if h == 102 {
			cache.ApplyWarmKeyFeedPage(1, 0, []WarmKeyFeedEvent{{Height: h, Entry: &WarmKeyEntry{Granter: "cold", ID: 2, RevokedAtHeight: h, End: "REVOKED"}}})
		}
		cache.ApplyWarmKeyFeedPage(1, 0, []WarmKeyFeedEvent{{Height: h}})
	}
	got, ok, err := cache.WarmKeyEntryAtHeight("cold", 1, 102+2*warmKeyFeedWindow)
	require.NoError(t, err)
	require.True(t, ok)
	require.Equal(t, live, got)
	got, ok, err = cache.WarmKeyEntryAtHeight("cold", 2, 101)
	require.NoError(t, err)
	require.True(t, ok)
	require.Equal(t, ending, got)
	got, ok, err = cache.WarmKeyEntryAtHeight("cold", 2, 102)
	require.NoError(t, err)
	require.True(t, ok)
	require.True(t, got.Ended())
	require.Equal(t, 2, fetch.count())
}

func TestWarmKeyPointCompactionCannotBridgeUnobservedBlocks(t *testing.T) {
	fetch := &pointWarmFetcher{}
	fetch.height = 100
	fetch.set("cold", WarmKeyEntry{Granter: "cold", Grantee: "warm", ID: 1, GrantedAtHeight: 90})
	cache := NewWarmKeyLogCopy(fetch, time.Hour)
	_, _, err := cache.WarmKeyEntryAtHeight("cold", 1, 100)
	require.NoError(t, err)
	// Block 101 was never covered. The first closed interval starts at 102.
	for h := int64(101); h <= 103+warmKeyFeedWindow; h++ {
		cache.ApplyWarmKeyFeedPage(1, 0, []WarmKeyFeedEvent{{Height: h}})
	}
	fetch.height = 102
	_, _, err = cache.WarmKeyEntryAtHeight("cold", 1, 102)
	require.NoError(t, err)
	// This answer was fetched after 103 was folded, so it cannot vouch for it.
	_, _, err = cache.WarmKeyEntryAtHeight("cold", 1, 103)
	require.ErrorIs(t, err, ErrWarmKeyViewBehind)
	require.Equal(t, 3, fetch.count())
}

func TestWarmKeyFoldedGrantKeepsCurrentPointRevision(t *testing.T) {
	const last = 101 + warmKeyFeedWindow
	fetch := &pointWarmFetcher{}
	fetch.height = last
	other := WarmKeyEntry{Granter: "cold", Grantee: "first", ID: 1, GrantedAtHeight: 95}
	grant := WarmKeyEntry{Granter: "cold", Grantee: "second", ID: 2, GrantedAtHeight: 101}
	fetch.set("cold", other, grant)
	cache := NewWarmKeyLogCopy(fetch, time.Hour)
	cache.ApplyWarmKeyFeedPage(1, 100, []WarmKeyFeedEvent{{Height: 101, Entry: &grant}, {Height: 101}})
	for h := int64(102); h <= last; h++ {
		cache.ApplyWarmKeyFeedPage(1, 0, []WarmKeyFeedEvent{{Height: h}})
	}

	// Both reads are newer than the folded block. Neither can invalidate the other.
	_, found, err := cache.WarmKeyEntryAtHeight("cold", 1, last)
	require.NoError(t, err)
	require.True(t, found)
	before := cache.WarmKeyRevision("cold")
	got, found, err := cache.WarmKeyEntryAtHeight("cold", 2, last)
	require.NoError(t, err)
	require.True(t, found)
	require.Equal(t, grant, got)
	require.Equal(t, before, cache.WarmKeyRevision("cold"))
}

func TestWarmKeyPointCorrectionAfterCompactionUsesRPCHeight(t *testing.T) {
	fetch := &pointWarmFetcher{}
	fetch.height = 100
	old := WarmKeyEntry{Granter: "cold", Grantee: "warm", ID: 1, GrantedAtHeight: 95}
	fetch.set("cold", old)
	cache := NewWarmKeyLogCopy(fetch, time.Hour)
	_, _, err := cache.WarmKeyEntryAtHeight("cold", 1, 100)
	require.NoError(t, err)
	const last = 101 + warmKeyFeedWindow
	for h := int64(100); h <= last; h++ {
		cache.ApplyWarmKeyFeedPage(1, 0, []WarmKeyFeedEvent{{Height: h}})
	}
	old.RevokedAtHeight, old.End = 101, "REPLACED"
	next := WarmKeyEntry{Granter: "cold", Grantee: "warm", ID: 2, GrantedAtHeight: 101}
	fetch.height = last
	fetch.set("cold", old, next)
	before := cache.WarmKeyRevision("cold")
	_, _, err = cache.WarmKeyEntryAtHeight("cold", 2, last)
	require.NoError(t, err)
	require.Greater(t, cache.WarmKeyRevision("cold"), before)
	got, found, err := cache.WarmKeyEntryAtHeight("cold", 1, last)
	require.NoError(t, err)
	require.True(t, found)
	require.Equal(t, old, got)
	require.Equal(t, 3, fetch.count())
}
