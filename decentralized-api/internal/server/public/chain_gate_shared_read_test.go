package public

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"decentralized-api/cosmosclient"

	"github.com/productscience/inference/x/inference/types"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// slowReadQueryServer blocks the queries behind the shared reads until release
// is closed and answers every other query at once.
type slowReadQueryServer struct {
	proofQueryServer
	started chan struct{}
	release chan struct{}
}

func (s *slowReadQueryServer) ParticipantsWithBalances(context.Context, *types.QueryParticipantsWithBalancesRequest) (*types.QueryParticipantsWithBalancesResponse, error) {
	close(s.started)
	<-s.release
	return &types.QueryParticipantsWithBalancesResponse{}, nil
}

func (s *slowReadQueryServer) GetCurrentEpoch(context.Context, *types.QueryGetCurrentEpochRequest) (*types.QueryGetCurrentEpochResponse, error) {
	close(s.started)
	<-s.release
	return nil, status.Error(codes.Unavailable, "no epoch in this test")
}

func (s *slowReadQueryServer) ModelsAll(context.Context, *types.QueryModelsAllRequest) (*types.QueryModelsAllResponse, error) {
	return &types.QueryModelsAllResponse{}, nil
}

// Test flow:
//  1. Start a server whose chain gate has one slot.
//  2. Request a participants route and block the chain query behind it, so that the caller waits for its shared read.
//  3. Request a gated route meanwhile and check that it gets the slot and answers 200.
func TestSharedReadRoutes_WaitingCallerHoldsNoGateSlot(t *testing.T) {
	for _, path := range []string{"/v1/participants", "/v1/epochs/current/participants"} {
		t.Run(path, func(t *testing.T) {
			queryServer := &slowReadQueryServer{started: make(chan struct{}), release: make(chan struct{})}
			queryClient, cleanup := newProofQueryClient(t, queryServer)
			defer cleanup()
			recorder := &cosmosclient.MockCosmosMessageClient{}
			recorder.On("NewInferenceQueryClient").Return(queryClient)

			s := NewServer(nil, newTestConfigManager(t), recorder, nil, nil, nil)
			s.chainReads = newChainGate(1, time.Millisecond)
			get := func(path string) int {
				rec := httptest.NewRecorder()
				s.e.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
				return rec.Code
			}

			waiting := make(chan struct{})
			go func() {
				defer close(waiting)
				get(path)
			}()
			<-queryServer.started
			gated := get("/v1/governance/models")
			close(queryServer.release)
			<-waiting

			require.Equal(t, http.StatusOK, gated)
		})
	}
}
