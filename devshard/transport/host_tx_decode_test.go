package transport

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"

	"devshard/host"
	"devshard/internal/testutil"
	"devshard/logging"
	"devshard/transport/rpcpb"
	"devshard/types"
)

func TestHostTxDecodersDiscardUnknownFields(t *testing.T) {
	msg := &types.MsgFinishInference{InferenceId: 4, ExecutorSlot: 1, EscrowId: "escrow-1"}
	clean := proto.Clone(msg).(*types.MsgFinishInference)
	msg.ProtoReflect().SetUnknown(protowire.AppendBytes(protowire.AppendTag(nil, 1000, protowire.BytesType), make([]byte, 64)))
	tx := &types.DevshardTx{Tx: &types.DevshardTx_FinishInference{FinishInference: msg}}
	tx.ProtoReflect().SetUnknown(protowire.AppendVarint(protowire.AppendTag(nil, 999, protowire.VarintType), 7))
	raw, err := proto.Marshal(tx)
	require.NoError(t, err)

	txs, err := DevshardTxsFromBytes([][]byte{raw})
	require.NoError(t, err)
	require.Empty(t, txs[0].ProtoReflect().GetUnknown())
	require.True(t, proto.Equal(clean, txs[0].GetFinishInference()))

	singleField := protowire.AppendBytes(protowire.AppendTag(nil, 3, protowire.BytesType), mustMarshalHostMempoolTx(t, msg))
	resp, err := HostResponseFromJSON(InferenceResponse{Mempool: [][]byte{raw, singleField}})
	require.NoError(t, err)
	require.Len(t, resp.Mempool, 1)
	require.Empty(t, resp.Mempool[0].ProtoReflect().GetUnknown())
	require.True(t, proto.Equal(clean, resp.Mempool[0].GetFinishInference()))
}

func mustMarshalHostMempoolTx(t *testing.T, msg proto.Message) []byte {
	t.Helper()
	raw, err := proto.Marshal(msg)
	require.NoError(t, err)
	return raw
}

func TestDecodeHostMempoolChecksEntireWireEntry(t *testing.T) {
	rawField := func(field protowire.Number, payload []byte) []byte {
		return protowire.AppendBytes(protowire.AppendTag(nil, field, protowire.BytesType), payload)
	}
	finish := rawField(3, nil)
	boundary := rawField(3, mustMarshalHostMempoolTx(t, &types.MsgFinishInference{
		ProposerSig: make([]byte, types.MaxHostTxBytes-6),
	}))
	require.Len(t, boundary, types.MaxHostTxBytes)
	over := rawField(3, mustMarshalHostMempoolTx(t, &types.MsgFinishInference{
		ProposerSig: make([]byte, types.MaxHostTxBytes-5),
	}))
	require.Len(t, over, types.MaxHostTxBytes+1)

	got := decodeHostMempool([][]byte{
		nil,
		rawField(4, nil),
		append(bytes.Clone(finish), rawField(4, nil)...),
		append(bytes.Clone(finish), finish...),
		rawField(3, []byte{0xff}),
		over,
		finish,
		rawField(2, nil),
		rawField(5, nil),
		rawField(6, nil),
		rawField(11, nil),
		boundary,
	})

	require.Len(t, got, 6)
	require.NotNil(t, got[0].GetFinishInference())
	require.NotNil(t, got[1].GetConfirmStart())
	require.NotNil(t, got[2].GetValidation())
	require.NotNil(t, got[3].GetValidationVote())
	require.NotNil(t, got[4].GetHeightAck())
	require.Equal(t, types.MaxHostTxBytes, proto.Size(got[5]))
}

func TestHostMempoolJSONCountPreservesResponseMetadata(t *testing.T) {
	logs := &warnCaptureLogger{}
	logging.SetLogger(logs)
	t.Cleanup(func() { logging.SetLogger(logging.NewSlogAdapter()) })
	array := "[" + strings.Repeat(`"GgA=",`, types.MaxTxListSize-1) + `"GgA="`
	var atLimit InferenceResponse
	require.NoError(t, decodeTxListJSON([]byte(`{"mempool":`+array+"]}"), &atLimit))
	require.Len(t, atLimit.Mempool, types.MaxTxListSize)
	require.Empty(t, logs.warns)
	overLimit := array + `,"GgA="]`
	body := `{"nonce":7,"receipt":"cmVjZWlwdA==","mempool":` + overLimit + "}"

	var wire InferenceResponse
	require.NoError(t, json.Unmarshal([]byte(body), &wire))
	response, err := HostResponseFromJSON(wire)
	require.NoError(t, err)
	require.Equal(t, uint64(7), response.Nonce)
	require.Equal(t, []byte("receipt"), response.Receipt)
	require.Empty(t, response.Mempool)
	require.Equal(t, []string{
		fmt.Sprintf("dropped optional host mempool subsystem=transport encoding=json response_type=*transport.InferenceResponse limit=%d error=%v", types.MaxTxListSize, ErrMempoolCountLimit),
	}, logs.warns)

	var vote VerifyTimeoutResponse
	voteBody := `{"accept":true,"signature":"dm90ZQ==","voter_slot":2,"mempool":` + overLimit + "}"
	require.NoError(t, json.Unmarshal([]byte(voteBody), &vote))
	require.True(t, vote.Accept)
	require.Equal(t, []byte("vote"), vote.Signature)
	require.Equal(t, uint32(2), vote.VoterSlot)
	require.Empty(t, vote.Mempool)
	require.Len(t, logs.warns, 2)
	require.Contains(t, logs.warns[1], "encoding=json response_type=*transport.VerifyTimeoutResponse")

	duplicate := `{"mempool":["!"],"mempool":["GgA="]}`
	require.NoError(t, json.Unmarshal([]byte(duplicate), &wire))
	require.Len(t, wire.Mempool, 1)
	require.Len(t, logs.warns, 2, "accepted mempool does not emit a drop warning")

	client := &HTTPClient{config: allowRetiredHTTP(DefaultClientConfig())}
	sse := receiptOnlySSE + "data: [DONE]\n\ndata: " + `{"devshard_meta":{"mempool":` + overLimit + "}}\n\n"
	response, err = client.parseSSEResponse(context.Background(), 0, strings.NewReader(sse), nil, nil)
	require.NoError(t, err)
	require.Equal(t, []byte("receipt"), response.Receipt)
	require.Empty(t, response.Mempool)
}

func TestHostMempoolRPCCountPreservesResponseMetadata(t *testing.T) {
	logs := &warnCaptureLogger{}
	logging.SetLogger(logs)
	t.Cleanup(func() { logging.SetLogger(logging.NewSlogAdapter()) })
	items := make([][]byte, types.MaxTxListSize+1)
	signature := []byte("vote")
	in := &rpcpb.VerifyTimeoutResponse{Signature: signature, VoterSlot: 2, Mempool: items}
	var out rpcpb.VerifyTimeoutResponse
	require.NoError(t, (challengeCodec{}).Unmarshal(mustMarshalHostMempoolTx(t, in), &out))
	require.Equal(t, signature, out.GetSignature())
	require.Equal(t, uint32(2), out.GetVoterSlot())
	require.Empty(t, out.GetMempool())
	require.Equal(t, []string{
		fmt.Sprintf("dropped optional host mempool subsystem=transport encoding=rpc response_type=*rpcpb.VerifyTimeoutResponse limit=%d error=%v", types.MaxTxListSize, ErrMempoolCountLimit),
	}, logs.warns)

	receipt := []byte("receipt")
	challenge := &rpcpb.ChallengeReceiptResponse{Receipt: receipt, Mempool: items}
	var challengeOut rpcpb.ChallengeReceiptResponse
	require.NoError(t, (challengeCodec{}).Unmarshal(mustMarshalHostMempoolTx(t, challenge), &challengeOut))
	require.Equal(t, receipt, challengeOut.GetReceipt())
	require.Empty(t, challengeOut.GetMempool())
	require.Len(t, logs.warns, 2)
	require.Contains(t, logs.warns[1], "encoding=rpc response_type=*rpcpb.ChallengeReceiptResponse")

	in.Mempool = items[1:]
	require.NoError(t, (challengeCodec{}).Unmarshal(mustMarshalHostMempoolTx(t, in), &out))
	require.Len(t, out.GetMempool(), types.MaxTxListSize)
	require.Len(t, logs.warns, 2, "accepted mempool does not emit a drop warning")

	query := &rpcpb.GetMempoolResponse{Txs: items}
	var queryOut rpcpb.GetMempoolResponse
	require.ErrorIs(t, (challengeCodec{}).Unmarshal(mustMarshalHostMempoolTx(t, query), &queryOut), ErrMempoolCountLimit)
	require.Len(t, logs.warns, 2, "standalone query returns the error")
}

func TestHTTPClient_OptionalMempoolPreservesMetadata(t *testing.T) {
	entries := strings.Repeat(`"GgA=",`, types.MaxTxListSize-1) + `"GgA="`
	for _, tc := range []struct {
		name    string
		mempool string
		want    int
	}{
		{"at limit", `"mempool":[` + entries + `]`, types.MaxTxListSize},
		{"over limit", `"mempool":[` + entries + `,"GgA="]`, 0},
		{"duplicate keys over limit", `"MEMPOOL":[` + entries + `],"m\u0065mpool":["GgA="]`, 0},
		{"null", `"mempool":null`, 0},
		{"malformed entry", `"mempool":["!"]`, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := `{"nonce":7,"receipt":"cmVjZWlwdA==","state_sig":"c2ln","accept":true,"signature":"dm90ZQ==","voter_slot":2,` + tc.mempool + "}"
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, body)
			}))
			t.Cleanup(server.Close)
			client := NewHTTPClient(server.URL, "escrow-1", testutil.MustGenerateKey(t), allowRetiredHTTP(DefaultClientConfig()))
			ctx := t.Context()

			var acknowledged *host.HostResponse
			resp, err := client.Send(ctx, host.HostRequest{Nonce: 7}, nil, func(r *host.HostResponse) { acknowledged = r })
			require.NoError(t, err)
			require.Same(t, resp, acknowledged)
			require.Equal(t, uint64(7), resp.Nonce)
			require.Equal(t, []byte("receipt"), resp.Receipt)
			require.Equal(t, []byte("sig"), resp.StateSig)
			require.Len(t, resp.Mempool, tc.want)

			receipt, mempool, err := client.ChallengeReceipt(ctx, 7, nil, nil)
			require.NoError(t, err)
			require.Equal(t, []byte("receipt"), receipt)
			require.Len(t, mempool, tc.want)

			receipt, mempool, err = client.ChallengeReceiptWires(ctx, 7, nil, nil, nil)
			require.NoError(t, err)
			require.Equal(t, []byte("receipt"), receipt)
			require.Len(t, mempool, tc.want)

			accept, sig, slot, mempool, _, err := client.VerifyTimeout(ctx, 7, types.TimeoutReason_TIMEOUT_REASON_EXECUTION, nil, nil, host.TimeoutArtifacts{})
			require.NoError(t, err)
			require.True(t, accept)
			require.Equal(t, []byte("vote"), sig)
			require.Equal(t, uint32(2), slot)
			require.Len(t, mempool, tc.want)

			accept, sig, slot, mempool, _, err = client.VerifyErrorMiss(ctx, 7, nil, host.TimeoutArtifacts{})
			require.NoError(t, err)
			require.True(t, accept)
			require.Equal(t, []byte("vote"), sig)
			require.Equal(t, uint32(2), slot)
			require.Len(t, mempool, tc.want)
		})
	}
}

func TestOptionalMempoolClearsOnReuse(t *testing.T) {
	entries := strings.Repeat(`"GgA=",`, types.MaxTxListSize) + `"GgA="`
	for _, body := range []string{
		`{"voter_slot":3}`,
		`{"voter_slot":3,"mempool":null}`,
		`{"voter_slot":3,"mempool":[` + entries + `]}`,
	} {
		var reply VerifyTimeoutResponse
		require.NoError(t, decodeTxListJSON([]byte(`{"voter_slot":2,"mempool":["GgA="]}`), &reply))
		require.Len(t, reply.Mempool, 1)
		require.NoError(t, decodeTxListJSON([]byte(body), &reply))
		require.Equal(t, uint32(3), reply.VoterSlot)
		require.Nil(t, reply.Mempool)
	}
}

func TestHTTPClient_GetMempoolBoundsNestedMessages(t *testing.T) {
	votes := make([]*types.TimeoutVote, types.MaxGroupSize+1)
	vote := &types.TimeoutVote{}
	for i := range votes {
		votes[i] = vote
	}
	large := &types.DevshardTx{Tx: &types.DevshardTx_Heartbeat{Heartbeat: &types.MsgHeartbeat{
		ObservedBlockHash: make([]byte, 1<<20),
	}}}
	timeout := &types.DevshardTx{Tx: &types.DevshardTx_TimeoutInference{TimeoutInference: &types.MsgTimeoutInference{Votes: votes}}}
	body, err := json.Marshal(map[string][][]byte{
		"txs": {mustMarshalHostMempoolTx(t, large), mustMarshalHostMempoolTx(t, timeout)},
	})
	require.NoError(t, err)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(body)
	}))
	defer server.Close()
	client := NewHTTPClient(server.URL, "escrow-1", testutil.MustGenerateKey(t), allowRetiredHTTP(DefaultClientConfig()))
	_, err = client.GetMempool(context.Background())
	require.ErrorIs(t, err, types.ErrDecodeLimit)

	got, err := DevshardTxsFromBytes([][]byte{mustMarshalHostMempoolTx(t, large)})
	require.NoError(t, err)
	require.Len(t, got, 1)
	require.True(t, proto.Equal(large, got[0]))
}

func TestHTTPClient_GetMempoolReportsCountLimit(t *testing.T) {
	body := `{"txs":[` + strings.Repeat(`"",`, types.MaxTxListSize) + `""]}`
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, body)
	}))
	defer server.Close()
	client := NewHTTPClient(server.URL, "escrow-1", testutil.MustGenerateKey(t), allowRetiredHTTP(DefaultClientConfig()))
	txs, err := client.GetMempool(context.Background())
	require.ErrorIs(t, err, ErrMempoolCountLimit)
	require.Nil(t, txs)
}
