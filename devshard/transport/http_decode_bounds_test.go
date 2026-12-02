package transport

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	"devshard/internal/testutil"
	"devshard/storage"
	"devshard/types"
)

// diffsBody is a JSON request body whose "diffs" array holds n empty records,
// under key.
func diffsBody(key string, n int) []byte {
	var b bytes.Buffer
	fmt.Fprintf(&b, `{"inference_id":1,"reason":"refused",%q:`, key)
	b.Write(emptyRecordsJSON(n))
	b.WriteByte('}')
	return b.Bytes()
}

// emptyTxs is a DiffContent of n empty txs, 2 bytes each.
func emptyTxs(n int) []byte {
	return bytes.Repeat([]byte{0x12, 0x00}, n)
}

func TestCheckDiffsJSONBody(t *testing.T) {
	require.NoError(t, CheckDiffsJSONBody(diffsBody("diffs", CatchUpMaxDiffs), CatchUpLimits))
	require.ErrorIs(t, CheckDiffsJSONBody(diffsBody("diffs", CatchUpMaxDiffs+1), CatchUpLimits), types.ErrDecodeLimit)
	require.NoError(t, CheckDiffsJSONBody(diffsBody("diffs", CatchUpMaxDiffs+1), PageLimits))

	// The key is matched by the JSON decoder, so its spellings cannot hide it.
	for _, key := range []string{"DIFFS", "Diffs", `diffs`} {
		body := bytes.Replace(diffsBody("diffs", CatchUpMaxDiffs+1), []byte(`"diffs"`), []byte(`"`+key+`"`), 1)
		require.ErrorIs(t, CheckDiffsJSONBody(body, CatchUpLimits), types.ErrDecodeLimit, key)
		var req VerifyTimeoutRequest
		require.NoError(t, json.Unmarshal(body, &req))
	}
	// A repeated key is checked at each occurrence.
	dup := []byte(`{"diffs":` + string(emptyRecordsJSON(CatchUpMaxDiffs+1)) + `,"diffs":[]}`)
	require.ErrorIs(t, CheckDiffsJSONBody(dup, CatchUpLimits), types.ErrDecodeLimit)

	for _, body := range []string{`{}`, `{"diffs":null}`, `{"diffs":[]}`, `{"mempool":` + string(emptyRecordsJSON(300)) + `}`} {
		require.NoError(t, CheckDiffsJSONBody([]byte(body), CatchUpLimits), body)
	}
	// Malformed bodies are left to the real decode.
	require.NoError(t, CheckDiffsJSONBody([]byte(`{"diffs":[`), CatchUpLimits))
	require.NoError(t, CheckDiffsJSONBody([]byte(`{"diffs":7}`), CatchUpLimits))
}

func TestCheckDiffsJSONBodyCountsBeforeDecode(t *testing.T) {
	body := diffsBody("diffs", 1<<20)
	var err error
	alloc := totalAlloc(func() { err = CheckDiffsJSONBody(body, PageLimits) })
	require.ErrorIs(t, err, types.ErrDecodeLimit)
	// One DiffJSON per record would be ~80 MiB.
	require.Less(t, alloc, uint64(16<<20))
}

func TestDiffsFromJSONCountsExtraTxs(t *testing.T) {
	djs := []DiffJSON{{Nonce: 1, Txs: emptyTxs(CatchUpLimits.Txs)}}
	_, err := DiffsFromJSON(djs, CatchUpLimits)
	require.NoError(t, err)
	_, err = DiffsFromJSON(djs, CatchUpLimits, []byte{})
	require.ErrorIs(t, err, types.ErrDecodeLimit)
	// The extra txs are counted with no diffs at all.
	over, err := proto.Marshal(timeoutVotes(types.MaxGroupSize + 1))
	require.NoError(t, err)
	_, err = DiffsFromJSON(nil, CatchUpLimits, over)
	require.ErrorIs(t, err, types.ErrDecodeLimit)
	// A malformed extra tx is left to its decode.
	_, err = DiffsFromJSON(nil, CatchUpLimits, []byte{0xff})
	require.NoError(t, err)
}

func TestCheckDiffsJSONLimitOnly(t *testing.T) {
	require.NoError(t, CheckDiffsJSON([]DiffJSON{{Nonce: 1, Txs: []byte{0xff}}}, PageLimits))
	half := emptyTxs(PageLimits.Txs/2 + 1)
	require.ErrorIs(t, CheckDiffsJSON([]DiffJSON{{Nonce: 1, Txs: half}, {Nonce: 2, Txs: half}}, PageLimits), types.ErrDecodeLimit)
	require.ErrorIs(t, CheckDiffsJSON(make([]DiffJSON, PageLimits.Diffs+1), PageLimits), types.ErrDecodeLimit)
}

// The HTTP twins of the SessionService verify and challenge RPCs apply the
// same per-request budgets.
func TestServer_HTTPVerifyAndChallengeBudgets(t *testing.T) {
	env := setupServerEnv(t)
	half := emptyTxs(types.MaxDecodedTxs/2 + 1)
	overTxs := []DiffJSON{{Nonce: 1, Txs: half}, {Nonce: 2, Txs: half}}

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
			post := func(v any) *httptest.ResponseRecorder {
				body, err := json.Marshal(v)
				require.NoError(t, err)
				return env.doPostAs(t, "/devshard/v2/sessions/escrow-1/"+r.path, body, signer)
			}

			rec := post(r.body(make([]DiffJSON, r.lim.Diffs+1)))
			require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
			require.Contains(t, rec.Body.String(), "decode limit")

			rec = post(r.body(overTxs))
			require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
			require.Contains(t, rec.Body.String(), "decode limit")

			rec = post(r.body([]DiffJSON{{Nonce: 1, Txs: entriesContent(t, r.lim.Entries/types.MaxGroupSize+1)}}))
			require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
			require.Contains(t, rec.Body.String(), "decode limit")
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
}

// entriesContent is a DiffContent of n timeout txs, each with a full votes
// list.
func entriesContent(t *testing.T, n int) []byte {
	t.Helper()
	txs := make([]*types.DevshardTx, n)
	for i := range txs {
		txs[i] = timeoutVotes(types.MaxGroupSize)
	}
	b, err := proto.Marshal(&types.DiffContent{Txs: txs})
	require.NoError(t, err)
	return b
}

func TestPeekStartProofBounded(t *testing.T) {
	_, _, err := PeekStartProof(diffsBody("diffs", PageLimits.Diffs+1))
	require.ErrorIs(t, err, types.ErrDecodeLimit)

	half := emptyTxs(PageLimits.Txs/2 + 1)
	body, err := json.Marshal(ChallengeReceiptRequest{Diffs: []DiffJSON{{Nonce: 1, Txs: half}, {Nonce: 2, Txs: half}}})
	require.NoError(t, err)
	_, _, err = PeekStartProof(body)
	require.ErrorIs(t, err, types.ErrDecodeLimit)
}

// pagedTxsServer serves GET .../diffs for any window with one record per
// nonce, each carrying perRecord empty txs, and records the windows asked.
func pagedTxsServer(t *testing.T, perRecord int, asked *[]string) *HTTPClient {
	t.Helper()
	type wire struct {
		Diff DiffJSON `json:"diff"`
	}
	txs := emptyTxs(perRecord)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		from, _ := strconv.ParseUint(r.URL.Query().Get("from"), 10, 64)
		to, _ := strconv.ParseUint(r.URL.Query().Get("to"), 10, 64)
		*asked = append(*asked, fmt.Sprintf("%d..%d", from, to))
		var out []wire
		for n := from; n <= to; n++ {
			out = append(out, wire{Diff: DiffJSON{Nonce: n, Txs: DiffWireTxs(n, txs)}})
		}
		w.Header().Set("Content-Type", "application/json")
		require.NoError(t, json.NewEncoder(w).Encode(out))
	}))
	t.Cleanup(srv.Close)
	cfg := DefaultClientConfig()
	cfg.RoutePrefix = ""
	return NewHTTPClient(srv.URL, "escrow-1", testutil.MustGenerateKey(t), cfg)
}

func TestHTTPClient_GetDiffs_CountsTxsAcrossRecords(t *testing.T) {
	var asked []string
	client := pagedTxsServer(t, types.MaxDecodedTxs/2+1, &asked)

	_, err := client.GetDiffs(context.Background(), 1, 2)
	require.ErrorIs(t, err, storage.ErrDiffPageLimit)
	require.Contains(t, err.Error(), "decode limit")

	// One record at the per-diff cap is always a page.
	diffs, err := client.GetDiffs(context.Background(), 1, 1)
	require.NoError(t, err)
	require.Len(t, diffs, 1)
	require.Len(t, diffs[0].Txs, types.MaxDecodedTxs/2+1)

	// A page of many small honest txs halves instead of stalling.
	asked = nil
	var got []uint64
	err = client.GetDiffPages(context.Background(), 1, 2, func(page []types.Diff) error {
		for _, d := range page {
			got = append(got, d.Nonce)
		}
		return nil
	})
	require.NoError(t, err)
	require.Equal(t, []uint64{1, 2}, got)
	require.Equal(t, "1..2,1..1,2..2", strings.Join(asked, ","))
}

func TestCheckDiffPageTxs(t *testing.T) {
	half := emptyTxs(types.MaxDecodedTxs/2 + 1)
	recs := [][]byte{half, half}
	err := checkDiffPageTxs(len(recs), func(i int) []byte { return recs[i] })
	require.ErrorIs(t, err, storage.ErrDiffPageLimit)
	require.ErrorIs(t, err, types.ErrDecodeLimit)
	require.NoError(t, checkDiffPageTxs(1, func(i int) []byte { return recs[i] }))

	// Entries count across records too.
	full := entriesContent(t, types.MaxDecodedTxEntries/types.MaxGroupSize/2+1)
	recs = [][]byte{full, full}
	require.ErrorIs(t, checkDiffPageTxs(len(recs), func(i int) []byte { return recs[i] }), types.ErrDecodeLimit)

	// A malformed record is left to its decode.
	recs = [][]byte{{0xff}, {0xff}}
	require.NoError(t, checkDiffPageTxs(len(recs), func(i int) []byte { return recs[i] }))
}

// The scaled budgets assume MaxGroupSize; an honest full page or catch-up of
// heartbeats carries one sync_vector entry per slot per diff.
func TestDecodeBudgetsFitHonestHeartbeats(t *testing.T) {
	require.GreaterOrEqual(t, types.PageDecodeLimits.Entries, MaxDecodedDiffs*types.MaxGroupSize)
	require.GreaterOrEqual(t, CatchUpLimits.Entries, CatchUpMaxDiffs*types.MaxGroupSize)
	require.GreaterOrEqual(t, types.PageDecodeLimits.Txs, MaxDecodedDiffs)
	require.Equal(t, types.PageDecodeLimits.Txs, CatchUpLimits.Txs)
}
