package public

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"common/utils"
	"decentralized-api/chainphase"
	"decentralized-api/cosmosclient"
	"decentralized-api/internal"
	"decentralized-api/internal/authzcache"

	"github.com/cosmos/cosmos-sdk/crypto/keys/secp256k1"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/labstack/echo/v4"
	"github.com/productscience/inference/x/inference/calculations"
	"github.com/productscience/inference/x/inference/types"
	"github.com/stretchr/testify/require"
)

type payloadQueryServer struct {
	proofQueryServer
	member         string
	inferenceEpoch uint64
	emptyEpoch     uint64
	epochCalls     atomic.Int64
	inferenceCalls atomic.Int64
}

func (s *payloadQueryServer) EpochGroupData(_ context.Context, req *types.QueryGetEpochGroupDataRequest) (*types.QueryGetEpochGroupDataResponse, error) {
	s.epochCalls.Add(1)
	if s.emptyEpoch != 0 && req.EpochIndex == s.emptyEpoch {
		return &types.QueryGetEpochGroupDataResponse{}, nil
	}
	return &types.QueryGetEpochGroupDataResponse{EpochGroupData: types.EpochGroupData{
		ValidationWeights: []*types.ValidationWeight{{MemberAddress: s.member}},
	}}, nil
}

func (s *payloadQueryServer) Inference(context.Context, *types.QueryGetInferenceRequest) (*types.QueryGetInferenceResponse, error) {
	s.inferenceCalls.Add(1)
	return &types.QueryGetInferenceResponse{Inference: types.Inference{EpochId: s.inferenceEpoch}}, nil
}

func getPayloadsForTest(t *testing.T, server *Server, validator string, epochId uint64, signer *testKey) int {
	t.Helper()
	const inferenceId = "inference-1"
	timestamp := time.Now().UnixNano()
	signature, err := calculations.Sign(signer, calculations.SignatureComponents{
		Payload:         inferenceId,
		EpochId:         epochId,
		Timestamp:       timestamp,
		TransferAddress: validator,
	}, calculations.Developer)
	require.NoError(t, err)

	req := httptest.NewRequest(http.MethodGet, "/v1/inference/payloads?inference_id="+inferenceId, nil)
	req.Header.Set(utils.XValidatorAddressHeader, validator)
	req.Header.Set(utils.XTimestampHeader, strconv.FormatInt(timestamp, 10))
	req.Header.Set(utils.XEpochIdHeader, strconv.FormatUint(epochId, 10))
	req.Header.Set(utils.AuthorizationHeader, signature)
	rec := httptest.NewRecorder()
	err = server.getInferencePayloads(echo.New().NewContext(req, rec))
	var httpErr *echo.HTTPError
	if errors.As(err, &httpErr) {
		return httpErr.Code
	}
	require.NoError(t, err)
	return rec.Code
}

func TestGetInferencePayloads_UnauthenticatedRequestsSkipChain(t *testing.T) {
	const epochId = uint64(5)
	memberKey := newTestKey()
	member := sdk.AccAddress(memberKey.key.PubKey().Address()).String()
	stranger := sdk.AccAddress(secp256k1.GenPrivKey().PubKey().Address()).String()

	queryServer := &payloadQueryServer{member: member, inferenceEpoch: epochId + 1}
	queryServer.pubkeyB64 = memberKey.GetPubKeyBase64()
	queryClient, cleanup := newProofQueryClient(t, queryServer)
	defer cleanup()

	mockRecorder := &cosmosclient.MockCosmosMessageClient{}
	mockRecorder.On("NewInferenceQueryClient").Return(queryClient)

	server := newPayloadTestServer(mockRecorder)

	for i := 0; i < 5; i++ {
		require.Equal(t, http.StatusServiceUnavailable, getPayloadsForTest(t, server, stranger, uint64(1000+i), newTestKey()))
	}
	require.Equal(t, int64(0), queryServer.epochCalls.Load())

	_, err := server.epochGroupDataCache.GetEpochGroupData(context.Background(), epochId)
	require.NoError(t, err)
	require.Equal(t, int64(1), queryServer.epochCalls.Load())

	for i := 0; i < 5; i++ {
		require.Equal(t, http.StatusUnauthorized, getPayloadsForTest(t, server, stranger, epochId, newTestKey()))
		require.Equal(t, http.StatusUnauthorized, getPayloadsForTest(t, server, member, epochId, newTestKey()))
	}
	require.Equal(t, int64(1), queryServer.epochCalls.Load())
	require.Equal(t, int64(0), queryServer.inferenceCalls.Load())

	require.Equal(t, http.StatusUnauthorized, getPayloadsForTest(t, server, member, epochId, memberKey))
	require.Equal(t, int64(1), queryServer.inferenceCalls.Load())
}

func newPayloadTestServer(recorder cosmosclient.CosmosMessageClient) *Server {
	return &Server{
		recorder:            recorder,
		authzCache:          authzcache.NewAuthzCache(recorder),
		epochGroupDataCache: internal.NewEpochGroupDataCache(recorder),
		inferenceReads:      newChainGate(inferenceReadSlots, 10*time.Millisecond),
	}
}

func TestWarmEpochMembers_ReachesEffectiveEpochDuringPoC(t *testing.T) {
	const upcoming = uint64(6)
	memberKey := newTestKey()
	member := sdk.AccAddress(memberKey.key.PubKey().Address()).String()

	queryServer := &payloadQueryServer{member: member, inferenceEpoch: upcoming - 2, emptyEpoch: upcoming}
	queryServer.pubkeyB64 = memberKey.GetPubKeyBase64()
	queryClient, cleanup := newProofQueryClient(t, queryServer)
	defer cleanup()

	mockRecorder := &cosmosclient.MockCosmosMessageClient{}
	mockRecorder.On("NewInferenceQueryClient").Return(queryClient)

	server := newPayloadTestServer(mockRecorder)
	server.phaseTracker = &chainphase.ChainPhaseTracker{}
	server.phaseTracker.Update(chainphase.BlockInfo{Height: 100}, &types.Epoch{Index: upcoming}, &types.EpochParams{}, true, nil)

	require.Equal(t, http.StatusServiceUnavailable, getPayloadsForTest(t, server, member, upcoming-1, memberKey))
	require.Eventually(t, func() bool {
		return server.epochGroupDataCache.HasEpochMembers(upcoming-1) && server.epochGroupDataCache.HasEpochMembers(upcoming-2)
	}, time.Second, time.Millisecond)
	require.False(t, server.epochGroupDataCache.HasEpochMembers(upcoming))
	require.True(t, server.isActiveValidator(member))

	require.Equal(t, http.StatusUnauthorized, getPayloadsForTest(t, server, member, upcoming-1, memberKey))
	require.Equal(t, http.StatusBadRequest, getPayloadsForTest(t, server, member, upcoming-3, memberKey))
	require.Equal(t, int64(1), queryServer.inferenceCalls.Load())
}

func TestGetInferencePayloads_BusyChainReturns503(t *testing.T) {
	const epochId = uint64(5)
	memberKey := newTestKey()
	member := sdk.AccAddress(memberKey.key.PubKey().Address()).String()

	queryServer := &payloadQueryServer{member: member, inferenceEpoch: epochId}
	queryServer.pubkeyB64 = memberKey.GetPubKeyBase64()
	queryClient, cleanup := newProofQueryClient(t, queryServer)
	defer cleanup()

	mockRecorder := &cosmosclient.MockCosmosMessageClient{}
	mockRecorder.On("NewInferenceQueryClient").Return(queryClient)

	server := newPayloadTestServer(mockRecorder)
	_, err := server.epochGroupDataCache.GetEpochGroupData(context.Background(), epochId)
	require.NoError(t, err)

	for i := 0; i < inferenceReadSlots; i++ {
		require.NotNil(t, server.inferenceReads.acquire(nil))
	}
	require.Equal(t, http.StatusServiceUnavailable, getPayloadsForTest(t, server, member, epochId, memberKey))
	require.Equal(t, int64(0), queryServer.inferenceCalls.Load())
}

func TestRateLimitKey(t *testing.T) {
	e := echo.New()
	e.IPExtractor = echo.ExtractIPFromRealIPHeader()
	key := func(remoteAddr, realIP, forwardedFor string) string {
		req := httptest.NewRequest(http.MethodPost, "/v1/poc/proofs", nil)
		req.RemoteAddr = remoteAddr
		if realIP != "" {
			req.Header.Set(echo.HeaderXRealIP, realIP)
		}
		if forwardedFor != "" {
			req.Header.Set(echo.HeaderXForwardedFor, forwardedFor)
		}
		id, err := rateLimitKey(e.NewContext(req, httptest.NewRecorder()))
		require.NoError(t, err)
		return id
	}

	require.Equal(t, "203.0.113.7", key("172.18.0.5:4000", "203.0.113.7", "1.2.3.4, 203.0.113.7"))
	require.Equal(t, "172.18.0.9", key("172.18.0.5:4000", "172.18.0.9", "1.2.3.4, 172.18.0.9"))
	require.Equal(t, "198.51.100.3", key("198.51.100.3:4000", "9.9.9.9", "9.9.9.9"))
	require.Equal(t, key("172.18.0.5:4000", "2001:db8:1:2::1", ""), key("172.18.0.5:4000", "2001:db8:1:2:ffff::9", ""))
	require.NotEqual(t, key("172.18.0.5:4000", "2001:db8:1:2::1", ""), key("172.18.0.5:4000", "2001:db8:1:3::1", ""))
}

func TestChainGate_HungHolderGivesItsSlotBack(t *testing.T) {
	gate := newChainGate(1, 10*time.Millisecond)
	gate.abandonTTL = 20 * time.Millisecond

	hung := gate.acquire(nil)
	require.NotNil(t, hung)
	require.Nil(t, gate.acquire(nil))

	var next *gateHold
	require.Eventually(t, func() bool {
		next = gate.acquire(nil)
		return next != nil
	}, time.Second, 5*time.Millisecond)
	require.Equal(t, int64(1), gate.abandoned.Load())

	hung.release()
	require.Equal(t, int64(0), gate.abandoned.Load())
	require.Equal(t, 1, len(gate.slots))
	next.release()
	require.Equal(t, 0, len(gate.slots))
}

func TestChainReadGate_LocalCallersHaveTheirOwnSlots(t *testing.T) {
	server := &Server{
		chainReads:      newChainGate(1, time.Millisecond),
		localChainReads: newChainGate(1, time.Millisecond),
	}
	e := echo.New()
	handler := gateMiddleware(server.chainReadGate)(func(c echo.Context) error { return c.NoContent(http.StatusOK) })
	call := func(remoteAddr, realIP string) int {
		req := httptest.NewRequest(http.MethodGet, "/v1/bridge/addresses", nil)
		req.RemoteAddr = remoteAddr
		if realIP != "" {
			req.Header.Set(echo.HeaderXRealIP, realIP)
		}
		rec := httptest.NewRecorder()
		err := handler(e.NewContext(req, rec))
		var httpErr *echo.HTTPError
		if errors.As(err, &httpErr) {
			return httpErr.Code
		}
		require.NoError(t, err)
		return rec.Code
	}

	require.NotNil(t, server.chainReads.acquire(nil))
	require.Equal(t, http.StatusServiceUnavailable, call("172.18.0.5:4000", "203.0.113.7"))
	require.Equal(t, http.StatusServiceUnavailable, call("203.0.113.7:4000", ""))
	require.Equal(t, http.StatusOK, call("172.18.0.9:4000", ""))
}

func TestGateMiddleware_FreesTheSlotBeforeWritingTheResponse(t *testing.T) {
	gate := newChainGate(1, time.Millisecond)
	slotsWhileWriting := -1
	handler := gateMiddleware(func(echo.Context) *chainGate { return gate })(func(c echo.Context) error {
		require.Equal(t, 1, len(gate.slots))
		c.Response().Before(func() { slotsWhileWriting = len(gate.slots) })
		return c.String(http.StatusOK, "body")
	})

	rec := httptest.NewRecorder()
	require.NoError(t, handler(echo.New().NewContext(httptest.NewRequest(http.MethodGet, "/v1/participants", nil), rec)))
	require.Equal(t, http.StatusOK, rec.Code)
	require.Equal(t, 0, slotsWhileWriting)
	require.Equal(t, 0, len(gate.slots))
}
