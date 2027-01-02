package grpcface_test

import (
	"context"
	"encoding/hex"
	"net/http/httptest"
	"strconv"
	"testing"

	"common/chain"
	"devshard/testenv/mockchain/adminface"
	"devshard/testenv/mockchain/fetcher"
	"devshard/testenv/mockchain/grpcface"
	"devshard/testenv/mockchain/rpcface"
	"devshard/testenv/mockchain/seed"
	"devshard/testenv/mockchain/store"

	"github.com/cosmos/cosmos-sdk/client/grpc/cmtservice"
	inferencetypes "github.com/productscience/inference/x/inference/types"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
)

func startTestServer(t *testing.T, st *store.Store) *chain.Client {
	t.Helper()
	return startTestServerWith(t, grpcface.Deps{Store: st})
}

func startTestServerWith(t *testing.T, deps grpcface.Deps) *chain.Client {
	t.Helper()
	srv, lis, err := grpcface.NewInProcessServer(deps)
	require.NoError(t, err)
	t.Cleanup(func() {
		srv.Stop()
		_ = lis.Close()
	})
	conn, err := grpc.NewClient(lis.Addr().String(),
		grpc.WithTransportCredentials(insecure.NewCredentials()),
	)
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	return chain.NewFromConn(conn)
}

func TestMockChainGRPC_Phase3aQueries(t *testing.T) {
	st := seed.Defaults()
	client := startTestServer(t, st)
	ctx := context.Background()

	paramsResp, err := client.InferenceQueryClient().Params(ctx, &inferencetypes.QueryParamsRequest{})
	require.NoError(t, err)
	require.NotNil(t, paramsResp.Params.DevshardEscrowParams)
	require.True(t, paramsResp.Params.DevshardEscrowParams.DevshardRequestsEnabled)

	epochResp, err := client.InferenceQueryClient().EpochInfo(ctx, &inferencetypes.QueryEpochInfoRequest{})
	require.NoError(t, err)
	require.Equal(t, uint64(1), epochResp.LatestEpoch.Index)
	require.Equal(t, int64(100), epochResp.LatestEpoch.PocStartBlockHeight)

	curEpoch, err := client.InferenceQueryClient().GetCurrentEpoch(ctx, &inferencetypes.QueryGetCurrentEpochRequest{})
	require.NoError(t, err)
	require.Equal(t, uint64(1), curEpoch.Epoch)

	escrowResp, err := client.InferenceQueryClient().DevshardEscrow(ctx, &inferencetypes.QueryGetDevshardEscrowRequest{Id: 1})
	require.NoError(t, err)
	require.True(t, escrowResp.Found)
	require.Equal(t, uint64(1), escrowResp.Escrow.Id)

	host := "gonka1host000000000000000000000000000000000"
	partResp, err := client.InferenceQueryClient().Participant(ctx, &inferencetypes.QueryGetParticipantRequest{Index: host})
	require.NoError(t, err)
	require.Equal(t, host, partResp.Participant.Address)
	require.Contains(t, partResp.Participant.InferenceUrl, "versiond-router")

	egdResp, err := client.InferenceQueryClient().EpochGroupData(ctx, &inferencetypes.QueryGetEpochGroupDataRequest{
		EpochIndex: 1,
		ModelId:    "test-model",
	})
	require.NoError(t, err)
	require.NotNil(t, egdResp.EpochGroupData.ModelSnapshot.ValidationThreshold)
	require.Equal(t, int64(50), egdResp.EpochGroupData.ModelSnapshot.ValidationThreshold.Value)
	require.Equal(t, int32(-2), egdResp.EpochGroupData.ModelSnapshot.ValidationThreshold.Exponent)

	grantResp, err := client.InferenceQueryClient().GranteesByMessageType(ctx, &inferencetypes.QueryGranteesByMessageTypeRequest{
		GranterAddress: host,
		MessageTypeUrl: "/inference.inference.MsgStartInference",
	})
	require.NoError(t, err)
	require.Len(t, grantResp.Grantees, 1)

	blockResp, err := client.CometServiceClient().GetLatestBlock(ctx, &cmtservice.GetLatestBlockRequest{})
	require.NoError(t, err)
	require.Equal(t, int64(150), blockResp.SdkBlock.Header.Height)
}

func TestMockChainGRPC_LatestBlockMatchesSignedHeader(t *testing.T) {
	st := seed.Defaults()
	svc, err := rpcface.NewService(st, rpcface.Config{})
	require.NoError(t, err)
	client := startTestServerWith(t, grpcface.Deps{Store: st, RPC: svc})

	resp, err := client.CometServiceClient().GetLatestBlock(context.Background(), &cmtservice.GetLatestBlockRequest{})
	require.NoError(t, err)
	require.NotNil(t, resp.BlockId)
	hash, at, err := svc.BlockStamp(resp.SdkBlock.Header.Height)
	require.NoError(t, err)
	require.Equal(t, hash, resp.BlockId.Hash)
	require.True(t, at.Equal(resp.SdkBlock.Header.Time))
}

func TestMockChainGRPC_ChainFetcherSnapshot(t *testing.T) {
	st := seed.Defaults()
	client := startTestServer(t, st)

	admin := adminface.NewServer(st, nil, nil)
	adminHTTP := httptest.NewServer(admin.Handler())
	t.Cleanup(adminHTTP.Close)

	f := fetcher.New(client, adminface.NewClient(adminHTTP.URL))
	snap, err := f.FetchSnapshot(context.Background())
	require.NoError(t, err)
	require.Equal(t, uint64(1), snap.CurrentEpochID)
	require.Equal(t, int64(150), snap.ParamsBlockHeight)
	require.True(t, snap.DevshardRequestsEnabled)
	require.Equal(t, uint32(6000), snap.ValidationRate)
}

func TestMockChainGRPC_BridgeEscrowRoundTrip(t *testing.T) {
	st := seed.Defaults()
	client := startTestServer(t, st)

	resp, err := client.InferenceQueryClient().DevshardEscrow(context.Background(),
		&inferencetypes.QueryGetDevshardEscrowRequest{Id: 1})
	require.NoError(t, err)
	require.True(t, resp.Found)

	_, err = hex.DecodeString(resp.Escrow.AppHash)
	require.NoError(t, err)
	require.NotEmpty(t, resp.Escrow.Slots)
}

func TestWarmKeyLogReturnsCoverageHeight(t *testing.T) {
	st := seed.Defaults()
	client := startTestServer(t, st)
	var header metadata.MD
	_, err := client.InferenceQueryClient().WarmKeyLog(t.Context(), &inferencetypes.QueryWarmKeyLogRequest{Granter: "participant"}, grpc.Header(&header))
	require.NoError(t, err)
	require.Equal(t, []string{strconv.FormatInt(st.BlockHeight, 10)}, header.Get("x-cosmos-block-height"))
}

func TestWarmKeyEntryReturnsCoverageHeight(t *testing.T) {
	st := seed.Defaults()
	st.SetGrantees("participant", "marker", []inferencetypes.Grantee{{Address: "warm"}})
	client := startTestServer(t, st).InferenceQueryClient()
	var header metadata.MD
	req := &inferencetypes.QueryWarmKeyEntryRequest{Granter: "participant", Id: 1}
	first, err := client.WarmKeyEntry(t.Context(), req, grpc.Header(&header))
	require.NoError(t, err)
	require.Equal(t, "warm", first.GetEntry().GetGrantee())
	require.Equal(t, []string{strconv.FormatInt(st.GetBlockHeight(), 10)}, header.Get("x-cosmos-block-height"))

	height := st.AdvanceBlock()
	st.SetGrantees("participant", "marker", nil)
	header = nil
	closed, err := client.WarmKeyEntry(t.Context(), req, grpc.Header(&header))
	require.NoError(t, err)
	require.Equal(t, height, closed.GetEntry().GetRevokedAtHeight())
	require.Equal(t, []string{strconv.FormatInt(height, 10)}, header.Get("x-cosmos-block-height"))
	require.Zero(t, first.GetEntry().GetRevokedAtHeight())

	req.Id = 2
	header = nil
	_, err = client.WarmKeyEntry(t.Context(), req, grpc.Header(&header))
	require.Equal(t, codes.NotFound, status.Code(err))
	require.Equal(t, []string{strconv.FormatInt(st.GetBlockHeight(), 10)}, header.Get("x-cosmos-block-height"))
}
