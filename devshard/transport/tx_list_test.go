package transport

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	"devshard/host"
	"devshard/internal/testutil"
	"devshard/transport/rpcpb"
	"devshard/transport/rpcpb/rpcpbconnect"
	"devshard/types"
)

func TestTxListPreflightBoundaries(t *testing.T) {
	for _, count := range []int{types.MaxTxListSize, types.MaxTxListSize + 1} {
		t.Run(fmt.Sprint(count), func(t *testing.T) {
			raw := make([][]byte, count)
			body := []byte(`{"other":["ignored"],"m\u0065mpool":[` + strings.Repeat(`"",`, count-1) + `""]}`)
			var jsonResp DevshardMetaEvent
			protoBody, err := proto.Marshal(&rpcpb.GetMempoolResponse{Txs: raw})
			require.NoError(t, err)
			var protoResp rpcpb.GetMempoolResponse
			jsonErr := json.Unmarshal(body, &jsonResp)
			protoErr := txListCodec{}.Unmarshal(protoBody, &protoResp)
			txs, txErr := DevshardTxsFromBytes(raw)
			if count > types.MaxTxListSize {
				require.ErrorIs(t, jsonErr, types.ErrDecodeLimit)
				require.ErrorIs(t, protoErr, types.ErrDecodeLimit)
				require.ErrorIs(t, txErr, types.ErrDecodeLimit)
				require.Nil(t, jsonResp.Mempool)
				require.Nil(t, protoResp.Txs)
				return
			}
			require.NoError(t, jsonErr)
			require.NoError(t, protoErr)
			require.NoError(t, txErr)
			require.Len(t, jsonResp.Mempool, count)
			require.Len(t, protoResp.Txs, count)
			require.Len(t, txs, count)
		})
	}
}

func TestMempoolPreflightChecksLegacyResponses(t *testing.T) {
	entries := strings.Repeat(`"",`, types.MaxTxListSize) + `""`
	var result mempoolJSONResponse
	require.ErrorIs(t, decodeTxListJSON([]byte(`{"txs":[`+entries+`]}`), &result), types.ErrDecodeLimit)
	require.Nil(t, result.Txs)
	require.ErrorIs(t, decodeTxListJSON([]byte(`{"txs":[`+entries+`],"next_after":"end"}`), &result), types.ErrDecodeLimit)

	var rpc rpcpb.GetMempoolResponse
	raw := make([][]byte, types.MaxTxListSize+1)
	old, err := proto.Marshal(&rpcpb.GetMempoolResponse{Txs: raw})
	require.NoError(t, err)
	require.ErrorIs(t, (txListCodec{}).Unmarshal(old, &rpc), types.ErrDecodeLimit)
	require.Nil(t, rpc.Txs)
	paged, err := proto.Marshal(&rpcpb.GetMempoolResponse{Txs: raw, NextAfter: mempoolLastPage})
	require.NoError(t, err)
	require.ErrorIs(t, (txListCodec{}).Unmarshal(paged, &rpc), types.ErrDecodeLimit)
}

func TestMempoolPagerKeepsStableSnapshotAndLegacyList(t *testing.T) {
	txs := make([]*types.DevshardTx, types.MaxTxListSize*2+1)
	for i := range txs {
		txs[i] = &types.DevshardTx{Tx: &types.DevshardTx_FinishInference{
			FinishInference: &types.MsgFinishInference{InferenceId: uint64(i)},
		}}
	}
	var pager MempoolPager
	snapshot := func() ([]*types.DevshardTx, error) { return txs, nil }
	legacy, next, err := pager.Page("escrow", "owner", "", snapshot)
	require.NoError(t, err)
	require.Empty(t, next)
	require.Len(t, legacy, len(txs))
	var collected []*types.DevshardTx
	for after := mempoolFirstPage; ; {
		page, next, err := pager.Page("escrow", "owner", after, snapshot)
		require.NoError(t, err)
		require.NoError(t, checkNextMempoolCursor(after, next, len(page)))
		require.LessOrEqual(t, len(page), types.MaxTxListSize)
		collected = append(collected, page...)
		if next == mempoolLastPage {
			break
		}
		_, _, err = pager.Page("escrow", "other", next, snapshot)
		require.ErrorIs(t, err, ErrMempoolSnapshot)
		after = next
		snapshot = func() ([]*types.DevshardTx, error) {
			t.Fatal("continuation reloaded live mempool")
			return nil, nil
		}
	}
	require.ElementsMatch(t, txs, collected)
}

func TestSSEMempoolChunks(t *testing.T) {
	client := &HTTPClient{config: DefaultClientConfig()}
	const receipt = "data: {\"devshard_receipt\":{\"mempool_chunks\":true}}\n\ndata: [DONE]\n\n"
	const first = receipt + "data: {\"devshard_meta\":{\"mempool\":[\"GgA=\"],\"more\":true}}\n\n"
	const last = "data: {\"devshard_meta\":{\"mempool\":[\"GgA=\"]}}\n\n"
	result, err := client.parseSSEResponse(context.Background(), 0, strings.NewReader(first+last), nil, nil)
	require.NoError(t, err)
	require.Len(t, result.Mempool, 2)

	_, err = client.parseSSEResponse(context.Background(), 0, strings.NewReader(first), nil, nil)
	require.ErrorIs(t, err, ErrSSEStreamTruncated)

	_, err = client.parseSSEResponse(context.Background(), 0, strings.NewReader(receipt), nil, nil)
	require.ErrorIs(t, err, ErrSSEStreamTruncated)

	for _, malformed := range []string{"!", "Cg=="} {
		end := fmt.Sprintf("data: {\"devshard_meta\":{\"mempool\":[%q]}}\n\n", malformed)
		result, err = client.parseSSEResponse(context.Background(), 0, strings.NewReader(first+end), nil, nil)
		require.Error(t, err)
		require.Len(t, result.Mempool, 1)
	}

	oversized := "data: {\"devshard_meta\":{\"mempool\":[" + strings.Repeat(`"",`, types.MaxTxListSize) + `""]}}` + "\n\n"
	_, err = client.parseSSEResponse(context.Background(), 0, strings.NewReader(first+oversized), nil, nil)
	require.ErrorIs(t, err, types.ErrDecodeLimit)

	result, err = client.parseSSEResponse(context.Background(), 0, strings.NewReader("data: [DONE]\n\n"+oversized), nil, nil)
	require.ErrorIs(t, err, types.ErrDecodeLimit)
	require.Empty(t, result.Mempool)
}

func TestHTTPClient_SSEMempoolFinish(t *testing.T) {
	signer := testutil.MustGenerateKey(t)
	finish := &types.MsgFinishInference{EscrowId: "escrow-1", InferenceId: 7, ServedHash: testutil.TestServedHash}
	finish.ProposerSig = testutil.SignProposerTx(t, signer, finish)
	finishTx := &types.DevshardTx{Tx: &types.DevshardTx_FinishInference{FinishInference: finish}}

	for _, tc := range []struct {
		name      string
		count     int
		chunks    bool
		cutStream bool
		want      int
	}{
		{"legacy at count limit", types.MaxTxListSize, false, false, types.MaxTxListSize},
		{"legacy drops over-limit mempool", types.MaxTxListSize + 1, false, false, 0},
		{"chunked keeps finish in final chunk", types.MaxTxListSize + 1, true, false, types.MaxTxListSize + 1},
		{"older chunked host sends finish past retention limit", maxSSEMempoolEntries + 1, true, false, maxSSEMempoolEntries},
		{"chunked respects total stream budget", types.MaxTxListSize + 1, true, true, types.MaxTxListSize},
	} {
		t.Run(tc.name, func(t *testing.T) {
			txs := make([]*types.DevshardTx, tc.count)
			for i := range txs[:len(txs)-1] {
				txs[i] = &types.DevshardTx{Tx: &types.DevshardTx_ConfirmStart{
					ConfirmStart: &types.MsgConfirmStart{InferenceId: uint64(i + 8)},
				}}
			}
			txs[len(txs)-1] = finishTx

			envelope := httptest.NewRecorder()
			// A replay can report a state nonce ahead of the requested inference.
			require.NoError(t, writeSSEEvent(envelope, map[string]DevshardReceiptEvent{
				"devshard_receipt": {Receipt: []byte("receipt"), Nonce: 8, MempoolChunks: tc.chunks},
			}))
			_, err := envelope.WriteString(sseTerminator)
			require.NoError(t, err)
			tail := httptest.NewRecorder()
			require.NoError(t, writeMempoolTail(tail, txs, tc.chunks))
			body := envelope.Body.String() + tail.Body.String()

			cfg := allowRetiredHTTP(DefaultClientConfig())
			cfg.MaxSSEStreamBytes = int64(len(body))
			if tc.cutStream {
				firstEventEnd := strings.Index(tail.Body.String(), "\n\n")
				require.GreaterOrEqual(t, firstEventEnd, 0)
				// Stop after the first chunk, whose complete event fits the budget.
				cfg.MaxSSEStreamBytes = int64(envelope.Body.Len() + firstEventEnd + 1)
			}
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = io.WriteString(w, body)
			}))
			t.Cleanup(server.Close)

			client := NewHTTPClient(server.URL, "escrow-1", signer, cfg)
			response, err := client.Send(t.Context(), host.HostRequest{Nonce: 7}, nil, nil)
			if tc.cutStream {
				require.ErrorIs(t, err, ErrSSEStreamTooLarge)
			} else {
				require.NoError(t, err)
			}
			require.Equal(t, []byte("receipt"), response.Receipt)
			require.Len(t, response.Mempool, tc.want)
			if tc.want > 0 && !tc.cutStream {
				require.True(t, proto.Equal(finishTx, response.Mempool[tc.want-1]))
			}
		})
	}
}

func TestSSEMempoolWriterPreservesLegacyTail(t *testing.T) {
	txs := make([]*types.DevshardTx, types.MaxTxListSize+1)
	for i := range txs {
		txs[i] = &types.DevshardTx{Tx: &types.DevshardTx_FinishInference{
			FinishInference: &types.MsgFinishInference{InferenceId: uint64(i + 1)},
		}}
	}
	for _, chunks := range []bool{false, true} {
		rec := httptest.NewRecorder()
		require.NoError(t, writeMempoolTail(rec, txs, chunks))
		want := 1
		receipt := "data: [DONE]\n\n"
		if chunks {
			want = 2
			receipt = "data: {\"devshard_receipt\":{\"mempool_chunks\":true}}\n\n" + receipt
		}
		require.Equal(t, want, strings.Count(rec.Body.String(), "devshard_meta"))
		c := &HTTPClient{config: DefaultClientConfig()}
		res, err := c.parseSSEResponse(context.Background(), 0, strings.NewReader(receipt+rec.Body.String()), nil, nil)
		if !chunks {
			require.ErrorIs(t, err, types.ErrDecodeLimit)
			continue
		}
		require.NoError(t, err)
		require.Len(t, res.Mempool, len(txs))
		require.Equal(t, uint64(1), res.Mempool[0].GetFinishInference().GetInferenceId())
	}
}

func TestMempoolPagesAndSSETailFitByteLimits(t *testing.T) {
	tx := func(id uint64, bytes int) *types.DevshardTx {
		return &types.DevshardTx{Tx: &types.DevshardTx_FinishInference{
			FinishInference: &types.MsgFinishInference{InferenceId: id, ResponseHash: make([]byte, bytes)},
		}}
	}
	txs := []*types.DevshardTx{tx(1, 6<<20), tx(2, 6<<20), tx(3, 13<<20), tx(4, 0)}
	var pager MempoolPager
	snapshot := func() ([]*types.DevshardTx, error) { return txs, nil }
	first, next, err := pager.Page("escrow", "owner", mempoolFirstPage, snapshot)
	require.NoError(t, err)
	require.Len(t, first, 1)
	require.True(t, strings.HasSuffix(next, ".1"))
	require.NoError(t, checkNextMempoolCursor(mempoolFirstPage, next, len(first)))
	second, end, err := pager.Page("escrow", "owner", next, snapshot)
	require.NoError(t, err)
	require.Equal(t, mempoolLastPage, end)
	require.Len(t, second, 2)
	require.Equal(t, uint64(4), second[1].GetFinishInference().GetInferenceId())
	for _, list := range [][]*types.DevshardTx{first, second} {
		raw, err := DevshardTxsToBytes(list)
		require.NoError(t, err)
		require.Less(t, proto.Size(&rpcpb.GetMempoolResponse{Txs: raw, NextAfter: next}), DefaultRPCQueryReadMaxBytes)
		body, err := json.Marshal(mempoolJSONResponse{Txs: raw, NextAfter: next})
		require.NoError(t, err)
		require.Less(t, len(body), MaxJSONResponseBytes)
	}
	rec := httptest.NewRecorder()
	require.NoError(t, writeMempoolTail(rec, txs, true))
	require.Equal(t, 2, strings.Count(rec.Body.String(), "devshard_meta"))
	for _, line := range strings.Split(rec.Body.String(), "\n") {
		require.Less(t, len(line), DefaultMaxSSEEventBytes)
	}
	const receipt = "data: {\"devshard_receipt\":{\"mempool_chunks\":true}}\n\n"
	client := &HTTPClient{config: DefaultClientConfig()}
	got, err := client.parseSSEResponse(context.Background(), 0, strings.NewReader(receipt+rec.Body.String()), nil, nil)
	require.NoError(t, err)
	require.Len(t, got.Mempool, 1, "inline proposals still obey the per-transaction limit")
	require.Equal(t, uint64(4), got.Mempool[0].GetFinishInference().GetInferenceId())
}
func TestMempoolPagerSaturationFinalReplayAndExpiry(t *testing.T) {
	now := time.Now()
	pager := MempoolPager{now: func() time.Time { return now }}
	txs := make([]*types.DevshardTx, types.MaxTxListSize+1)
	snapshot := func() ([]*types.DevshardTx, error) { return txs, nil }
	start := func(escrow string) (string, error) {
		_, next, err := pager.Page(escrow, "owner", mempoolFirstPage, snapshot)
		return next, err
	}
	var cursors []string
	for range maxMempoolSnapshots {
		next, err := start("one")
		require.NoError(t, err)
		cursors = append(cursors, next)
	}
	_, err := start("one")
	require.ErrorIs(t, err, ErrMempoolSnapshot)
	_, err = start("two")
	require.NoError(t, err)

	for range 2 {
		page, next, err := pager.Page("one", "owner", cursors[0], snapshot)
		require.NoError(t, err)
		require.Equal(t, mempoolLastPage, next)
		require.Len(t, page, 1)
	}
	_, err = start("one")
	require.NoError(t, err)
	now = now.Add(mempoolFinalReplay)
	_, _, err = pager.Page("one", "owner", cursors[0], snapshot)
	require.ErrorIs(t, err, ErrMempoolSnapshot)
	_, _, err = pager.Page("one", "owner", cursors[1], snapshot)
	require.NoError(t, err)
	now = now.Add(mempoolSnapshotTTL)
	_, _, err = pager.Page("one", "owner", cursors[2], snapshot)
	require.ErrorIs(t, err, ErrMempoolSnapshot)
}

func TestMempoolReadRestartsOnce(t *testing.T) {
	var calls []string
	cursor := strings.Repeat("A", 26) + ".128"
	txs, err := readMempoolPages(mempoolFirstPage, func(after string) ([][]byte, string, error) {
		calls = append(calls, after)
		switch len(calls) {
		case 1:
			return make([][]byte, types.MaxTxListSize), cursor, nil
		case 2:
			return nil, "", ErrMempoolSnapshot
		default:
			return [][]byte{{}}, mempoolLastPage, nil
		}
	})
	require.NoError(t, err)
	require.Len(t, txs, 1)
	require.Equal(t, []string{mempoolFirstPage, cursor, mempoolFirstPage}, calls)
	_, err = readMempoolPages(mempoolFirstPage, func(after string) ([][]byte, string, error) {
		if after == mempoolFirstPage {
			return make([][]byte, types.MaxTxListSize), cursor, nil
		}
		return nil, "", ErrMempoolSnapshot
	})
	require.ErrorIs(t, err, ErrMempoolSnapshot)
}

func TestMempoolReadRejectsOversizedSnapshot(t *testing.T) {
	cursor := strings.Repeat("A", 26) + ".1"
	large := make([]byte, maxMempoolSnapshotBytes/4)
	txs, err := readMempoolPages(mempoolFirstPage, func(after string) ([][]byte, string, error) {
		if after == mempoolFirstPage {
			return [][]byte{{}}, cursor, nil
		}
		return [][]byte{large, large, large, large}, mempoolLastPage, nil
	})
	require.ErrorIs(t, err, types.ErrDecodeLimit)
	require.Nil(t, txs)
}

type legacyMempoolRPC struct {
	rpcpbconnect.UnimplementedSessionServiceHandler
	count int
}

func (s legacyMempoolRPC) GetMempool(context.Context, *connect.Request[rpcpb.GetMempoolRequest]) (*connect.Response[rpcpb.GetMempoolResponse], error) {
	return connect.NewResponse(&rpcpb.GetMempoolResponse{Txs: make([][]byte, s.count)}), nil
}

func TestLegacyResponsesThroughProxyRespectReceiveLimit(t *testing.T) {
	for _, count := range []int{types.MaxTxListSize, types.MaxTxListSize + 1} {
		t.Run(fmt.Sprint(count), func(t *testing.T) {
			entries := strings.Repeat(`"",`, count-1) + `""`
			mux := http.NewServeMux()
			pattern, handler := rpcpbconnect.NewSessionServiceHandler(legacyMempoolRPC{count: count})
			mux.Handle(pattern, handler)
			mux.HandleFunc(DefaultRoutePrefix()+"/sessions/escrow/mempool", func(w http.ResponseWriter, _ *http.Request) {
				fmt.Fprintf(w, `{"txs":[%s]}`, entries)
			})
			mux.HandleFunc(DefaultRoutePrefix()+"/sessions/escrow/chat/completions", func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				fmt.Fprintf(w, `{"nonce":7,"receipt":"cmVjZWlwdA==","mempool":[%s]}`, strings.Repeat(`"GgA=",`, count-1)+`"GgA="`)
			})
			origin := httptest.NewServer(mux)
			defer origin.Close()
			target, err := url.Parse(origin.URL)
			require.NoError(t, err)
			ingress := httptest.NewServer(httputil.NewSingleHostReverseProxy(target))
			defer ingress.Close()
			config := DefaultClientConfig()
			config.AllowRetiredHTTPSession = true
			config.RoutePrefix = ""
			client := NewHTTPClient(ingress.URL, "escrow", testutil.MustGenerateKey(t), config)
			ctx := context.Background()
			txs, getErr := client.GetMempool(ctx)
			chat, chatErr := client.Send(ctx, host.HostRequest{}, nil, nil)
			rpc := rpcpbconnect.NewSessionServiceClient(ingress.Client(), ingress.URL, connect.WithCodec(txListCodec{}))
			req := connect.NewRequest(&rpcpb.GetMempoolRequest{})
			req.Header().Set(HeaderMempoolAfter, mempoolFirstPage)
			resp, rpcErr := rpc.GetMempool(ctx, req)
			if count > types.MaxTxListSize {
				require.ErrorIs(t, getErr, ErrMempoolCountLimit)
				require.NoError(t, chatErr)
				require.Equal(t, []byte("receipt"), chat.Receipt)
				require.Empty(t, chat.Mempool)
				require.ErrorContains(t, rpcErr, types.ErrDecodeLimit.Error())
				return
			}
			require.NoError(t, errors.Join(getErr, chatErr, rpcErr))
			require.Len(t, txs, count)
			require.Len(t, chat.Mempool, count)
			require.Len(t, resp.Msg.GetTxs(), count)
		})
	}
}
