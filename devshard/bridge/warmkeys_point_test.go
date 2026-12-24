package bridge

import (
	"context"
	"testing"
	"time"

	"common/chain"
	inferencetypes "github.com/productscience/inference/x/inference/types"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/metadata"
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
	for _, opt := range opts {
		if header, ok := opt.(grpc.HeaderCallOption); ok {
			*header.HeaderAddr = metadata.MD{"x-cosmos-block-height": q.headers}
		}
	}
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
