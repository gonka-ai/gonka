package transport

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/labstack/echo/v4"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	devshardpkg "devshard"
	"devshard/heightsync"
	"devshard/host"
	"devshard/internal/testutil"
	"devshard/logging"
	"devshard/signing"
	"devshard/state"
	"devshard/storage"
	"devshard/stub"
	"devshard/types"
)

func allowRetiredHTTP(cfg ClientConfig) ClientConfig {
	cfg.AllowRetiredHTTPSession = true
	return cfg
}

func setupClientTestEnv(t *testing.T) (*HTTPClient, *httptest.Server, *signing.Secp256k1Signer, []types.SlotAssignment, *host.Host) {
	t.Helper()
	client, ts, userSigner, group, h, _ := setupClientTestEnvWithHostSigner(t)
	return client, ts, userSigner, group, h
}

func setupClientTestEnvWithHostSigner(t *testing.T) (*HTTPClient, *httptest.Server, *signing.Secp256k1Signer, []types.SlotAssignment, *host.Host, *signing.Secp256k1Signer) {
	t.Helper()
	return setupClientTestEnvClock(t, false)
}

func setupClientTestEnvClock(t *testing.T, header bool) (*HTTPClient, *httptest.Server, *signing.Secp256k1Signer, []types.SlotAssignment, *host.Host, *signing.Secp256k1Signer) {
	t.Helper()
	hostSigner := testutil.MustGenerateKey(t)
	userSigner := testutil.MustGenerateKey(t)
	group := testutil.MakeGroup([]*signing.Secp256k1Signer{hostSigner})
	config := testutil.DefaultConfig(1)
	config.HeightsyncTimeoutClock = header
	verifier := signing.NewSecp256k1Verifier()

	sm, err := state.NewStateMachine("escrow-1", config, group, 100000, userSigner.Address(), verifier, testutil.MustMemoryStore(t, "escrow-1", userSigner.Address(), config, group, 100000))
	require.NoError(t, err)
	engine := stub.NewInferenceEngine()
	store := storage.NewMemory()
	require.NoError(t, store.CreateSession(storage.CreateSessionParams{
		EscrowID:       "escrow-1",
		Version:        testutil.RuntimeTestVersion,
		Config:         config,
		Group:          group,
		InitialBalance: 100000,
	}))

	h, err := host.NewHost(sm, hostSigner, engine, "escrow-1", group, nil, host.WithGrace(100), host.WithStorage(store))
	require.NoError(t, err)

	srv, err := NewServer(h, store, verifier, userSigner.Address())
	require.NoError(t, err)

	e := echo.New()
	g := e.Group("/devshard/v2")
	registerServer(g, srv)

	ts := httptest.NewServer(e)
	t.Cleanup(ts.Close)

	cfg := allowRetiredHTTP(DefaultClientConfig())
	cfg.RoutePrefix = testRoutePrefix
	client := NewHTTPClient(ts.URL, "escrow-1", userSigner, cfg)
	// Single-host groups map inference 1 to executor slot 0. Wire the user
	// client as that peer so /verify-timeout can challenge-receipt itself
	// (owner is allowed on challenge-receipt). Without this, executorClient
	// is nil and a refused timeout is accepted.
	srv.SetPeerClients(map[int]HostPeerClient{0: client})
	return client, ts, userSigner, group, h, hostSigner
}

func TestHTTPClient_CatalogHealthzURL(t *testing.T) {
	for _, tc := range []struct {
		name, base, prefix, want string
	}{
		{"public host", "https://host.example", "/devshard/v2", "https://host.example/devshard/v2/healthz"},
		{"direct router", "http://router:8080", "/devshard/v2", "http://router:8080/devshard/v2/healthz"},
		{"normalized", " https://host.example/ ", " /devshard/v2/ ", "https://host.example/devshard/v2/healthz"},
		{"default version", "https://host.example", "", "https://host.example" + devshardpkg.DefaultRoutePrefix() + "/healthz"},
		{"empty base", " ", "/devshard/v2", ""},
		{"invalid prefix", "https://host.example", "/other/v2", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := allowRetiredHTTP(DefaultClientConfig())
			cfg.RoutePrefix = tc.prefix
			c := NewHTTPClient(tc.base, "1", nil, cfg)
			require.Equal(t, tc.want, c.CatalogHealthzURL())
		})
	}
	require.Empty(t, (*HTTPClient)(nil).CatalogHealthzURL())
}

func TestHTTPClient_Send_RoundTrip(t *testing.T) {
	client, _, userSigner, _, _ := setupClientTestEnv(t)
	ctx := context.Background()

	diff := testutil.SignDiff(t, userSigner, "escrow-1", 1, []*types.DevshardTx{testutil.StartTx(1)})

	resp, err := client.Send(ctx, host.HostRequest{
		Diffs: []types.Diff{diff},
		Nonce: 1,
		Payload: &host.InferencePayload{
			Prompt:      testutil.TestPrompt,
			Model:       "llama",
			InputLength: 100,
			MaxTokens:   testutil.TestMaxTokens,
			StartedAt:   1000,
		},
	}, nil, nil)
	require.NoError(t, err)
	require.Equal(t, uint64(1), resp.Nonce)
	require.NotNil(t, resp.StateSig)
	require.NotNil(t, resp.Receipt)
	require.NotEmpty(t, resp.Mempool)

	// Verify mempool contains MsgFinishInference.
	var hasFinish bool
	for _, tx := range resp.Mempool {
		if tx.GetFinishInference() != nil {
			hasFinish = true
		}
	}
	require.True(t, hasFinish, "mempool should contain MsgFinishInference")
}

func TestHTTPClient_ChallengeReceipt_ReturnsRecoveryMempool(t *testing.T) {
	client, _, userSigner, _, _ := setupClientTestEnv(t)
	ctx := context.Background()

	diff := testutil.SignDiff(t, userSigner, "escrow-1", 1, []*types.DevshardTx{testutil.StartTx(1)})
	payload := &host.InferencePayload{
		Prompt:      testutil.TestPrompt,
		Model:       "llama",
		InputLength: 100,
		MaxTokens:   testutil.TestMaxTokens,
		StartedAt:   1000,
	}

	receipt, mempool, err := client.ChallengeReceipt(ctx, 1, payload, []types.Diff{diff})
	require.NoError(t, err)
	require.NotEmpty(t, receipt, "challenge must return the executor receipt")
	require.NotEmpty(t, mempool, "client must return executor mempool from challenge response")

	var got *types.MsgConfirmStart
	for _, tx := range mempool {
		if cs := tx.GetConfirmStart(); cs != nil && cs.InferenceId == 1 {
			got = cs
			break
		}
	}
	require.NotNil(t, got, "returned mempool must include MsgConfirmStart")
	require.Equal(t, receipt, got.ExecutorSig)
}

func TestHTTPClient_VerifyTimeout_ReturnsRecoveryMempool(t *testing.T) {
	for _, header := range []bool{false, true} {
		name := "legacy"
		if header {
			name = "header"
		}
		t.Run(name, func(t *testing.T) {
			testVerifyTimeoutReturnsRecoveryMempool(t, header)
		})
	}
}

func testVerifyTimeoutReturnsRecoveryMempool(t *testing.T, header bool) {
	client, _, userSigner, _, h, hostSigner := setupClientTestEnvClock(t, header)
	ctx := context.Background()

	h.AddTx(&types.DevshardTx{Tx: &types.DevshardTx_ConfirmStart{ConfirmStart: &types.MsgConfirmStart{
		InferenceId: 99,
		ExecutorSig: []byte("other"),
	}}})

	refusal := testutil.DefaultConfig(1).RefusalTimeout
	startAt := int64(1_000_000)
	dueAt := startAt + int64(refusal)*1000
	heartbeat := &types.DevshardTx{Tx: &types.DevshardTx_Heartbeat{Heartbeat: &types.MsgHeartbeat{SlotsNum: 1, Reason: "quiet_session"}}}
	ack := func(ref, height uint64, hash []byte, timeMs int64) *types.DevshardTx {
		msg := &types.MsgHeightAck{RefNonce: ref, SlotId: 0, ObservedHeight: height, ObservedBlockHash: hash,
			ObservedTimeMs: timeMs, SyncState: types.SyncState_SYNCED, PeerSeen: []byte{0x01}}
		require.NoError(t, heightsync.SignAck(hostSigner, msg))
		return &types.DevshardTx{Tx: &types.DevshardTx_HeightAck{HeightAck: msg}}
	}
	start := testutil.StartTx(3)
	start.GetStartInference().StartedAt = 1000
	start.GetStartInference().ObservedHeight = 100
	start.GetStartInference().ObservedBlockHash = []byte{0x01}
	start.GetStartInference().ObservedTimeMs = startAt
	diffs := []types.Diff{
		testutil.SignDiff(t, userSigner, "escrow-1", 1, []*types.DevshardTx{heartbeat}),
		testutil.SignDiff(t, userSigner, "escrow-1", 2, []*types.DevshardTx{ack(1, 100, []byte{0x01}, startAt)}),
		testutil.SignDiff(t, userSigner, "escrow-1", 3, []*types.DevshardTx{start}),
		testutil.SignDiff(t, userSigner, "escrow-1", 4, []*types.DevshardTx{heartbeat}),
		testutil.SignDiff(t, userSigner, "escrow-1", 5, []*types.DevshardTx{ack(4, 100+uint64(refusal), []byte{0x02}, dueAt)}),
	}
	payload := &host.InferencePayload{
		Prompt:      testutil.TestPrompt,
		Model:       "llama",
		InputLength: 100,
		MaxTokens:   testutil.TestMaxTokens,
		StartedAt:   1000,
	}

	accept, _, _, mempool, _, err := client.VerifyTimeout(ctx, 3, types.TimeoutReason_TIMEOUT_REASON_REFUSED, payload, diffs, host.TimeoutArtifacts{})
	require.NoError(t, err)
	require.False(t, accept, "alive executor must reject the refused timeout")
	require.NotEmpty(t, mempool, "reject must return recovery mempool")

	var got *types.MsgConfirmStart
	for _, tx := range mempool {
		if cs := tx.GetConfirmStart(); cs != nil && cs.InferenceId == 3 {
			got = cs
			break
		}
	}
	require.NotNil(t, got, "verify-timeout mempool must include MsgConfirmStart")
	require.Equal(t, uint64(100), got.ObservedHeight, "the receipt carries the floor as of its inference")
	requireRecoveryOnlyFor(t, mempool, 3)
}

func TestHTTPClient_VerifyTimeout_ExecutionOmitsPrompt(t *testing.T) {
	user := testutil.MustGenerateKey(t)
	prompt := []byte(`{"messages":[{"role":"user","content":"execution-timeout-prompt-must-stay-off-the-wire"}]}`)
	payload := &host.InferencePayload{
		Prompt:      prompt,
		Model:       "llama",
		InputLength: 100,
		MaxTokens:   testutil.TestMaxTokens,
		StartedAt:   1000,
	}
	diff := testutil.SignDiff(t, user, "escrow-1", 1, []*types.DevshardTx{testutil.StartTx(1)})
	promptB64 := base64.StdEncoding.EncodeToString(prompt)

	var body []byte
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var err error
		body, err = io.ReadAll(r.Body)
		require.NoError(t, err)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"accept":true,"voter_slot":1}`))
	}))
	t.Cleanup(ts.Close)
	client := NewHTTPClient(ts.URL, "escrow-1", user, allowRetiredHTTP(DefaultClientConfig()))

	_, _, _, _, _, err := client.VerifyTimeout(context.Background(), 1, types.TimeoutReason_TIMEOUT_REASON_EXECUTION, payload, []types.Diff{diff}, host.TimeoutArtifacts{})
	require.NoError(t, err)
	var execution VerifyTimeoutRequest
	require.NoError(t, json.Unmarshal(body, &execution))
	require.Equal(t, "execution", execution.Reason)
	require.Nil(t, execution.Payload)
	require.Len(t, execution.Diffs, 1)
	require.NotContains(t, body, []byte(promptB64))
	wire := VerifyTimeoutRequestToProto(VerifyTimeoutRequest{
		InferenceID: 1,
		Reason:      "execution",
		Payload:     timeoutVotePayload(types.TimeoutReason_TIMEOUT_REASON_EXECUTION, payload),
		Diffs:       execution.Diffs,
	})
	raw, err := proto.Marshal(wire)
	require.NoError(t, err)
	require.NotContains(t, raw, prompt)

	body = nil
	_, _, _, _, _, err = client.VerifyTimeout(context.Background(), 1, types.TimeoutReason_TIMEOUT_REASON_REFUSED, payload, []types.Diff{diff}, host.TimeoutArtifacts{})
	require.NoError(t, err)
	var refused VerifyTimeoutRequest
	require.NoError(t, json.Unmarshal(body, &refused))
	require.Equal(t, "refused", refused.Reason)
	require.NotNil(t, refused.Payload)
	require.Equal(t, prompt, refused.Payload.Prompt)
	require.Len(t, refused.Diffs, 1)
}

func TestHTTPClient_Send_ReturnsUpstreamStatusError(t *testing.T) {
	userSigner := testutil.MustGenerateKey(t)
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "bad signature", http.StatusForbidden)
	}))
	t.Cleanup(ts.Close)

	client := NewHTTPClient(ts.URL, "escrow-1", userSigner, allowRetiredHTTP(DefaultClientConfig()))
	_, err := client.Send(context.Background(), host.HostRequest{Nonce: 1}, nil, nil)
	require.Error(t, err)

	var statusErr *UpstreamStatusError
	require.True(t, errors.As(err, &statusErr))
	require.Equal(t, http.StatusForbidden, statusErr.StatusCode)
	require.Contains(t, statusErr.Path, "/sessions/escrow-1/chat/completions")
	require.Contains(t, statusErr.Body, "bad signature")
}

func TestHTTPClient_Send_CapturesDevshardErrorHeader(t *testing.T) {
	userSigner := testutil.MustGenerateKey(t)
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set(HeaderDevshardError, DevshardErrorEscrowSettled)
		http.Error(w, "escrow already settled: escrow 1", http.StatusConflict)
	}))
	t.Cleanup(ts.Close)

	client := NewHTTPClient(ts.URL, "escrow-1", userSigner, allowRetiredHTTP(DefaultClientConfig()))
	_, err := client.Send(context.Background(), host.HostRequest{Nonce: 1}, nil, nil)
	require.Error(t, err)

	var statusErr *UpstreamStatusError
	require.True(t, errors.As(err, &statusErr))
	require.Equal(t, DevshardErrorEscrowSettled, statusErr.DevshardError)
}

func TestHTTPClient_Send_NoPayloadUsesQueryTimeout(t *testing.T) {
	signer := testutil.MustGenerateKey(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(200 * time.Millisecond)
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(srv.Close)

	cfg := allowRetiredHTTP(DefaultClientConfig())
	cfg.InferenceTimeout = time.Second
	cfg.QueryTimeout = 25 * time.Millisecond
	client := NewHTTPClient(srv.URL, "escrow-1", signer, cfg)

	start := time.Now()
	_, err := client.Send(context.Background(), host.HostRequest{Nonce: 1}, nil, nil)

	require.Error(t, err)
	require.Less(t, time.Since(start), 200*time.Millisecond)
}

func TestHTTPClient_GetDiffs(t *testing.T) {
	client, _, userSigner, _, _ := setupClientTestEnv(t)
	ctx := context.Background()

	// Send an inference to create a stored diff.
	diff := testutil.SignDiff(t, userSigner, "escrow-1", 1, []*types.DevshardTx{testutil.StartTx(1)})
	_, err := client.Send(ctx, host.HostRequest{
		Diffs: []types.Diff{diff},
		Nonce: 1,
		Payload: &host.InferencePayload{
			Prompt:      testutil.TestPrompt,
			Model:       "llama",
			InputLength: 100,
			MaxTokens:   testutil.TestMaxTokens,
			StartedAt:   1000,
		},
	}, nil, nil)
	require.NoError(t, err)

	// Fetch diffs.
	pages := collectDiffPages(t, client, 1, 1)
	require.Len(t, pages, 1)
	require.Len(t, pages[0], 1)
	require.Equal(t, uint64(1), pages[0][0].Nonce)
}

// diffWindowServer serves GET /diffs for the stored nonces. A window wider
// than maxNonces gets the byte-budget 400 the real server sends.
func diffWindowServer(t *testing.T, stored func(uint64) bool, maxNonces uint64) (*HTTPClient, func() [][2]uint64) {
	t.Helper()
	var mu sync.Mutex
	var calls [][2]uint64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		from, _ := strconv.ParseUint(r.URL.Query().Get("from"), 10, 64)
		to, _ := strconv.ParseUint(r.URL.Query().Get("to"), 10, 64)
		mu.Lock()
		calls = append(calls, [2]uint64{from, to})
		mu.Unlock()
		if to < from || to-from >= uint64(storage.DiffPageMaxNonces) || to-from >= maxNonces {
			http.Error(w, storage.ErrDiffPageLimit.Error(), http.StatusBadRequest)
			return
		}
		type wire struct {
			Diff DiffJSON `json:"diff"`
		}
		out := make([]wire, 0, to-from+1)
		for nonce := from; nonce <= to; nonce++ {
			if !stored(nonce) {
				continue
			}
			txs, err := proto.Marshal(&types.DiffContent{Nonce: nonce})
			if err != nil {
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
			out = append(out, wire{Diff: DiffJSON{Nonce: nonce, Txs: txs}})
		}
		body, err := json.Marshal(out)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(body)
	}))
	t.Cleanup(srv.Close)

	cfg := DefaultClientConfig()
	cfg.RoutePrefix = ""
	client := NewHTTPClient(srv.URL, "escrow-1", testutil.MustGenerateKey(t), cfg)
	return client, func() [][2]uint64 {
		mu.Lock()
		defer mu.Unlock()
		return append([][2]uint64(nil), calls...)
	}
}

func collectDiffPages(t *testing.T, client *HTTPClient, from, to uint64) [][]types.Diff {
	t.Helper()
	var pages [][]types.Diff
	require.NoError(t, client.GetDiffPages(context.Background(), from, to, func(page []types.Diff) error {
		pages = append(pages, page)
		return nil
	}))
	return pages
}

func pageNonces(pages [][]types.Diff) [][2]uint64 {
	out := make([][2]uint64, len(pages))
	for i, page := range pages {
		out[i] = [2]uint64{page[0].Nonce, page[len(page)-1].Nonce}
	}
	return out
}

func TestHTTPClient_GetDiffPages_PagesAWideRange(t *testing.T) {
	const n = storage.DiffPageMaxNonces + 1
	client, calls := diffWindowServer(t, func(uint64) bool { return true }, storage.DiffPageMaxNonces)

	pages := collectDiffPages(t, client, 1, n)
	require.Equal(t, [][2]uint64{{1, storage.DiffPageMaxNonces}, {n, n}}, pageNonces(pages),
		"each request window reaches the caller as its own page")
	require.Equal(t, [][2]uint64{{1, storage.DiffPageMaxNonces}, {n, n}}, calls())
}

func TestHTTPClient_GetDiffPages_HalvesAShortWindowOverBudget(t *testing.T) {
	client, calls := diffWindowServer(t, func(uint64) bool { return true }, 4)

	pages := collectDiffPages(t, client, 1, 10)
	require.Equal(t, [][2]uint64{{1, 3}, {4, 7}, {8, 10}}, pageNonces(pages))
	require.Equal(t, [][2]uint64{{1, 10}, {1, 5}, {1, 3}, {4, 10}, {4, 7}, {8, 10}}, calls(),
		"a window under one nonce page still halves on the byte budget")
}

func TestHTTPClient_GetDiffPages_SkipsAnEmptyWindow(t *testing.T) {
	const tail = 2*storage.DiffPageMaxNonces + 3
	client, calls := diffWindowServer(t, func(n uint64) bool { return n <= 3 || n >= tail-1 }, storage.DiffPageMaxNonces)

	pages := collectDiffPages(t, client, 1, tail)
	require.Equal(t, [][2]uint64{{1, 3}, {tail - 1, tail}}, pageNonces(pages))
	require.Equal(t, [][2]uint64{
		{1, storage.DiffPageMaxNonces},
		{storage.DiffPageMaxNonces + 1, 2 * storage.DiffPageMaxNonces},
		{2*storage.DiffPageMaxNonces + 1, tail},
	}, calls())
}

func TestHTTPClient_GetDiffPages_CallbackErrorStopsTheWalk(t *testing.T) {
	client, calls := diffWindowServer(t, func(uint64) bool { return true }, storage.DiffPageMaxNonces)
	stop := errors.New("stop")

	err := client.GetDiffPages(context.Background(), 1, 3*storage.DiffPageMaxNonces, func([]types.Diff) error {
		return stop
	})
	require.ErrorIs(t, err, stop)
	require.Len(t, calls(), 1)
}

// rawDiffsServer answers every GET /diffs with records, whatever was asked.
func rawDiffsServer(t *testing.T, records []DiffJSON) *HTTPClient {
	t.Helper()
	type wire struct {
		Diff DiffJSON `json:"diff"`
	}
	out := make([]wire, len(records))
	for i, d := range records {
		out[i] = wire{Diff: d}
	}
	body, err := json.Marshal(out)
	require.NoError(t, err)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(body)
	}))
	t.Cleanup(srv.Close)

	cfg := DefaultClientConfig()
	cfg.RoutePrefix = ""
	return NewHTTPClient(srv.URL, "escrow-1", testutil.MustGenerateKey(t), cfg)
}

func requireNoDiffPage(t *testing.T, client *HTTPClient, target error) {
	t.Helper()
	err := client.GetDiffPages(context.Background(), 1, storage.DiffPageMaxNonces, func([]types.Diff) error {
		t.Fatal("a page that breaks the page rule must not reach the caller")
		return nil
	})
	require.ErrorIs(t, err, target)
}

func TestHTTPClient_GetDiffPages_RejectsMoreRecordsThanOnePage(t *testing.T) {
	records := make([]DiffJSON, storage.DiffPageMaxNonces+1)
	for i := range records {
		records[i] = DiffJSON{Nonce: uint64(i + 1)}
	}
	requireNoDiffPage(t, rawDiffsServer(t, records), ErrDiffPageOversized)
}

func TestHTTPClient_GetDiffPages_RejectsAMultiRecordPageOverTheByteBudget(t *testing.T) {
	half := make([]byte, storage.DiffPageMaxBytes/2+diffWireNonceBytes+1)
	records := []DiffJSON{{Nonce: 1, Txs: half}, {Nonce: 2, Txs: half}}
	requireNoDiffPage(t, rawDiffsServer(t, records), ErrDiffPageOversized)
}

func TestHTTPClient_GetDiffPages_RejectsABodyOverOnePage(t *testing.T) {
	records := []DiffJSON{{Nonce: 1, Txs: make([]byte, maxDiffPageBodyBytes)}}
	requireNoDiffPage(t, rawDiffsServer(t, records), ErrResponseBodyTooLarge)
}

func TestHTTPClient_GetDiffPages_AcceptsAPageAtTheByteBudget(t *testing.T) {
	promptTx := func(n int) []*types.DevshardTx {
		return []*types.DevshardTx{{Tx: &types.DevshardTx_StartInference{StartInference: &types.MsgStartInference{
			InferenceId: 1,
			PromptHash:  make([]byte, n),
		}}}}
	}
	half := storage.DiffPageMaxBytes / 2
	overhead := proto.Size(&types.DiffContent{Txs: promptTx(half)}) - half
	txs := promptTx(half - overhead)
	require.Equal(t, half, proto.Size(&types.DiffContent{Txs: txs}), "stored txs_proto as DiffSizes measures it")

	const base = uint64(1) << 62
	var records []DiffJSON
	for nonce := base; nonce <= base+1; nonce++ {
		dj, err := DiffToJSON(types.Diff{Nonce: nonce, Txs: txs})
		require.NoError(t, err)
		records = append(records, dj)
	}
	require.Greater(t, len(records[0].Txs)+len(records[1].Txs), storage.DiffPageMaxBytes,
		"the wire txs carry the nonce on top of the stored bytes")

	pages := collectDiffPages(t, rawDiffsServer(t, records), base, base+1)
	require.Equal(t, [][2]uint64{{base, base + 1}}, pageNonces(pages))
}

func TestHTTPClient_GetDiffPages_AcceptsASingleDiffOverTheByteBudget(t *testing.T) {
	txs := []*types.DevshardTx{{Tx: &types.DevshardTx_StartInference{StartInference: &types.MsgStartInference{
		InferenceId: 1,
		PromptHash:  make([]byte, storage.DiffPageMaxBytes+1),
	}}}}
	dj, err := DiffToJSON(types.Diff{Nonce: 1, Txs: txs})
	require.NoError(t, err)
	require.Greater(t, len(dj.Txs), storage.DiffPageMaxBytes)

	pages := collectDiffPages(t, rawDiffsServer(t, []DiffJSON{dj}), 1, 1)
	require.Len(t, pages, 1)
	require.Len(t, pages[0], 1, "a diff larger than the byte budget is a page by itself")
	require.Equal(t, uint64(1), pages[0][0].Nonce)
}

func TestHTTPClient_GetMempool(t *testing.T) {
	client, _, userSigner, _, _ := setupClientTestEnv(t)
	ctx := context.Background()

	// Send an inference to populate mempool with MsgFinishInference.
	diff := testutil.SignDiff(t, userSigner, "escrow-1", 1, []*types.DevshardTx{testutil.StartTx(1)})
	_, err := client.Send(ctx, host.HostRequest{
		Diffs: []types.Diff{diff},
		Nonce: 1,
		Payload: &host.InferencePayload{
			Prompt:      testutil.TestPrompt,
			Model:       "llama",
			InputLength: 100,
			MaxTokens:   testutil.TestMaxTokens,
			StartedAt:   1000,
		},
	}, nil, nil)
	require.NoError(t, err)

	// Fetch mempool.
	txs, err := client.GetMempool(ctx)
	require.NoError(t, err)
	require.NotEmpty(t, txs)
}

func TestHTTPClientGetMempoolPaginates(t *testing.T) {
	client, _, _, _, h := setupClientTestEnv(t)
	want := make([]uint64, types.MaxTxListSize+1)
	for i := range want {
		want[i] = uint64(i + 1)
		h.HostMempool().AddTx(&types.DevshardTx{Tx: &types.DevshardTx_FinishInference{
			FinishInference: &types.MsgFinishInference{InferenceId: want[i]},
		}})
	}
	got, err := client.GetMempool(context.Background())
	require.NoError(t, err)
	gotIDs := make([]uint64, len(got))
	for i, tx := range got {
		gotIDs[i] = tx.GetFinishInference().GetInferenceId()
	}
	require.ElementsMatch(t, want, gotIDs)
}

func TestParseSSE_PartialResult(t *testing.T) {
	// Simulate a server that sends devshard_receipt then closes the connection.
	// parseSSEResponse should return the partial result with receipt alongside the error.
	client := &HTTPClient{config: allowRetiredHTTP(DefaultClientConfig())}

	sseData := "data: {\"devshard_receipt\":{\"state_sig\":\"c2ln\",\"state_hash\":\"aGFzaA==\",\"nonce\":1,\"receipt\":\"cmVjZWlwdA==\",\"confirmed_at\":1000}}\n\n"
	// Use a reader that returns the data then an error (simulating connection drop).
	r := &truncatedReader{data: []byte(sseData)}

	result, err := client.parseSSEResponse(context.Background(), 0, r, nil, nil)
	require.Error(t, err, "should return error from broken stream")
	require.NotNil(t, result, "should return partial result")
	require.Equal(t, uint64(1), result.Nonce)
	require.NotNil(t, result.Receipt, "receipt should be extracted from partial stream")
	require.Equal(t, int64(1000), result.ConfirmedAt)
}

// truncatedReader returns data and then io.ErrUnexpectedEOF.
type truncatedReader struct {
	data []byte
	pos  int
	done bool
}

func (r *truncatedReader) Read(p []byte) (int, error) {
	if r.done {
		return 0, io.ErrUnexpectedEOF
	}
	if r.pos >= len(r.data) {
		r.done = true
		return 0, io.ErrUnexpectedEOF
	}
	n := copy(p, r.data[r.pos:])
	r.pos += n
	return n, nil
}

func TestHTTPClient_Send_SSE(t *testing.T) {
	client, _, userSigner, _, _ := setupClientTestEnv(t)
	ctx := context.Background()

	var streamLines []string
	streamSink := lineCollector(func(line string) {
		streamLines = append(streamLines, line)
	})

	diff := testutil.SignDiff(t, userSigner, "escrow-1", 1, []*types.DevshardTx{testutil.StartTx(1)})
	resp, err := client.Send(ctx, host.HostRequest{
		Diffs: []types.Diff{diff},
		Nonce: 1,
		Payload: &host.InferencePayload{
			Prompt:      testutil.TestPrompt,
			Model:       "llama",
			InputLength: 100,
			MaxTokens:   testutil.TestMaxTokens,
			StartedAt:   1000,
		},
	}, streamSink, nil)
	require.NoError(t, err)
	require.Equal(t, uint64(1), resp.Nonce)
	require.NotNil(t, resp.StateSig)
	require.NotNil(t, resp.Receipt)
	require.NotEmpty(t, resp.Mempool)

	// StreamCallback should have received inference data lines.
	require.NotEmpty(t, streamLines, "stream callback should receive inference data")

	// Verify mempool contains MsgFinishInference.
	var hasFinish bool
	for _, tx := range resp.Mempool {
		if tx.GetFinishInference() != nil {
			hasFinish = true
		}
	}
	require.True(t, hasFinish, "mempool should contain MsgFinishInference")
}

type stubAdmissionController struct {
	calls    []string
	observed []string
	err      error
}

func (s *stubAdmissionController) AllowRequest(participantKey, path string) error {
	s.calls = append(s.calls, participantKey+":"+path)
	return s.err
}

func (s *stubAdmissionController) ObserveResult(participantKey, path string, statusCode int) {
	s.observed = append(s.observed, fmt.Sprintf("%s:%s:%d", participantKey, path, statusCode))
}

func (s *stubAdmissionController) ObserveTransportFailure(participantKey, path string, err error) {
	s.observed = append(s.observed, fmt.Sprintf("%s:%s:transport", participantKey, path))
}

func TestHTTPClient_Send_UsesAdmissionController(t *testing.T) {
	client, _, userSigner, _, _ := setupClientTestEnv(t)
	ctx := context.Background()
	admission := &stubAdmissionController{err: fmt.Errorf("participant request budget exhausted")}
	client.config.ParticipantKey = "shared-host"
	client.config.Admission = admission

	diff := testutil.SignDiff(t, userSigner, "escrow-1", 1, []*types.DevshardTx{testutil.StartTx(1)})
	_, err := client.Send(ctx, host.HostRequest{
		Diffs: []types.Diff{diff},
		Nonce: 1,
		Payload: &host.InferencePayload{
			Prompt:      testutil.TestPrompt,
			Model:       "llama",
			InputLength: 100,
			MaxTokens:   testutil.TestMaxTokens,
			StartedAt:   1000,
		},
	}, nil, nil)
	require.ErrorContains(t, err, "participant request budget exhausted")
	require.Len(t, admission.calls, 1)
	require.Contains(t, admission.calls[0], "shared-host")
	require.Contains(t, admission.calls[0], "/sessions/escrow-1/chat/completions")
}

func TestHTTPClient_Send_ObservesUpstream503(t *testing.T) {
	signer := testutil.MustGenerateKey(t)
	admission := &stubAdmissionController{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = w.Write([]byte("nginx limit"))
	}))
	t.Cleanup(server.Close)

	client := NewHTTPClient(server.URL, "escrow-1", signer, ClientConfig{
		AllowRetiredHTTPSession: true,
		InferenceTimeout:        DefaultClientConfig().InferenceTimeout,
		GossipTimeout:           DefaultClientConfig().GossipTimeout,
		VerifyTimeout:           DefaultClientConfig().VerifyTimeout,
		QueryTimeout:            DefaultClientConfig().QueryTimeout,
		ParticipantKey:          "shared-host",
		Admission:               admission,
	})

	_, err := client.Send(context.Background(), host.HostRequest{
		Nonce: 1,
		Payload: &host.InferencePayload{
			Prompt:      testutil.TestPrompt,
			Model:       "llama",
			InputLength: 100,
			MaxTokens:   testutil.TestMaxTokens,
			StartedAt:   1000,
		},
	}, nil, nil)
	require.Error(t, err)
	var upstreamErr *UpstreamStatusError
	require.ErrorAs(t, err, &upstreamErr)
	require.Equal(t, http.StatusServiceUnavailable, upstreamErr.StatusCode)
	require.Len(t, admission.observed, 1)
	require.Contains(t, admission.observed[0], "shared-host")
	require.Contains(t, admission.observed[0], ":503")
}

type lineCollector func(line string)

func (c lineCollector) Write(p []byte) (int, error) {
	c(string(p))
	return len(p), nil
}

const receiptOnlySSE = "data: {\"devshard_receipt\":{\"state_sig\":\"c2ln\",\"state_hash\":\"aGFzaA==\",\"nonce\":1,\"receipt\":\"cmVjZWlwdA==\",\"confirmed_at\":1000}}\n\n"

const engineCoreErrorSSE = "data: {\"error\":{\"code\":500,\"message\":\"EngineCore encountered an issue\",\"type\":\"InternalServerError\"},\"id\":\"devshard-1-1\"}\n\n"

func sseMetaWithFinish(t *testing.T, inferenceID uint64) string {
	t.Helper()
	tx := &types.DevshardTx{Tx: &types.DevshardTx_FinishInference{FinishInference: &types.MsgFinishInference{ServedHash: testutil.TestServedHash, InferenceId: inferenceID}}}
	b, err := DevshardTxsToBytes([]*types.DevshardTx{tx})
	require.NoError(t, err)
	raw, err := json.Marshal(map[string]any{"devshard_meta": DevshardMetaEvent{Mempool: b}})
	require.NoError(t, err)
	return "data: " + string(raw) + "\n\n"
}

type failAllWrites struct{ err error }

func (w failAllWrites) Write([]byte) (int, error) { return 0, w.err }

func TestParseSSE_ReadsMetaAfterErrorAndDone(t *testing.T) {
	// Host order is receipt, OpenAI error envelope, [DONE], then
	// devshard_meta with MsgFinishInference. The reader must not stop at
	// [DONE] or a stream-write error: Finish is the signed miss artifact.
	client := &HTTPClient{config: allowRetiredHTTP(DefaultClientConfig())}
	body := receiptOnlySSE + engineCoreErrorSSE + "data: [DONE]\n\n" + sseMetaWithFinish(t, 1)

	result, err := client.parseSSEResponse(context.Background(), 0, strings.NewReader(body), failAllWrites{err: errors.New("client gone")}, nil)
	require.NoError(t, err)
	require.NotNil(t, result)
	require.NotNil(t, result.Receipt)
	require.True(t, userHasFinish(result.Mempool, 1), "devshard_meta after [DONE] must populate Finish")
}

func TestParseSSE_ErrorDoneEOFWithoutMetaHasNoFinish(t *testing.T) {
	// Stream ended after the error envelope with no meta. There is no signed
	// artifact; the gateway must not treat this as an error-miss.
	client := &HTTPClient{config: allowRetiredHTTP(DefaultClientConfig())}
	body := receiptOnlySSE + engineCoreErrorSSE + "data: [DONE]\n\n"

	result, err := client.parseSSEResponse(context.Background(), 0, strings.NewReader(body), nil, nil)
	require.NoError(t, err)
	require.NotNil(t, result)
	require.NotNil(t, result.Receipt)
	require.False(t, userHasFinish(result.Mempool, 1))
	require.Empty(t, result.Mempool)
}

func TestParseSSE_CancelledContextKeepsMetaTail(t *testing.T) {
	// If the attempt context is cancelled as the body closes, a complete
	// devshard_meta tail is still a successful response. Dropping it would
	// lose MsgFinishInference and produce no_finish_tx votes.
	client := &HTTPClient{config: allowRetiredHTTP(DefaultClientConfig())}
	body := receiptOnlySSE + engineCoreErrorSSE + "data: [DONE]\n\n" + sseMetaWithFinish(t, 1)

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	result, err := client.parseSSEResponse(ctx, 0, strings.NewReader(body), nil, nil)
	require.NoError(t, err)
	require.True(t, userHasFinish(result.Mempool, 1))
}

func userHasFinish(txs []*types.DevshardTx, nonce uint64) bool {
	for _, tx := range txs {
		if tx == nil {
			continue
		}
		if fi := tx.GetFinishInference(); fi != nil && fi.InferenceId == nonce {
			return true
		}
	}
	return false
}

func TestParseSSE_CancelledContextReportsCancellation(t *testing.T) {
	// A cancelled attempt (client disconnect, race resolved, drain) can see the
	// peer close with a clean EOF after the receipt already arrived. The receipt
	// sets the terminator, so without a context check this would read as a
	// successful empty response and be scored against the host. It must instead
	// surface as the cancellation it is.
	client := &HTTPClient{config: allowRetiredHTTP(DefaultClientConfig())}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	result, err := client.parseSSEResponse(ctx, 0, strings.NewReader(receiptOnlySSE), nil, nil)
	require.Error(t, err)
	require.ErrorIs(t, err, context.Canceled)
	require.NotNil(t, result)
	require.NotNil(t, result.Receipt, "receipt should still be extracted from the partial stream")
}

func TestParseSSE_ReceiptThenCleanEOFSucceeds(t *testing.T) {
	// Without cancellation, a receipt-terminated stream that closes cleanly is a
	// successful completion, even when it carried no content. This guards against
	// the context check regressing the normal empty-but-complete path.
	client := &HTTPClient{config: allowRetiredHTTP(DefaultClientConfig())}

	result, err := client.parseSSEResponse(context.Background(), 0, strings.NewReader(receiptOnlySSE), nil, nil)
	require.NoError(t, err)
	require.NotNil(t, result)
	require.Equal(t, uint64(1), result.Nonce)
	require.NotNil(t, result.Receipt)
}

type sseErrorLog struct {
	errs []string
}

func (l *sseErrorLog) Info(string, ...any)  {}
func (l *sseErrorLog) Warn(string, ...any)  {}
func (l *sseErrorLog) Debug(string, ...any) {}
func (l *sseErrorLog) Error(msg string, _ ...any) {
	l.errs = append(l.errs, msg)
}

func TestParseSSE_ContentWithoutDoneLogsButDoesNotMiss(t *testing.T) {
	client := &HTTPClient{config: allowRetiredHTTP(DefaultClientConfig())}
	body := receiptOnlySSE + "data: {\"choices\":[{\"delta\":{\"content\":\"hi\"}}]}\n\n"
	log := &sseErrorLog{}
	logging.SetLogger(log)
	t.Cleanup(func() { logging.SetLogger(logging.NewSlogAdapter()) })

	result, err := client.parseSSEResponse(context.Background(), 0, strings.NewReader(body), nil, nil)

	require.NoError(t, err)
	require.NotNil(t, result)
	require.Equal(t, uint64(1), result.Nonce)
	require.Contains(t, log.errs, "sse_content_without_done")

	log.errs = nil
	withDone := body + "data: [DONE]\n\n"
	result, err = client.parseSSEResponse(context.Background(), 0, strings.NewReader(withDone), nil, nil)
	require.NoError(t, err)
	require.NotNil(t, result.Receipt)
	require.NotContains(t, log.errs, "sse_content_without_done")
}

func TestObserveTransportFailure_IgnoresContextCancellation(t *testing.T) {
	admission := &stubAdmissionController{}
	client := &HTTPClient{config: allowRetiredHTTP(DefaultClientConfig())}
	client.config.ParticipantKey = "shared-host"
	client.config.Admission = admission

	const path = "/sessions/escrow-1/chat/completions"

	// Our own cancellation must never quarantine the host, whether it arrives
	// bare or wrapped.
	client.observeTransportFailure(path, context.Canceled)
	client.observeTransportFailure(path, fmt.Errorf("POST %s: %w", path, context.Canceled))
	require.Empty(t, admission.observed, "cancellation must not be reported as a transport failure")

	// A genuine transport error is still reported.
	client.observeTransportFailure(path, errors.New("connection refused"))
	require.Len(t, admission.observed, 1)
	require.Contains(t, admission.observed[0], "shared-host")
	require.Contains(t, admission.observed[0], "transport")
}

// endlessReader serves the same byte forever and records how much it handed out,
// standing in for a host that opens `data: ` and never sends a newline.
type endlessReader struct {
	fill   byte
	served int
}

func (r *endlessReader) Read(p []byte) (int, error) {
	for i := range p {
		p[i] = r.fill
	}
	r.served += len(p)
	return len(p), nil
}

func TestMaxSSEEventBytes_DefaultsToHardCap(t *testing.T) {
	client := &HTTPClient{config: allowRetiredHTTP(DefaultClientConfig())}
	require.Equal(t, DefaultMaxSSEEventBytes, client.maxSSEEventBytes())
	require.Equal(t, MaxJSONResponseBytes, DefaultMaxSSEEventBytes, "a host that does not stream sends its whole response as one event")

	client.config.MaxSSEEventBytes = 4096
	require.Equal(t, 4096, client.maxSSEEventBytes())
}

func TestMaxSSEEventBytes_DefaultCapIsSixteenMebibytes(t *testing.T) {
	require.Equal(t, 16<<20, DefaultMaxSSEEventBytes)
}

func TestParseSSE_OversizeEventAbortsNearTheLimit(t *testing.T) {
	// A selected executor can answer 200 + text/event-stream, start a data line
	// and then stream forever without a newline, [DONE] or a receipt. The read
	// must abort at the cap instead of growing for the whole inference deadline.
	client := &HTTPClient{config: allowRetiredHTTP(DefaultClientConfig())}
	client.config.MaxSSEEventBytes = 128 << 10

	endless := &endlessReader{fill: 'x'}
	result, err := client.parseSSEResponse(context.Background(), 0,
		newInfiniteDataLineReader(endless), nil, nil)

	require.ErrorIs(t, err, ErrSSEEventTooLarge)
	require.NotNil(t, result)
	require.Less(t, endless.served, client.config.MaxSSEEventBytes+2*sseReaderBufferSize,
		"oversize must abort near the limit, not after buffering the attacker's whole payload")
}

func TestParseSSE_OversizeAfterReceiptStillFailsTheSend(t *testing.T) {
	// No silent success: a valid receipt earlier in the stream must not turn an
	// oversize event into a completed attempt.
	client := &HTTPClient{config: allowRetiredHTTP(DefaultClientConfig())}
	client.config.MaxSSEEventBytes = 32 << 10

	endless := &endlessReader{fill: 'z'}
	r := io.MultiReader(strings.NewReader(receiptOnlySSE), newInfiniteDataLineReader(endless))

	result, err := client.parseSSEResponse(context.Background(), 0, r, nil, nil)
	require.ErrorIs(t, err, ErrSSEEventTooLarge)
	require.NotNil(t, result)
	require.NotNil(t, result.Receipt, "receipt observed before the oversize event is still reported")
}

func TestParseSSE_EventAtTheLimitStillParses(t *testing.T) {
	// The cap must not clip legitimate traffic: an event sized exactly at the
	// limit is forwarded whole (spanning many bufio buffer refills) and the
	// terminator after it is still seen.
	client := &HTTPClient{config: allowRetiredHTTP(DefaultClientConfig())}

	const prefix = `data: {"choices":[{"delta":{"content":"`
	const suffix = `"}}]}`
	padding := strings.Repeat("y", DefaultMaxSSEEventBytes-len(prefix)-len(suffix)-1)
	event := prefix + padding + suffix + "\n"
	require.Len(t, event, DefaultMaxSSEEventBytes)

	var forwarded []string
	sink := lineCollector(func(line string) {
		forwarded = append(forwarded, line)
	})

	result, err := client.parseSSEResponse(context.Background(), 0,
		strings.NewReader(event+"\n"+receiptOnlySSE), sink, nil)

	require.NoError(t, err)
	require.NotNil(t, result)
	require.Equal(t, uint64(1), result.Nonce)
	require.NotNil(t, result.Receipt)
	require.NotEmpty(t, forwarded)
	require.Contains(t, forwarded[0], padding, "the near-limit event must not be truncated")
}

func TestParseSSE_RealisticLogprobChunkStaysWellUnderTheCap(t *testing.T) {
	// Forced logprobs + top_logprobs: 5 + return_token_ids is the widest chunk
	// shape the gateway asks for; lock in that it has ample headroom under the
	// cap so the DoS guard never fires on legitimate traffic.
	var top []string
	for i := 0; i < 5; i++ {
		top = append(top, fmt.Sprintf(`{"token":"candidate_%d","logprob":-%d.2345678901234,"bytes":[99,97,110,100,105,100,97,116,101]}`, i, i+1))
	}
	chunk := fmt.Sprintf(`data: {"id":"chatcmpl-%s","object":"chat.completion.chunk","created":1730000000,"model":"Qwen/Qwen3-235B-A22B-Instruct-2507-FP8","choices":[{"index":0,"delta":{"content":"candidate_0"},"logprobs":{"content":[{"token":"candidate_0","logprob":-0.1234567890123,"bytes":[99,97,110,100,105,100,97,116,101],"top_logprobs":[%s]}]},"finish_reason":null,"token_ids":[151644,872,198,3838,374]}]}`+"\n",
		strings.Repeat("a", 29), strings.Join(top, ","))

	require.Less(t, len(chunk), DefaultMaxSSEEventBytes/4,
		"a real widest-shape chunk must sit far below the event cap")

	client := &HTTPClient{config: allowRetiredHTTP(DefaultClientConfig())}
	var forwarded []string
	sink := lineCollector(func(line string) {
		forwarded = append(forwarded, line)
	})

	result, err := client.parseSSEResponse(context.Background(), 0,
		strings.NewReader(chunk+"\n"+receiptOnlySSE), sink, nil)

	require.NoError(t, err)
	require.NotNil(t, result.Receipt)
	require.Len(t, forwarded, 1)
	require.Contains(t, forwarded[0], "top_logprobs")
}

func TestParseSSE_WholeResponseWithLogprobsParsesAsOneEvent(t *testing.T) {
	const entry = `{"token":"tok","logprob":-0.1234567890123,"bytes":[116,111,107],"top_logprobs":[{"token":"tok","logprob":-1.2345678901234,"bytes":[116,111,107]},{"token":"tok","logprob":-1.2345678901234,"bytes":[116,111,107]},{"token":"tok","logprob":-1.2345678901234,"bytes":[116,111,107]},{"token":"tok","logprob":-1.2345678901234,"bytes":[116,111,107]},{"token":"tok","logprob":-1.2345678901234,"bytes":[116,111,107]}]}`
	logprobEntries := strings.TrimSuffix(strings.Repeat(entry+",", 4096), ",")
	response := `{"id":"chatcmpl-1","object":"chat.completion","choices":[{"index":0,"message":{"role":"assistant","content":"answer"},"logprobs":{"content":[` + logprobEntries + `]},"finish_reason":"stop"}]}`
	require.Greater(t, len(response), 1<<20, "the response must be larger than the old 1 MiB cap")
	client := &HTTPClient{config: DefaultClientConfig()}
	var forwarded []string
	sink := lineCollector(func(line string) {
		forwarded = append(forwarded, line)
	})

	result, err := client.parseSSEResponse(context.Background(), 0,
		strings.NewReader("data: "+response+"\n\n"+receiptOnlySSE), sink, nil)

	require.NoError(t, err, "a whole response with forced logprobs was rejected as an oversize event")
	require.NotNil(t, result.Receipt)
	require.Len(t, forwarded, 1)
	require.Contains(t, forwarded[0], `"finish_reason":"stop"`, "the response line was not forwarded whole")
}

func TestReadBoundedResponseBody_RejectsOversizeInsteadOfTruncating(t *testing.T) {
	// The legacy non-stream JSON path is the way around the SSE event cap: a host
	// answering application/json can stream forever into one ReadAll.
	endless := &endlessReader{fill: 'q'}
	body, err := readBoundedResponseBody(endless, 4096)
	require.ErrorIs(t, err, ErrResponseBodyTooLarge)
	require.Nil(t, body)

	legal := strings.Repeat("j", 4096)
	body, err = readBoundedResponseBody(strings.NewReader(legal), 4096)
	require.NoError(t, err)
	require.Equal(t, legal, string(body))
}

func TestHTTPClient_DoesNotFollowRedirect(t *testing.T) {
	var hitDest atomic.Bool
	dest := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		hitDest.Store(true)
	}))
	t.Cleanup(dest.Close)
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, dest.URL+"/stolen", http.StatusFound)
	}))
	t.Cleanup(origin.Close)

	c := NewHTTPClient(origin.URL, "escrow-1", testutil.MustGenerateKey(t))
	resp, err := c.http.Get(origin.URL + "/")
	require.NoError(t, err)
	t.Cleanup(func() { _ = resp.Body.Close() })
	require.Equal(t, http.StatusFound, resp.StatusCode)
	require.False(t, hitDest.Load(), "session/signature headers must not follow a 302")
}

func TestClassifiersReadConnectApplicationStatus(t *testing.T) {
	notFound := connect.NewError(connect.CodeFailedPrecondition, errors.New("escrow is not open on this host"))
	notFound.Meta().Set(HeaderDevshardError, DevshardErrorEscrowNotFound)
	require.True(t, IsUpstreamEscrowNotFound(fmt.Errorf("chat: %w", notFound)))

	settled := connect.NewError(connect.CodeFailedPrecondition, errors.New("escrow settled"))
	settled.Meta().Set(HeaderDevshardError, DevshardErrorEscrowSettled)
	require.False(t, IsUpstreamEscrowNotFound(settled))

	missing := connect.NewError(connect.CodeNotFound, errors.New("session not found"))
	require.True(t, IsSessionNotFound(fmt.Errorf("diffs: %w", missing)))
	require.False(t, IsSessionNotFound(connect.NewError(connect.CodeNotFound, errors.New("unknown turn"))))

	open := connect.NewError(connect.CodeFailedPrecondition, errors.New("escrow is not open on this host"))
	require.False(t, IsUpstreamEscrowNotFound(open))
}

// newInfiniteDataLineReader opens an SSE data line that never terminates.
func newInfiniteDataLineReader(filler io.Reader) io.Reader {
	return io.MultiReader(strings.NewReader("data: "), filler)
}

// A host may answer application/json despite being asked to stream, and the gateway's force-streaming
// switch makes that the normal case rather than the legacy one. Without the acknowledgement the
// attempt looks refused: timeoutKind reads a zero receipt as a refusal, which is the wrong vote
// against a host that answered.
func TestHTTPClient_Send_JSONResponseStillDeliversTheReceipt(t *testing.T) {
	signer := testutil.MustGenerateKey(t)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		body, marshalErr := json.Marshal(InferenceResponse{Nonce: 7, Receipt: []byte("receipt-7")})
		require.NoError(t, marshalErr)
		_, _ = w.Write(body)
	}))
	t.Cleanup(server.Close)
	client := NewHTTPClient(server.URL, "escrow-1", signer, allowRetiredHTTP(DefaultClientConfig()))

	var acknowledged *host.HostResponse
	response, err := client.Send(context.Background(), host.HostRequest{Nonce: 7}, nil,
		func(partial *host.HostResponse) { acknowledged = partial })

	require.NoError(t, err)
	require.NotNil(t, acknowledged, "the JSON path never acknowledged the nonce")
	require.Equal(t, response, acknowledged, "the acknowledgement carried something other than the response")
}

func TestHTTPChallengeClientsPreserveEvidenceAlongsidePending(t *testing.T) {
	tx := &types.DevshardTx{Tx: &types.DevshardTx_ConfirmStart{ConfirmStart: &types.MsgConfirmStart{InferenceId: 7, ExecutorSig: []byte("receipt")}}}
	encoded, err := proto.Marshal(tx)
	require.NoError(t, err)
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		require.NoError(t, json.NewEncoder(w).Encode(ChallengeReceiptResponse{Receipt: []byte("receipt"), Mempool: [][]byte{encoded}, EvidencePending: true}))
	}))
	defer ts.Close()
	client := NewHTTPClient(ts.URL, "escrow-1", testutil.MustGenerateKey(t), allowRetiredHTTP(DefaultClientConfig()))
	for _, wires := range []bool{false, true} {
		var receipt []byte
		var pool []*types.DevshardTx
		var err error
		if wires {
			receipt, pool, err = client.ChallengeReceiptWires(context.Background(), 7, nil, nil, nil)
		} else {
			receipt, pool, err = client.ChallengeReceipt(context.Background(), 7, nil, nil)
		}
		require.ErrorIs(t, err, types.ErrHeaderPending)
		require.Equal(t, []byte("receipt"), receipt)
		require.Len(t, pool, 1)
		require.True(t, proto.Equal(tx, pool[0]))
	}
}
