package queryapitest

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cosmos/cosmos-sdk/client/grpc/cmtservice"
	"github.com/golang/protobuf/proto"
	"github.com/labstack/echo/v4"
	inferencetypes "github.com/productscience/inference/x/inference/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"common/queryapi"
)

// These tests count the chain queries behind the two participants routes: how
// many reads a number of requests at once costs the node.

// -- GET /v1/participants --

// countingParticipantsServer counts scans (first pages) and can hold a scan
// open until the test lets it go.
type countingParticipantsServer struct {
	stubParticipantsServer
	scans atomic.Int64
	hold  chan struct{}
}

func (s *countingParticipantsServer) ParticipantsWithBalances(ctx context.Context, req *inferencetypes.QueryParticipantsWithBalancesRequest) (*inferencetypes.QueryParticipantsWithBalancesResponse, error) {
	if req.Pagination == nil || len(req.Pagination.Key) == 0 {
		s.scans.Add(1)
		if s.hold != nil {
			<-s.hold
		}
	}
	return s.stubParticipantsServer.ParticipantsWithBalances(ctx, req)
}

func newCountingParticipantsServer() *countingParticipantsServer {
	return &countingParticipantsServer{
		stubParticipantsServer: stubParticipantsServer{
			firstPage: []inferencetypes.ParticipantWithBalance{
				{Participant: inferencetypes.Participant{Address: "gonka1abc", Weight: 10}},
			},
		},
	}
}

// burst sends n requests at once through call and returns their status codes.
func burst(t *testing.T, n int, path string, call func(echo.Context) error) []int {
	t.Helper()
	codes := make([]int, n)
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			e := echo.New()
			rec := httptest.NewRecorder()
			c := e.NewContext(httptest.NewRequest(http.MethodGet, path, nil), rec)
			if err := call(c); err != nil {
				e.HTTPErrorHandler(err, c)
			}
			codes[i] = rec.Code
		}(i)
	}
	wg.Wait()
	return codes
}

func TestGetParticipants_BurstIsOneScan(t *testing.T) {
	srv := newCountingParticipantsServer()
	srv.hold = make(chan struct{})
	h := handlersWithInference(t, srv)

	done := make(chan []int, 1)
	go func() { done <- burst(t, 100, "/v1/participants", h.GetParticipants) }()

	require.Eventually(t, func() bool { return srv.scans.Load() == 1 }, 2*time.Second, time.Millisecond)
	// Let the rest of the burst arrive while the scan is still running.
	time.Sleep(50 * time.Millisecond)
	close(srv.hold)

	for _, code := range <-done {
		require.Equal(t, http.StatusOK, code)
	}
	assert.Equal(t, int64(1), srv.scans.Load(), "100 requests, one scan of the chain")
}

func TestGetParticipants_NextRequestReusesTheAnswer(t *testing.T) {
	srv := newCountingParticipantsServer()
	h := handlersWithInference(t, srv)

	for i := 0; i < 5; i++ {
		ctx, rec := echoContext(t, http.MethodGet, "/v1/participants?k"+string(rune('0'+i))+"=ZZZZ")
		require.NoError(t, h.GetParticipants(ctx))
		require.Equal(t, http.StatusOK, rec.Code)
		require.Contains(t, rec.Body.String(), "gonka1abc")
	}
	assert.Equal(t, int64(1), srv.scans.Load(), "a query string does not make a new scan")
}

func TestGetParticipants_ClientHangUpDoesNotRestartTheScan(t *testing.T) {
	srv := newCountingParticipantsServer()
	srv.hold = make(chan struct{})
	h := handlersWithInference(t, srv)

	// Ten clients ask and hang up while the scan is running.
	for i := 0; i < 10; i++ {
		ctx, _ := echoContext(t, http.MethodGet, "/v1/participants")
		reqCtx, hangUp := context.WithCancel(context.Background())
		ctx.SetRequest(ctx.Request().WithContext(reqCtx))
		errc := make(chan error, 1)
		go func() { errc <- h.GetParticipants(ctx) }()
		require.Eventually(t, func() bool { return srv.scans.Load() == 1 }, 2*time.Second, time.Millisecond)
		hangUp()
		require.Error(t, <-errc)
	}
	require.Equal(t, int64(1), srv.scans.Load(), "hanging up neither stops the scan nor starts another")

	close(srv.hold)

	// The scan they started finishes and serves the next caller.
	require.Eventually(t, func() bool {
		ctx, rec := echoContext(t, http.MethodGet, "/v1/participants")
		return h.GetParticipants(ctx) == nil && rec.Code == http.StatusOK
	}, 2*time.Second, 5*time.Millisecond)
	assert.Equal(t, int64(1), srv.scans.Load())
}

// -- GET /v1/epochs/{epoch}/participants --

type countingEpochInference struct {
	stubEpochParticipantsInference
	currentEpochCalls atomic.Int64
}

func (s *countingEpochInference) GetCurrentEpoch(context.Context, *inferencetypes.QueryGetCurrentEpochRequest) (*inferencetypes.QueryGetCurrentEpochResponse, error) {
	s.currentEpochCalls.Add(1)
	return &inferencetypes.QueryGetCurrentEpochResponse{Epoch: 1}, nil
}

// countingEpochComet counts loads (proof queries) and can hold one open.
type countingEpochComet struct {
	stubEpochParticipantsComet
	loads atomic.Int64
	hold  chan struct{}
}

func (s *countingEpochComet) ABCIQuery(ctx context.Context, req *cmtservice.ABCIQueryRequest) (*cmtservice.ABCIQueryResponse, error) {
	if req.Prove {
		s.loads.Add(1)
		if s.hold != nil {
			<-s.hold
		}
	}
	return s.stubEpochParticipantsComet.ABCIQuery(ctx, req)
}

// newCountingEpochComet fills the stub's value up front. The stub fills it on
// first use, which is a data race once two loads run at the same time.
func newCountingEpochComet(t *testing.T, hold chan struct{}) *countingEpochComet {
	t.Helper()
	value, err := proto.Marshal(&inferencetypes.ActiveParticipants{CreatedAtBlockHeight: 100, EpochGroupId: 1})
	require.NoError(t, err)
	return &countingEpochComet{
		stubEpochParticipantsComet: stubEpochParticipantsComet{value: value},
		hold:                       hold,
	}
}

func epochParticipantsCall(h *queryapi.Handlers, epoch string) func(echo.Context) error {
	return func(c echo.Context) error { return h.GetEpochParticipants(c, epoch) }
}

func TestGetEpochParticipants_BurstForCurrentIsOneLoad(t *testing.T) {
	inf := &countingEpochInference{}
	comet := newCountingEpochComet(t, make(chan struct{}))
	h := handlersWithInferenceAndComet(t, inf, comet)

	done := make(chan []int, 1)
	go func() {
		done <- burst(t, 100, "/v1/epochs/current/participants", epochParticipantsCall(h, "current"))
	}()

	require.Eventually(t, func() bool { return comet.loads.Load() == 1 }, 2*time.Second, time.Millisecond)
	time.Sleep(50 * time.Millisecond)
	close(comet.hold)

	for _, code := range <-done {
		require.Equal(t, http.StatusOK, code)
	}
	assert.Equal(t, int64(1), comet.loads.Load(), "100 requests, one load")
	assert.Equal(t, int64(1), inf.currentEpochCalls.Load(), "the current epoch is resolved inside that one load")
}

func TestGetEpochParticipants_OneEpochWrittenTwoWaysIsOneEntry(t *testing.T) {
	comet := newCountingEpochComet(t, nil)
	h := handlersWithInferenceAndComet(t, &countingEpochInference{}, comet)

	for _, epoch := range []string{"1", "01", "001", "1"} {
		ctx, rec := echoContext(t, http.MethodGet, "/v1/epochs/"+epoch+"/participants")
		require.NoError(t, h.GetEpochParticipants(ctx, epoch))
		require.Equal(t, http.StatusOK, rec.Code)
	}
	assert.Equal(t, int64(1), comet.loads.Load())
}

func TestGetEpochParticipants_BadEpochReachesNoChain(t *testing.T) {
	inf := &countingEpochInference{}
	comet := newCountingEpochComet(t, nil)
	h := handlersWithInferenceAndComet(t, inf, comet)

	for _, epoch := range []string{"0", "", "latest", "-1", "1e3"} {
		ctx, _ := echoContext(t, http.MethodGet, "/v1/epochs/x/participants")
		err := h.GetEpochParticipants(ctx, epoch)
		var httpErr *echo.HTTPError
		require.ErrorAs(t, err, &httpErr, "epoch %q", epoch)
		require.Equal(t, http.StatusBadRequest, httpErr.Code, "epoch %q", epoch)
	}
	assert.Zero(t, comet.loads.Load())
	assert.Zero(t, inf.currentEpochCalls.Load())
}

func TestGetEpochParticipants_ManyEpochNumbersAreRefusedNotQueued(t *testing.T) {
	comet := newCountingEpochComet(t, make(chan struct{}))
	h := handlersWithInferenceAndComet(t, &countingEpochInference{}, comet)

	// 60 different epoch numbers at once, while the chain is slow to answer.
	const epochs = 60
	var refused, answered atomic.Int64
	var wg sync.WaitGroup
	for i := 0; i < epochs; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			epoch := string(rune('1'+i/10)) + string(rune('0'+i%10))
			e := echo.New()
			rec := httptest.NewRecorder()
			c := e.NewContext(httptest.NewRequest(http.MethodGet, "/v1/epochs/"+epoch+"/participants", nil), rec)
			if err := h.GetEpochParticipants(c, epoch); err != nil {
				e.HTTPErrorHandler(err, c)
			}
			switch rec.Code {
			case http.StatusServiceUnavailable:
				refused.Add(1)
			case http.StatusOK:
				answered.Add(1)
			}
		}(i)
	}

	// Eight loads reach the chain. The others are refused as busy: at once past
	// the waiting line, or after the wait for a slot.
	const atOnce = 8
	require.Eventually(t, func() bool { return refused.Load() == epochs-atOnce }, 10*time.Second, 10*time.Millisecond)
	require.Equal(t, int64(atOnce), comet.loads.Load(), "never more than eight loads on the chain at once")

	close(comet.hold)
	wg.Wait()
	assert.Equal(t, int64(atOnce), answered.Load())
	assert.Equal(t, int64(atOnce), comet.loads.Load())
}
