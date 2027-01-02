package harness

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"testing"
	"time"

	"devshard/testenv/config"

	"github.com/stretchr/testify/require"
)

const ChildClockFaultFile = "/tmp/devshard-clock-fault"

func FailChildClock(t *testing.T, stack *Stack, cfg *config.File) {
	t.Helper()
	require.NotEmpty(t, cfg.Hosts)
	for _, h := range cfg.Hosts {
		require.NotEmpty(t, h.ID)
		stack.ComposeExec(t, h.ID, "touch", ChildClockFaultFile)
	}
}

func BootHostPingStack(t *testing.T, prefix string) (*Stack, *config.File, Endpoints) {
	t.Helper()
	stack := NewStack(t, prefix)
	RequireLinuxDevshardd(t, stack.TestenvDir)
	WriteStackConfig(t, stack.WorkDir)
	stack.RunGencompose(t)
	PatchComposeEnvKey(t, stack.ComposePath, "DEVSHARD_GATEWAY_HOST_PING_INTERVAL", `"3s"`)
	PatchComposeEnvKey(t, stack.ComposePath, "DEVSHARD_GATEWAY_HOST_PING_TIMEOUT", `"1s"`)
	cfg := stack.LoadConfig(t)
	requireTwoVersiondHosts(t, cfg)
	stack.Up(t)
	eps := stack.Endpoints(t, cfg)
	client := GatewayChatClient()
	WaitStackHealthy(t, stack, eps)
	WaitGatewayChatReady(t, client, eps.GatewayHTTP, 3*time.Minute, stack)
	WaitGETOK(t, client, eps.RouterHTTP+"/"+cfg.Versiond.VersionName+"/healthz", 5*time.Minute, "devshardd health via router", stack)
	return stack, cfg, eps
}

func GatewayMetricsURL(eps Endpoints) string {
	return eps.GatewayHTTP + "/metrics"
}

func FetchChildPingHeaders(t *testing.T, client *http.Client, routerHTTP, version string) (status int, recv, send string) {
	t.Helper()
	if client == nil {
		client = HTTPClient()
	}
	url := fmt.Sprintf("%s/%s/clock", routerHTTP, version)
	resp, err := client.Get(url)
	require.NoError(t, err)
	defer resp.Body.Close()
	return resp.StatusCode, resp.Header.Get("X-Server-Recv-Ns"), resp.Header.Get("X-Server-Send-Ns")
}

func PostAdminCreateEscrow(t *testing.T, client *http.Client, gatewayURL, adminAPIKey, modelID string, amount uint64) map[string]any {
	t.Helper()
	if client == nil {
		client = HTTPClient()
	}
	payload, err := json.Marshal(map[string]any{
		"amount":          amount,
		"model_id":        modelID,
		"private_key_env": GatewayEscrowKeyEnv,
		"activate":        true,
	})
	require.NoError(t, err)
	req, err := http.NewRequest(http.MethodPost, gatewayURL+"/v1/admin/escrows", bytes.NewReader(payload))
	require.NoError(t, err)
	setAdminBearer(req, adminAPIKey)
	req.Header.Set("Content-Type", "application/json")
	resp, err := client.Do(req)
	require.NoError(t, err)
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	require.Equal(t, http.StatusOK, resp.StatusCode, "POST /v1/admin/escrows: %s", string(body))
	var created map[string]any
	require.NoError(t, json.Unmarshal(body, &created))
	require.NotZero(t, created["escrow_id"])
	return created
}
