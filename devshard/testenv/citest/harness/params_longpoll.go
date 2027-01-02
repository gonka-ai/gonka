package harness

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"common/nodemanager/gen"
	"devshard/testenv/mockchain/adminface"

	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
)

type MockDAPIEndpoints struct {
	HTTP string
	GRPC string
}

func MockDAPIFromEndpoints(eps Endpoints) MockDAPIEndpoints {
	return MockDAPIEndpoints{
		HTTP: eps.MockDapiHTTP,
		GRPC: eps.MockDapiGRPC,
	}
}

func DialMockDAPI(t *testing.T, addr string) *grpc.ClientConn {
	t.Helper()
	conn, err := grpc.NewClient(addr, grpc.WithTransportCredentials(insecure.NewCredentials()))
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	return conn
}

func PatchTestenvParams(t *testing.T, client *http.Client, mockDapiHTTP string, req adminface.ParamsRequest) {
	t.Helper()
	data, err := json.Marshal(req)
	require.NoError(t, err)
	httpReq, err := http.NewRequest(http.MethodPost, mockDapiHTTP+"/testenv/params", bytes.NewReader(data))
	require.NoError(t, err)
	httpReq.Header.Set("Content-Type", "application/json")
	resp, err := client.Do(httpReq)
	require.NoError(t, err)
	defer resp.Body.Close()
	require.Equal(t, http.StatusOK, resp.StatusCode, "POST /testenv/params")
}

func GetRuntimeConfigOnce(ctx context.Context, client gen.NodeManagerClient, clientHeight int64) (*gen.GetRuntimeConfigResponse, error) {
	return client.GetRuntimeConfig(ctx, &gen.GetRuntimeConfigRequest{
		ClientParamsBlockHeight: clientHeight,
		MaxWaitSeconds:          0,
	})
}

func WaitRuntimeConfigLongPoll(ctx context.Context, client gen.NodeManagerClient, clientHeight int64, maxWait time.Duration) (*gen.GetRuntimeConfigResponse, error) {
	sec := int32(maxWait / time.Second)
	if sec < 1 {
		sec = 1
	}
	return client.GetRuntimeConfig(ctx, &gen.GetRuntimeConfigRequest{
		ClientParamsBlockHeight: clientHeight,
		MaxWaitSeconds:          sec,
	})
}
