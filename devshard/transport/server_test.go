package transport

import (
	"bufio"
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	json "github.com/goccy/go-json"
	"github.com/labstack/echo/v4"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	"devshard"
	"devshard/bridge"
	"devshard/host"
	"devshard/internal/testutil"
	"devshard/signing"
	"devshard/state"
	"devshard/storage"
	"devshard/stub"
	"devshard/types"
)

const testRoutePrefix = "/devshard/v2"

type serverTestEnv struct {
	server     *Server
	echo       *echo.Echo
	store      *storage.Memory
	userSigner *signing.Secp256k1Signer
	hostSigner *signing.Secp256k1Signer
	group      []types.SlotAssignment
	config     types.SessionConfig
	sm         *state.StateMachine
}

func (e *serverTestEnv) flooredStartTx(id uint64) *types.DevshardTx {
	tx := testutil.StartTx(id)
	h, hash, _ := e.sm.HeightSyncFloorAsOf(id)
	if h > 0 {
		tx.GetStartInference().ObservedHeight, tx.GetStartInference().ObservedBlockHash = h, hash
	}
	return tx
}

// registerServer wires srv's handlers onto g using the same auth + rate-limit
// chain as server/routes.go withSessionAuth. Kept in tests; production wiring
// uses RegisterLazySessionRoutes.
func registerServer(g *echo.Group, srv *Server) {
	withAuth := func(recordChatTerminal bool, handler echo.HandlerFunc) echo.HandlerFunc {
		return func(c echo.Context) error {
			wrapped := srv.RateLimitMiddleware(recordChatTerminal)(handler)
			return srv.AuthMiddleware(wrapped)(c)
		}
	}
	g.POST("/sessions/:id/chat/completions", withAuth(true, srv.HandleInference))
	g.POST("/sessions/:id/height-sync", withAuth(false, srv.HandleHeightSync))
	g.POST("/sessions/:id/heightsync/repair", withAuth(false, srv.HandleHeightSyncRepair))
	g.POST("/sessions/:id/verify-timeout", withAuth(false, srv.HandleVerifyTimeout))
	g.POST("/sessions/:id/verify-error-miss", withAuth(false, srv.HandleVerifyErrorMiss))
	g.POST("/sessions/:id/challenge-receipt", withAuth(false, srv.HandleChallengeReceipt))
	g.POST("/sessions/:id/gossip/nonce", withAuth(false, srv.HandleGossipNonce))
	g.POST("/sessions/:id/gossip/txs", withAuth(false, srv.HandleGossipTxs))
	g.GET("/sessions/:id/diffs", srv.HandleGetDiffs)
	g.GET("/sessions/:id/mempool", srv.HandleGetMempool)
	g.GET("/sessions/:id/signatures", srv.HandleGetSignatures)
}

func setupServerEnv(t *testing.T, opts ...ServerOption) *serverTestEnv {
	return setupServerEnvHost(t, nil, opts...)
}

func setupServerEnvHost(t *testing.T, hostOpts []host.HostOption, opts ...ServerOption) *serverTestEnv {
	return setupServerEnvEngine(t, nil, hostOpts, opts...)
}

func setupServerEnvEngine(t *testing.T, engine devshard.InferenceEngine, hostOpts []host.HostOption, opts ...ServerOption) *serverTestEnv {
	t.Helper()
	hostSigner := testutil.MustGenerateKey(t)
	userSigner := testutil.MustGenerateKey(t)
	group := testutil.MakeGroup([]*signing.Secp256k1Signer{hostSigner})
	config := testutil.DefaultConfig(1)
	verifier := signing.NewSecp256k1Verifier()

	sm, err := state.NewStateMachine("escrow-1", config, group, 100000, userSigner.Address(), verifier, testutil.MustMemoryStore(t, "escrow-1", userSigner.Address(), config, group, 100000))
	require.NoError(t, err)
	if engine == nil {
		engine = stub.NewInferenceEngine()
	}
	store := storage.NewMemory()
	require.NoError(t, store.CreateSession(storage.CreateSessionParams{
		EscrowID:       "escrow-1",
		Version:        testutil.RuntimeTestVersion,
		Config:         config,
		Group:          group,
		InitialBalance: 100000,
	}))

	allHost := []host.HostOption{host.WithGrace(100), host.WithStorage(store)}
	allHost = append(allHost, hostOpts...)
	h, err := host.NewHost(sm, hostSigner, engine, "escrow-1", group, nil, allHost...)
	require.NoError(t, err)

	srv, err := NewServer(h, store, verifier, userSigner.Address(), opts...)
	require.NoError(t, err)

	e := echo.New()
	g := e.Group("/devshard/v2")
	registerServer(g, srv)

	return &serverTestEnv{
		server:     srv,
		echo:       e,
		store:      store,
		userSigner: userSigner,
		hostSigner: hostSigner,
		group:      group,
		config:     config,
		sm:         sm,
	}
}

func TestNewServer_DefaultsRequestBodyLimit(t *testing.T) {
	env := setupServerEnv(t)
	require.Equal(t, DefaultMaxBodySize, env.server.maxBodySize)
}

func TestServer_RejectsChunkedBodyOverActualLimit(t *testing.T) {
	env := setupServerEnv(t)
	env.server.maxBodySize = 8

	body := []byte("123456789")
	ts := time.Now().Unix()
	sig, err := SignRequest(env.userSigner, "escrow-1", body, ts)
	require.NoError(t, err)

	req := httptest.NewRequest(
		http.MethodPost,
		testRoutePrefix+"/sessions/escrow-1/chat/completions",
		strings.NewReader(string(body)),
	)
	req.ContentLength = -1
	req.TransferEncoding = []string{"chunked"}
	req.Header.Set(HeaderSignature, hex.EncodeToString(sig))
	req.Header.Set(HeaderTimestamp, fmt.Sprintf("%d", ts))
	rec := httptest.NewRecorder()
	env.echo.ServeHTTP(rec, req)

	require.Equal(t, http.StatusRequestEntityTooLarge, rec.Code, rec.Body.String())
}

func (env *serverTestEnv) doPost(t *testing.T, path string, body []byte) *httptest.ResponseRecorder {
	t.Helper()

	ts := time.Now().Unix()
	sig, err := SignRequest(env.userSigner, "escrow-1", body, ts)
	require.NoError(t, err)

	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(string(body)))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(HeaderSignature, hex.EncodeToString(sig))
	req.Header.Set(HeaderTimestamp, fmt.Sprintf("%d", ts))
	rec := httptest.NewRecorder()
	env.echo.ServeHTTP(rec, req)
	return rec
}

func (env *serverTestEnv) doPostContentType(t *testing.T, path, contentType string, body []byte) *httptest.ResponseRecorder {
	t.Helper()
	ts := time.Now().Unix()
	sig, err := SignRequest(env.userSigner, "escrow-1", body, ts)
	require.NoError(t, err)
	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(string(body)))
	req.Header.Set("Content-Type", contentType)
	req.Header.Set(HeaderSignature, hex.EncodeToString(sig))
	req.Header.Set(HeaderTimestamp, fmt.Sprintf("%d", ts))
	rec := httptest.NewRecorder()
	env.echo.ServeHTTP(rec, req)
	return rec
}

func (env *serverTestEnv) doGet(t *testing.T, path string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, path, nil)
	rec := httptest.NewRecorder()
	env.echo.ServeHTTP(rec, req)
	return rec
}

func TestServer_Inference_ValidAuth(t *testing.T) {
	env := setupServerEnv(t)

	// Build a valid inference request.
	diff := testutil.SignDiff(t, env.userSigner, "escrow-1", 1, []*types.DevshardTx{testutil.StartTx(1)})
	dj, err := DiffToJSON(diff)
	require.NoError(t, err)

	ir := InferenceRequest{
		Diffs: []DiffJSON{dj},
		Nonce: 1,
		Payload: &PayloadJSON{
			Prompt:      testutil.TestPrompt,
			Model:       "llama",
			InputLength: 100,
			MaxTokens:   testutil.TestMaxTokens,
			StartedAt:   1000,
		},
	}
	body, err := json.Marshal(ir)
	require.NoError(t, err)

	rec := env.doPost(t, "/devshard/v2/sessions/escrow-1/chat/completions", body)
	require.Equal(t, http.StatusOK, rec.Code, "body: %s", rec.Body.String())
	require.Equal(t, "text/event-stream", rec.Header().Get("Content-Type"))

	// Parse SSE events.
	var receipt DevshardReceiptEvent
	var meta DevshardMetaEvent
	lines := strings.Split(rec.Body.String(), "\n")
	for _, line := range lines {
		if !strings.HasPrefix(line, "data: ") {
			continue
		}
		data := strings.TrimPrefix(line, "data: ")
		if data == "[DONE]" {
			continue
		}
		var envelope map[string]json.RawMessage
		if err := json.Unmarshal([]byte(data), &envelope); err != nil {
			continue
		}
		if raw, ok := envelope["devshard_receipt"]; ok {
			require.NoError(t, json.Unmarshal(raw, &receipt))
		}
		if raw, ok := envelope["devshard_meta"]; ok {
			require.NoError(t, json.Unmarshal(raw, &meta))
		}
	}

	require.Equal(t, uint64(1), receipt.Nonce)
	require.NotNil(t, receipt.StateSig)
	require.NotNil(t, receipt.Receipt) // single host is always executor
	require.NotEmpty(t, meta.Mempool)
}

func TestServer_ChunkedMempoolCapsTailAndSendsFinishFirst(t *testing.T) {
	env := setupServerEnv(t)
	for i := range maxSSEMempoolEntries + 1 {
		env.server.host.HostMempool().AddTx(&types.DevshardTx{Tx: &types.DevshardTx_ConfirmStart{
			ConfirmStart: &types.MsgConfirmStart{InferenceId: uint64(i + 2)},
		}})
	}

	diff := testutil.SignDiff(t, env.userSigner, "escrow-1", 1, []*types.DevshardTx{testutil.StartTx(1)})
	dj, err := DiffToJSON(diff)
	require.NoError(t, err)
	body, err := json.Marshal(InferenceRequest{
		Diffs: []DiffJSON{dj},
		Nonce: 1,
		Payload: &PayloadJSON{
			Prompt: testutil.TestPrompt, Model: "llama", InputLength: 100,
			MaxTokens: testutil.TestMaxTokens, StartedAt: 1000,
		},
	})
	require.NoError(t, err)

	server := httptest.NewServer(env.echo)
	t.Cleanup(server.Close)
	cfg := allowRetiredHTTP(DefaultClientConfig())
	cfg.RoutePrefix = testRoutePrefix
	client := NewHTTPClient(server.URL, "escrow-1", env.userSigner, cfg)
	resp, err := client.doPostRaw(t.Context(), "/sessions/escrow-1/chat/completions", body)
	require.NoError(t, err)
	defer resp.Body.Close()

	// Count the wire tail before the client can apply its own retention limit.
	var count int
	var last *DevshardMetaEvent
	lines := bufio.NewScanner(resp.Body)
	for lines.Scan() {
		const metaPrefix = `data: {"devshard_meta":`
		value, ok := strings.CutPrefix(lines.Text(), metaPrefix)
		if !ok {
			continue
		}
		meta := new(DevshardMetaEvent)
		require.NoError(t, json.Unmarshal([]byte(strings.TrimSuffix(value, "}")), meta))
		if count == 0 {
			txs, err := DevshardTxsFromBytes(meta.Mempool)
			require.NoError(t, err)
			require.NotEmpty(t, txs)
			finish := txs[0].GetFinishInference()
			require.NotNil(t, finish)
			require.EqualValues(t, 1, finish.InferenceId)
			require.NotEmpty(t, finish.ProposerSig)
		}
		count += len(meta.Mempool)
		last = meta
	}
	require.NoError(t, lines.Err())
	require.Equal(t, maxSSEMempoolEntries, count)
	require.NotNil(t, last)
	require.False(t, last.More)
}

func TestServer_Inference_NoAuth(t *testing.T) {
	env := setupServerEnv(t)

	body := []byte(`{}`)
	req := httptest.NewRequest(http.MethodPost, "/devshard/v2/sessions/escrow-1/chat/completions",
		strings.NewReader(string(body)))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	env.echo.ServeHTTP(rec, req)
	require.Equal(t, http.StatusUnauthorized, rec.Code)
}

func TestServer_Inference_NotInGroup(t *testing.T) {
	env := setupServerEnv(t)

	outsider := testutil.MustGenerateKey(t)
	body := []byte(`{}`)
	ts := time.Now().Unix()
	sig, err := SignRequest(outsider, "escrow-1", body, ts)
	require.NoError(t, err)

	req := httptest.NewRequest(http.MethodPost, "/devshard/v2/sessions/escrow-1/chat/completions",
		strings.NewReader(string(body)))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(HeaderSignature, hex.EncodeToString(sig))
	req.Header.Set(HeaderTimestamp, fmt.Sprintf("%d", ts))
	rec := httptest.NewRecorder()
	env.echo.ServeHTTP(rec, req)
	require.Equal(t, http.StatusForbidden, rec.Code)
}

func TestServer_GetDiffs(t *testing.T) {
	env := setupServerEnv(t)

	// First apply a diff via the inference endpoint.
	diff := testutil.SignDiff(t, env.userSigner, "escrow-1", 1, []*types.DevshardTx{testutil.StartTx(1)})
	dj, err := DiffToJSON(diff)
	require.NoError(t, err)
	ir := InferenceRequest{
		Diffs:   []DiffJSON{dj},
		Nonce:   1,
		Payload: &PayloadJSON{Prompt: testutil.TestPrompt, Model: "llama", InputLength: 100, MaxTokens: testutil.TestMaxTokens, StartedAt: 1000},
	}
	body, _ := json.Marshal(ir)
	rec := env.doPost(t, "/devshard/v2/sessions/escrow-1/chat/completions", body)
	require.Equal(t, http.StatusOK, rec.Code)

	// Now GET diffs.
	rec = env.doGet(t, "/devshard/v2/sessions/escrow-1/diffs?from=1&to=1")
	require.Equal(t, http.StatusOK, rec.Code)

	var diffs []json.RawMessage
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &diffs))
	require.Len(t, diffs, 1)
}

func TestServer_GetDiffs_RejectsRangeOverOnePage(t *testing.T) {
	env := setupServerEnv(t)
	const n = storage.DiffPageMaxNonces + 1
	for i := uint64(1); i <= n; i++ {
		require.NoError(t, env.store.AppendDiff("escrow-1", types.DiffRecord{
			Diff: types.Diff{Nonce: i},
		}))
	}

	rec := env.doGet(t, fmt.Sprintf("/devshard/v2/sessions/escrow-1/diffs?from=1&to=%d", n))
	require.Equal(t, http.StatusBadRequest, rec.Code)
	require.Contains(t, rec.Body.String(), fmt.Sprintf("%d", storage.DiffPageMaxNonces))
	require.Contains(t, rec.Body.String(), fmt.Sprintf("%d", storage.DiffPageMaxBytes))

	rec = env.doGet(t, fmt.Sprintf("/devshard/v2/sessions/escrow-1/diffs?from=1&to=%d", storage.DiffPageMaxNonces))
	require.Equal(t, http.StatusOK, rec.Code)
	var diffs []json.RawMessage
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &diffs))
	require.Len(t, diffs, storage.DiffPageMaxNonces)
}

func TestServer_GetDiffs_RejectsByteBudget(t *testing.T) {
	env := setupServerEnv(t)
	huge := &types.DevshardTx{Tx: &types.DevshardTx_StartInference{StartInference: &types.MsgStartInference{
		PromptHash: bytes.Repeat([]byte{0xab}, storage.DiffPageMaxBytes+1),
	}}}
	require.NoError(t, env.store.AppendDiff("escrow-1", types.DiffRecord{
		Diff: types.Diff{Nonce: 1, Txs: []*types.DevshardTx{huge}},
	}))
	require.NoError(t, env.store.AppendDiff("escrow-1", types.DiffRecord{
		Diff: types.Diff{Nonce: 2},
	}))

	rec := env.doGet(t, "/devshard/v2/sessions/escrow-1/diffs?from=1&to=2")
	require.Equal(t, http.StatusBadRequest, rec.Code)
	require.Contains(t, rec.Body.String(), fmt.Sprintf("%d", storage.DiffPageMaxNonces))
	require.Contains(t, rec.Body.String(), fmt.Sprintf("%d", storage.DiffPageMaxBytes))

	rec = env.doGet(t, "/devshard/v2/sessions/escrow-1/diffs?from=1&to=1")
	require.Equal(t, http.StatusOK, rec.Code)
	var diffs []json.RawMessage
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &diffs))
	require.Len(t, diffs, 1)
}

func TestServer_GetMempool(t *testing.T) {
	env := setupServerEnv(t)

	// Apply a diff to populate the mempool with MsgFinishInference.
	diff := testutil.SignDiff(t, env.userSigner, "escrow-1", 1, []*types.DevshardTx{testutil.StartTx(1)})
	dj, err := DiffToJSON(diff)
	require.NoError(t, err)
	ir := InferenceRequest{
		Diffs:   []DiffJSON{dj},
		Nonce:   1,
		Payload: &PayloadJSON{Prompt: testutil.TestPrompt, Model: "llama", InputLength: 100, MaxTokens: testutil.TestMaxTokens, StartedAt: 1000},
	}
	body, _ := json.Marshal(ir)
	rec := env.doPost(t, "/devshard/v2/sessions/escrow-1/chat/completions", body)
	require.Equal(t, http.StatusOK, rec.Code)

	// GET mempool.
	rec = env.doGet(t, "/devshard/v2/sessions/escrow-1/mempool")
	require.Equal(t, http.StatusOK, rec.Code)

	var result struct {
		Txs [][]byte `json:"txs"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &result))
	require.NotEmpty(t, result.Txs)
}

func TestServerMempoolPagingRequiresAuthentication(t *testing.T) {
	env := setupServerEnv(t)
	const path = "/devshard/v2/sessions/escrow-1/mempool"
	require.Equal(t, http.StatusOK, env.doGet(t, path).Code)
	require.Equal(t, http.StatusUnauthorized, env.doGet(t, path+"?after=start").Code)
	require.Empty(t, env.server.mempoolPages.snapshots)
}

func TestServer_RateLimit(t *testing.T) {
	env := setupServerEnv(t)

	// Re-create server with a tight rate limit.
	srv, err := NewServer(env.server.host, env.store,
		env.server.verifier, env.userSigner.Address(),
		WithRateLimit(RateLimitConfig{RequestsPerSecond: 1, BurstSize: 1}))
	require.NoError(t, err)

	e := echo.New()
	g := e.Group("/devshard/v2")
	registerServer(g, srv)

	body := []byte(`{}`)
	doReq := func() int {
		ts := time.Now().Unix()
		sig, _ := SignRequest(env.userSigner, "escrow-1", body, ts)
		req := httptest.NewRequest(http.MethodPost, "/devshard/v2/sessions/escrow-1/chat/completions",
			strings.NewReader(string(body)))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set(HeaderSignature, hex.EncodeToString(sig))
		req.Header.Set(HeaderTimestamp, fmt.Sprintf("%d", ts))
		rec := httptest.NewRecorder()
		e.ServeHTTP(rec, req)
		return rec.Code
	}

	// First request should pass (burst=1).
	code := doReq()
	// Could be 200 or 400 (bad inference body), but not 429.
	require.NotEqual(t, http.StatusTooManyRequests, code)

	// Second request should be rate limited.
	code = doReq()
	require.Equal(t, http.StatusTooManyRequests, code)
}

func TestHandleGossipNonce_WarmKey(t *testing.T) {
	// Set up: host signer at slot 0, warm key for slot 0.
	hostSigner := testutil.MustGenerateKey(t)
	warmSigner := testutil.MustGenerateKey(t)
	userSigner := testutil.MustGenerateKey(t)
	group := testutil.MakeGroup([]*signing.Secp256k1Signer{hostSigner})
	config := testutil.DefaultConfig(1)
	verifier := signing.NewSecp256k1Verifier()

	resolver := func(warmAddr, coldAddr string) (bool, error) {
		return warmAddr == warmSigner.Address() && coldAddr == hostSigner.Address(), nil
	}

	sm, err := state.NewStateMachine("escrow-1", config, group, 100000, userSigner.Address(), verifier, testutil.MustMemoryStore(t, "escrow-1", userSigner.Address(), config, group, 100000), state.WithWarmKeyResolver(resolver))
	require.NoError(t, err)

	// Bind the warm key in the first diff, then confirm with it.
	diff1 := testutil.SignDiff(t, userSigner, "escrow-1", 1, []*types.DevshardTx{
		testutil.WarmKeyBindTx(0, warmSigner.Address(), 1), testutil.StartTx(1),
	})
	_, err = sm.ApplyDiff(diff1)
	require.NoError(t, err)

	// inference 1 % 1 = 0, executor = slot 0.
	execSig := testutil.SignExecutorReceipt(t, warmSigner, "escrow-1", 1, testutil.TestPromptHash[:], "llama", 100, testutil.TestMaxTokens)
	confirmTx := &types.DevshardTx{Tx: &types.DevshardTx_ConfirmStart{ConfirmStart: &types.MsgConfirmStart{
		InferenceId: 1, ExecutorSig: execSig,
	}}}
	diff2 := testutil.SignDiff(t, userSigner, "escrow-1", 2, []*types.DevshardTx{confirmTx})
	_, err = sm.ApplyDiff(diff2)
	require.NoError(t, err)

	store := storage.NewMemory()
	require.NoError(t, store.CreateSession(storage.CreateSessionParams{
		EscrowID:       "escrow-1",
		Version:        testutil.RuntimeTestVersion,
		Config:         config,
		Group:          group,
		InitialBalance: 100000,
	}))

	// Rebuild SM from scratch for host (host needs nonce 0 start).
	sm2, err := state.NewStateMachine("escrow-1", config, group, 100000, userSigner.Address(), verifier, testutil.MustMemoryStore(t, "escrow-1", userSigner.Address(), config, group, 100000), state.WithWarmKeyResolver(resolver))
	require.NoError(t, err)
	engine := stub.NewInferenceEngine()
	h, err := host.NewHost(sm2, hostSigner, engine, "escrow-1", group, nil, host.WithGrace(100), host.WithStorage(store), host.WithVerifier(verifier))
	require.NoError(t, err)

	srv, err := NewServer(h, store, verifier, userSigner.Address())
	require.NoError(t, err)

	e := echo.New()
	g := e.Group("/devshard/v2")
	registerServer(g, srv)

	// Apply diffs through the host to populate storage.
	_, err = h.HandleRequest(context.Background(), host.HostRequest{Diffs: []types.Diff{diff1, diff2}})
	require.NoError(t, err)

	// Compute state root for signing.
	stateRoot, err := h.StateRoot()
	require.NoError(t, err)

	// Sign state with warm key.
	sigContent := &types.StateSignatureContent{
		StateRoot: stateRoot,
		EscrowId:  "escrow-1",
		Nonce:     2,
	}
	sigData, merr := proto.Marshal(sigContent)
	require.NoError(t, merr)
	warmStateSig, err := warmSigner.Sign(sigData)
	require.NoError(t, err)

	// Build gossip nonce request.
	nonceReq := GossipNonceRequest{
		Nonce:     2,
		StateHash: stateRoot,
		StateSig:  warmStateSig,
		SlotID:    0,
	}
	body, err := json.Marshal(nonceReq)
	require.NoError(t, err)

	// Sign the HTTP request with warm key (warm key is a group member via bridge).
	ts := time.Now().Unix()
	sig, err := SignRequest(warmSigner, "escrow-1", body, ts)
	require.NoError(t, err)

	req := httptest.NewRequest(http.MethodPost, "/devshard/v2/sessions/escrow-1/gossip/nonce", strings.NewReader(string(body)))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(HeaderSignature, hex.EncodeToString(sig))
	req.Header.Set(HeaderTimestamp, fmt.Sprintf("%d", ts))
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, req)

	require.Equal(t, http.StatusOK, rec.Code, "warm key gossip nonce should succeed, got: %s", rec.Body.String())
}

func TestServer_StreamingInference(t *testing.T) {
	env := setupServerEnv(t)

	diff := testutil.SignDiff(t, env.userSigner, "escrow-1", 1, []*types.DevshardTx{testutil.StartTx(1)})
	dj, err := DiffToJSON(diff)
	require.NoError(t, err)

	ir := InferenceRequest{
		Diffs: []DiffJSON{dj},
		Nonce: 1,
		Payload: &PayloadJSON{
			Prompt:      testutil.TestPrompt,
			Model:       "llama",
			InputLength: 100,
			MaxTokens:   testutil.TestMaxTokens,
			StartedAt:   1000,
		},
		Stream: true,
	}
	body, err := json.Marshal(ir)
	require.NoError(t, err)

	rec := env.doPost(t, "/devshard/v2/sessions/escrow-1/chat/completions", body)
	require.Equal(t, http.StatusOK, rec.Code)
	require.Equal(t, "text/event-stream", rec.Header().Get("Content-Type"))

	// Parse all SSE events.
	var hasReceipt, hasMeta, hasInferenceData bool
	lines := strings.Split(rec.Body.String(), "\n")
	for _, line := range lines {
		if !strings.HasPrefix(line, "data: ") {
			continue
		}
		data := strings.TrimPrefix(line, "data: ")
		if data == "[DONE]" {
			hasInferenceData = true
			continue
		}
		var envelope map[string]json.RawMessage
		if err := json.Unmarshal([]byte(data), &envelope); err != nil {
			continue
		}
		if _, ok := envelope["devshard_receipt"]; ok {
			hasReceipt = true
		}
		if _, ok := envelope["devshard_meta"]; ok {
			hasMeta = true
		}
		if _, ok := envelope["choices"]; ok {
			hasInferenceData = true
		}
	}
	require.True(t, hasReceipt, "should have devshard_receipt event")
	require.True(t, hasMeta, "should have devshard_meta event")
	require.True(t, hasInferenceData, "should have inference data events")
}

func (env *serverTestEnv) doPostAs(t *testing.T, path string, body []byte, signer *signing.Secp256k1Signer) *httptest.ResponseRecorder {
	t.Helper()
	ts := time.Now().Unix()
	sig, err := SignRequest(signer, "escrow-1", body, ts)
	require.NoError(t, err)
	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(string(body)))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(HeaderSignature, hex.EncodeToString(sig))
	req.Header.Set(HeaderTimestamp, fmt.Sprintf("%d", ts))
	rec := httptest.NewRecorder()
	env.echo.ServeHTTP(rec, req)
	return rec
}

func TestServer_Inference_GroupMemberRejected(t *testing.T) {
	env := setupServerEnv(t)
	body := []byte(`{}`)
	rec := env.doPostAs(t, "/devshard/v2/sessions/escrow-1/chat/completions", body, env.hostSigner)
	require.Equal(t, http.StatusForbidden, rec.Code)
}

func TestServer_VerifyTimeout_GroupMemberRejected(t *testing.T) {
	env := setupServerEnv(t)
	body := []byte(`{}`)
	rec := env.doPostAs(t, "/devshard/v2/sessions/escrow-1/verify-timeout", body, env.hostSigner)
	require.Equal(t, http.StatusForbidden, rec.Code)
}

func TestServer_VerifyTimeout_RequestsDisabled(t *testing.T) {
	hostSigner := testutil.MustGenerateKey(t)
	userSigner := testutil.MustGenerateKey(t)
	group := testutil.MakeGroup([]*signing.Secp256k1Signer{hostSigner})
	config := testutil.DefaultConfig(1)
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

	tracker := devshard.NewAvailabilityTracker(false, 100, 7)
	h, err := host.NewHost(sm, hostSigner, engine, "escrow-1", group, nil,
		host.WithGrace(100),
		host.WithStorage(store),
		host.WithAvailabilityProvider(tracker),
	)
	require.NoError(t, err)

	srv, err := NewServer(h, store, verifier, userSigner.Address())
	require.NoError(t, err)

	e := echo.New()
	g := e.Group("/devshard/v2")
	registerServer(g, srv)

	body := []byte(`{}`)
	ts := time.Now().Unix()
	sig, err := SignRequest(userSigner, "escrow-1", body, ts)
	require.NoError(t, err)

	req := httptest.NewRequest(http.MethodPost, "/devshard/v2/sessions/escrow-1/verify-timeout", strings.NewReader(string(body)))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(HeaderSignature, hex.EncodeToString(sig))
	req.Header.Set(HeaderTimestamp, fmt.Sprintf("%d", ts))
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, req)

	require.Equal(t, http.StatusServiceUnavailable, rec.Code)
	require.Equal(t, DevshardErrorRequestsDisabled, rec.Header().Get(HeaderDevshardError))
}

func TestServer_ChallengeReceipt_GroupMemberAllowed(t *testing.T) {
	env := setupServerEnv(t)
	// Group members (peer hosts) must be allowed to call ChallengeReceipt
	// during timeout verification. Empty diffs + no matching inference = 200 with empty receipt.
	body := []byte(`{"inference_id":999,"diffs":[],"payload":null}`)
	rec := env.doPostAs(t, "/devshard/v2/sessions/escrow-1/challenge-receipt", body, env.hostSigner)
	require.Equal(t, http.StatusOK, rec.Code)
}

func TestServer_ChallengeReceipt_ReturnsRecoveryMempool(t *testing.T) {
	env := setupServerEnv(t)
	diff := testutil.SignDiff(t, env.userSigner, "escrow-1", 1, []*types.DevshardTx{testutil.StartTx(1)})
	dj, err := DiffToJSON(diff)
	require.NoError(t, err)
	body, err := json.Marshal(ChallengeReceiptRequest{
		InferenceID: 1,
		Payload: &PayloadJSON{
			Prompt:      testutil.TestPrompt,
			Model:       "llama",
			InputLength: 100,
			MaxTokens:   testutil.TestMaxTokens,
			StartedAt:   1000,
		},
		Diffs: []DiffJSON{dj},
	})
	require.NoError(t, err)

	env.server.host.AddTx(&types.DevshardTx{Tx: &types.DevshardTx_ConfirmStart{ConfirmStart: &types.MsgConfirmStart{
		InferenceId: 99,
		ExecutorSig: []byte("other"),
	}}})

	rec := env.doPostAs(t, "/devshard/v2/sessions/escrow-1/challenge-receipt", body, env.hostSigner)
	require.Equal(t, http.StatusOK, rec.Code, "body: %s", rec.Body.String())

	var resp ChallengeReceiptResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
	require.NotEmpty(t, resp.Receipt, "challenge must return the executor receipt")
	require.NotEmpty(t, resp.Mempool, "challenge response must return recovery mempool txs")

	txs, err := DevshardTxsFromBytes(resp.Mempool)
	require.NoError(t, err)
	require.True(t, hasConfirmStartTx(txs, 1), "recovery mempool must include MsgConfirmStart")
	require.False(t, hasConfirmStartTx(txs, 99), "recovery mempool must not include other inferences")
	requireRecoveryOnlyFor(t, txs, 1)
}

func hasConfirmStartTx(txs []*types.DevshardTx, inferenceID uint64) bool {
	for _, tx := range txs {
		if cs := tx.GetConfirmStart(); cs != nil && cs.InferenceId == inferenceID {
			return true
		}
	}
	return false
}

func requireRecoveryOnlyFor(t *testing.T, txs []*types.DevshardTx, id uint64) {
	t.Helper()
	require.NotEmpty(t, txs)
	for _, tx := range txs {
		switch {
		case tx.GetConfirmStart() != nil:
			require.Equal(t, id, tx.GetConfirmStart().InferenceId)
		case tx.GetFinishInference() != nil:
			require.Equal(t, id, tx.GetFinishInference().InferenceId)
		default:
			t.Fatalf("unexpected recovery tx type: %T", tx.GetTx())
		}
	}
}

func TestServer_NonExecutor_SSE(t *testing.T) {
	// 3 hosts, request to non-executor.
	hostSigners := []*signing.Secp256k1Signer{testutil.MustGenerateKey(t), testutil.MustGenerateKey(t), testutil.MustGenerateKey(t)}
	userSigner := testutil.MustGenerateKey(t)
	group := testutil.MakeGroup(hostSigners)
	config := testutil.DefaultConfig(3)
	verifier := signing.NewSecp256k1Verifier()

	// Host at slot 0. Inference 1 maps to executor slot 1, so host 0 is NOT executor.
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

	h, err := host.NewHost(sm, hostSigners[0], engine, "escrow-1", group, nil, host.WithGrace(100), host.WithStorage(store))
	require.NoError(t, err)

	srv, err := NewServer(h, store, verifier, userSigner.Address())
	require.NoError(t, err)

	e := echo.New()
	g := e.Group("/devshard/v2")
	registerServer(g, srv)

	diff := testutil.SignDiff(t, userSigner, "escrow-1", 1, []*types.DevshardTx{testutil.StartTx(1)})
	dj, err := DiffToJSON(diff)
	require.NoError(t, err)
	ir := InferenceRequest{
		Diffs:   []DiffJSON{dj},
		Nonce:   1,
		Payload: &PayloadJSON{Prompt: testutil.TestPrompt, Model: "llama", InputLength: 100, MaxTokens: testutil.TestMaxTokens, StartedAt: 1000},
	}
	body, _ := json.Marshal(ir)

	ts := require.New(t)
	reqTime := time.Now().Unix()
	sig, sigErr := SignRequest(userSigner, "escrow-1", body, reqTime)
	ts.NoError(sigErr)

	req := httptest.NewRequest(http.MethodPost, "/devshard/v2/sessions/escrow-1/chat/completions", strings.NewReader(string(body)))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(HeaderSignature, hex.EncodeToString(sig))
	req.Header.Set(HeaderTimestamp, fmt.Sprintf("%d", reqTime))
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, req)

	require.Equal(t, http.StatusOK, rec.Code)
	require.Equal(t, "text/event-stream", rec.Header().Get("Content-Type"))

	// Parse events: should have receipt but no inference data (not executor).
	var receipt DevshardReceiptEvent
	var hasInferenceData bool
	lines := strings.Split(rec.Body.String(), "\n")
	for _, line := range lines {
		if !strings.HasPrefix(line, "data: ") {
			continue
		}
		data := strings.TrimPrefix(line, "data: ")
		if data == "[DONE]" {
			hasInferenceData = true
			continue
		}
		var envelope map[string]json.RawMessage
		if err := json.Unmarshal([]byte(data), &envelope); err != nil {
			continue
		}
		if raw, ok := envelope["devshard_receipt"]; ok {
			json.Unmarshal(raw, &receipt)
		}
		if _, ok := envelope["choices"]; ok {
			hasInferenceData = true
		}
	}

	require.Nil(t, receipt.Receipt, "non-executor should not have receipt")
	require.False(t, hasInferenceData, "non-executor should not have inference data")
}

// membershipBridge answers VerifyWarmKey from a script; every other bridge
// method is unused by the membership check.
type membershipBridge struct {
	bridge.MainnetBridge
	answer func(warm, cold string) (bool, error)
}

func (b membershipBridge) VerifyWarmKey(warm, cold string) (bool, error) { return b.answer(warm, cold) }

// Test flow:
//  1. Bind a warm key in the host's state and point the bridge at three answers in turn: live, ended,
//     unreachable; then ask about a key the state does not bind.
//  2. Assert membership follows the history unless the bridge has seen the grant end, and admits an unbound key
//     only when the bridge reports a live grant.
func TestIsGroupMember_WarmKeyBackstopFollowsTheBridge(t *testing.T) {
	hostSigner := testutil.MustGenerateKey(t)
	warmSigner := testutil.MustGenerateKey(t)
	userSigner := testutil.MustGenerateKey(t)
	group := testutil.MakeGroup([]*signing.Secp256k1Signer{hostSigner})
	config := testutil.DefaultConfig(1)
	verifier := signing.NewSecp256k1Verifier()
	sm, err := state.NewStateMachine("escrow-1", config, group, 100000, userSigner.Address(), verifier, testutil.MustMemoryStore(t, "escrow-1", userSigner.Address(), config, group, 100000))
	require.NoError(t, err)
	store := storage.NewMemory()
	require.NoError(t, store.CreateSession(storage.CreateSessionParams{
		EscrowID: "escrow-1", Version: testutil.RuntimeTestVersion, Config: config, Group: group, InitialBalance: 100000,
	}))
	h, err := host.NewHost(sm, hostSigner, stub.NewInferenceEngine(), "escrow-1", group, nil, host.WithGrace(100), host.WithStorage(store), host.WithVerifier(verifier))
	require.NoError(t, err)
	answer := func(string, string) (bool, error) { return true, nil }
	srv, err := NewServer(h, store, verifier, userSigner.Address(), WithBridge(membershipBridge{answer: func(w, c string) (bool, error) { return answer(w, c) }}))
	require.NoError(t, err)

	stranger := testutil.MustGenerateKey(t)
	require.True(t, srv.IsGroupMember(warmSigner.Address()), "a live grant admits an unbound key")
	answer = func(string, string) (bool, error) { return false, nil }
	require.False(t, srv.IsGroupMember(stranger.Address()))

	_, err = h.HandleRequest(context.Background(), host.HostRequest{Diffs: []types.Diff{
		testutil.SignDiff(t, userSigner, "escrow-1", 1, []*types.DevshardTx{testutil.WarmKeyBindTx(0, warmSigner.Address(), 1)}),
	}})
	require.NoError(t, err)
	require.False(t, srv.IsGroupMember(warmSigner.Address()), "the bridge saw the grant end: refused ahead of the revoke diff")
	answer = func(string, string) (bool, error) { return false, errors.New("chain down") }
	require.True(t, srv.IsGroupMember(warmSigner.Address()), "an outage leaves the binding in force")
	answer = func(string, string) (bool, error) { return true, nil }
	require.True(t, srv.IsGroupMember(warmSigner.Address()))
}

// Test flow:
//  1. Two validators A and B; the history binds W to A's slot. The bridge answers "no live grant" for A and
//     fails for B.
//  2. Assert W is refused: the failure for B says nothing about A's binding, which the bridge did answer for.
//     With the answers swapped (A fails, B says no) the binding to A stands.
func TestIsGroupMember_OutageOnAnotherValidatorDoesNotOverrideARevoke(t *testing.T) {
	a, b := testutil.MustGenerateKey(t), testutil.MustGenerateKey(t)
	warmSigner := testutil.MustGenerateKey(t)
	userSigner := testutil.MustGenerateKey(t)
	group := testutil.MakeGroup([]*signing.Secp256k1Signer{a, b})
	config := testutil.DefaultConfig(2)
	verifier := signing.NewSecp256k1Verifier()
	sm, err := state.NewStateMachine("escrow-1", config, group, 100000, userSigner.Address(), verifier, testutil.MustMemoryStore(t, "escrow-1", userSigner.Address(), config, group, 100000))
	require.NoError(t, err)
	store := storage.NewMemory()
	require.NoError(t, store.CreateSession(storage.CreateSessionParams{
		EscrowID: "escrow-1", Version: testutil.RuntimeTestVersion, Config: config, Group: group, InitialBalance: 100000,
	}))
	h, err := host.NewHost(sm, a, stub.NewInferenceEngine(), "escrow-1", group, nil, host.WithGrace(100), host.WithStorage(store), host.WithVerifier(verifier))
	require.NoError(t, err)
	_, err = h.HandleRequest(context.Background(), host.HostRequest{Diffs: []types.Diff{
		testutil.SignDiff(t, userSigner, "escrow-1", 1, []*types.DevshardTx{testutil.WarmKeyBindTx(0, warmSigner.Address(), 1)}),
	}})
	require.NoError(t, err)

	failing := b.Address()
	srv, err := NewServer(h, store, verifier, userSigner.Address(), WithBridge(membershipBridge{answer: func(_, cold string) (bool, error) {
		if cold == failing {
			return false, errors.New("chain down")
		}
		return false, nil
	}}))
	require.NoError(t, err)
	require.False(t, srv.IsGroupMember(warmSigner.Address()), "A answered: the grant ended")

	failing = a.Address()
	require.True(t, srv.IsGroupMember(warmSigner.Address()), "A could not be asked: the binding to A stands")
}

// Test flow:
//  1. A host at nonce 1 receives a gossip notification for nonce 3 signed by a warm key its history does not
//     bind (the binding is in a diff it has not applied), while the bridge reports the key's grant live.
//  2. Assert the notification passes the signer check (so recovery can fetch the binding), while the same key
//     signing a nonce at or below the head is refused, and a key the bridge does not know is refused either way.
func TestServeGossipNonce_AdmitsAFutureNonceByAGrantedKey(t *testing.T) {
	hostSigner := testutil.MustGenerateKey(t)
	warmSigner := testutil.MustGenerateKey(t)
	userSigner := testutil.MustGenerateKey(t)
	group := testutil.MakeGroup([]*signing.Secp256k1Signer{hostSigner})
	config := testutil.DefaultConfig(1)
	verifier := signing.NewSecp256k1Verifier()
	// The host's state machine and the transport share one grant source in
	// production (the bridge's log copy); here both see the same answer.
	live := func(w, _ string) (bool, error) { return w == warmSigner.Address(), nil }
	sm, err := state.NewStateMachine("escrow-1", config, group, 100000, userSigner.Address(), verifier, testutil.MustMemoryStore(t, "escrow-1", userSigner.Address(), config, group, 100000),
		state.WithWarmKeyResolver(live))
	require.NoError(t, err)
	store := storage.NewMemory()
	require.NoError(t, store.CreateSession(storage.CreateSessionParams{
		EscrowID: "escrow-1", Version: testutil.RuntimeTestVersion, Config: config, Group: group, InitialBalance: 100000,
	}))
	h, err := host.NewHost(sm, hostSigner, stub.NewInferenceEngine(), "escrow-1", group, nil, host.WithGrace(100), host.WithStorage(store), host.WithVerifier(verifier))
	require.NoError(t, err)
	_, err = h.HandleRequest(context.Background(), host.HostRequest{Diffs: []types.Diff{
		testutil.SignDiff(t, userSigner, "escrow-1", 1, []*types.DevshardTx{testutil.StartTx(1)}),
	}})
	require.NoError(t, err)
	srv, err := NewServer(h, store, verifier, userSigner.Address(), WithBridge(membershipBridge{answer: live}))
	require.NoError(t, err)

	sign := func(signer *signing.Secp256k1Signer, nonce uint64) GossipNonceRequest {
		root := make([]byte, 32)
		data, err := proto.Marshal(&types.StateSignatureContent{StateRoot: root, EscrowId: "escrow-1", Nonce: nonce})
		require.NoError(t, err)
		sig, err := signer.Sign(data)
		require.NoError(t, err)
		return GossipNonceRequest{Nonce: nonce, StateHash: root, StateSig: sig, SlotID: 0}
	}
	require.NoError(t, srv.ServeGossipNonce(sign(warmSigner, 3)), "a future nonce by a granted key starts recovery")
	require.ErrorIs(t, srv.ServeGossipNonce(sign(warmSigner, 1)), ErrGossipInvalidStateSig, "nonce 1 is judged by the history at nonce 1")
	stranger := testutil.MustGenerateKey(t)
	require.ErrorIs(t, srv.ServeGossipNonce(sign(stranger, 3)), ErrGossipInvalidStateSig)

	// Bind and revoke the key, then re-grant it on chain: peers may have
	// bound it again in diffs this host has not applied, so a future nonce
	// signed by it still starts recovery, while nonces at or below the head
	// follow the history.
	_, err = h.HandleRequest(context.Background(), host.HostRequest{Diffs: []types.Diff{
		testutil.SignDiff(t, userSigner, "escrow-1", 2, []*types.DevshardTx{testutil.WarmKeyBindTx(0, warmSigner.Address(), 1)}),
		testutil.SignDiff(t, userSigner, "escrow-1", 3, []*types.DevshardTx{testutil.WarmKeyRevokeTx(0, warmSigner.Address(), 1)}),
	}})
	require.NoError(t, err)
	require.NoError(t, srv.ServeGossipNonce(sign(warmSigner, 5)), "a revoked key with a live grant may be bound again ahead")
	require.ErrorIs(t, srv.ServeGossipNonce(sign(warmSigner, 3)), ErrGossipInvalidStateSig, "revoked at 3")
}
