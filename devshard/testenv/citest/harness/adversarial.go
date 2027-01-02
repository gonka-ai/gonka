package harness

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/tls"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"

	"common/chain"
	"devshard/signing"
	"devshard/testenv/config"
	"devshard/testenv/mockchain/adminface"
	"devshard/testenv/mockopenai"
	"devshard/transport"
	"devshard/transport/rpcpb"
	"devshard/transport/rpcpb/rpcpbconnect"

	"connectrpc.com/connect"
	inferencetypes "github.com/productscience/inference/x/inference/types"
	"github.com/stretchr/testify/require"
	"golang.org/x/net/http2"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/protobuf/proto"
)

const (
	gatewayStatusPollInterval = 500 * time.Millisecond
	rotationWatchWindow       = 30 * time.Second
)

// BootAdversarialStack boots the standard stack and waits for gateway chat readiness.
func BootAdversarialStack(t *testing.T, prefix string) (*Stack, *config.File, Endpoints) {
	t.Helper()
	stack, cfg, eps := BootStack(t, prefix)
	client := GatewayChatClient()
	WaitStackHealthy(t, stack, eps)
	WaitGatewayChatReady(t, client, eps.GatewayHTTP, 3*time.Minute, stack)
	WaitGETOK(t, client, eps.RouterHTTP+"/"+cfg.Versiond.VersionName+"/healthz", 5*time.Minute, "devshardd health via router", stack)
	return stack, cfg, eps
}

// BootErrorMissAdversarialStack boots HA + two solos so error-finish-miss
// votes from two non-executor identities exceed VoteThreshold.
func BootErrorMissAdversarialStack(t *testing.T, prefix string) (*Stack, *config.File, Endpoints) {
	t.Helper()
	stack, cfg, eps := BootErrorMissStack(t, prefix)
	client := GatewayChatClient()
	WaitStackHealthy(t, stack, eps)
	WaitGatewayChatReady(t, client, eps.GatewayHTTP, 3*time.Minute, stack)
	WaitGETOK(t, client, eps.RouterHTTP+"/"+cfg.Versiond.VersionName+"/healthz", 5*time.Minute, "devshardd health via router", stack)
	return stack, cfg, eps
}

// PatchMockOpenAIFault posts runtime fault knobs to mock-openai /testenv/fault.
func PatchMockOpenAIFault(t *testing.T, client *http.Client, mockOpenAIURL string, patch mockopenai.FaultPatch) {
	t.Helper()
	if client == nil {
		client = HTTPClient()
	}
	data, err := json.Marshal(patch)
	require.NoError(t, err)
	resp, err := client.Post(mockOpenAIURL+"/testenv/fault", "application/json", bytes.NewReader(data))
	require.NoError(t, err)
	defer resp.Body.Close()
	require.Equal(t, http.StatusOK, resp.StatusCode, "POST mock-openai /testenv/fault")
}

// ResetMockOpenAIFault clears mock-openai fault injection knobs.
func ResetMockOpenAIFault(t *testing.T, client *http.Client, mockOpenAIURL string) {
	t.Helper()
	zero := 0
	f := false
	empty := ""
	PatchMockOpenAIFault(t, client, mockOpenAIURL, mockopenai.FaultPatch{
		LatencyMs:           &zero,
		StreamTTFTMs:        &zero,
		HTTPStatus:          &zero,
		DropFirstChunk:      &f,
		PartialStream:       &f,
		SSEErrorMessage:     &empty,
		StreamChunkDelay:    &zero,
		PauseStream:         &f,
		StreamErrorEnvelope: &f,
	})
}

func ReleaseMockOpenAIStreams(t *testing.T, client *http.Client, mockOpenAIURL string) {
	t.Helper()
	if client == nil {
		client = HTTPClient()
	}
	resp, err := client.Post(mockOpenAIURL+"/testenv/stream/release", "application/json", nil)
	require.NoError(t, err)
	defer resp.Body.Close()
	require.Equal(t, http.StatusOK, resp.StatusCode, "POST mock-openai stream release")
}

// PatchTestenvGrantees replaces warm-key grantees for a validator via mock-dapi.
func PatchTestenvGrantees(t *testing.T, client *http.Client, mockDapiHTTP string, req adminface.GranteesRequest) {
	t.Helper()
	if client == nil {
		client = HTTPClient()
	}
	data, err := json.Marshal(req)
	require.NoError(t, err)
	resp, err := client.Post(mockDapiHTTP+"/testenv/grantees", "application/json", bytes.NewReader(data))
	require.NoError(t, err)
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	require.Equal(t, http.StatusOK, resp.StatusCode, "POST /testenv/grantees: %s", string(body))
}

// RequireWarmKeyRevoked asserts the warm grantee is no longer authorized for a validator granter.
func RequireWarmKeyRevoked(t *testing.T, eps Endpoints, granter, warmAddress string) {
	t.Helper()
	conn := dialMockChainGRPC(t, eps.MockChainGRPC)
	c := chain.NewFromConn(conn)
	resp, err := c.InferenceQueryClient().GranteesByMessageType(context.Background(), &inferencetypes.QueryGranteesByMessageTypeRequest{
		GranterAddress: granter,
		MessageTypeUrl: "/inference.inference.MsgStartInference",
	})
	require.NoError(t, err)
	for _, g := range resp.GetGrantees() {
		require.NotEqual(t, warmAddress, g.GetAddress(), "warm key still authorized for %s", granter)
	}
}

// RequireWarmKeyTransportAccepted exercises the real signed Connect handshake.
// This complements the negative probe: a permission error is meaningful only
// after the same path accepted a granted key.
func RequireWarmKeyTransportAccepted(t *testing.T, stack *Stack, cfg *config.File, eps Endpoints, warmPrivateKeyHex string) {
	t.Helper()
	escrowID := GetGatewayEscrowID(t, nil, eps.GatewayHTTP)
	signer, err := signing.SignerFromHex(warmPrivateKeyHex)
	require.NoError(t, err)
	base := strings.TrimRight(stack.RouterH2HTTP(t), "/") + "/devshard/" + cfg.Versiond.VersionName + "/sessions/" + escrowID + "/rpc"
	auth := rpcpbconnect.NewPeerAuthServiceClient(routerH2Client(t), base, connect.WithGRPC())
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	resp, err := auth.Attach(ctx, connect.NewRequest(signedWarmKeyAttach(t, signer, cfg.Hosts[0].Address)))
	require.NoError(t, err)
	require.NotEmpty(t, resp.Msg.GetSessionToken())
}

// RequireWarmKeyTransportRejected asserts Connect gossip denies a revoked warm key.
// Echo POST /sessions/:id/gossip/nonce is retired (410 before auth). Peers call
// GossipService.Nonce. Membership is VerifyWarmKey: Attach runs it before a
// token exists, and Nonce runs it again for a peer that already has one.
// A revoked grantee therefore comes back permission-denied. A valid key is
// not: this does not accept "no handshake" (unauthenticated), which every
// caller without a token would see.
func RequireWarmKeyTransportRejected(t *testing.T, stack *Stack, cfg *config.File, eps Endpoints, warmPrivateKeyHex string) {
	t.Helper()
	require.NotNil(t, stack)
	require.NotNil(t, cfg)
	require.NotEmpty(t, cfg.Hosts)
	hostAddr := cfg.Hosts[0].Address
	require.NotEmpty(t, hostAddr, "host address")
	version := cfg.Versiond.VersionName
	if version == "" {
		version = "v2"
	}
	escrowID := GetGatewayEscrowID(t, nil, eps.GatewayHTTP)
	signer, err := signing.SignerFromHex(warmPrivateKeyHex)
	require.NoError(t, err)

	base := strings.TrimRight(stack.RouterH2HTTP(t), "/") + "/devshard/" + version + "/sessions/" + escrowID + "/rpc"
	httpClient := routerH2Client(t)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	auth := rpcpbconnect.NewPeerAuthServiceClient(httpClient, base, connect.WithGRPC())
	attachReq := connect.NewRequest(signedWarmKeyAttach(t, signer, hostAddr))
	attachResp, err := auth.Attach(ctx, attachReq)
	if err != nil {
		require.Equal(t, connect.CodePermissionDenied, connect.CodeOf(err),
			"revoked warm key must be permission-denied at Connect attach (gossip's membership gate): %v", err)
		return
	}
	require.NotNil(t, attachResp)
	require.NotEmpty(t, attachResp.Msg.GetSessionToken())

	payload, err := proto.Marshal(&rpcpb.GossipNonceRequest{Nonce: 1, StateSig: []byte{0}})
	require.NoError(t, err)
	env, err := transport.SignEnvelope(signer, escrowID, payload, time.Now().Unix())
	require.NoError(t, err)
	nonceReq := connect.NewRequest(env)
	transport.SetSessionHeader(nonceReq.Header(), attachResp.Msg.GetSessionToken())
	gossip := rpcpbconnect.NewGossipServiceClient(httpClient, base, connect.WithGRPC())
	_, err = gossip.Nonce(ctx, nonceReq)
	require.Equal(t, connect.CodePermissionDenied, connect.CodeOf(err),
		"revoked warm key must be permission-denied on Connect gossip: %v", err)
}

func signedWarmKeyAttach(t *testing.T, signer signing.Signer, hostAddr string) *rpcpb.AttachRequest {
	t.Helper()
	nonce := make([]byte, 16)
	_, err := rand.Read(nonce)
	require.NoError(t, err)
	ts := time.Now().Unix()
	sig, err := transport.SignAttach(signer, hostAddr, ts, signer.Address(), nonce, transport.AttachProtocolVersion, nil)
	require.NoError(t, err)
	return &rpcpb.AttachRequest{
		PeerAddress:     signer.Address(),
		AttachNonce:     nonce,
		ProtocolVersion: transport.AttachProtocolVersion,
		Signature:       sig,
		HostAddress:     hostAddr,
		Timestamp:       ts,
	}
}

// routerH2Client speaks prior-knowledge HTTP/2 to versiond-router's h2 bind.
func routerH2Client(t *testing.T) *http.Client {
	t.Helper()
	tr := &http2.Transport{
		AllowHTTP: true,
		DialTLSContext: func(ctx context.Context, network, addr string, _ *tls.Config) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, network, addr)
		},
	}
	t.Cleanup(tr.CloseIdleConnections)
	return &http.Client{Transport: tr, Timeout: 20 * time.Second}
}

// DialMockChainGRPC dials the mock-chain inference gRPC port from a citest config.
func DialMockChainGRPC(t *testing.T, eps Endpoints) *grpc.ClientConn {
	t.Helper()
	return dialMockChainGRPC(t, eps.MockChainGRPC)
}

func dialMockChainGRPC(t *testing.T, addr string) *grpc.ClientConn {
	t.Helper()
	conn, err := grpc.NewClient(addr, grpc.WithTransportCredentials(insecure.NewCredentials()))
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	return conn
}

// RequireEscrowSettledOnChain queries mock-chain gRPC and requires the escrow is marked settled.
func RequireEscrowSettledOnChain(t *testing.T, eps Endpoints, id uint64) {
	t.Helper()
	conn := dialMockChainGRPC(t, eps.MockChainGRPC)
	c := chain.NewFromConn(conn)
	resp, err := c.InferenceQueryClient().DevshardEscrow(context.Background(), &inferencetypes.QueryGetDevshardEscrowRequest{Id: id})
	require.NoError(t, err)
	require.True(t, resp.GetFound(), "escrow %d not found on mock-chain", id)
	require.True(t, resp.GetEscrow().GetSettled(), "escrow %d not settled on mock-chain", id)
}

// PatchTestenvEscrowSettle marks an escrow settled on mock-chain (via mock-dapi proxy).
func PatchTestenvEscrowSettle(t *testing.T, client *http.Client, mockDapiHTTP string, id uint64) {
	t.Helper()
	if client == nil {
		client = HTTPClient()
	}
	data, err := json.Marshal(adminface.EscrowRequest{ID: &id, Settle: true})
	require.NoError(t, err)
	resp, err := client.Post(mockDapiHTTP+"/testenv/escrow", "application/json", bytes.NewReader(data))
	require.NoError(t, err)
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	require.Equal(t, http.StatusOK, resp.StatusCode, "POST /testenv/escrow: %s", string(body))
}

// WaitGatewayEscrowRetired polls GET /v1/status until escrowID is no longer a routable escrow.
func WaitGatewayEscrowRetired(t *testing.T, client *http.Client, gatewayURL, escrowID string, timeout time.Duration) {
	t.Helper()
	if timeout == 0 {
		timeout = 2 * time.Minute
	}
	require.NotEmpty(t, escrowID)
	ok := AssertEventually(t, timeout, gatewayStatusPollInterval, func() bool {
		escrows, err := GetGatewayStatusEscrows(client, gatewayURL)
		return err == nil && !statusListsEscrow(escrows, escrowID)
	})
	require.True(t, ok, "escrow %s still routable on /v1/status after %s", escrowID, timeout)
}

// RequireGatewayEscrowNotRotated asserts /v1/status picked up no new escrow after previousEscrowID died: it either still lists previousEscrowID alone or lists nothing.
func RequireGatewayEscrowNotRotated(t *testing.T, client *http.Client, gatewayURL, previousEscrowID string) {
	t.Helper()
	deadline := time.Now().Add(rotationWatchWindow)
	for {
		escrows, err := GetGatewayStatusEscrows(client, gatewayURL)
		require.NoError(t, err)
		if len(escrows) == 0 {
			return
		}
		for _, escrow := range escrows {
			require.Equal(t, previousEscrowID, escrow.EscrowID, "gateway silently rotated to a new escrow after stale settlement")
		}
		if time.Now().After(deadline) {
			t.Logf("gateway still routes escrow %s after settle (not rotated)", previousEscrowID)
			return
		}
		time.Sleep(gatewayStatusPollInterval)
	}
}

// PatchAdversarialFastTimeouts lowers refusal/execution timeouts so gateway adversarial paths fail quickly.
func PatchAdversarialFastTimeouts(t *testing.T, client *http.Client, mockDapiHTTP string) {
	t.Helper()
	refusal := int64(5)
	execution := int64(8)
	PatchTestenvParams(t, client, mockDapiHTTP, adminface.ParamsRequest{
		RefusalTimeout:   &refusal,
		ExecutionTimeout: &execution,
	})
	time.Sleep(8 * time.Second)
}

func PostGatewayChatExpectStatus(t *testing.T, client *http.Client, gatewayURL, adminAPIKey string, req ChatCompletionRequest, wantStatus int) {
	t.Helper()
	if client == nil {
		client = GatewayChatClient()
	}
	data, err := json.Marshal(req)
	require.NoError(t, err)
	httpReq, err := http.NewRequest(http.MethodPost, gatewayURL+"/v1/chat/completions", bytes.NewReader(data))
	require.NoError(t, err)
	httpReq.Header.Set("Content-Type", "application/json")
	setAdminBearer(httpReq, adminAPIKey)
	resp, err := client.Do(httpReq)
	require.NoError(t, err)
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	require.Equal(t, wantStatus, resp.StatusCode, "POST /v1/chat/completions: %s", string(body))
}

func postGatewayChatHTTPStatus(client *http.Client, gatewayURL, adminAPIKey string, req ChatCompletionRequest) (status int, transportErr error, body string) {
	if client == nil {
		client = &http.Client{Timeout: 2 * time.Minute}
	}
	data, err := json.Marshal(req)
	if err != nil {
		return 0, err, ""
	}
	httpReq, err := http.NewRequest(http.MethodPost, gatewayURL+"/v1/chat/completions", bytes.NewReader(data))
	if err != nil {
		return 0, err, ""
	}
	httpReq.Header.Set("Content-Type", "application/json")
	setAdminBearer(httpReq, adminAPIKey)
	resp, err := client.Do(httpReq)
	if err != nil {
		return 0, err, ""
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, nil, string(raw)
}

// PostGatewayChatExpectFailure posts non-stream chat and requires HTTP status >= 400 or transport timeout.
func PostGatewayChatExpectFailure(t *testing.T, client *http.Client, gatewayURL, adminAPIKey string, req ChatCompletionRequest) int {
	t.Helper()
	status, transportErr, body := postGatewayChatHTTPStatus(client, gatewayURL, adminAPIKey, req)
	if transportErr != nil {
		t.Logf("citest: gateway chat failed with transport error: %v", transportErr)
		return 0
	}
	if status >= 400 {
		return status
	}
	t.Fatalf("expected gateway error, got %d: %s", status, body)
	return status
}

// PostGatewayChatFailure posts non-stream chat and requires HTTP status >= 400.
// Unlike PostGatewayChatExpectFailure, a transport timeout is a test failure.
func PostGatewayChatFailure(t *testing.T, client *http.Client, gatewayURL, adminAPIKey string, req ChatCompletionRequest) (int, string) {
	t.Helper()
	status, transportErr, body := postGatewayChatHTTPStatus(client, gatewayURL, adminAPIKey, req)
	require.NoError(t, transportErr, "gateway chat transport error")
	require.GreaterOrEqual(t, status, 400, "expected gateway error body, got %d: %s", status, body)
	return status, body
}

// WaitGatewayChatExpectFailure polls until gateway chat returns HTTP >= 400 or a transport error.
// Each attempt uses a unique request body so a single early 200 cannot freeze the
// wait on gateway chat-response cache hits (TTL is long).
func WaitGatewayChatExpectFailure(t *testing.T, client *http.Client, gatewayURL, adminAPIKey string, req ChatCompletionRequest, wait time.Duration) int {
	t.Helper()
	if client == nil {
		client = GatewayChatClient()
	}
	var status int
	var lastBody string
	attempt := 0
	ok := AssertEventually(t, wait, 2*time.Second, func() bool {
		attempt++
		var transportErr error
		status, transportErr, lastBody = postGatewayChatHTTPStatus(client, gatewayURL, adminAPIKey, uniquifyChatRequest(req, attempt))
		if transportErr != nil {
			lastBody = transportErr.Error()
			return true
		}
		return status >= 400
	})
	require.True(t, ok, "gateway chat did not fail within %s (last status=%d body=%s)", wait, status, lastBody)
	if status == 0 && lastBody != "" {
		t.Logf("citest: gateway chat failed with transport error: %s", lastBody)
		return 0
	}
	require.NotEqual(t, http.StatusOK, status, "gateway chat should not succeed on stale settled escrow: %s", lastBody)
	return status
}

// uniquifyChatRequest returns a shallow copy of req whose last user message
// content is tagged with attempt, changing the gateway chat cache key.
func uniquifyChatRequest(req ChatCompletionRequest, attempt int) ChatCompletionRequest {
	out := req
	if len(req.Messages) == 0 {
		out.Messages = []ChatMessage{{Role: "user", Content: fmt.Sprintf("citest-unique-%d", attempt)}}
		return out
	}
	msgs := make([]ChatMessage, len(req.Messages))
	copy(msgs, req.Messages)
	last := len(msgs) - 1
	msgs[last].Content = fmt.Sprintf("%s [citest-attempt-%d]", msgs[last].Content, attempt)
	out.Messages = msgs
	return out
}
