//go:build devshard_test

package transport_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/require"

	devtest "devshard/internal/testutil"
	"devshard/storage"
	"devshard/transport"
	"devshard/types"
)

func emptyDevshardTxs(n int) []*types.DevshardTx {
	txs := make([]*types.DevshardTx, n)
	for i := range txs {
		txs[i] = &types.DevshardTx{}
	}
	return txs
}

// voteTxs is n timeout txs with a full votes list each, plus one tx with
// extra votes when extra > 0.
func voteTxs(n, extra int) []*types.DevshardTx {
	vote := func(k int) *types.DevshardTx {
		return &types.DevshardTx{Tx: &types.DevshardTx_TimeoutInference{TimeoutInference: &types.MsgTimeoutInference{
			Votes: make([]*types.TimeoutVote, k),
		}}}
	}
	txs := make([]*types.DevshardTx, n, n+1)
	for i := range txs {
		txs[i] = vote(types.MaxGroupSize)
	}
	if extra > 0 {
		txs = append(txs, vote(extra))
	}
	return txs
}

// httpDiffsClient serves records as a GET .../diffs response.
func httpDiffsClient(t *testing.T, records []types.DiffRecord) *transport.HTTPClient {
	t.Helper()
	type wire struct {
		Diff transport.DiffJSON `json:"diff"`
	}
	out := make([]wire, len(records))
	for i, rec := range records {
		dj, err := transport.DiffToJSON(rec.Diff)
		require.NoError(t, err)
		out[i] = wire{Diff: dj}
	}
	body, err := json.Marshal(out)
	require.NoError(t, err)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(body)
	}))
	t.Cleanup(srv.Close)
	cfg := transport.DefaultClientConfig()
	cfg.RoutePrefix = ""
	return transport.NewHTTPClient(srv.URL, "escrow-1", devtest.MustGenerateKey(t), cfg)
}

// Both GetDiffs clients hold a page's records to one tx and entry budget
// summed across them: a page at the budget decodes, one more tx or entry is
// refused with ErrDiffPageLimit before any record is decoded.
func TestGetDiffs_PageTxAndEntryBudgetOnBothTransports(t *testing.T) {
	page := func(a, b []*types.DevshardTx) []types.DiffRecord {
		return []types.DiffRecord{{Diff: types.Diff{Nonce: 1, Txs: a}}, {Diff: types.Diff{Nonce: 2, Txs: b}}}
	}
	txA, txB := types.MaxDecodedTxs/2, types.MaxDecodedTxs-types.MaxDecodedTxs/2
	entryHalf := types.MaxDecodedTxEntries / types.MaxGroupSize / 2
	cases := []struct {
		name    string
		records []types.DiffRecord
		over    bool
	}{
		{"txs at budget", page(emptyDevshardTxs(txA), emptyDevshardTxs(txB)), false},
		{"txs one over", page(emptyDevshardTxs(txA), emptyDevshardTxs(txB+1)), true},
		{"entries at budget", page(voteTxs(entryHalf, 0), voteTxs(entryHalf, 0)), false},
		{"entries one over", page(voteTxs(entryHalf, 0), voteTxs(entryHalf, 1)), true},
	}
	transports := []struct {
		name string
		get  func(t *testing.T, records []types.DiffRecord) ([]types.Diff, error)
	}{
		{"http", func(t *testing.T, records []types.DiffRecord) ([]types.Diff, error) {
			return httpDiffsClient(t, records).GetDiffs(context.Background(), 1, 2)
		}},
		{"connect", func(t *testing.T, records []types.DiffRecord) ([]types.Diff, error) {
			rpc := newQueryRPCClient(t, queryLookup{diffs: records}, transport.EndpointDiffs, 0)
			return rpc.GetDiffs(context.Background(), 1, 2)
		}},
	}
	for _, tr := range transports {
		for _, tc := range cases {
			t.Run(tr.name+"/"+tc.name, func(t *testing.T) {
				diffs, err := tr.get(t, tc.records)
				if tc.over {
					require.ErrorIs(t, err, storage.ErrDiffPageLimit)
					require.ErrorIs(t, err, types.ErrDecodeLimit)
					return
				}
				require.NoError(t, err)
				require.Len(t, diffs, 2)
				for i, d := range diffs {
					require.Len(t, d.Txs, len(tc.records[i].Diff.Txs))
				}
			})
		}
	}
}
