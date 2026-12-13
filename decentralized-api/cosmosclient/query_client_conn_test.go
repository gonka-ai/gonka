package cosmosclient

import (
	"context"
	"testing"

	inferencetypes "github.com/productscience/inference/x/inference/types"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

type recordingConn struct {
	methods []string
	err     error
}

func (c *recordingConn) Invoke(_ context.Context, method string, _, _ any, _ ...grpc.CallOption) error {
	c.methods = append(c.methods, method)
	return c.err
}

func (c *recordingConn) NewStream(context.Context, *grpc.StreamDesc, string, ...grpc.CallOption) (grpc.ClientStream, error) {
	return nil, nil
}

func TestQueriesUseChainGRPCWhenConfigured(t *testing.T) {
	conn := &recordingConn{}
	qc := inferencetypes.NewQueryClient(newObservedQueryClientConn(grpcQueryConn{grpc: conn, rpc: &recordingConn{}}))

	_, err := qc.Params(context.Background(), &inferencetypes.QueryParamsRequest{})
	require.NoError(t, err)
	require.Equal(t, []string{"/inference.inference.Query/Params"}, conn.methods)
}

func TestLatestHeightNotReadyOnGRPCRetriesOverRPC(t *testing.T) {
	notReady := status.Error(codes.Unknown, "codespace sdk code 26: invalid height: context did not contain latest block height in either check state or finalize block state (7521007)")
	direct := &recordingConn{err: notReady}
	rpc := &recordingConn{}
	qc := inferencetypes.NewQueryClient(grpcQueryConn{grpc: direct, rpc: rpc})

	_, err := qc.Params(context.Background(), &inferencetypes.QueryParamsRequest{})
	require.NoError(t, err)
	require.Len(t, rpc.methods, 1)

	other := &recordingConn{err: status.Error(codes.NotFound, "not found")}
	rpc = &recordingConn{}
	_, err = inferencetypes.NewQueryClient(grpcQueryConn{grpc: other, rpc: rpc}).Params(context.Background(), &inferencetypes.QueryParamsRequest{})
	require.Error(t, err)
	require.Empty(t, rpc.methods)
}
