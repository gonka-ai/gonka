package e2e

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/api/types/mount"
	"github.com/docker/docker/client"
	"github.com/docker/go-connections/nat"
	"github.com/stretchr/testify/require"
	"github.com/testcontainers/testcontainers-go"
	tclog "github.com/testcontainers/testcontainers-go/log"
	"github.com/testcontainers/testcontainers-go/wait"

	"devshard/e2e/testutil"
)

type quietTestcontainersLogger struct{}

func (quietTestcontainersLogger) Printf(string, ...any) {}

func init() {
	tclog.SetDefault(quietTestcontainersLogger{})
}

type e2eEnv struct {
	networkName string
	network     testcontainers.Network
	containers  []namedContainer
	clientURL   string
	statsURL    string

	gateway          testcontainers.Container
	mockChain        testcontainers.Container
	images           e2eImages
	hostURLs         []string
	hostControlURLs  []string
	hostVolumeNames  []string
	hostEnv          map[string]string
	hostEnvOverrides map[int]map[string]string
	usePostgres      bool
}

type namedContainer struct {
	name      string
	container testcontainers.Container
}

type containerSpec struct {
	name              string
	image             string
	port              string
	extraPorts        []string
	aliases           []string
	env               map[string]string
	tmpfs             map[string]string
	waitPath          string
	waitLog           string
	waitLogOccurrence int
	mounts            []mount.Mount
	files             []testcontainers.ContainerFile
}

const (
	// One source for both the stand and the assertions that read what the stand configured.
	e2eHostCount    = 3
	e2eMaxTokensCap = 4096
	// mockDapiGRPCPort is the node-manager port, as a real dapi serves it.
	mockDapiGRPCPort = "9400"
)

// standModel is the routed model the stand serves; the escrow and the client body have to name the same one.
func standModel(opts e2eEnvOptions) string {
	if opts.model == "" {
		return defaultStandModel
	}
	return opts.model
}

type e2eEnvOptions struct {
	hostVolumeNames     []string
	usePostgresStorage  bool
	hostEnv             map[string]string
	hostEnvOverrides    map[int]map[string]string
	mockChainEnv        map[string]string
	gatewayEnvOverrides map[string]string
	// mockChainParams patches the chain's escrow params first: a session takes its deadlines when opened.
	mockChainParams map[string]any
	// gatewayVolumeName keeps storage across a restart; without it Docker recreates the dir empty.
	gatewayVolumeName string

	// model routes the whole stand at one routed model id, so a test can reach a filter profile.
	model string

	mockChainAliases []string
	mockChainFiles   []testcontainers.ContainerFile
	gatewayFiles     []testcontainers.ContainerFile
}

func startE2EEnv(ctx context.Context, t *testing.T, images e2eImages, opts e2eEnvOptions) *e2eEnv {
	t.Helper()
	testutil.DebugLogf(t, "E2E images: mock-chain=%s mock-dapi=%s host=%s gateway=%s postgres=%s",
		images.mockChain, images.mockDapi, images.host, images.gateway, images.postgres)

	networkName := fmt.Sprintf("devshard-e2e-%s-%d",
		strings.ToLower(strings.NewReplacer("/", "-", "_", "-").Replace(t.Name())),
		time.Now().UnixNano(),
	)
	testutil.DebugLogf(t, "creating Docker network %s", networkName)
	network, err := testcontainers.GenericNetwork(ctx, testcontainers.GenericNetworkRequest{
		NetworkRequest: testcontainers.NetworkRequest{
			Name:           networkName,
			CheckDuplicate: true,
		},
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = network.Remove(context.Background()) })

	env := &e2eEnv{
		networkName:      networkName,
		network:          network,
		images:           images,
		hostVolumeNames:  opts.hostVolumeNames,
		hostEnv:          opts.hostEnv,
		hostEnvOverrides: opts.hostEnvOverrides,
		usePostgres:      opts.usePostgresStorage,
	}
	if len(opts.hostVolumeNames) > 0 {
		t.Cleanup(func() { removeDockerVolumes(context.Background(), t, opts.hostVolumeNames) })
	}
	t.Cleanup(func() { env.terminate(context.Background(), t) })

	mockChain := env.startContainer(ctx, t, containerSpec{
		name:       mockChainAlias,
		image:      images.mockChain,
		port:       "9090/tcp",
		aliases:    append([]string{mockChainAlias}, opts.mockChainAliases...),
		env:        opts.mockChainEnv,
		extraPorts: []string{"26657/tcp", "9191/tcp"},
		waitLog:    "mock-chain gRPC listening",
		files:      opts.mockChainFiles,
	})
	if len(opts.mockChainParams) > 0 {
		patchMockChainParams(ctx, t, mockChain, opts.mockChainParams)
	}
	env.startMockDapi(ctx, t)

	postgres := env.startContainer(ctx, t, containerSpec{
		name:    postgresAlias,
		image:   images.postgres,
		port:    "5432/tcp",
		aliases: []string{postgresAlias},
		env: map[string]string{
			"POSTGRES_DB":       "devshard",
			"POSTGRES_USER":     "devshard",
			"POSTGRES_PASSWORD": "devshard",
			"PGDATA":            "/tmp/pgdata",
		},
		tmpfs: map[string]string{
			"/tmp/pgdata": "rw",
		},
		waitLog:           "database system is ready to accept connections",
		waitLogOccurrence: 2,
	})

	env.hostURLs = make([]string, e2eHostCount)
	env.hostControlURLs = make([]string, len(env.hostURLs))
	for i := range env.hostURLs {
		env.hostURLs[i] = fmt.Sprintf("http://devshard-host-%d:8080", i)
	}
	if env.usePostgres {
		env.createPostgresHostDatabases(ctx, t, postgres)
	}
	for i := range env.hostURLs {
		env.hostControlURLs[i] = containerURL(ctx, t, env.startHostWithEnv(ctx, t, i, opts.hostEnvOverrides[i]), "8080/tcp")
	}

	env.mockChain = mockChain
	env.startGateway(ctx, t, opts)
	require.NotNil(t, mockChain)
	require.NotNil(t, postgres)
	return env
}

// startMockDapi runs the testenv mock dapi as the gateway's node manager: it follows the mock chain's blocks over CometBFT and serves them as the dapi block feed, so the gateway's header-time map keeps a live tip.
func (e *e2eEnv) startMockDapi(ctx context.Context, t *testing.T) {
	t.Helper()
	e.startContainer(ctx, t, containerSpec{
		name:    mockDapiAlias,
		image:   e.images.mockDapi,
		port:    "9100/tcp",
		aliases: []string{mockDapiAlias},
		env: map[string]string{
			"MOCK_DAPI_GRPC_ADDR":    ":" + mockDapiGRPCPort,
			"MOCK_DAPI_HTTP_ADDR":    ":9100",
			"MOCK_CHAIN_GRPC_ADDR":   mockChainAlias + ":9090",
			"MOCK_CHAIN_RPC_ADDR":    "http://" + mockChainAlias + ":26657",
			"MOCK_CHAIN_TESTENV_URL": "http://" + mockChainAlias + ":9191",
		},
		waitPath: "/testenv/ml-stats",
	})
}

// startGateway runs cmd/gateway against the stand's hosts and mock chain.
func (e *e2eEnv) startGateway(ctx context.Context, t *testing.T, opts e2eEnvOptions) {
	t.Helper()
	gatewayEnv := map[string]string{
		"DEVSHARDS_JSON":         fmt.Sprintf(`[{"id":%q,"model":%q,"private_key_env":"GATEWAY_ESCROW_KEY"}]`, defaultEscrowID, standModel(opts)),
		"GATEWAY_ESCROW_KEY":     testutil.EnvDefault("DEVSHARD_E2E_USER_PRIVATE_KEY", testutil.UserPrivateKey),
		"DEVSHARD_CHAIN_GRPC":    mockChainAlias + ":9090",
		"DEVSHARD_PUBLIC_API":    "http://" + mockChainAlias + ":9191",
		"DEVSHARD_ADMIN_API_KEY": testutil.AdminAPIKey,
		"DEVSHARD_STORAGE_DIR":   "/tmp/gateway",
		"GATEWAY_MAX_TOKENS_CAP": strconv.Itoa(e2eMaxTokensCap),
		"DEVSHARD_PORT":          "8080",
		// Off in production, on here: it is the only surface that says what became of each nonce.
		"DEVSHARD_STATS_ENABLED":          "true",
		"DEVSHARD_STATS_PORT":             "9091",
		"DEVSHARD_STATS_SNAPSHOT_SECONDS": "3600",
		// Hosts are Docker DNS names that resolve to private IPs.
		// Production leaves this unset so the dial-time SSRF guard stays on.
		"DEVSHARD_ALLOW_PRIVATE_ADDRESSES": "true",
		// On in production, off here: the stand's hosts have no catalog and no oracle, so no session
		// could seed a tip. The cadence itself is left on.
		"DEVSHARD_REQUIRE_HEIGHT_SEED": "false",
		// Governance is read from the mock chain; the mock dapi serves the gateway only its block and warm-key feed.
		"DEVSHARD_PARAMS_SOURCE": "chain",
		"NODE_MANAGER_ADDR":      mockDapiAlias + ":" + mockDapiGRPCPort,
	}
	for k, v := range opts.gatewayEnvOverrides {
		gatewayEnv[k] = v
	}
	spec := containerSpec{
		name:       gatewayName,
		image:      e.images.gateway,
		port:       "8080/tcp",
		extraPorts: []string{"9091/tcp"},
		aliases:    []string{gatewayName},
		env:        gatewayEnv,
		// /metrics, not /v1/status: the kill switch turns that route off and the wait would never end.
		waitPath: "/metrics",
		files:    opts.gatewayFiles,
	}
	if opts.gatewayVolumeName == "" {
		spec.tmpfs = map[string]string{"/tmp": "rw"}
	} else {
		spec.mounts = []mount.Mount{{Type: mount.TypeVolume, Source: opts.gatewayVolumeName, Target: "/tmp"}}
		t.Cleanup(func() { removeDockerVolumes(context.Background(), t, []string{opts.gatewayVolumeName}) })
	}
	e.gateway = e.startContainer(ctx, t, spec)
	e.readGatewayURLs(ctx, t)
}

// restartGateway restarts the same container, so the storage the ledger snapshotted into survives.
func (e *e2eEnv) restartGateway(ctx context.Context, t *testing.T) {
	t.Helper()
	require.NotNil(t, e.gateway, "no gateway container: this scenario did not ask for one")
	testutil.DebugLogf(t, "restarting %s", gatewayName)
	require.NoError(t, e.gateway.Stop(ctx, nil), "stop %s", gatewayName)
	require.NoError(t, e.gateway.Start(ctx), "start %s", gatewayName)
	// Docker reassigns published ports on start, so the pre-restart URLs point at a dead socket.
	e.readGatewayURLs(ctx, t)
}

func (e *e2eEnv) readGatewayURLs(ctx context.Context, t *testing.T) {
	t.Helper()
	host, err := e.gateway.Host(ctx)
	require.NoError(t, err)
	port, err := e.gateway.MappedPort(ctx, "8080/tcp")
	require.NoError(t, err)
	e.clientURL = "http://" + host + ":" + port.Port()
	ledgerPort, err := e.gateway.MappedPort(ctx, "9091/tcp")
	require.NoError(t, err)
	e.statsURL = "http://" + host + ":" + ledgerPort.Port()
	testutil.DebugLogf(t, "gateway client URL: %s, nonce ledger URL: %s", e.clientURL, e.statsURL)
}

func patchMockChainParams(ctx context.Context, t *testing.T, mockChain testcontainers.Container, params map[string]any) {
	t.Helper()
	host, err := mockChain.Host(ctx)
	require.NoError(t, err)
	port, err := mockChain.MappedPort(ctx, "9191/tcp")
	require.NoError(t, err)
	testutil.PostJSON(t, &http.Client{Timeout: testutil.DefaultRequestTimeout},
		"http://"+host+":"+port.Port()+"/testenv/params", params)
}

func hostName(index int) string {
	return fmt.Sprintf("devshard-host-%d", index)
}

func postgresHostDatabaseName(index int) string {
	return fmt.Sprintf("devshard_host_%d", index)
}

func (e *e2eEnv) createPostgresHostDatabases(ctx context.Context, t *testing.T, postgres testcontainers.Container) {
	t.Helper()
	for i := range e.hostURLs {
		dbName := postgresHostDatabaseName(i)
		code, output, err := postgres.Exec(ctx, []string{"createdb", "-U", "devshard", dbName})
		var body []byte
		if output != nil {
			body, _ = io.ReadAll(output)
		}
		require.NoError(t, err, "create postgres database %s: %s", dbName, string(body))
		require.Equal(t, 0, code, "create postgres database %s: %s", dbName, string(body))
		testutil.DebugLogf(t, "created Postgres database %s for %s", dbName, hostName(i))
	}
}

// e2eHostSessionEnv returns escrow session fields that must match
// e2e/mock-chain-config.yaml so the gateway (chain-backed) and hosts agree.
func e2eHostSessionEnv() map[string]string {
	return map[string]string{
		"DEVSHARD_TOKEN_PRICE":                  "7",
		"DEVSHARD_CREATE_DEVSHARD_FEE":          "12345",
		"DEVSHARD_FEE_PER_NONCE":                "19",
		"DEVSHARD_VALIDATION_RATE":              "10000",
		"DEVSHARD_VOTE_THRESHOLD_FACTOR":        "66",
		"DEVSHARD_INFERENCE_SEAL_GRACE_NONCES":  "9",
		"DEVSHARD_INFERENCE_SEAL_GRACE_SECONDS": "77",
		"DEVSHARD_AUTO_SEAL_EVERY_N_NONCES":     "21",
	}
}

func (e *e2eEnv) startHost(ctx context.Context, t *testing.T, index int) testcontainers.Container {
	return e.startHostWithEnv(ctx, t, index, nil)
}

func (e *e2eEnv) startHostWithEnv(ctx context.Context, t *testing.T, index int, overrides map[string]string) testcontainers.Container {
	t.Helper()
	env := map[string]string{
		"DEVSHARD_ESCROW_ID":         defaultEscrowID,
		"DEVSHARD_HOST_INDEX":        fmt.Sprintf("%d", index),
		"DEVSHARD_HOST_PRIVATE_KEYS": strings.Join(testutil.HostPrivateKeys, ","),
		"DEVSHARD_USER_PRIVATE_KEY":  testutil.UserPrivateKey,
		"DEVSHARD_PEER_URLS":         strings.Join(e.hostURLs, ","),
		"DEVSHARD_E2E":               "1",
		"DEVSHARD_STUB_INFERENCE":    "1",
		"DEVSHARD_CHAIN_RPC":         "http://" + mockChainAlias + ":26657",
		"NODE_RPC_URL":               "http://" + mockChainAlias + ":26657",
		"NODE_GRPC_URL":              mockChainAlias + ":9090",
		// Peer URLs are compose aliases on the test network (private IPs).
		"DEVSHARD_ALLOW_PRIVATE_ADDRESSES": "true",
	}
	for k, v := range e2eHostSessionEnv() {
		env[k] = v
	}
	for k, v := range e.hostEnv {
		env[k] = v
	}
	for k, v := range e.hostEnvOverrides[index] {
		env[k] = v
	}
	for k, v := range overrides {
		env[k] = v
	}
	var mounts []mount.Mount
	if index < len(e.hostVolumeNames) && e.hostVolumeNames[index] != "" {
		env["DEVSHARD_DATA_DIR"] = "/data/devshard-host"
		mounts = append(mounts, mount.Mount{
			Type:   mount.TypeVolume,
			Source: e.hostVolumeNames[index],
			Target: "/data",
		})
	}
	if e.usePostgres {
		env["PGHOST"] = postgresAlias
		env["PGPORT"] = "5432"
		env["PGDATABASE"] = postgresHostDatabaseName(index)
		env["PGUSER"] = "devshard"
		env["PGPASSWORD"] = "devshard"
		env["PG_CONNECT_TIMEOUT"] = "10s"
	}
	return e.startContainer(ctx, t, containerSpec{
		name:     hostName(index),
		image:    e.images.host,
		port:     "8080/tcp",
		aliases:  []string{hostName(index)},
		env:      env,
		mounts:   mounts,
		waitPath: "/health",
	})
}

func (e *e2eEnv) restartHost(ctx context.Context, t *testing.T, index int) {
	t.Helper()
	name := hostName(index)
	testutil.DebugLogf(t, "restarting %s", name)
	e.stopHost(ctx, t, index)
	e.hostControlURLs[index] = containerURL(ctx, t, e.startHost(ctx, t, index), "8080/tcp")
}

func containerURL(ctx context.Context, t *testing.T, container testcontainers.Container, portName string) string {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	var last error
	for {
		host, err := container.Host(ctx)
		port, portErr := container.MappedPort(ctx, nat.Port(portName))
		if err == nil && portErr == nil {
			return "http://" + host + ":" + port.Port()
		}
		if err != nil {
			last = err
		} else {
			last = portErr
		}
		if ctx.Err() != nil || !time.Now().Before(deadline) || !dockerStartRetryable(last) {
			require.NoError(t, last)
		}
		time.Sleep(300 * time.Millisecond)
	}
}

func dockerStartRetryable(err error) bool {
	if err == nil {
		return false
	}
	msg := err.Error()
	return strings.Contains(msg, "context deadline exceeded") || strings.Contains(msg, "not found")
}

func (e *e2eEnv) stopHost(ctx context.Context, t *testing.T, index int) {
	t.Helper()
	e.stopContainer(ctx, t, hostName(index))
}

// stopContainer terminates one container by name and forgets it.
func (e *e2eEnv) stopContainer(ctx context.Context, t *testing.T, name string) {
	t.Helper()
	testutil.DebugLogf(t, "stopping %s", name)
	for i := range e.containers {
		if e.containers[i].name != name {
			continue
		}
		require.NoError(t, e.containers[i].container.Terminate(ctx), "terminate %s", name)
		e.containers = append(e.containers[:i], e.containers[i+1:]...)
		return
	}
	t.Fatalf("container %s not found", name)
}

// stopMockChain silences the chain so the observer stops refreshing its snapshot.
func (e *e2eEnv) stopMockChain(ctx context.Context, t *testing.T) {
	t.Helper()
	e.stopContainer(ctx, t, mockChainAlias)
}

func (e *e2eEnv) restartAllHosts(ctx context.Context, t *testing.T) {
	t.Helper()
	for i := range e.hostURLs {
		e.restartHost(ctx, t, i)
	}
}

func (e *e2eEnv) startContainer(ctx context.Context, t *testing.T, spec containerSpec) testcontainers.Container {
	t.Helper()
	testutil.DebugLogf(t, "starting container %s image=%s aliases=%s port=%s waitPath=%s waitLog=%q",
		spec.name, spec.image, strings.Join(spec.aliases, ","), spec.port, spec.waitPath, spec.waitLog)
	exposedPorts := append([]string{spec.port}, spec.extraPorts...)

	var waitStrategy wait.Strategy
	if spec.waitLog != "" {
		occurrence := spec.waitLogOccurrence
		if occurrence <= 0 {
			occurrence = 1
		}
		waitStrategy = wait.ForLog(spec.waitLog).
			WithOccurrence(occurrence).
			WithStartupTimeout(testutil.DefaultRequestTimeout)
	} else {
		waitStrategy = wait.ForHTTP(spec.waitPath).
			WithPort(nat.Port(spec.port)).
			WithStartupTimeout(testutil.DefaultRequestTimeout)
	}

	var started testcontainers.Container
	var err error
	for attempt := 1; attempt <= 3; attempt++ {
		started, err = testcontainers.GenericContainer(ctx, testcontainers.GenericContainerRequest{
			ContainerRequest: testcontainers.ContainerRequest{
				Image:          spec.image,
				Env:            spec.env,
				ExposedPorts:   exposedPorts,
				Networks:       []string{e.networkName},
				NetworkAliases: map[string][]string{e.networkName: spec.aliases},
				Tmpfs:          spec.tmpfs,
				Files:          spec.files,
				HostConfigModifier: func(hostConfig *container.HostConfig) {
					hostConfig.Mounts = append(hostConfig.Mounts, spec.mounts...)
				},
				WaitingFor: waitStrategy,
			},
			Started: true,
			Logger:  quietTestcontainersLogger{},
		})
		if err == nil {
			break
		}
		if started != nil {
			dumpContainerLogs(ctx, t, spec.name, started)
			_ = started.Terminate(context.Background())
			started = nil
		}
		if attempt == 3 || !dockerStartRetryable(err) {
			t.Fatalf("start %s container from image %s: %v", spec.name, spec.image, err)
		}
		t.Logf("retrying start %s after docker API error: %v", spec.name, err)
		time.Sleep(time.Second)
	}
	e.containers = append(e.containers, namedContainer{name: spec.name, container: started})
	testutil.DebugLogf(t, "container %s is ready", spec.name)
	return started
}

func sqliteHostVolumeNames(t *testing.T) []string {
	t.Helper()
	base := strings.ToLower(strings.NewReplacer("/", "-", "_", "-").Replace(t.Name()))
	names := make([]string, 3)
	for i := range names {
		names[i] = fmt.Sprintf("devshard-e2e-%s-sqlite-%d", base, i)
	}
	return names
}

func removeDockerVolumes(ctx context.Context, t *testing.T, names []string) {
	t.Helper()
	cli, err := client.NewClientWithOpts(client.FromEnv, client.WithAPIVersionNegotiation())
	if err != nil {
		t.Logf("create docker client for volume cleanup: %v", err)
		return
	}
	defer cli.Close()
	for _, name := range names {
		if name == "" {
			continue
		}
		if err := cli.VolumeRemove(ctx, name, true); err != nil {
			t.Logf("remove docker volume %s: %v", name, err)
		}
	}
}

func (e *e2eEnv) terminate(ctx context.Context, t *testing.T) {
	t.Helper()
	if t.Failed() && testutil.DebugEnabled() {
		e.dumpContainerLogs(ctx, t)
	}
	for i := len(e.containers) - 1; i >= 0; i-- {
		c := e.containers[i]
		if err := c.container.Terminate(ctx); err != nil {
			t.Logf("terminate %s: %v", c.name, err)
		}
	}
}

func (e *e2eEnv) dumpContainerLogs(ctx context.Context, t *testing.T) {
	t.Helper()
	for i := len(e.containers) - 1; i >= 0; i-- {
		c := e.containers[i]
		dumpContainerLogs(ctx, t, c.name, c.container)
	}
}

func dumpContainerLogs(ctx context.Context, t *testing.T, name string, c testcontainers.Container) {
	t.Helper()
	logs, err := c.Logs(ctx)
	if err != nil {
		t.Logf("debug logs for %s unavailable: %v", name, err)
		return
	}
	body, readErr := io.ReadAll(logs)
	if closeErr := logs.Close(); closeErr != nil {
		t.Logf("close debug logs for %s: %v", name, closeErr)
	}
	if readErr != nil {
		t.Logf("read debug logs for %s: %v", name, readErr)
		return
	}
	t.Logf("debug logs for %s:\n%s", name, string(body))
}
