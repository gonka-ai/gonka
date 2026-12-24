package internal

import (
	"context"
	"net"
	"sync"
	"testing"

	"decentralized-api/cosmosclient"

	"github.com/productscience/inference/x/inference/types"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/test/bufconn"
)

type mutableEpochGroupQueryServer struct {
	types.UnimplementedQueryServer
	mu   sync.Mutex
	data types.EpochGroupData
}

func (s *mutableEpochGroupQueryServer) EpochGroupData(
	_ context.Context,
	_ *types.QueryGetEpochGroupDataRequest,
) (*types.QueryGetEpochGroupDataResponse, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return &types.QueryGetEpochGroupDataResponse{EpochGroupData: s.data}, nil
}

func (s *mutableEpochGroupQueryServer) set(data types.EpochGroupData) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.data = data
}

func startEpochGroupCacheTestServer(t *testing.T, srv types.QueryServer) (*grpc.ClientConn, func()) {
	t.Helper()
	listener := bufconn.Listen(1 << 20)
	server := grpc.NewServer()
	types.RegisterQueryServer(server, srv)
	go func() { _ = server.Serve(listener) }()
	dialer := func(context.Context, string) (net.Conn, error) { return listener.Dial() }
	conn, err := grpc.DialContext(context.Background(), "bufnet", grpc.WithContextDialer(dialer), grpc.WithInsecure())
	require.NoError(t, err)
	cleanup := func() { server.Stop(); _ = listener.Close(); _ = conn.Close() }
	return conn, cleanup
}

func TestIsActiveParticipant_RefetchesEmptyCachedEpoch(t *testing.T) {
	queryServer := &mutableEpochGroupQueryServer{
		data: types.EpochGroupData{
			// Epoch start: models may exist before ValidationWeights are assigned.
			SubGroupModels: []string{"Qwen/Qwen2.5-7B-Instruct"},
		},
	}
	conn, cleanup := startEpochGroupCacheTestServer(t, queryServer)
	t.Cleanup(cleanup)

	mockCosmos := &cosmosclient.MockCosmosMessageClient{}
	mockCosmos.On("NewInferenceQueryClient").Return(types.NewQueryClient(conn))

	cache := NewEpochGroupDataCache(mockCosmos)

	// First fetch (as refreshModelValidationThresholds does at epoch start) caches 0 participants.
	_, err := cache.GetEpochGroupData(context.Background(), 2)
	require.NoError(t, err)

	active, err := cache.IsActiveParticipant(context.Background(), 2, "gonka1participant")
	require.NoError(t, err)
	require.False(t, active)

	// Later, members are assigned on-chain.
	queryServer.set(types.EpochGroupData{
		SubGroupModels: []string{"Qwen/Qwen2.5-7B-Instruct"},
		ValidationWeights: []*types.ValidationWeight{
			{MemberAddress: "gonka1participant"},
		},
	})

	active, err = cache.IsActiveParticipant(context.Background(), 2, "gonka1participant")
	require.NoError(t, err)
	require.True(t, active, "empty pre-member cache must be refreshed once ValidationWeights exist")
}

func TestIsCachedActiveParticipant_NeverQueriesChain(t *testing.T) {
	queryServer := &mutableEpochGroupQueryServer{
		data: types.EpochGroupData{
			ValidationWeights: []*types.ValidationWeight{
				{MemberAddress: "gonka1participant"},
			},
		},
	}
	conn, cleanup := startEpochGroupCacheTestServer(t, queryServer)
	t.Cleanup(cleanup)

	mockCosmos := &cosmosclient.MockCosmosMessageClient{}
	mockCosmos.On("NewInferenceQueryClient").Return(types.NewQueryClient(conn))

	cache := NewEpochGroupDataCache(mockCosmos)

	require.False(t, cache.HasEpochMembers(2))
	require.False(t, cache.IsCachedActiveParticipant("gonka1participant"))
	mockCosmos.AssertNotCalled(t, "NewInferenceQueryClient")

	_, err := cache.GetEpochGroupData(context.Background(), 2)
	require.NoError(t, err)

	require.True(t, cache.HasEpochMembers(2))
	require.True(t, cache.IsCachedActiveParticipant("gonka1participant"))
	require.False(t, cache.IsCachedActiveParticipant("gonka1stranger"))
}

type perEpochQueryServer struct {
	types.UnimplementedQueryServer
	empty uint64
}

func (s *perEpochQueryServer) EpochGroupData(_ context.Context, req *types.QueryGetEpochGroupDataRequest) (*types.QueryGetEpochGroupDataResponse, error) {
	if req.EpochIndex == s.empty {
		return &types.QueryGetEpochGroupDataResponse{}, nil
	}
	return &types.QueryGetEpochGroupDataResponse{EpochGroupData: types.EpochGroupData{
		ValidationWeights: []*types.ValidationWeight{{MemberAddress: "member"}},
	}}, nil
}

func TestEpochGroupDataCache_KeepsThreeNewestEpochs(t *testing.T) {
	conn, cleanup := startEpochGroupCacheTestServer(t, &perEpochQueryServer{empty: 9})
	defer cleanup()
	recorder := &cosmosclient.MockCosmosMessageClient{}
	recorder.On("NewInferenceQueryClient").Return(types.NewQueryClient(conn))
	cache := NewEpochGroupDataCache(recorder)

	for _, epoch := range []uint64{0, 5, 6, 7, 8, 9, 2} {
		_, err := cache.GetEpochGroupData(context.Background(), epoch)
		require.NoError(t, err)
	}

	for epoch, cached := range map[uint64]bool{0: false, 2: false, 5: false, 6: true, 7: true, 8: true, 9: false} {
		require.Equal(t, cached, cache.HasEpochMembers(epoch), "epoch %d", epoch)
	}
}

func TestIsActiveParticipant_AnswersForEpochOutsideTheCachedSpan(t *testing.T) {
	conn, cleanup := startEpochGroupCacheTestServer(t, &perEpochQueryServer{})
	defer cleanup()
	recorder := &cosmosclient.MockCosmosMessageClient{}
	recorder.On("NewInferenceQueryClient").Return(types.NewQueryClient(conn))
	cache := NewEpochGroupDataCache(recorder)

	_, err := cache.GetEpochGroupData(context.Background(), 20)
	require.NoError(t, err)

	active, err := cache.IsActiveParticipant(context.Background(), 3, "member")
	require.NoError(t, err)
	require.True(t, active)
	require.False(t, cache.HasEpochMembers(3))
}
