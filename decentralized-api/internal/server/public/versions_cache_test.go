package public

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"decentralized-api/cosmosclient"

	"github.com/cosmos/cosmos-sdk/client/grpc/cmtservice"
	"github.com/labstack/echo/v4"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
)

type countingCometClient struct {
	cmtservice.ServiceClient
	nodeInfoCalls int
}

func (c *countingCometClient) GetNodeInfo(context.Context, *cmtservice.GetNodeInfoRequest, ...grpc.CallOption) (*cmtservice.GetNodeInfoResponse, error) {
	c.nodeInfoCalls++
	return &cmtservice.GetNodeInfoResponse{ApplicationVersion: &cmtservice.VersionInfo{}}, nil
}

// Test flow:
// 1. Serve /v1/versions on a fake clock: the first request builds the response.
// 2. Advance 14 s, just under the 15 s TTL: the cached response is served and nothing is rebuilt.
// 3. Advance 2 s more, past 15 s since the build: the response is rebuilt, so gateways see fresh per-node state.
func TestVersionsCacheExpiresAfterFifteenSeconds(t *testing.T) {
	comet := &countingCometClient{}
	mc := &cosmosclient.MockCosmosMessageClient{}
	mc.On("NewCometQueryClient").Return(comet)
	mc.On("GetContext").Return(nil)

	clock := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	s := &Server{e: echo.New(), recorder: mc, versionsCache: newVersionsCache()}
	s.versionsCache.now = func() time.Time { return clock }

	serve := func() {
		rec := httptest.NewRecorder()
		c := s.e.NewContext(httptest.NewRequest(http.MethodGet, "/v1/versions", nil), rec)
		require.NoError(t, s.getVersions(c))
		require.Equal(t, http.StatusOK, rec.Code)
	}

	serve()
	require.Equal(t, 1, comet.nodeInfoCalls, "first request builds the response")

	clock = clock.Add(14 * time.Second)
	serve()
	require.Equal(t, 1, comet.nodeInfoCalls, "response younger than 15 s is served from cache")

	clock = clock.Add(2 * time.Second)
	serve()
	require.Equal(t, 2, comet.nodeInfoCalls, "response older than 15 s is rebuilt")
}
