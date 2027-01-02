package transport

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	"devshard/internal/testutil"
	"devshard/storage"
	"devshard/transport/rpcpb"
	"devshard/types"
)

func keyedBody(key string, n int) []byte {
	var b bytes.Buffer
	b.WriteString(`{"inference_id":1,"reason":"refused","` + key + `":`)
	b.Write(emptyRecordsJSON(n))
	b.WriteByte('}')
	return b.Bytes()
}

func emptyTxsJSONBody(key string, n int) []byte {
	var b bytes.Buffer
	b.WriteString(`{"` + key + `":[`)
	for i := range n {
		if i > 0 {
			b.WriteByte(',')
		}
		b.WriteString(`""`)
	}
	b.WriteString(`]}`)
	return b.Bytes()
}

func emptyTxs(n int) []byte {
	return bytes.Repeat([]byte{0x12, 0x00}, n)
}

var diffsKeySpellings = []string{
	"diffs", "DIFFS", "Diffs",
	`diffs`, `DIFFS`,
	"diffſ", "DIFFſ", `diffſ`, `diffſ`,
}

func TestCheckDiffsJSONBody(t *testing.T) {
	over := CatchUpMaxDiffs + 1
	for _, key := range diffsKeySpellings {
		var std VerifyTimeoutRequest
		require.NoError(t, json.Unmarshal(keyedBody(key, over), &std), key)
		require.Len(t, std.Diffs, over, "encoding/json maps %s onto Diffs", key)

		require.ErrorIs(t, CheckDiffsJSONBody(keyedBody(key, over), CatchUpLimits), types.ErrDecodeLimit, key)
		require.NoError(t, CheckDiffsJSONBody(keyedBody(key, CatchUpMaxDiffs), CatchUpLimits), key)
	}
	require.NoError(t, CheckDiffsJSONBody(keyedBody("diffs", over), PageLimits))

	for _, other := range []string{"diffs", "DIFFS", "diffſ"} {
		dup := []byte(`{"diffs":` + string(emptyRecordsJSON(over)) + `,"` + other + `":[]}`)
		require.ErrorIs(t, CheckDiffsJSONBody(dup, CatchUpLimits), types.ErrDecodeLimit, other)
		dup = []byte(`{"` + other + `":[],"diffs":` + string(emptyRecordsJSON(over)) + `}`)
		require.ErrorIs(t, CheckDiffsJSONBody(dup, CatchUpLimits), types.ErrDecodeLimit, other)
	}

	for _, body := range []string{
		`{}`, `{"diffs":null}`, `{"diffs":[]}`,
		`{"mempool":` + string(emptyRecordsJSON(over)) + `}`,
		`{"payload":{"diffs":` + string(emptyRecordsJSON(over)) + `}}`,
	} {
		require.NoError(t, CheckDiffsJSONBody([]byte(body), CatchUpLimits), body)
	}
	for _, body := range []string{`{"diffs":[`, `{"diffs":7}`, `[]`, `not json`, ``} {
		require.NoError(t, CheckDiffsJSONBody([]byte(body), CatchUpLimits), body)
	}
}

func TestCheckDiffsJSONBodyCountsBeforeDecode(t *testing.T) {
	body := keyedBody("diffs", 1<<20)
	var err error
	alloc := totalAlloc(func() { err = CheckDiffsJSONBody(body, PageLimits) })
	require.ErrorIs(t, err, types.ErrDecodeLimit)
	require.Less(t, alloc, uint64(16<<20))
}

func TestCheckTxsJSONBody(t *testing.T) {
	for _, key := range []string{"txs", "TXS", `txs`, "txſ"} {
		var std GossipTxsRequest
		require.NoError(t, json.Unmarshal(emptyTxsJSONBody(key, 3), &std), key)
		require.Len(t, std.Txs, 3, "encoding/json maps %s onto Txs", key)

		require.NoError(t, CheckTxsJSONBody(emptyTxsJSONBody(key, types.MaxDecodedTxs)), key)
		require.ErrorIs(t, CheckTxsJSONBody(emptyTxsJSONBody(key, types.MaxDecodedTxs+1)), types.ErrDecodeLimit, key)
	}
	require.NoError(t, CheckTxsJSONBody([]byte(`{"txs":[`)))
}

func TestDiffsFromJSONCountsExtraTxs(t *testing.T) {
	djs := []DiffJSON{{Nonce: 1, Txs: emptyTxs(CatchUpLimits.Txs)}}
	_, err := DiffsFromJSON(djs, CatchUpLimits)
	require.NoError(t, err)
	_, err = DiffsFromJSON(djs, CatchUpLimits, []byte{})
	require.ErrorIs(t, err, types.ErrDecodeLimit)
	over, err := proto.Marshal(timeoutVotes(types.MaxGroupSize + 1))
	require.NoError(t, err)
	_, err = DiffsFromJSON(nil, CatchUpLimits, over)
	require.ErrorIs(t, err, types.ErrDecodeLimit)
	_, err = DiffsFromJSON(nil, CatchUpLimits, []byte{0xff})
	require.NoError(t, err)
}

func TestCheckDiffsJSONLimitOnly(t *testing.T) {
	require.NoError(t, CheckDiffsJSON([]DiffJSON{{Nonce: 1, Txs: []byte{0xff}}}, PageLimits))
	at, over := splitTxs(PageLimits.Txs)
	require.NoError(t, CheckDiffsJSON(at, PageLimits))
	require.ErrorIs(t, CheckDiffsJSON(over, PageLimits), types.ErrDecodeLimit)
	require.NoError(t, CheckDiffsJSON(make([]DiffJSON, PageLimits.Diffs), PageLimits))
	require.ErrorIs(t, CheckDiffsJSON(make([]DiffJSON, PageLimits.Diffs+1), PageLimits), types.ErrDecodeLimit)
}

func splitTxs(total int) (at, over []DiffJSON) {
	a, b := total/2, total-total/2
	at = []DiffJSON{{Nonce: 1, Txs: emptyTxs(a)}, {Nonce: 2, Txs: emptyTxs(b)}}
	over = []DiffJSON{{Nonce: 1, Txs: emptyTxs(a)}, {Nonce: 2, Txs: emptyTxs(b + 1)}}
	return at, over
}

func entriesContent(t *testing.T, n, extra int) []byte {
	t.Helper()
	txs := make([]*types.DevshardTx, n, n+1)
	for i := range txs {
		txs[i] = timeoutVotes(types.MaxGroupSize)
	}
	if extra > 0 {
		txs = append(txs, timeoutVotes(extra))
	}
	b, err := proto.Marshal(&types.DiffContent{Txs: txs})
	require.NoError(t, err)
	return b
}

// Test flow:
// 1. Send over-budget bodies to the HTTP twins of the verify and challenge RPCs.
// 2. Require the same per-request budgets as `SessionService`.
func TestServer_HTTPVerifyAndChallengeBudgets(t *testing.T) {
	env := setupServerEnv(t)
	type route struct {
		path  string
		owner bool
		lim   DiffLimits
		body  func(diffs []DiffJSON) any
	}
	routes := []route{
		{"verify-timeout", true, CatchUpLimits, func(d []DiffJSON) any {
			return VerifyTimeoutRequest{InferenceID: 1, Reason: "refused", Diffs: d}
		}},
		{"verify-error-miss", true, CatchUpLimits, func(d []DiffJSON) any {
			return VerifyErrorMissRequest{InferenceID: 1, Diffs: d}
		}},
		{"challenge-receipt", false, PageLimits, func(d []DiffJSON) any {
			return ChallengeReceiptRequest{InferenceID: 1, Diffs: d}
		}},
	}
	for _, r := range routes {
		t.Run(r.path, func(t *testing.T) {
			signer := env.hostSigner
			if r.owner {
				signer = env.userSigner
			}
			path := "/devshard/v2/sessions/escrow-1/" + r.path
			postRaw := func(body []byte) *httptest.ResponseRecorder {
				return env.doPostAs(t, path, body, signer)
			}
			post := func(v any) *httptest.ResponseRecorder {
				body, err := json.Marshal(v)
				require.NoError(t, err)
				return postRaw(body)
			}
			refused := func(rec *httptest.ResponseRecorder) {
				t.Helper()
				require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
				require.Contains(t, rec.Body.String(), "decode limit")
			}

			refused(post(r.body(make([]DiffJSON, r.lim.Diffs+1))))
			refused(postRaw(keyedBody("DIFFS", r.lim.Diffs+1)))
			refused(postRaw(keyedBody(`diffs`, r.lim.Diffs+1)))

			_, overTxs := splitTxs(r.lim.Txs)
			refused(post(r.body(overTxs)))
			per := r.lim.Entries / types.MaxGroupSize
			refused(post(r.body([]DiffJSON{{Nonce: 1, Txs: entriesContent(t, per, 1)}})))

			for _, body := range []string{`{"diffs":[`, `{"diffs":7}`} {
				rec := postRaw([]byte(body))
				require.Equal(t, http.StatusBadRequest, rec.Code, body)
				require.Contains(t, rec.Body.String(), "invalid json", body)
			}
		})
	}

	t.Run("verify-error-miss finish_tx", func(t *testing.T) {
		finish, err := proto.Marshal(&types.DevshardTx{Tx: &types.DevshardTx_ErrorMiss{ErrorMiss: &types.MsgErrorMiss{
			Votes: make([]*types.ErrorMissVote, types.MaxGroupSize+1),
		}}})
		require.NoError(t, err)
		body, err := json.Marshal(VerifyErrorMissRequest{InferenceID: 1, FinishTx: finish})
		require.NoError(t, err)
		rec := env.doPostAs(t, "/devshard/v2/sessions/escrow-1/verify-error-miss", body, env.userSigner)
		require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
		require.Contains(t, rec.Body.String(), "decode limit")
	})

	t.Run("gossip-txs", func(t *testing.T) {
		path := "/devshard/v2/sessions/escrow-1/gossip/txs"
		rec := env.doPostAs(t, path, emptyTxsJSONBody("txs", types.MaxDecodedTxs+1), env.hostSigner)
		require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
		require.Contains(t, rec.Body.String(), "decode limit")

		rec = env.doPostAs(t, path, []byte(`{"txs":[`), env.hostSigner)
		require.Equal(t, http.StatusBadRequest, rec.Code)
		require.Contains(t, rec.Body.String(), "invalid json")
	})
}

func TestPeekStartProofBounded(t *testing.T) {
	_, _, err := PeekStartProof(keyedBody("diffs", PageLimits.Diffs+1))
	require.ErrorIs(t, err, types.ErrDecodeLimit)
	_, _, err = PeekStartProof(keyedBody("diffſ", PageLimits.Diffs+1))
	require.ErrorIs(t, err, types.ErrDecodeLimit)

	at, over := splitTxs(PageLimits.Txs)
	body, err := json.Marshal(ChallengeReceiptRequest{Diffs: over})
	require.NoError(t, err)
	_, _, err = PeekStartProof(body)
	require.ErrorIs(t, err, types.ErrDecodeLimit)
	body, err = json.Marshal(ChallengeReceiptRequest{Diffs: at})
	require.NoError(t, err)
	diffs, _, err := PeekStartProof(body)
	require.NoError(t, err)
	require.Len(t, diffs, 2)
}

func pagedTxsServer(t *testing.T, txsAt func(uint64) int) (*HTTPClient, func() []string) {
	t.Helper()
	type wire struct {
		Diff DiffJSON `json:"diff"`
	}
	var (
		mu    sync.Mutex
		asked []string
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		from, _ := strconv.ParseUint(r.URL.Query().Get("from"), 10, 64)
		to, _ := strconv.ParseUint(r.URL.Query().Get("to"), 10, 64)
		mu.Lock()
		asked = append(asked, fmt.Sprintf("%d..%d", from, to))
		mu.Unlock()
		var out []wire
		for n := from; n <= to; n++ {
			out = append(out, wire{Diff: DiffJSON{Nonce: n, Txs: DiffWireTxs(n, emptyTxs(txsAt(n)))}})
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(out)
	}))
	t.Cleanup(srv.Close)
	cfg := DefaultClientConfig()
	cfg.RoutePrefix = ""
	client := NewHTTPClient(srv.URL, "escrow-1", testutil.MustGenerateKey(t), cfg)
	return client, func() []string {
		mu.Lock()
		defer mu.Unlock()
		return slices.Clone(asked)
	}
}

// Test flow:
// 1. Serve a page over the tx budget only in sum.
// 2. Require the walk to shrink to windows that fit, delivering diffs in nonce order.
func TestHTTPClient_GetDiffPages_ShrinksOverBudgetWindow(t *testing.T) {
	per := types.MaxDecodedTxs/2 + 1
	client, asked := pagedTxsServer(t, func(uint64) int { return per })
	var got []uint64
	err := client.GetDiffPages(context.Background(), 1, 2, func(page []types.Diff) error {
		for _, d := range page {
			require.Len(t, d.Txs, per)
			got = append(got, d.Nonce)
		}
		return nil
	})
	require.NoError(t, err)
	require.Equal(t, []uint64{1, 2}, got)
	require.Equal(t, "1..2", asked()[0])
	require.Contains(t, asked(), "1..1")
}

// Test flow:
// 1. Serve a single diff that is over the budget.
// 2. Require the walk to fail instead of shrinking forever or delivering it.
func TestHTTPClient_GetDiffPages_SingletonOverBudgetFails(t *testing.T) {
	client, asked := pagedTxsServer(t, func(n uint64) int {
		if n == 1 {
			return types.MaxDecodedTxs + 1
		}
		return 1
	})
	err := client.GetDiffPages(context.Background(), 1, 2, func([]types.Diff) error {
		t.Fatal("an over-budget diff must not reach the caller")
		return nil
	})
	require.ErrorIs(t, err, types.ErrDecodeLimit)
	require.NotErrorIs(t, err, storage.ErrDiffPageLimit)
	require.Contains(t, asked(), "1..1")
}

func TestCheckDiffPageTxs(t *testing.T) {
	check := func(recs ...[]byte) error {
		return checkDiffPageTxs(len(recs), func(i int) []byte { return recs[i] })
	}
	a, b := types.MaxDecodedTxs/2, types.MaxDecodedTxs-types.MaxDecodedTxs/2
	require.NoError(t, check(emptyTxs(a), emptyTxs(b)))
	err := check(emptyTxs(a), emptyTxs(b+1))
	require.ErrorIs(t, err, storage.ErrDiffPageLimit)
	require.ErrorIs(t, err, types.ErrDecodeLimit)
	require.NoError(t, check(emptyTxs(types.MaxDecodedTxs+1)))

	half := types.MaxDecodedTxEntries / types.MaxGroupSize / 2
	full := entriesContent(t, half, 0)
	require.NoError(t, check(full, full))
	require.ErrorIs(t, check(full, entriesContent(t, half, 1)), types.ErrDecodeLimit)

	require.NoError(t, check([]byte{0xff}, []byte{0xff}))
}

// Test flow:
// 1. Read the page and catch-up budget constants.
// 2. Require each to admit one heartbeat per diff, with a full sync_vector entry per slot at MaxGroupSize.
func TestDecodeBudgetsFitHonestHeartbeats(t *testing.T) {
	for _, lim := range []struct {
		name  string
		diffs int
		DiffLimits
	}{
		{"page", MaxDecodedDiffs, PageLimits},
		{"catch-up", CatchUpMaxDiffs, CatchUpLimits},
	} {
		require.Equal(t, lim.diffs, lim.Diffs, lim.name)
		require.GreaterOrEqual(t, lim.Txs, lim.diffs, "%s: one heartbeat per diff", lim.name)
		require.GreaterOrEqual(t, lim.Entries, lim.diffs*types.MaxGroupSize, "%s: a full sync_vector per diff", lim.name)
	}
}

// Test flow:
// 1. Build a catch-up chunk with more txs per diff than a scaled page budget allows.
// 2. Require the verify routes to admit it.
func TestCatchUpAdmitsBusyChunk(t *testing.T) {
	scaled := types.PageDecodeLimits.Scaled(CatchUpMaxDiffs, MaxDecodedDiffs).Txs
	perDiff := 2*scaled/CatchUpMaxDiffs + 1
	content := emptyTxs(perDiff)
	djs := make([]DiffJSON, CatchUpMaxDiffs)
	pb := make([]*rpcpb.Diff, CatchUpMaxDiffs)
	for i := range djs {
		djs[i] = DiffJSON{Nonce: uint64(i + 1), Txs: content}
		pb[i] = &rpcpb.Diff{Nonce: uint64(i + 1), Txs: content}
	}
	require.Greater(t, perDiff*CatchUpMaxDiffs, 2*scaled)

	diffs, err := DiffsFromJSON(djs, CatchUpLimits)
	require.NoError(t, err)
	require.Len(t, diffs, CatchUpMaxDiffs)

	b, err := proto.Marshal(&rpcpb.VerifyTimeoutRequest{Diffs: pb})
	require.NoError(t, err)
	require.NoError(t, CheckDiffsPayload(b, CatchUpLimits, fieldNumber(t, &rpcpb.VerifyTimeoutRequest{}, "diffs")))

	body, err := json.Marshal(VerifyTimeoutRequest{InferenceID: 1, Reason: "refused", Diffs: djs})
	require.NoError(t, err)
	require.NoError(t, CheckDiffsJSONBody(body, CatchUpLimits))
}
