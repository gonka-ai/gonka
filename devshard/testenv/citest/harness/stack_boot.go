package harness

import (
	"fmt"
	"io"
	"net/http"
	"strconv"
	"testing"
	"time"

	"devshard/testenv/config"

	"github.com/stretchr/testify/require"
)

const (
	errorMissRefusalTimeoutSeconds   = 10
	errorMissExecutionTimeoutSeconds = 30
)

func BootMixedVersiondStack(t *testing.T, prefix, baselineImage string) (*Stack, *config.File, Endpoints) {
	t.Helper()
	stack := NewStack(t, prefix)
	RequireLinuxDevshardd(t, stack.TestenvDir)
	WriteStackConfig(t, stack.WorkDir)
	stack.RunGencompose(t)
	PinVersiondServiceImage(t, stack.ComposePath, "versiond-0", baselineImage)
	cfg := stack.LoadConfig(t)
	requireTwoVersiondHosts(t, cfg)
	stack.Up(t)
	return stack, cfg, stack.Endpoints(t, cfg)
}

func BootProxyOverlayStack(t *testing.T, prefix string) (*Stack, *config.File, Endpoints) {
	t.Helper()
	t.Setenv(config.ProxyOverlayEnv, "1")
	stack := NewStack(t, prefix)
	RequireLinuxDevshardd(t, stack.TestenvDir)
	WriteStackConfig(t, stack.WorkDir)
	stack.RunGencompose(t)
	stack.PrepareProxyOverlay(t)
	DisableHostRPCStatsCompose(t, stack.ComposePath)
	cfg := stack.LoadConfig(t)
	pinProxyOverlayIP(t, stack, cfg)
	requireTwoVersiondHosts(t, cfg)
	stack.Up(t)
	return stack, cfg, stack.Endpoints(t, cfg)
}

func BootStack(t *testing.T, prefix string) (*Stack, *config.File, Endpoints) {
	t.Helper()
	stack := NewStack(t, prefix)
	RequireLinuxDevshardd(t, stack.TestenvDir)
	WriteStackConfig(t, stack.WorkDir)
	stack.RunGencompose(t)
	cfg := stack.LoadConfig(t)
	requireTwoVersiondHosts(t, cfg)
	stack.Up(t)
	return stack, cfg, stack.Endpoints(t, cfg)
}

func BootErrorMissStack(t *testing.T, prefix string) (*Stack, *config.File, Endpoints) {
	t.Helper()
	stack := NewStack(t, prefix)
	RequireLinuxDevshardd(t, stack.TestenvDir)
	WriteMultiConfig(t, stack.WorkDir, MultiConfigOpts{
		Hosts:            4,
		EscrowSlots:      3,
		RefusalTimeout:   errorMissRefusalTimeoutSeconds,
		ExecutionTimeout: errorMissExecutionTimeoutSeconds,
	})
	stack.RunGencompose(t)
	cfg := stack.LoadConfig(t)
	requireFourVersiondHosts(t, cfg)
	stack.Up(t)
	return stack, cfg, stack.Endpoints(t, cfg)
}

func BootStackBuild(t *testing.T, prefix string) (*Stack, *config.File, Endpoints) {
	t.Helper()
	stack := NewStack(t, prefix)
	RequireLinuxDevshardd(t, stack.TestenvDir)
	WriteStackConfig(t, stack.WorkDir)
	stack.RunGencompose(t)
	cfg := stack.LoadConfig(t)
	requireTwoVersiondHosts(t, cfg)
	RequireGatewayGRPCOnlyCompose(t, stack.ComposePath)
	stack.UpBuild(t)
	return stack, cfg, stack.Endpoints(t, cfg)
}

func BootHeightSyncStack(t *testing.T, prefix string) (*Stack, *config.File, Endpoints) {
	t.Helper()
	stack := NewStack(t, prefix)
	RequireLinuxDevshardd(t, stack.TestenvDir)
	WriteStackConfig(t, stack.WorkDir)
	stack.RunGencompose(t)
	EnableHeightSyncCompose(t, stack.ComposePath)
	cfg := stack.LoadConfig(t)
	requireTwoVersiondHosts(t, cfg)
	stack.Up(t)
	return stack, cfg, stack.Endpoints(t, cfg)
}

func BootHeightSyncHAPlusSoloStack(t *testing.T, prefix string) (*Stack, *config.File, Endpoints) {
	t.Helper()
	stack := NewStack(t, prefix)
	RequireLinuxDevshardd(t, stack.TestenvDir)
	WriteMultiConfig(t, stack.WorkDir, MultiConfigOpts{Hosts: 3, EscrowSlots: 2})
	stack.RunGencompose(t)
	EnableHeightSyncCompose(t, stack.ComposePath)
	cfg := stack.LoadConfig(t)
	requireThreeVersiondHosts(t, cfg)
	require.Len(t, config.OnChainIdentityHosts(cfg), 2, "HA pair + solo is two identities")
	require.Empty(t, cfg.Hosts[1].SlotIDs, "versiond-1 is the HA replica and must own no slots")
	require.NotEmpty(t, cfg.Hosts[2].SlotIDs, "the solo must own a slot so stopping it is H43")
	stack.Up(t)
	return stack, cfg, stack.Endpoints(t, cfg)
}

func BootHeightSyncSoloOracleOverlayStack(t *testing.T, prefix string, delta int64, fabricate bool) (*Stack, *config.File, Endpoints) {
	t.Helper()
	require.True(t, delta != 0 || fabricate, "oracle overlay needs a height delta and/or fabricate_hash")
	stack := NewStack(t, prefix)
	RequireLinuxDevshardd(t, stack.TestenvDir)
	WriteMultiConfig(t, stack.WorkDir, MultiConfigOpts{Hosts: 3, EscrowSlots: 2})
	stack.RunGencompose(t)
	EnableHeightSyncCompose(t, stack.ComposePath)
	cfg := stack.LoadConfig(t)
	requireThreeVersiondHosts(t, cfg)
	require.Len(t, config.OnChainIdentityHosts(cfg), 2, "HA pair + solo is two identities")
	solo := FirstSoloHostID(t, cfg)
	lines := []string{fmt.Sprintf("DEVSHARD_TESTENV_ORACLE_HEIGHT_DELTA: %q", strconv.FormatInt(delta, 10))}
	if fabricate {
		lines = append(lines, `DEVSHARD_TESTENV_ORACLE_FABRICATE_HASH: "true"`)
	}
	PatchComposeServiceInsertEnv(t, stack.ComposePath, solo, "DEVSHARD_CHAINORACLE_URL", lines...)
	PatchComposeServiceInsertEnv(t, stack.ComposePath, gatewayComposeService, "DEVSHARD_CHAINORACLE_URL",
		`DEVSHARD_GATEWAY_CHAIN_ORACLE: "true"`)
	stack.Up(t)
	return stack, cfg, stack.Endpoints(t, cfg)
}

func FirstSoloHostID(t *testing.T, cfg *config.File) string {
	t.Helper()
	require.NotNil(t, cfg)
	require.NotEmpty(t, cfg.Hosts)
	haKey := config.VersiondKeyName(cfg, cfg.Hosts[0])
	for _, h := range config.OnChainIdentityHosts(cfg) {
		if config.VersiondKeyName(cfg, h) != haKey {
			require.NotEmpty(t, h.ID)
			return h.ID
		}
	}
	t.Fatal("expected a solo identity besides the HA pair")
	return ""
}

func BootHeightSyncLegacyDapiStack(t *testing.T, prefix string) (*Stack, *config.File, Endpoints) {
	t.Helper()
	stack := NewStack(t, prefix)
	RequireLinuxDevshardd(t, stack.TestenvDir)
	WriteStackConfig(t, stack.WorkDir)
	stack.RunGencompose(t)
	EnableHeightSyncCompose(t, stack.ComposePath)
	EnableLegacyDapiCompose(t, stack.ComposePath)
	cfg := stack.LoadConfig(t)
	requireTwoVersiondHosts(t, cfg)
	stack.Up(t)
	return stack, cfg, stack.Endpoints(t, cfg)
}

func BootObservabilityStack(t *testing.T, prefix string) (*Stack, *config.File, Endpoints, ObservabilityEndpoints) {
	t.Helper()
	stack := NewStack(t, prefix)
	RequireLinuxDevshardd(t, stack.TestenvDir)
	WriteStackConfig(t, stack.WorkDir)
	stack.RunGencompose(t)
	cfg := stack.LoadConfig(t)
	requireTwoVersiondHosts(t, cfg)
	started := time.Now()
	stack.UpWithObservability(t, cfg)
	obs := stack.ObservabilityHostEndpoints(t)
	obs.StartedAt = started
	return stack, cfg, stack.Endpoints(t, cfg), obs
}

func BootMLNodePoolStack(t *testing.T, prefix string, mlNodes int) (*Stack, *config.File, Endpoints) {
	t.Helper()
	if mlNodes < 2 {
		t.Fatalf("BootMLNodePoolStack requires mlNodes >= 2, got %d", mlNodes)
	}
	stack := NewStack(t, prefix)
	RequireLinuxDevshardd(t, stack.TestenvDir)
	WriteMultiConfig(t, stack.WorkDir, MultiConfigOpts{Hosts: 2, EscrowSlots: 2, MLNodes: mlNodes})
	stack.RunGencompose(t)
	cfg := stack.LoadConfig(t)
	requireTwoVersiondHosts(t, cfg)
	require.Equal(t, mlNodes, cfg.ResolvedMLNodes())
	stack.Up(t)
	return stack, cfg, stack.Endpoints(t, cfg)
}

func WaitStackHealthy(t *testing.T, stack *Stack, eps Endpoints) {
	t.Helper()
	client := HTTPClient()
	poll := 5 * time.Minute

	WaitGETOK(t, client, eps.MockChainRPC+"/health", poll, "mock-chain RPC health")
	WaitGETOK(t, client, eps.MockDapiHTTP+"/healthz", poll, "mock-dapi healthz")
	WaitGETOK(t, client, eps.MockDapiHTTP+"/v1/epochs/latest", 30*time.Second, "mock-dapi epochs/latest", stack)
	WaitGETOK(t, client, eps.RouterHTTP+"/healthz", poll, "versiond-router healthz", stack)
	WaitRouterCatalogAdmitted(t, stack, poll)
	WaitGETOK(t, client, eps.GatewayHTTP+"/v1/status", poll, "gateway /v1/status", stack)
}

func requireTwoVersiondHosts(t *testing.T, cfg *config.File) {
	t.Helper()
	if len(cfg.Hosts) != 2 {
		t.Fatalf("expected 2 versiond hosts, got %d", len(cfg.Hosts))
	}
}

func BootValidationLeaseRaceStack(t *testing.T, prefix string) (*Stack, *config.File, Endpoints) {
	t.Helper()
	stack := NewStack(t, prefix)
	RequireLinuxDevshardd(t, stack.TestenvDir)
	WriteValidationLeaseRaceConfig(t, stack.WorkDir)
	stack.RunGencompose(t)
	cfg := stack.LoadConfig(t)
	requireThreeVersiondHosts(t, cfg)
	stack.Up(t)
	return stack, cfg, stack.Endpoints(t, cfg)
}

func requireThreeVersiondHosts(t *testing.T, cfg *config.File) {
	t.Helper()
	if len(cfg.Hosts) != 3 {
		t.Fatalf("expected 3 versiond hosts (HA pair + solo), got %d", len(cfg.Hosts))
	}
}

type PayloadWithholdingBootOpts struct {
	PayloadHTTPStatus string
	FaultValidator    string
	VoteFalse         string
}

func BootPayloadWithholdingStack(t *testing.T, prefix string, opts PayloadWithholdingBootOpts) (*Stack, *config.File, Endpoints) {
	t.Helper()
	stack := NewStack(t, prefix)
	RequireLinuxDevshardd(t, stack.TestenvDir)
	WritePayloadWithholdingConfig(t, stack.WorkDir)
	stack.RunGencompose(t)
	cfg := stack.LoadConfig(t)
	requireFourVersiondHosts(t, cfg)
	if opts.PayloadHTTPStatus != "" {
		PatchComposeEnvKey(t, stack.ComposePath, "DEVSHARD_TESTENV_PAYLOAD_HTTP_STATUS", opts.PayloadHTTPStatus)
	}
	if opts.FaultValidator != "" {
		addr := opts.FaultValidator
		if addr == "$solo" {
			require.GreaterOrEqual(t, len(cfg.Hosts), 3)
			addr = cfg.Hosts[2].Address
			require.NotEmpty(t, addr)
		}
		PatchComposeEnvKey(t, stack.ComposePath, "DEVSHARD_TESTENV_PAYLOAD_FAULT_VALIDATOR", addr)
	}
	if opts.VoteFalse != "" {
		PatchComposeEnvKey(t, stack.ComposePath, "DEVSHARD_VALIDATION_VOTE_FALSE_ON_FETCH_FAILURE", opts.VoteFalse)
	}
	stack.Up(t)
	return stack, cfg, stack.Endpoints(t, cfg)
}

func requireFourVersiondHosts(t *testing.T, cfg *config.File) {
	t.Helper()
	if len(cfg.Hosts) != 4 {
		t.Fatalf("expected 4 versiond hosts (HA pair + 2 solos), got %d", len(cfg.Hosts))
	}
}

func RouterSessionURL(routerHTTP, version, sessionID, suffix string) string {
	return routerHTTP + "/" + version + "/sessions/" + sessionID + suffix
}

func GetResponseHeader(client *http.Client, url, header string) (string, error) {
	value, _, err := getResponseHeader(client, url, header)
	return value, err
}

func GetSuccessfulResponseHeader(client *http.Client, url, header string) (string, error) {
	value, status, err := getResponseHeader(client, url, header)
	if err != nil {
		return "", err
	}
	if status < http.StatusOK || status >= http.StatusMultipleChoices {
		return "", fmt.Errorf("GET %s returned status %d", url, status)
	}
	return value, nil
}

func getResponseHeader(client *http.Client, url, header string) (string, int, error) {
	resp, err := client.Get(url)
	if err != nil {
		return "", 0, err
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, resp.Body)
	return resp.Header.Get(header), resp.StatusCode, nil
}

func RequireResponseHeader(t *testing.T, client *http.Client, url, header string) string {
	t.Helper()
	value, err := GetResponseHeader(client, url, header)
	require.NoError(t, err)
	require.NotEmpty(t, value, "missing response header %q from %s (rebuild versiond-router?)", header, url)
	return value
}

func RequireSuccessfulResponseHeader(
	t *testing.T,
	client *http.Client,
	url string,
	header string,
) string {
	t.Helper()
	value, err := GetSuccessfulResponseHeader(client, url, header)
	require.NoError(t, err)
	require.NotEmpty(t, value, "missing response header %q from %s", header, url)
	return value
}
