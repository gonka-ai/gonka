package protocol

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"sync/atomic"
	"testing"
	"time"

	"github.com/labstack/echo/v4"
	"github.com/stretchr/testify/require"

	"common/httpguard"

	"devshard/chainoracle/blocks/headertime"
	"devshard/gossip"
	"devshard/host"
	"devshard/internal/testutil"
	"devshard/signing"
	"devshard/state"
	"devshard/storage"
	"devshard/stub"
	"devshard/transport"
	"devshard/types"
	"devshard/user"
)

// See README.md, "Test rig".
func TestMain(m *testing.M) {
	httpguard.SetAllowPrivate(true)
	state.SetFixtureProtocolVersion("v6")
	host.SetTestChainTip(host.StaticTipOracle(100))
	os.Exit(m.Run())
}

type httpTestEnv struct {
	session     *user.Session
	hosts       []*host.Host
	servers     []*transport.Server
	httpServers []*httptest.Server
	clients     []*transport.HTTPClient
	hostClients []*transport.HTTPClient
	signers     []*signing.Secp256k1Signer
	userSigner  *signing.Secp256k1Signer
	group       []types.SlotAssignment
	config      types.SessionConfig
	stores      []*storage.Memory
	gossips     []*gossip.Gossip
	headers     protocolHeaders
}

type recoveryVerifierClient struct {
	user.HostClient
	source *recoveryVerifierSource
}

type recoveryVerifierSource struct {
	txs []*types.DevshardTx
}

func (c *recoveryVerifierClient) VerifyTimeout(_ context.Context, _ uint64, _ types.TimeoutReason, _ *host.InferencePayload, _ []types.Diff, _ host.TimeoutArtifacts) (bool, []byte, uint32, []*types.DevshardTx, string, error) {
	return false, nil, 0, c.source.txs, "", nil
}

func (c *recoveryVerifierClient) VerifyErrorMiss(_ context.Context, _ uint64, _ []types.Diff, _ host.TimeoutArtifacts) (bool, []byte, uint32, []*types.DevshardTx, string, error) {
	return false, nil, 0, c.source.txs, "", nil
}

const httpTestRoutePrefix = "/devshard/v2"

func httpTestClient(baseURL string, escrowID string, signer signing.Signer) *transport.HTTPClient {
	cfg := transport.DefaultClientConfig()
	cfg.AllowRetiredHTTPSession = true
	cfg.RoutePrefix = httpTestRoutePrefix
	return transport.NewHTTPClient(baseURL, escrowID, signer, cfg)
}

func registerServer(g *echo.Group, srv *transport.Server) {
	g.Use(srv.AuthMiddleware)
	g.POST("/sessions/:id/chat/completions", srv.HandleInference)
	g.POST("/sessions/:id/height-sync", srv.HandleHeightSync)
	g.POST("/sessions/:id/heightsync/repair", srv.HandleHeightSyncRepair)
	g.POST("/sessions/:id/verify-timeout", srv.HandleVerifyTimeout)
	g.POST("/sessions/:id/verify-error-miss", srv.HandleVerifyErrorMiss)
	g.POST("/sessions/:id/challenge-receipt", srv.HandleChallengeReceipt)
	g.POST("/sessions/:id/gossip/nonce", srv.HandleGossipNonce)
	g.POST("/sessions/:id/gossip/txs", srv.HandleGossipTxs)
	g.GET("/sessions/:id/diffs", srv.HandleGetDiffs)
	g.GET("/sessions/:id/mempool", srv.HandleGetMempool)
	g.GET("/sessions/:id/signatures", srv.HandleGetSignatures)
}

func setupHTTPEnv(t *testing.T, numHosts int, balance, grace uint64, cfgs ...types.SessionConfig) *httpTestEnv {
	t.Helper()
	return setupHTTPEnvWiring(t, numHosts, balance, grace, true, cfgs...)
}

func setupHTTPEnvWiring(t *testing.T, numHosts int, balance, grace uint64, hostVerifier bool, cfgs ...types.SessionConfig) *httpTestEnv {
	t.Helper()
	return setupHTTPEnvRig(t, numHosts, balance, grace, hostVerifier, nil, cfgs...)
}

func setupArmedHTTPEnv(t *testing.T, numHosts int, balance, grace uint64, cfgs ...types.SessionConfig) (*httpTestEnv, *protocolRig) {
	t.Helper()
	return setupArmedHTTPEnvWiring(t, numHosts, balance, grace, true, cfgs...)
}

func setupArmedHTTPEnvWiring(t *testing.T, numHosts int, balance, grace uint64, hostVerifier bool, cfgs ...types.SessionConfig) (*httpTestEnv, *protocolRig) {
	t.Helper()
	rig := newProtocolRig(numHosts)
	env := setupHTTPEnvRig(t, numHosts, balance, grace, hostVerifier, rig, cfgs...)
	rig.observe(env.session)
	rig.seed(t, env.session)
	return env, rig
}

func setupHTTPEnvRig(t *testing.T, numHosts int, balance, grace uint64, hostVerifier bool, rig *protocolRig, cfgs ...types.SessionConfig) *httpTestEnv {
	t.Helper()
	hostSigners := make([]*signing.Secp256k1Signer, numHosts)
	for i := range hostSigners {
		hostSigners[i] = testutil.MustGenerateKey(t)
	}
	userSigner := testutil.MustGenerateKey(t)
	group := testutil.MakeGroup(hostSigners)
	config := testutil.DefaultConfig(numHosts)
	if len(cfgs) > 0 {
		config = cfgs[0]
	}
	verifier := signing.NewSecp256k1Verifier()

	hosts := make([]*host.Host, numHosts)
	servers := make([]*transport.Server, numHosts)
	httpServers := make([]*httptest.Server, numHosts)
	stores := make([]*storage.Memory, numHosts)
	var tipHeight atomic.Int64
	tipHeight.Store(100)

	var headers protocolHeaders
	if rig != nil {
		headers = protocolHeaders{rig: rig}
	}
	for i := range hostSigners {
		smOpts := []state.SMOption{}
		if rig != nil {
			smOpts = append(smOpts, state.WithHeaderTimes(headers))
		}
		sm, err := state.NewStateMachine("escrow-1", config, group, balance, userSigner.Address(), verifier, testutil.MustMemoryStore(t, "escrow-1", userSigner.Address(), config, group, balance), smOpts...)
		require.NoError(t, err)
		engine := stub.NewInferenceEngine()
		store := storage.NewMemory()
		require.NoError(t, store.CreateSession(storage.CreateSessionParams{
			EscrowID:       "escrow-1",
			Version:        "v6",
			Config:         config,
			Group:          group,
			InitialBalance: balance,
		}))
		stores[i] = store

		hostOpts := []host.HostOption{host.WithGrace(grace), host.WithStorage(store)}
		if hostVerifier {
			hostOpts = append(hostOpts, host.WithVerifier(verifier))
		}
		if rig != nil {
			hostOpts = append(hostOpts, host.WithChainOracle(rig.oracles[i]))
		} else {
			hostOpts = append(hostOpts, host.WithChainOracle(rigOracle{height: &tipHeight}))
		}
		h, err := host.NewHost(sm, hostSigners[i], engine, "escrow-1", group, nil, hostOpts...)
		require.NoError(t, err)
		hosts[i] = h

		srv, srvErr := transport.NewServer(h, store, verifier, userSigner.Address())
		require.NoError(t, srvErr)
		servers[i] = srv

		e := echo.New()
		g := e.Group("/devshard/v2")
		registerServer(g, srv)
		ts := httptest.NewServer(e)
		t.Cleanup(ts.Close)
		httpServers[i] = ts
	}

	clients := make([]*transport.HTTPClient, numHosts)
	hostClients := make([]*transport.HTTPClient, numHosts)
	userClients := make([]user.HostClient, numHosts)
	for i := range httpServers {
		c := httpTestClient(httpServers[i].URL, "escrow-1", userSigner)
		clients[i] = c
		userClients[i] = c
		hostClients[i] = httpTestClient(httpServers[i].URL, "escrow-1", hostSigners[i])
	}

	for _, srv := range servers {
		peers := make(map[int]*transport.HTTPClient)
		for j, c := range clients {
			peers[j] = c
		}
		srv.SetPeerClients(transport.HTTPPeerClients(peers))
	}

	gossips := make([]*gossip.Gossip, numHosts)
	for i, srv := range servers {
		var peers []gossip.PeerClient
		for j, c := range hostClients {
			if j == i {
				continue
			}
			peers = append(peers, c)
		}
		g := gossip.NewGossip("escrow-1", uint32(i), peers, hosts[i].HostMempool(), gossip.WithSigAccumulator(hosts[i]))
		gossips[i] = g
		srv.SetGossip(g)
	}

	userOpts := []state.SMOption{}
	if rig != nil {
		userOpts = append(userOpts, state.WithHeaderTimes(headers))
	}
	userSM, err := state.NewStateMachine("escrow-1", config, group, balance, userSigner.Address(), verifier, testutil.MustMemoryStore(t, "escrow-1", userSigner.Address(), config, group, balance), userOpts...)
	require.NoError(t, err)
	var sessionOpts []user.SessionOption
	if rig != nil {
		sessionOpts = rig.sessionOptions(numHosts)
	}
	session, err := user.NewSession(userSM, userSigner, "escrow-1", group, userClients, verifier, sessionOpts...)
	require.NoError(t, err)

	return &httpTestEnv{
		session:     session,
		hosts:       hosts,
		servers:     servers,
		httpServers: httpServers,
		clients:     clients,
		hostClients: hostClients,
		signers:     hostSigners,
		userSigner:  userSigner,
		group:       group,
		config:      config,
		stores:      stores,
		gossips:     gossips,
		headers:     headers,
	}
}

func setupArmedRecoveryVerifierEnv(t *testing.T, numHosts int, recovery []*types.DevshardTx, cfgs ...types.SessionConfig) (*httpTestEnv, *user.Session, *recoveryVerifierSource, *protocolRig) {
	t.Helper()
	rig := newProtocolRig(numHosts)
	env := setupHTTPEnvRig(t, numHosts, 1000000, 100, true, rig, cfgs...)
	session, source := setupHTTPRecoveryVerifierSession(t, env, recovery, rig.sessionOptions(numHosts)...)
	rig.observe(session)
	rig.seed(t, session)
	return env, session, source, rig
}

func setupHTTPRecoveryVerifierSession(t *testing.T, env *httpTestEnv, recovery []*types.DevshardTx, opts ...user.SessionOption) (*user.Session, *recoveryVerifierSource) {
	t.Helper()
	verifier := signing.NewSecp256k1Verifier()
	smOpts := []state.SMOption{}
	if env.headers.rig != nil {
		smOpts = append(smOpts, state.WithHeaderTimes(env.headers))
	}
	sm, err := state.NewStateMachine(
		"escrow-1",
		env.config,
		env.group,
		1000000,
		env.userSigner.Address(),
		verifier,
		testutil.MustMemoryStore(t, "escrow-1", env.userSigner.Address(), env.config, env.group, 1000000),
		smOpts...,
	)
	require.NoError(t, err)

	source := &recoveryVerifierSource{txs: recovery}
	clients := make([]user.HostClient, len(env.clients))
	for i, c := range env.clients {
		clients[i] = &recoveryVerifierClient{HostClient: c, source: source}
	}

	session, err := user.NewSession(sm, env.userSigner, "escrow-1", env.group, clients, verifier, opts...)
	require.NoError(t, err)
	return session, source
}

type protocolHeaderTimes struct{ ms int64 }

func (p protocolHeaderTimes) HeaderTimeMs(uint64, []byte) (int64, error) {
	if p.ms <= 0 {
		return 0, types.ErrHeaderPending
	}
	return p.ms, nil
}

func (p protocolHeaderTimes) StoredAt(uint64) (headertime.Record, bool) {
	if p.ms <= 0 {
		return headertime.Record{}, false
	}
	return headertime.Record{TimeMs: p.ms}, true
}

func withHTTPTimeoutBuffer(t *testing.T, d time.Duration) {
	t.Helper()
	prev := user.TimeoutBuffer
	user.TimeoutBuffer = d
	t.Cleanup(func() {
		user.TimeoutBuffer = prev
	})
}

func TestHTTP_HappyPath(t *testing.T) {
	env := setupHTTPEnv(t, 3, 1000000, 100)
	ctx := context.Background()
	params := defaultParams()

	for i := 0; i < 15; i++ {
		result, err := env.session.SendInference(ctx, params)
		require.NoError(t, err, "inference %d", i+1)
		require.NotNil(t, result)
	}

	drainSessionPending(t, ctx, env.session)
	preFinalize := env.session.StateMachine().SnapshotState()
	require.Equal(t, 15, len(preFinalize.Inferences))
	for id, rec := range preFinalize.Inferences {
		require.Equal(t, types.StatusFinished, rec.Status, "inference %d should be finished", id)
	}

	err := env.session.Finalize(ctx)
	require.NoError(t, err)

	st := env.session.StateMachine().SnapshotState()
	require.Equal(t, types.PhaseSettlement, st.Phase)
	require.Empty(t, st.Inferences, "v2 drains live inferences at settlement")
	require.Equal(t, 15, len(env.session.StateMachine().ExportSealedNonces()))

	settlementNonce := env.session.Nonce() - uint64(len(env.group))

	time.Sleep(100 * time.Millisecond)

	merged := make(map[uint32][]byte)
	for _, c := range env.clients {
		sigs, err := c.GetSignatures(ctx, settlementNonce)
		if err != nil {
			continue
		}
		for slotID, sig := range sigs {
			merged[slotID] = sig
		}
	}
	require.NotEmpty(t, merged, "should have signatures at settlement nonce %d", settlementNonce)
}

func TestHTTP_Auth_Rejected(t *testing.T) {
	env := setupHTTPEnv(t, 1, 100000, 100)

	badSigner := testutil.MustGenerateKey(t)
	badClient := httpTestClient(env.httpServers[0].URL, "escrow-1", badSigner)

	diff := testutil.SignDiff(t, env.userSigner, "escrow-1", 1, []*types.DevshardTx{testutil.StartTx(1)})
	_, err := badClient.Send(context.Background(), host.HostRequest{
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
	require.Error(t, err)
	require.Contains(t, err.Error(), "403")
}

func TestHTTP_GossipPropagation(t *testing.T) {
	env := setupHTTPEnv(t, 3, 100000, 100)
	ctx := context.Background()

	diff := testutil.SignDiff(t, env.userSigner, "escrow-1", 1, []*types.DevshardTx{testutil.StartTx(1)})
	resp, err := env.clients[0].Send(ctx, host.HostRequest{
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
	require.NotNil(t, resp)

	time.Sleep(100 * time.Millisecond)

	err = env.hostClients[1].GossipNonce(ctx, 1, resp.StateHash, resp.StateSig, 0)
	require.NoError(t, err)
}

func TestHTTP_EquivocationDetection(t *testing.T) {
	env := setupHTTPEnv(t, 3, 100000, 100)
	ctx := context.Background()

	diff := testutil.SignDiff(t, env.userSigner, "escrow-1", 1, []*types.DevshardTx{testutil.StartTx(1)})
	resp, err := env.clients[0].Send(ctx, host.HostRequest{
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
	require.NotEmpty(t, resp.StateHash)

	err = env.hostClients[1].GossipNonce(ctx, 1, resp.StateHash, resp.StateSig, 0)
	require.NoError(t, err)

	err = env.hostClients[1].GossipNonce(ctx, 1, []byte("wrong-hash"), []byte("wrong-sig"), 2)
	require.Error(t, err)
}

func TestHTTP_TimeoutRefused(t *testing.T) {
	env, rig := setupArmedHTTPEnv(t, 5, 1000000, 100)
	ctx := context.Background()

	prepared, err := env.session.PrepareInference(ctx, defaultParams())
	require.NoError(t, err)
	nonce, executor := prepared.Nonce(), prepared.HostIdx()
	rig.raise(t, env.session, 100_000)

	env.httpServers[executor].Close()

	verifiers := make(map[int]user.TimeoutVerifier)
	for i := range env.clients {
		if i == executor {
			continue
		}
		verifiers[i] = env.clients[i]
	}

	allDiffs := rig.journal()
	for i, h := range env.hosts {
		if i == executor {
			continue
		}
		_, err := h.HandleRequest(ctx, host.HostRequest{Diffs: allDiffs, Nonce: allDiffs[len(allDiffs)-1].Nonce})
		require.NoError(t, err)
	}

	votes, _, _, err := env.session.CollectTimeoutVotes(ctx, nonce, types.TimeoutReason_TIMEOUT_REASON_REFUSED, refusedPayload(), verifiers, allDiffs)
	require.NoError(t, err)
	require.True(t, len(votes) > int(env.config.VoteThreshold), "need >%d votes, got %d", env.config.VoteThreshold, len(votes))

	timeoutTx := &types.DevshardTx{Tx: &types.DevshardTx_TimeoutInference{
		TimeoutInference: &types.MsgTimeoutInference{
			InferenceId: nonce,
			Reason:      types.TimeoutReason_TIMEOUT_REASON_REFUSED,
			Votes:       votes,
		},
	}}
	diff := testutil.SignDiff(t, env.userSigner, "escrow-1", env.session.Nonce()+1, []*types.DevshardTx{timeoutTx})
	_, err = env.session.StateMachine().ApplyDiff(diff)
	require.NoError(t, err)

	st := env.session.StateMachine().SnapshotState()
	require.Equal(t, types.StatusTimedOut, st.Inferences[nonce].Status)
}

func TestHTTP_TimeoutExecution(t *testing.T) {
	config := testutil.DefaultConfig(5)
	config.ExecutionTimeout = 0
	env, rig := setupArmedHTTPEnv(t, 5, 1000000, 100, config)
	ctx := context.Background()

	prepared, err := env.session.PrepareInference(ctx, defaultParams())
	require.NoError(t, err)
	nonce, executor := prepared.Nonce(), prepared.HostIdx()
	receipt, _, err := env.clients[executor].ChallengeReceipt(ctx, nonce, refusedPayload(), rig.journal())
	require.NoError(t, err)
	confirmTx := findConfirmStart(env.hosts[executor].MempoolTxs(), nonce)
	require.NotNil(t, confirmTx)
	require.Equal(t, receipt, confirmTx.GetConfirmStart().ExecutorSig)

	diff := testutil.SignDiff(t, env.userSigner, "escrow-1", env.session.Nonce()+1, []*types.DevshardTx{confirmTx})
	_, err = env.session.StateMachine().ApplyDiff(diff)
	require.NoError(t, err)

	env.httpServers[executor].Close()

	allDiffs := append(rig.journal(), diff)
	for i, h := range env.hosts {
		if i == executor {
			continue
		}
		_, err := h.HandleRequest(ctx, host.HostRequest{Diffs: allDiffs, Nonce: diff.Nonce})
		require.NoError(t, err)
	}

	verifiers := make(map[int]user.TimeoutVerifier)
	for i := range env.clients {
		if i == executor {
			continue
		}
		verifiers[i] = env.clients[i]
	}

	votes, _, _, err := env.session.CollectTimeoutVotes(ctx, nonce, types.TimeoutReason_TIMEOUT_REASON_EXECUTION, nil, verifiers, allDiffs)
	require.NoError(t, err)
	require.True(t, len(votes) > int(env.config.VoteThreshold),
		"need >%d votes, got %d", env.config.VoteThreshold, len(votes))
}

func TestHTTP_TimeoutRejected(t *testing.T) {
	env := setupHTTPEnv(t, 3, 100000, 100)
	ctx := context.Background()
	params := defaultParams()

	_, err := env.session.SendInference(ctx, params)
	require.NoError(t, err)

	_, err = env.session.SendInference(ctx, params)
	require.NoError(t, err)

	st := env.session.StateMachine().SnapshotState()
	require.Equal(t, types.StatusFinished, st.Inferences[1].Status)

	allDiffs := env.session.Diffs()
	_, err = env.hosts[2].HandleRequest(ctx, host.HostRequest{Diffs: allDiffs, Nonce: allDiffs[len(allDiffs)-1].Nonce})
	require.NoError(t, err)

	accept, _, _, _, _, err := env.clients[2].VerifyTimeout(ctx, 1, types.TimeoutReason_TIMEOUT_REASON_REFUSED, nil, nil, host.TimeoutArtifacts{})
	require.Error(t, err)
	require.False(t, accept)
}

func TestHTTP_ChallengeReceipt_RejectsTimeout(t *testing.T) {
	env := setupHTTPEnv(t, 5, 1000000, 100)
	ctx := context.Background()
	params := defaultParams()

	_, err := env.session.SendInference(ctx, params)
	require.NoError(t, err)

	allDiffs := env.session.Diffs()
	for i, h := range env.hosts {
		if i == 1 {
			continue
		}
		_, err := h.HandleRequest(ctx, host.HostRequest{Diffs: allDiffs, Nonce: allDiffs[len(allDiffs)-1].Nonce})
		require.NoError(t, err)
	}

	verifiers := make(map[int]user.TimeoutVerifier)
	for i := range env.clients {
		if i == 1 {
			continue
		}
		verifiers[i] = env.clients[i]
	}

	votes, _, _, err := env.session.CollectTimeoutVotes(ctx, 1, types.TimeoutReason_TIMEOUT_REASON_REFUSED, &host.InferencePayload{
		Prompt:      testutil.TestPrompt,
		Model:       "llama",
		InputLength: 100,
		MaxTokens:   testutil.TestMaxTokens,
		StartedAt:   1000,
	}, verifiers, allDiffs)
	require.NoError(t, err)
	require.Equal(t, 0, len(votes), "all hosts should reject timeout because executor is alive and produced receipt")
}

func TestHTTP_RefusedTimeoutChallengeRecoveryLandsInNextDiff(t *testing.T) {
	env, rig := setupArmedHTTPEnv(t, 5, 1000000, 100)
	ctx := context.Background()

	prepared, err := env.session.PrepareInference(context.Background(), defaultParams())
	require.NoError(t, err)
	rig.raise(t, env.session, refusalDueHeight)
	executorIdx := prepared.HostIdx()
	diffs := env.session.Diffs()
	_, err = env.hosts[executorIdx].HandleRequest(ctx, host.HostRequest{Diffs: diffs, Nonce: diffs[len(diffs)-1].Nonce})
	require.NoError(t, err)

	handleRecoveredRefusal(t, env.session, prepared.Nonce())
	require.NotNil(t, findConfirmStart(env.hosts[executorIdx].MempoolTxs(), prepared.Nonce()),
		"executor should queue recovery MsgConfirmStart after challenge")

	recovery := confirmDiff(t, rig.journal(), prepared.Nonce())
	require.Greater(t, recovery.Nonce, prepared.Nonce(),
		"recovery MsgConfirmStart from challenge should land in a later user diff")
}

func TestHTTP_RefusedTimeoutRecoveryDeduplicatesAcrossVerifierRejects(t *testing.T) {
	env, rig := setupArmedHTTPEnv(t, 5, 1000000, 100)
	ctx := context.Background()

	prepared, err := env.session.PrepareInference(context.Background(), defaultParams())
	require.NoError(t, err)
	rig.raise(t, env.session, refusalDueHeight)
	diffs := env.session.Diffs()
	_, err = env.hosts[prepared.HostIdx()].HandleRequest(ctx, host.HostRequest{Diffs: diffs, Nonce: diffs[len(diffs)-1].Nonce})
	require.NoError(t, err)

	handleRecoveredRefusal(t, env.session, prepared.Nonce())

	recovery := confirmDiff(t, rig.journal(), prepared.Nonce())
	require.Equal(t, 1, countConfirmStart(recovery.Txs, prepared.Nonce()),
		"multiple verifier rejects must not duplicate the executor ConfirmStart in the recovery diff")
}

func TestHTTP_RefusedTimeoutRecoveryIgnoresUnrelatedMempool(t *testing.T) {
	ctx := context.Background()
	unrelated := []*types.DevshardTx{
		{Tx: &types.DevshardTx_ConfirmStart{ConfirmStart: &types.MsgConfirmStart{
			InferenceId: 999,
			ExecutorSig: []byte("other-receipt"),
		}}},
		{Tx: &types.DevshardTx_FinishInference{FinishInference: &types.MsgFinishInference{
			InferenceId:  999,
			ResponseHash: []byte("other-response"), ServedHash: testutil.TestServedHash,
		}}},
	}
	_, session, _, rig := setupArmedRecoveryVerifierEnv(t, 3, unrelated)

	prepared, err := session.PrepareInference(context.Background(), defaultParams())
	require.NoError(t, err)
	rig.raise(t, session, refusalDueHeight)
	beforeDiffs := len(session.Diffs())

	_, err = session.HandleTimeout(ctx, prepared.Nonce(), time.Unix(0, 0), refusedPayload())
	require.Error(t, err)
	require.Contains(t, err.Error(), "insufficient votes")
	require.Len(t, session.Diffs(), beforeDiffs)

	rec, ok := session.StateMachine().SnapshotState().Inferences[prepared.Nonce()]
	require.True(t, ok)
	require.Equal(t, types.StatusPending, rec.Status)
}

func TestHTTP_ExecutionTimeoutDoesNotUseConfirmStartRecovery(t *testing.T) {
	withHTTPTimeoutBuffer(t, 0)
	config := testutil.DefaultConfig(3)
	config.ExecutionTimeout = 0
	env, session, recoverySource, rig := setupArmedRecoveryVerifierEnv(t, 3, nil, config)
	ctx := context.Background()

	prepared, err := session.PrepareInference(context.Background(), defaultParams())
	require.NoError(t, err)
	executorIdx := prepared.HostIdx()
	receipt, _, err := env.hosts[executorIdx].ChallengeReceipt(ctx, prepared.Nonce(), refusedPayload(), rig.journal())
	require.NoError(t, err)
	require.NotEmpty(t, receipt)
	confirmTx := findConfirmStart(env.hosts[executorIdx].MempoolTxs(), prepared.Nonce())
	require.NotNil(t, confirmTx)
	recoverySource.txs = []*types.DevshardTx{confirmTx}

	resp := stampedReceiptResponse(receipt, confirmTx)
	require.NoError(t, session.ProcessResponse(executorIdx, resp, prepared.Nonce()))
	require.NoError(t, session.SendPendingDiff(ctx))
	require.Equal(t, types.StatusStarted, session.StateMachine().SnapshotState().Inferences[prepared.Nonce()].Status)
	beforeDiffs := len(session.Diffs())
	session.StateMachine().SetHeaderTimes(protocolHeaderTimes{ms: time.Now().Add(-time.Second).UnixMilli()})

	_, err = session.HandleTimeout(ctx, prepared.Nonce(), time.Unix(0, 0), nil)
	require.Error(t, err)
	require.Contains(t, err.Error(), "insufficient votes")
	require.Len(t, session.Diffs(), beforeDiffs, "execution timeout must not publish ConfirmStart recovery")
	require.Equal(t, types.StatusStarted, session.StateMachine().SnapshotState().Inferences[prepared.Nonce()].Status)
}

func TestHTTP_RefusedTimeoutChallengeTimeoutThenRecoveryTxIsAvailable(t *testing.T) {
	env, rig := setupArmedHTTPEnv(t, 5, 1000000, 100)
	ctx := context.Background()

	prepared, err := env.session.PrepareInference(context.Background(), defaultParams())
	require.NoError(t, err)
	rig.raise(t, env.session, refusalDueHeight)
	executorIdx := prepared.HostIdx()
	diffs := env.session.Diffs()
	_, err = env.hosts[executorIdx].HandleRequest(ctx, host.HostRequest{Diffs: diffs, Nonce: diffs[len(diffs)-1].Nonce})
	require.NoError(t, err)
	challenged := make(chan struct{}, 1)
	slowExecutor := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		require.NoError(t, err)

		var req transport.ChallengeReceiptRequest
		require.NoError(t, json.Unmarshal(body, &req))
		diffs := make([]types.Diff, 0, len(req.Diffs))
		for i, dj := range req.Diffs {
			diff, err := transport.DiffFromJSON(dj)
			require.NoError(t, err, "decode diff %d", i)
			diffs = append(diffs, diff)
		}

		receipt, _, err := env.hosts[executorIdx].ChallengeReceipt(r.Context(), req.InferenceID, transport.PayloadFromJSON(req.Payload), diffs)
		require.NoError(t, err)
		mempool, err := transport.DevshardTxsToBytes(host.RecoveryTxsFor(env.hosts[executorIdx].MempoolTxs(), req.InferenceID))
		require.NoError(t, err)
		select {
		case challenged <- struct{}{}:
		default:
		}

		time.Sleep(500 * time.Millisecond)
		_ = json.NewEncoder(w).Encode(transport.ChallengeReceiptResponse{Receipt: receipt, Mempool: mempool})
	}))
	t.Cleanup(slowExecutor.Close)

	slowCfg := transport.DefaultClientConfig()
	slowCfg.AllowRetiredHTTPSession = true
	slowCfg.RoutePrefix = httpTestRoutePrefix
	slowCfg.VerifyTimeout = 100 * time.Millisecond
	slowClient := transport.NewHTTPClient(slowExecutor.URL, "escrow-1", env.userSigner, slowCfg)

	for _, srv := range env.servers {
		peers := make(map[int]*transport.HTTPClient)
		for i, c := range env.clients {
			peers[i] = c
		}
		peers[executorIdx] = slowClient
		srv.SetPeerClients(transport.HTTPPeerClients(peers))
	}

	all := env.session.TimeoutVerifiers()
	first := make(map[int]user.TimeoutVerifier, len(all))
	var freshKey int
	var fresh user.TimeoutVerifier
	held := false
	for k, v := range all {
		if k == executorIdx {
			continue
		}
		if !held {
			freshKey, fresh = k, v
			held = true
			continue
		}
		first[k] = v
	}
	votes, recovery, _, err := env.session.CollectTimeoutVotes(ctx, prepared.Nonce(), types.TimeoutReason_TIMEOUT_REASON_REFUSED, refusedPayload(), first, env.session.Diffs())
	require.NoError(t, err)
	require.True(t, len(votes) > int(env.config.VoteThreshold), "challenge response timeouts should initially look like executor unreachable")
	require.Empty(t, recovery)

	select {
	case <-challenged:
	case <-time.After(5 * time.Second):
		t.Fatal("executor was not challenged before verifier timeout")
	}
	require.NotNil(t, findConfirmStart(env.hosts[executorIdx].MempoolTxs(), prepared.Nonce()),
		"executor must keep ConfirmStart even when verifier times out waiting for challenge response")

	for _, srv := range env.servers {
		peers := make(map[int]*transport.HTTPClient)
		for i, c := range env.clients {
			peers[i] = c
		}
		srv.SetPeerClients(transport.HTTPPeerClients(peers))
	}

	votes, recovery, _, err = env.session.CollectTimeoutVotes(ctx, prepared.Nonce(), types.TimeoutReason_TIMEOUT_REASON_REFUSED, refusedPayload(), map[int]user.TimeoutVerifier{freshKey: fresh}, env.session.Diffs())
	require.NoError(t, err)
	require.Empty(t, votes, "once the executor recovery tx is reachable, timeout should no longer pass as clean refused")
	require.NotNil(t, findConfirmStart(recovery, prepared.Nonce()), "next check must surface executor ConfirmStart as recovery")
}

func TestHTTP_ExecutionTimeoutRejectedWhenExecutorHasFinish(t *testing.T) {
	config := testutil.DefaultConfig(3)
	config.ExecutionTimeout = 0
	env, rig := setupArmedHTTPEnv(t, 3, 1000000, 100, config)
	ctx := context.Background()

	prepared, err := env.session.PrepareInference(context.Background(), defaultParams())
	require.NoError(t, err)
	executorIdx := prepared.HostIdx()

	receipt, _, err := env.clients[executorIdx].ChallengeReceipt(ctx, prepared.Nonce(), refusedPayload(), rig.journal())
	require.NoError(t, err)
	require.NotEmpty(t, receipt)
	confirmTx := findConfirmStart(env.hosts[executorIdx].MempoolTxs(), prepared.Nonce())
	require.NotNil(t, confirmTx)

	require.NoError(t, env.session.ProcessResponse(executorIdx, stampedReceiptResponse(receipt, confirmTx), prepared.Nonce()))
	require.NoError(t, env.session.SendPendingDiff(ctx))
	require.Equal(t, types.StatusStarted, env.session.StateMachine().SnapshotState().Inferences[prepared.Nonce()].Status)

	require.Eventually(t, func() bool {
		return findFinish(env.hosts[executorIdx].MempoolTxs(), prepared.Nonce()) != nil
	}, 5*time.Second, 20*time.Millisecond)

	votes, recovery, _, err := env.session.CollectTimeoutVotes(ctx, prepared.Nonce(), types.TimeoutReason_TIMEOUT_REASON_EXECUTION, nil, env.session.TimeoutVerifiers(), env.session.Diffs())
	require.NoError(t, err)
	require.Empty(t, votes, "executor finish in mempool must reject execution timeout")
	require.Nil(t, findConfirmStart(recovery, prepared.Nonce()), "execution-timeout rejection must not carry the receipt")
	require.NotNil(t, findFinish(recovery, prepared.Nonce()), "the verified finish is what the user sequences")
}

func TestHTTP_NextRequestSettlesFinishFromExecutorMempool(t *testing.T) {
	env := setupHTTPEnv(t, 1, 1000000, 100)
	ctx := context.Background()

	prepared, err := env.session.PrepareInference(context.Background(), defaultParams())
	require.NoError(t, err)
	executorIdx := prepared.HostIdx()

	receipt, _, err := env.clients[executorIdx].ChallengeReceipt(ctx, prepared.Nonce(), refusedPayload(), env.session.Diffs())
	require.NoError(t, err)
	require.NotEmpty(t, receipt)
	confirmTx := findConfirmStart(env.hosts[executorIdx].MempoolTxs(), prepared.Nonce())
	require.NotNil(t, confirmTx)

	require.NoError(t, env.session.ProcessResponse(executorIdx, stampedReceiptResponse(receipt, confirmTx), prepared.Nonce()))
	require.Eventually(t, func() bool {
		return findFinish(env.hosts[executorIdx].MempoolTxs(), prepared.Nonce()) != nil
	}, 5*time.Second, 20*time.Millisecond)
	require.NoError(t, env.session.SendPendingDiff(ctx))
	require.Equal(t, types.StatusStarted, env.session.StateMachine().SnapshotState().Inferences[prepared.Nonce()].Status)
	require.NotNil(t, findFinish(env.session.PendingTxs(), prepared.Nonce()),
		"ConfirmStart publish response must pull FinishInference from executor mempool into session pending txs")

	_, err = env.session.SendInference(ctx, defaultParams())
	require.NoError(t, err)
	require.Equal(t, types.StatusFinished, env.session.StateMachine().SnapshotState().Inferences[prepared.Nonce()].Status)
}

func TestHTTP_ExecutionTimeoutAfterFinishPulledPendingDoesNotTimeout(t *testing.T) {
	withHTTPTimeoutBuffer(t, 0)
	config := testutil.DefaultConfig(1)
	config.ExecutionTimeout = 0
	env, rig := setupArmedHTTPEnv(t, 1, 1000000, 100, config)
	ctx := context.Background()

	prepared, err := env.session.PrepareInference(context.Background(), defaultParams())
	require.NoError(t, err)
	executorIdx := prepared.HostIdx()

	receipt, _, err := env.clients[executorIdx].ChallengeReceipt(ctx, prepared.Nonce(), refusedPayload(), rig.journal())
	require.NoError(t, err)
	require.NotEmpty(t, receipt)
	confirmTx := findConfirmStart(env.hosts[executorIdx].MempoolTxs(), prepared.Nonce())
	require.NotNil(t, confirmTx)

	require.NoError(t, env.session.ProcessResponse(executorIdx, stampedReceiptResponse(receipt, confirmTx), prepared.Nonce()))
	require.Eventually(t, func() bool {
		return findFinish(env.hosts[executorIdx].MempoolTxs(), prepared.Nonce()) != nil
	}, 5*time.Second, 20*time.Millisecond)
	require.NoError(t, env.session.SendPendingDiff(ctx))
	require.Equal(t, types.StatusStarted, env.session.StateMachine().SnapshotState().Inferences[prepared.Nonce()].Status)
	require.NotNil(t, findFinish(env.session.PendingTxs(), prepared.Nonce()),
		"test setup expects FinishInference to be pending before timeout handling starts")

	result, err := env.session.HandleTimeout(ctx, prepared.Nonce(), time.Unix(0, 0), nil)
	require.NoError(t, err, "pending FinishInference should be published instead of timing out the started inference")
	require.Equal(t, "nonce_closed", result.DetailReason)
	require.Empty(t, result.Reason, "the closing finish lands before the deadline")
	require.Equal(t, types.StatusFinished, env.session.StateMachine().SnapshotState().Inferences[prepared.Nonce()].Status)
}

func TestHTTP_StateRecovery(t *testing.T) {
	env := setupHTTPEnv(t, 3, 100000, 100)
	ctx := context.Background()
	params := defaultParams()

	for i := 0; i < 3; i++ {
		_, err := env.session.SendInference(ctx, params)
		require.NoError(t, err)
	}

	allDiffs := env.session.Diffs()
	lastNonce := allDiffs[len(allDiffs)-1].Nonce
	var roots [][]byte
	for _, h := range env.hosts {
		_, err := h.HandleRequest(ctx, host.HostRequest{Diffs: allDiffs, Nonce: lastNonce})
		require.NoError(t, err)
		root, err := h.StateRoot()
		require.NoError(t, err)
		roots = append(roots, root)
	}

	require.Len(t, roots, 3)
	for i := 1; i < len(roots); i++ {
		require.Equal(t, roots[0], roots[i], "host %d state root must match host 0", i)
	}

	for i, h := range env.hosts {
		st := h.SnapshotState()
		require.Equal(t, lastNonce, st.LatestNonce, "host %d nonce mismatch", i)
	}

	var storedDiffs int
	for _, c := range env.clients {
		_ = c.GetDiffPages(ctx, 1, lastNonce, func(page []types.Diff) error {
			storedDiffs += len(page)
			return nil
		})
	}
	require.True(t, storedDiffs > 0, "at least one host should have stored diffs")
}

func TestHTTP_Finalize(t *testing.T) {
	env := setupHTTPEnv(t, 5, 1000000, 100)
	ctx := context.Background()
	params := defaultParams()

	for i := 0; i < 15; i++ {
		_, err := env.session.SendInference(ctx, params)
		require.NoError(t, err)
	}

	drainSessionPending(t, ctx, env.session)
	preFinalize := env.session.StateMachine().SnapshotState()
	for id, rec := range preFinalize.Inferences {
		require.Equal(t, types.StatusFinished, rec.Status, "inference %d", id)
	}

	err := env.session.Finalize(ctx)
	require.NoError(t, err)

	st := env.session.StateMachine().SnapshotState()
	require.Equal(t, types.PhaseSettlement, st.Phase)
	require.Empty(t, st.Inferences)

	sigs := env.session.Signatures()
	signedSlots := make(map[uint32]bool)
	for _, slotSigs := range sigs {
		for slotID := range slotSigs {
			signedSlots[slotID] = true
		}
	}
	for i := uint32(0); i < 5; i++ {
		require.True(t, signedSlots[i], "slot %d should have signed", i)
	}
}

func TestHTTP_GossipAmplification(t *testing.T) {
	env := setupHTTPEnv(t, 3, 100000, 100)
	ctx := context.Background()

	diff := testutil.SignDiff(t, env.userSigner, "escrow-1", 1, []*types.DevshardTx{testutil.StartTx(1)})
	resp, err := env.clients[0].Send(ctx, host.HostRequest{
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
	require.NotNil(t, resp.StateSig)
	require.NotEmpty(t, resp.StateHash)

	time.Sleep(200 * time.Millisecond)

	err = env.hostClients[1].GossipNonce(ctx, 1, resp.StateHash, resp.StateSig, 0)
	require.NoError(t, err, "host 1 should accept matching hash (already seen via amplification)")

	err = env.hostClients[2].GossipNonce(ctx, 1, resp.StateHash, resp.StateSig, 0)
	require.NoError(t, err, "host 2 should accept matching hash (already seen via amplification)")
}

func TestHTTP_SignatureAccumulation(t *testing.T) {
	env := setupHTTPEnv(t, 5, 1000000, 100)
	ctx := context.Background()
	params := defaultParams()

	for i := 0; i < 5; i++ {
		_, err := env.session.SendInference(ctx, params)
		require.NoError(t, err)
	}

	time.Sleep(200 * time.Millisecond)

	hostIdx := int(1 % uint64(len(env.group)))
	sigs, err := env.clients[hostIdx].GetSignatures(ctx, 1)
	require.NoError(t, err)
	require.NotEmpty(t, sigs, "host %d should have at least own sig for nonce 1", hostIdx)
}

func TestHTTP_GossipRecovery(t *testing.T) {
	env := setupHTTPEnv(t, 3, 100000, 100)
	ctx := context.Background()
	params := defaultParams()

	for i := 0; i < 3; i++ {
		_, err := env.session.SendInference(ctx, params)
		require.NoError(t, err)
	}

	g := env.gossips[2]
	g.RecoveryDelay = 0

	allDiffs := env.session.Diffs()
	lastDiff := allDiffs[len(allDiffs)-1]
	lastNonce := lastDiff.Nonce

	err := g.OnNonceReceived(lastNonce, lastDiff.PostStateRoot, []byte("sig-placeholder"), 0)
	require.NoError(t, err)

	g.SetRecovery(
		env.clients[0],
		env.hosts[2],
	)

	g.AfterRequest(ctx, 0, []byte("seed"), []byte("seed-sig"))
	time.Sleep(10 * time.Millisecond)

	_, err = env.hosts[2].HandleRequest(ctx, host.HostRequest{
		Diffs: allDiffs,
		Nonce: lastNonce,
	})
	require.NoError(t, err)

	for _, d := range allDiffs {
		sigs, err := env.hosts[2].GetSignatures(d.Nonce)
		if err == nil && len(sigs) > 0 {
			t.Logf("host 2 has %d sigs at nonce %d", len(sigs), d.Nonce)
		}
	}
}

func TestHTTP_HostDown_FullFlow(t *testing.T) {
	env := setupHTTPEnv(t, 5, 1000000, 100)
	ctx := context.Background()
	params := defaultParams()

	for i := 0; i < 3; i++ {
		_, err := env.session.SendInference(ctx, params)
		require.NoError(t, err)
	}

	env.httpServers[3].Close()

	failCount := 0
	for i := 0; i < 10; i++ {
		_, err := env.session.SendInference(ctx, params)
		if err != nil {
			failCount++
			break
		}
	}

	st := env.session.StateMachine().SnapshotState()
	require.NotEmpty(t, st.Inferences)

	allDiffs := env.session.Diffs()
	if len(allDiffs) > 0 {
		lastNonce := allDiffs[len(allDiffs)-1].Nonce
		var roots [][]byte
		for i, h := range env.hosts {
			if i == 3 {
				continue
			}
			_, err := h.HandleRequest(ctx, host.HostRequest{Diffs: allDiffs, Nonce: lastNonce})
			if err != nil {
				continue
			}
			root, err := h.StateRoot()
			if err != nil {
				continue
			}
			roots = append(roots, root)
		}
		for i := 1; i < len(roots); i++ {
			require.Equal(t, roots[0], roots[i], "live hosts should have same state root")
		}
	}
}

func TestHTTP_GossipIntegration(t *testing.T) {
	env := setupHTTPEnv(t, 3, 100000, 100)
	ctx := context.Background()

	diff := testutil.SignDiff(t, env.userSigner, "escrow-1", 1, []*types.DevshardTx{testutil.StartTx(1)})
	resp, err := env.clients[0].Send(ctx, host.HostRequest{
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
	require.NotNil(t, resp.StateSig)
	require.NotEmpty(t, resp.StateHash)

	err = env.hostClients[1].GossipNonce(ctx, 1, resp.StateHash, resp.StateSig, 0)
	require.NoError(t, err)
}

func TestHTTP_EquivocationViaGossipHTTP(t *testing.T) {
	env := setupHTTPEnv(t, 3, 100000, 100)
	ctx := context.Background()

	diff := testutil.SignDiff(t, env.userSigner, "escrow-1", 1, []*types.DevshardTx{testutil.StartTx(1)})
	resp, err := env.clients[0].Send(ctx, host.HostRequest{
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

	err = env.hostClients[2].GossipNonce(ctx, 1, resp.StateHash, resp.StateSig, 0)
	require.NoError(t, err)

	err = env.hostClients[2].GossipNonce(ctx, 1, []byte("hash-b"), resp.StateSig, 1)
	require.Error(t, err)
}

func TestHTTP_LazyTxGossipHTTP(t *testing.T) {
	env := setupHTTPEnv(t, 3, 100000, 100)
	ctx := context.Background()

	diff := testutil.SignDiff(t, env.userSigner, "escrow-1", 1, []*types.DevshardTx{testutil.StartTx(1)})
	resp, err := env.clients[1].Send(ctx, host.HostRequest{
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

	require.NotEmpty(t, resp.Mempool, "executor should produce mempool txs")

	hostClient := httpTestClient(env.httpServers[0].URL, "escrow-1", env.signers[1])
	err = hostClient.GossipTxs(ctx, resp.Mempool)
	require.NoError(t, err)

	time.Sleep(50 * time.Millisecond)

	mempoolTxs := env.hosts[0].MempoolTxs()
	require.NotEmpty(t, mempoolTxs, "host 0 mempool should contain gossipped txs")
}

func TestHTTP_StateHashVerification(t *testing.T) {
	numHosts := 3
	hostSigners := make([]*signing.Secp256k1Signer, numHosts)
	for i := range hostSigners {
		hostSigners[i] = testutil.MustGenerateKey(t)
	}
	userSigner := testutil.MustGenerateKey(t)
	group := testutil.MakeGroup(hostSigners)
	config := testutil.DefaultConfig(numHosts)
	verifier := signing.NewSecp256k1Verifier()

	sm0, err := state.NewStateMachine("escrow-1", config, group, 100000, userSigner.Address(), verifier, testutil.MustMemoryStore(t, "escrow-1", userSigner.Address(), config, group, 100000))
	require.NoError(t, err)
	engine0 := stub.NewInferenceEngine()
	h0, err := host.NewHost(sm0, hostSigners[0], engine0, "escrow-1", group, nil, host.WithGrace(100))
	require.NoError(t, err)

	sm1, err := state.NewStateMachine("escrow-1", config, group, 99999, userSigner.Address(), verifier, testutil.MustMemoryStore(t, "escrow-1", userSigner.Address(), config, group, 99999))
	require.NoError(t, err)
	engine1 := stub.NewInferenceEngine()
	h1, err := host.NewHost(sm1, hostSigners[1], engine1, "escrow-1", group, nil, host.WithGrace(100))
	require.NoError(t, err)

	sm2, err := state.NewStateMachine("escrow-1", config, group, 100000, userSigner.Address(), verifier, testutil.MustMemoryStore(t, "escrow-1", userSigner.Address(), config, group, 100000))
	require.NoError(t, err)
	engine2 := stub.NewInferenceEngine()
	h2, err := host.NewHost(sm2, hostSigners[2], engine2, "escrow-1", group, nil, host.WithGrace(100))
	require.NoError(t, err)

	clients := []user.HostClient{
		&user.InProcessClient{Host: h0},
		&user.InProcessClient{Host: h1},
		&user.InProcessClient{Host: h2},
	}

	userSM, err := state.NewStateMachine("escrow-1", config, group, 100000, userSigner.Address(), verifier, testutil.MustMemoryStore(t, "escrow-1", userSigner.Address(), config, group, 100000))
	require.NoError(t, err)
	session, err := user.NewSession(userSM, userSigner, "escrow-1", group, clients, verifier)
	require.NoError(t, err)

	ctx := context.Background()
	params := defaultParams()

	_, err = session.SendInference(ctx, params)
	require.Error(t, err)
	require.ErrorIs(t, err, types.ErrPostStateRootMismatch)
}

func TestHTTP_GetSignatures(t *testing.T) {
	env := setupHTTPEnv(t, 3, 100000, 100)
	ctx := context.Background()
	params := defaultParams()

	_, err := env.session.SendInference(ctx, params)
	require.NoError(t, err)

	hostIdx := int(1 % uint64(len(env.group)))
	sigs, err := env.clients[hostIdx].GetSignatures(ctx, 1)
	require.NoError(t, err)
	require.NotEmpty(t, sigs, "should have own sig stored")
}

func TestAttack_UserCannotGossip(t *testing.T) {
	env := setupHTTPEnv(t, 3, 100000, 100)
	ctx := context.Background()

	userClient := httpTestClient(env.httpServers[0].URL, "escrow-1", env.userSigner)

	err := userClient.GossipNonce(ctx, 1, []byte("fake-hash"), []byte("fake-sig"), 0)
	require.Error(t, err)
	require.Contains(t, err.Error(), "403", "user should be forbidden from gossiping")

	err = userClient.GossipTxs(ctx, []*types.DevshardTx{testutil.StartTx(1)})
	require.Error(t, err)
	require.Contains(t, err.Error(), "403", "user should be forbidden from gossiping txs")
}

func TestAttack_GossipUnverifiedNonce(t *testing.T) {
	env := setupHTTPEnv(t, 3, 100000, 100)
	ctx := context.Background()

	diff := testutil.SignDiff(t, env.userSigner, "escrow-1", 1, []*types.DevshardTx{testutil.StartTx(1)})
	resp, err := env.clients[0].Send(ctx, host.HostRequest{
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
	require.NotEmpty(t, resp.StateHash)

	hostClient := httpTestClient(env.httpServers[1].URL, "escrow-1", env.signers[2])
	err = hostClient.GossipNonce(ctx, 1, []byte("fake-hash"), []byte("garbage-sig"), 2)
	require.Error(t, err, "gossip with invalid sig should be rejected")

	hostClient1 := httpTestClient(env.httpServers[1].URL, "escrow-1", env.signers[0])
	err = hostClient1.GossipNonce(ctx, 1, resp.StateHash, resp.StateSig, 0)
	require.NoError(t, err, "real gossip must not be rejected after fake was blocked")
}

func TestAttack_GossipEmptySigBypass(t *testing.T) {
	env := setupHTTPEnv(t, 3, 100000, 100)
	ctx := context.Background()

	diff := testutil.SignDiff(t, env.userSigner, "escrow-1", 1, []*types.DevshardTx{testutil.StartTx(1)})
	resp, err := env.clients[0].Send(ctx, host.HostRequest{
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
	require.NotEmpty(t, resp.StateHash)

	hostClient := httpTestClient(env.httpServers[1].URL, "escrow-1", env.signers[2])
	err = hostClient.GossipNonce(ctx, 1, []byte("fake-hash"), nil, 2)
	require.Error(t, err, "gossip with empty sig must be rejected")

	err = hostClient.GossipNonce(ctx, 1, []byte("fake-hash"), []byte("some-sig"), 99)
	require.Error(t, err, "gossip with invalid slot id must be rejected")

	hostClient1 := httpTestClient(env.httpServers[1].URL, "escrow-1", env.signers[0])
	err = hostClient1.GossipNonce(ctx, 1, resp.StateHash, resp.StateSig, 0)
	require.NoError(t, err, "real gossip must succeed after rejected bypass attempts")
}

func TestHTTP_T1_HonestRecovery_ConfirmStartReachesSessionAndPeer(t *testing.T) {
	for _, header := range []bool{false, true} {
		t.Run(timeoutClockName(header), func(t *testing.T) {
			t.Parallel()
			testHTTPHonestRecoveryConfirmStart(t, header)
		})
	}
}

func testHTTPHonestRecoveryConfirmStart(t *testing.T, header bool) {
	t.Helper()
	cfg := testutil.DefaultConfig(3)
	cfg.HeightsyncTimeoutClock = header
	env, rig := setupArmedHTTPEnv(t, 3, 1000000, 100, cfg)
	ctx := context.Background()

	prepared, err := env.session.PrepareInference(context.Background(), defaultParams())
	require.NoError(t, err)
	rig.raise(t, env.session, refusalDueHeight)
	nonce := prepared.Nonce()
	executorIdx := prepared.HostIdx()
	diffs := env.session.Diffs()
	_, err = env.hosts[executorIdx].HandleRequest(ctx, host.HostRequest{Diffs: diffs, Nonce: diffs[len(diffs)-1].Nonce})
	require.NoError(t, err)

	handleRecoveredRefusal(t, env.session, prepared.Nonce())

	recovery := confirmDiff(t, rig.journal(), nonce)
	require.Equal(t, 1, countConfirmStart(recovery.Txs, nonce), "recovery diff must carry exactly one ConfirmStart for the inference")
	got := findConfirmStart(recovery.Txs, nonce)
	require.NotNil(t, got)

	rec, ok := env.session.StateMachine().GetInference(nonce)
	require.True(t, ok)
	cs := got.GetConfirmStart()
	want := testutil.SignExecutorReceipt(t, env.signers[executorIdx], "escrow-1", nonce, rec.PromptHash, rec.Model, rec.InputLength, rec.MaxTokens,
		testutil.ReceiptStamp{Height: cs.ObservedHeight, Hash: cs.ObservedBlockHash, TimeMs: cs.ObservedTimeMs, StartedAt: rec.StartedAt, ConfirmedAt: cs.ConfirmedAt})
	require.Equal(t, want, cs.ExecutorSig, "session must copy the executor's receipt, not mint a new ConfirmStart")

	peer := rig.peerBefore(t, env, recovery.Nonce)
	require.Equal(t, types.StatusPending, peer.SnapshotState().Inferences[nonce].Status)

	_, err = peer.ApplyDiff(recovery)
	require.NoError(t, err)
	after := peer.SnapshotState().Inferences[nonce].Status
	if findFinish(recovery.Txs, nonce) != nil {
		require.Equal(t, types.StatusFinished, after)
		return
	}
	require.Equal(t, types.StatusStarted, after, "peer SM that only saw StartInference must apply ConfirmStart: Pending → Started")

	require.Eventually(t, func() bool {
		return findFinish(env.hosts[executorIdx].MempoolTxs(), nonce) != nil
	}, 5*time.Second, 20*time.Millisecond, "executor execution should queue FinishInference")
	finish := findFinish(env.hosts[executorIdx].MempoolTxs(), nonce)
	require.NotNil(t, finish)

	settlePeer := rig.peerBefore(t, env, recovery.Nonce)
	settle := testutil.SignDiff(t, env.userSigner, "escrow-1", recovery.Nonce, []*types.DevshardTx{got, finish})
	_, err = settlePeer.ApplyDiff(settle)
	require.NoError(t, err, "ConfirmStart + FinishInference sourced after challenge must apply")
	require.Equal(t, types.StatusFinished, settlePeer.SnapshotState().Inferences[nonce].Status)
}

func TestHTTP_T2_OmittedConfirmStart_VotingVerifiersRetainPoolCopy(t *testing.T) {
	env, rig := setupArmedHTTPEnv(t, 3, 1000000, 100)
	ctx := context.Background()

	prepared, err := env.session.PrepareInference(context.Background(), defaultParams())
	require.NoError(t, err)
	rig.raise(t, env.session, refusalDueHeight)
	executorIdx := prepared.HostIdx()
	nonce := prepared.Nonce()
	diffs := env.session.Diffs()
	_, err = env.hosts[executorIdx].HandleRequest(ctx, host.HostRequest{Diffs: diffs, Nonce: diffs[len(diffs)-1].Nonce})
	require.NoError(t, err)

	votes, recovery, _, err := env.session.CollectTimeoutVotes(ctx, prepared.Nonce(), types.TimeoutReason_TIMEOUT_REASON_REFUSED, refusedPayload(), env.session.TimeoutVerifiers(), env.session.Diffs())
	require.NoError(t, err)
	require.Empty(t, votes, "alive executor must cause verifiers to reject the timeout")
	require.NotNil(t, findConfirmStart(recovery, nonce), "reject votes must carry executor ConfirmStart")

	execConfirm := findConfirmStart(env.hosts[executorIdx].MempoolTxs(), nonce)
	require.NotNil(t, execConfirm)
	wantHash := types.TxHash(execConfirm)

	require.NoError(t, env.session.SendPendingDiff(ctx), "empty pending must still produce a follow-up diff")
	omitDiffs := rig.journal()
	require.GreaterOrEqual(t, len(omitDiffs), 2)
	require.Equal(t, 0, countConfirmStart(omitDiffs[len(omitDiffs)-1].Txs, nonce), "user-omitted diff must not include ConfirmStart")

	for i, h := range env.hosts {
		_, err := h.HandleRequest(ctx, host.HostRequest{Diffs: omitDiffs, Nonce: omitDiffs[len(omitDiffs)-1].Nonce})
		require.NoError(t, err, "host %d", i)
		rec, ok := h.SnapshotState().Inferences[nonce]
		require.True(t, ok, "host %d", i)
		require.Equal(t, types.StatusPending, rec.Status, "host %d collective state must stay Pending when ConfirmStart is omitted", i)
	}

	for i, h := range env.hosts {
		got := findConfirmStart(h.MempoolTxs(), nonce)
		if i == executorIdx {
			require.NotNil(t, got, "executor must still hold ConfirmStart")
			require.Equal(t, wantHash, types.TxHash(got))
			continue
		}
		require.NotNil(t, got, "voting verifier %d must retain ConfirmStart after omission", i)
		require.Equal(t, wantHash, types.TxHash(got), "verifier %d must keep the same hash as the executor", i)
	}

	peer := newPeerSM(t, env, 1000000)
	for _, d := range omitDiffs {
		_, err := peer.ApplyDiff(d)
		require.NoError(t, err)
	}
	require.Equal(t, types.StatusPending, peer.SnapshotState().Inferences[nonce].Status)

	honest := testutil.SignDiff(t, env.userSigner, "escrow-1", omitDiffs[len(omitDiffs)-1].Nonce+1, []*types.DevshardTx{execConfirm})
	_, err = peer.ApplyDiff(honest)
	require.NoError(t, err, "exact mempool ConfirmStart must still apply after omission")
	require.Equal(t, types.StatusStarted, peer.SnapshotState().Inferences[nonce].Status)
}

func refusedPayload() *host.InferencePayload {
	p := defaultParams()
	return &host.InferencePayload{
		Prompt:      p.Prompt,
		Model:       p.Model,
		InputLength: p.InputLength,
		MaxTokens:   p.MaxTokens,
		StartedAt:   p.StartedAt,
	}
}

func handleRecoveredRefusal(t *testing.T, session *user.Session, nonce uint64) user.TimeoutResult {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	result, err := session.HandleTimeout(ctx, nonce, time.Unix(0, 0), refusedPayload())
	rec := session.StateMachine().SnapshotState().Inferences[nonce]
	if err == nil {
		require.Equal(t, types.StatusFinished, rec.Status, "%+v", result)
		return result
	}
	require.ErrorIs(t, err, context.DeadlineExceeded, "a recovered receipt is not a timeout failure")
	require.Equal(t, "context_canceled", result.DetailReason)
	require.Equal(t, types.StatusStarted, rec.Status)
	return result
}

func confirmDiff(t *testing.T, diffs []types.Diff, inferenceID uint64) types.Diff {
	t.Helper()
	for _, d := range diffs {
		if findConfirmStart(d.Txs, inferenceID) != nil {
			return d
		}
	}
	require.FailNow(t, "no diff carries ConfirmStart", "inference %d", inferenceID)
	return types.Diff{}
}

func findConfirmStart(txs []*types.DevshardTx, inferenceID uint64) *types.DevshardTx {
	for _, tx := range txs {
		if cs := tx.GetConfirmStart(); cs != nil && cs.InferenceId == inferenceID {
			return tx
		}
	}
	return nil
}

func findFinish(txs []*types.DevshardTx, inferenceID uint64) *types.DevshardTx {
	for _, tx := range txs {
		if fi := tx.GetFinishInference(); fi != nil && fi.InferenceId == inferenceID {
			return tx
		}
	}
	return nil
}

func countConfirmStart(txs []*types.DevshardTx, inferenceID uint64) int {
	n := 0
	for _, tx := range txs {
		if cs := tx.GetConfirmStart(); cs != nil && cs.InferenceId == inferenceID {
			n++
		}
	}
	return n
}

func newPeerSM(t *testing.T, env *httpTestEnv, balance uint64) *state.StateMachine {
	t.Helper()
	smOpts := []state.SMOption{}
	if env.headers.rig != nil {
		smOpts = append(smOpts, state.WithHeaderTimes(env.headers))
	}
	sm, err := state.NewStateMachine(
		"escrow-1",
		env.config,
		env.group,
		balance,
		env.userSigner.Address(),
		signing.NewSecp256k1Verifier(),
		testutil.MustMemoryStore(t, "escrow-1", env.userSigner.Address(), env.config, env.group, balance),
		smOpts...,
	)
	require.NoError(t, err)
	return sm
}
