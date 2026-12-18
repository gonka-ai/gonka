package harness

import (
	"context"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"devshard/testenv/config"

	"github.com/stretchr/testify/require"
)

// versiond hosts declare stop_grace_period: 30m so operator evacuation can drain. Fault-injection StopService
// must not inherit that: without --timeout, compose waits the full grace, the 2m CommandContext SIGKILLs the
// CLI, and the container is still running (H27/H40), hence composeFaultStopTimeout.
//
// gatewayComposeService is the citest gateway. Heartbeat/seed and escrow warmup wait for catalog admission
// inside the process, but client chat does not. Start the process after the router has admitted the version
// so the first chat is not a catalog-503 flake.
const (
	defaultStackTimeout       = 12 * time.Minute
	composeCleanupStopTimeout = 5 * time.Second
	composeFaultStopTimeout   = 10 * time.Second
	gatewayComposeService     = "gateway"
)

const (
	hostAddrEnv       = "TESTENV_HOST_ADDR"
	keepStackEnv      = "TESTENV_CITEST_KEEP_STACK"
	dumpLogsOnExitEnv = "TESTENV_CITEST_DUMP_LOGS"
)

// Stack is a generated compose workdir for Docker citest.
type Stack struct {
	WorkDir       string
	TestenvDir    string
	ConfigPath    string
	ComposePath   string
	Timeout       time.Duration
	Observability bool
	ObsProfile    ObsProfile
	payloadEnv    map[string]string // merged into .env by PrepareObservabilityOverlay
	// ProxyOverlay appends docker-compose.proxy.yml. Default citest must
	// leave this false so existing suites stay on versiond-router:8080.
	ProxyOverlay bool
	// ComposeProject is the docker compose project label. Empty uses the
	// workdir basename (Compose default). Observability citest sets this so
	// Promtail only ships this stack's containers.
	ComposeProject string
}

// Endpoints are host-published URLs for health probes.
type Endpoints struct {
	MockChainRPC   string
	MockChainGRPC  string
	MockChainAdmin string
	MockDapiHTTP   string
	MockDapiGRPC   string
	MockOpenAIHTTP string
	RouterHTTP     string
	GatewayHTTP    string
}

// NewStack creates a temp workdir under testenv and registers cleanup.
func NewStack(t *testing.T, prefix string) *Stack {
	t.Helper()
	RequireDocker(t)

	testenvDir, err := filepath.Abs("..")
	require.NoError(t, err)

	workDir, err := os.MkdirTemp(testenvDir, prefix)
	require.NoError(t, err)
	t.Cleanup(func() {
		if keepStackEnabled() {
			t.Logf("citest: keeping stack workdir %s because %s=1", workDir, keepStackEnv)
			return
		}
		_ = os.RemoveAll(workDir)
	})

	return &Stack{
		WorkDir:        workDir,
		TestenvDir:     testenvDir,
		ConfigPath:     filepath.Join(workDir, "config.yaml"),
		ComposePath:    filepath.Join(workDir, "docker-compose.yml"),
		Timeout:        defaultStackTimeout,
		ComposeProject: strings.ToLower(filepath.Base(workDir)),
	}
}

// RequireDocker skips when docker is unavailable.
func RequireDocker(t *testing.T) {
	t.Helper()
	if _, err := exec.LookPath("docker"); err != nil {
		t.Skip("docker not on PATH")
	}
}

// RequireLinuxDevshardd skips when the container-mounted devshardd binary is missing.
func RequireLinuxDevshardd(t *testing.T, testenvDir string) {
	t.Helper()
	devsharddPath := filepath.Join(testenvDir, "..", "..", "build", "devshardd")
	if _, err := os.Stat(devsharddPath); err != nil {
		t.Skipf("linux devshardd binary missing at %s (run: make -C testenv build-devshardd)", devsharddPath)
	}
}

// RunGencompose renders compose + keyrings into the workdir.
func (s *Stack) RunGencompose(t *testing.T) {
	t.Helper()
	gen := exec.Command("go", "run", "./cmd/gencompose",
		"-config", s.ConfigPath,
		"-out", s.ComposePath,
	)
	gen.Dir = s.TestenvDir
	out, err := gen.CombinedOutput()
	if err != nil {
		t.Fatalf("gencompose: %v\n%s", err, out)
	}
	fixComposePaths(t, s.ComposePath, s.TestenvDir)
	PinVersiondImagesFromEnv(t, s.ComposePath)
	PatchComposeUseRandomHostPorts(t, s.ComposePath)
}

// LoadConfig reads the generated config.yaml after gencompose.
func (s *Stack) LoadConfig(t *testing.T) *config.File {
	t.Helper()
	cfg, err := config.Load(s.ConfigPath)
	require.NoError(t, err)
	return cfg
}

// Endpoints reads Docker-assigned host-published ports from a running compose stack.
func (s *Stack) Endpoints(t *testing.T, cfg *config.File) Endpoints {
	t.Helper()
	eps := s.MockChainEndpoints(t, cfg)
	eps.MockDapiHTTP = "http://" + s.composePublishedAddr(t, "mock-dapi", cfg.MockDapi.HTTPPort)
	eps.MockDapiGRPC = s.composePublishedAddr(t, "mock-dapi", cfg.MockDapi.GRPCPort)
	eps.MockOpenAIHTTP = "http://" + s.composePublishedAddr(t, cfg.PrimaryMLNodeID(), cfg.MockOpenAI.HTTPPort)
	eps.RouterHTTP = "http://" + s.composePublishedAddr(t, "versiond-router", 8080)
	eps.GatewayHTTP = "http://" + s.composePublishedAddr(t, gatewayComposeService, cfg.Gateway.Port)
	return eps
}

// RouterHTTP is the host-published versiond-router URL. Use this when the
// gateway is stopped (`Endpoints` also queries gateway).
func (s *Stack) RouterHTTP(t *testing.T) string {
	t.Helper()
	return "http://" + s.composePublishedAddr(t, "versiond-router", 8080)
}

// MockChainEndpoints reads Docker-assigned host ports for a mock-chain-only stack.
func (s *Stack) MockChainEndpoints(t *testing.T, cfg *config.File) Endpoints {
	t.Helper()
	return Endpoints{
		MockChainRPC:   "http://" + s.composePublishedAddr(t, "mock-chain", cfg.MockChain.RPCPort),
		MockChainGRPC:  s.composePublishedAddr(t, "mock-chain", cfg.MockChain.GRPCPort),
		MockChainAdmin: "http://" + s.composePublishedAddr(t, "mock-chain", cfg.MockChain.TestenvPort),
	}
}

func (s *Stack) composePublishedAddr(t *testing.T, service string, targetPort int) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	args := append([]string{"compose"}, s.composeFileArgs()...)
	args = append(args, "port", service, strconv.Itoa(targetPort))
	cmd := exec.CommandContext(ctx, "docker", args...)
	cmd.Dir = s.WorkDir
	cmd.Env = s.composeEnv()
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "docker compose port %s %d\n%s", service, targetPort, out)
	raw := strings.TrimSpace(string(out))
	host, port, err := net.SplitHostPort(raw)
	require.NoError(t, err, "parse docker compose port output %q", raw)
	host = hostPublishedAddr(host)
	return net.JoinHostPort(host, port)
}

func hostPublishedAddr(composeHost string) string {
	override := strings.TrimSpace(os.Getenv(hostAddrEnv))
	if override != "" {
		return override
	}
	switch composeHost {
	case "", "0.0.0.0", "::":
		return "127.0.0.1"
	default:
		return composeHost
	}
}

// Up starts the stack with docker compose up (expects citest-images built; pulls missing hub images).
// Set TESTENV_CITEST_BUILD=1 to pass --build (local iteration); CI should reuse images from citest-images.
// Up starts the stack with docker compose up (expects citest-images built; pulls missing hub images).
// The gateway starts only after GET /{version}/healthz succeeds so heartbeats
// are not 503 undeclared_version.
func (s *Stack) Up(t *testing.T) {
	t.Helper()
	s.upAfterCatalog(t, ComposeBuildEnabled())
}

// UpBuild starts the stack and always rebuilds images first.
func (s *Stack) UpBuild(t *testing.T) {
	t.Helper()
	s.upAfterCatalog(t, true)
}

// UpServices starts only the named compose services (optionally rebuilding images).
func (s *Stack) UpServices(t *testing.T, build bool, services ...string) {
	t.Helper()
	s.composeUp(t, build, services)
}

// UpWithObservability starts the stack and observability overlay (see PrepareObservabilityOverlay).
// Same image policy as Up: reuse by default; TESTENV_CITEST_BUILD=1 adds --build.
// (devshardd is volume-mounted; gateway is baked into devshard-runtime — rebuild when that code changes.)
func (s *Stack) UpWithObservability(t *testing.T, cfg *config.File) {
	t.Helper()
	s.PrepareObservabilityOverlay(t, cfg)
	s.upAfterCatalog(t, ComposeBuildEnabled())
}

// ComposeBuildEnabled reports whether compose up should pass --build.
// Opt-in via TESTENV_CITEST_BUILD=1; Makefile citest-* targets build images separately.
func ComposeBuildEnabled() bool {
	return os.Getenv("TESTENV_CITEST_BUILD") == "1"
}

func keepStackEnabled() bool {
	return os.Getenv(keepStackEnv) == "1"
}

func dumpLogsOnExitEnabled() bool {
	return os.Getenv(dumpLogsOnExitEnv) == "1"
}

// UpInfra starts every compose service except the gateway. Compatibility tests
// use this to put a short, explicit bound on catalog admission failures instead
// of inheriting the normal five-minute healthy-stack startup window.
func (s *Stack) UpInfra(t *testing.T, build bool) {
	t.Helper()
	s.ensureProxyOverlay(t)
	infra := withoutComposeService(s.composeServiceNames(t), gatewayComposeService)
	require.NotEmpty(t, infra, "compose has no services besides %s", gatewayComposeService)
	s.composeUp(t, build, infra)
}

// UpGateway creates the gateway after a caller has established catalog
// admission. This preserves the heartbeat ordering enforced by Up; StartGateway
// is reserved for a gateway container that was already created and then stopped.
func (s *Stack) UpGateway(t *testing.T) {
	t.Helper()
	s.composeUp(t, false, []string{gatewayComposeService})
}

// upAfterCatalog brings up every compose service except the gateway, waits for
// router catalog admission, then starts the gateway.
func (s *Stack) upAfterCatalog(t *testing.T, build bool) {
	t.Helper()
	s.UpInfra(t, build)
	WaitRouterCatalogAdmitted(t, s, 5*time.Minute)
	// Carry the requested build policy through the delayed gateway startup.
	// UpGateway intentionally reuses images, but UpBuild must not silently run
	// a stale gateway from a different protocol/source checkout.
	s.composeUp(t, build, []string{gatewayComposeService})
}

func (s *Stack) composeServiceNames(t *testing.T) []string {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	args := append([]string{"compose"}, s.composeFileArgs()...)
	args = append(args, "config", "--services")
	cmd := exec.CommandContext(ctx, "docker", args...)
	cmd.Dir = s.WorkDir
	cmd.Env = s.composeEnv()
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "docker compose config --services\n%s", out)
	var names []string
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		line = strings.TrimSpace(line)
		if line != "" {
			names = append(names, line)
		}
	}
	require.NotEmpty(t, names, "compose has no services")
	return names
}

func withoutComposeService(names []string, skip string) []string {
	out := make([]string, 0, len(names))
	for _, name := range names {
		if name != skip {
			out = append(out, name)
		}
	}
	return out
}

func composeStopArgs(fileArgs []string, service string, timeout time.Duration) []string {
	seconds := int((timeout + time.Second - 1) / time.Second)
	if seconds < 1 {
		seconds = 1
	}
	args := append([]string{"compose"}, fileArgs...)
	return append(args, "stop", "--timeout", strconv.Itoa(seconds), service)
}

// observabilityFragmentArgs prefers the isolated copies written next to the
// stack. Those copies bind-mount ./data and publish a random host port.
func (s *Stack) observabilityFragmentArgs(profile ObsProfile) []string {
	args := make([]string, 0, len(profile.ComposeFragmentNames())*2)
	for _, frag := range profile.ComposeFragmentNames() {
		path := filepath.Join(s.WorkDir, frag)
		if _, err := os.Stat(path); err != nil {
			path = filepath.Join(s.TestenvDir, frag)
		}
		args = append(args, "-f", path)
	}
	return args
}

func (s *Stack) composeFileArgs() []string {
	args := []string{"-f", s.ComposePath}
	if s.ProxyOverlay {
		args = append(args, "-f", proxyOverlayPath(s))
	}
	if s.Observability {
		profile := s.ObsProfile
		if profile == "" {
			profile = ResolveObsProfile()
		}
		overlay := filepath.Join(s.WorkDir, "docker-compose.observability.yml")
		if _, err := os.Stat(overlay); err == nil {
			args = append(args, "-f", overlay)
			args = append(args, s.observabilityFragmentArgs(profile)...)
		} else {
			args = append(args, "-f", filepath.Join(s.TestenvDir, "docker-compose.observability.yml"))
			for _, frag := range profile.ComposeFragmentNames() {
				args = append(args, "-f", filepath.Join(s.TestenvDir, frag))
			}
		}
		ipOverride := filepath.Join(s.WorkDir, "docker-compose.observability.ip.yml")
		if _, err := os.Stat(ipOverride); err == nil {
			args = append(args, "-f", ipOverride)
		}
	}
	return args
}

func (s *Stack) composeEnv() []string {
	env := append(os.Environ(), "COMPOSE_HTTP_TIMEOUT=300")
	if s.ComposeProject != "" {
		env = append(env, "COMPOSE_PROJECT_NAME="+s.ComposeProject)
	}
	if s.Observability {
		env = append(env, "TESTENV_OBS_CONFIG_DIR="+s.WorkDir)
	}
	return env
}

func (s *Stack) composeUp(t *testing.T, build bool, services []string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), s.Timeout)
	defer cancel()

	t.Cleanup(func() {
		if dumpLogsOnExitEnabled() {
			DumpComposeLogs(t, s)
		}
		if keepStackEnabled() {
			t.Logf("citest: keeping compose stack %s because %s=1", filepath.Base(s.WorkDir), keepStackEnv)
			return
		}
		s.Down(t)
	})

	args := append([]string{"compose"}, s.composeFileArgs()...)
	args = append(args, "up", "-d", "--wait", "--pull", "missing")
	if len(services) == 1 && services[0] == gatewayComposeService {
		// Infra was already started and catalog-admitted. Rebuilding/recreating
		// its dependencies here can reset the mock chain and change pinned escrow
		// anchors after hosts have bound their sessions.
		args = append(args, "--no-deps")
	}
	if build {
		args = append(args, "--build")
	}
	args = append(args, services...)
	up := exec.CommandContext(ctx, "docker", args...)
	up.Dir = s.WorkDir
	up.Env = s.composeEnv()
	out, err := up.CombinedOutput()
	if err != nil {
		DumpComposeLogs(t, s)
		s.Down(t)
		t.Fatalf("docker compose up: %v\n%s", err, out)
	}
}

// Down stops the stack and removes volumes.
func (s *Stack) Down(t *testing.T) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	args := append([]string{"compose"}, s.composeFileArgs()...)
	args = append(args,
		"down",
		"--volumes",
		"--remove-orphans",
		"--timeout", strconv.Itoa(int(composeCleanupStopTimeout/time.Second)),
	)
	cmd := exec.CommandContext(ctx, "docker", args...)
	cmd.Dir = s.WorkDir
	cmd.Env = s.composeEnv()
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Logf("docker compose cleanup: %v\n%s", err, out)
	}
}

// StopService stops a compose service without removing volumes (fault injection).
func (s *Stack) StopService(t *testing.T, service string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, "docker", composeStopArgs(s.composeFileArgs(), service, composeFaultStopTimeout)...)
	cmd.Dir = s.WorkDir
	cmd.Env = s.composeEnv()
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("docker compose stop %s: %v\n%s", service, err, out)
	}
	running, err := s.ServiceRunning(service)
	if err != nil {
		t.Fatalf("inspect stopped %s: %v", service, err)
	}
	if running {
		t.Fatalf("docker compose stop %s: container still running", service)
	}
}

// ServiceStopResult records Docker's terminal state after a compose stop. Exit
// code 137 proves Docker had to consume its SIGKILL backstop even though the
// compose command itself reports success.
type ServiceStopResult struct {
	ContainerID string
	ExitCode    int
}

// StopServiceGracefully sends the container stop signal and gives versiond a
// caller-controlled grace before Docker's SIGKILL backstop. It returns errors
// instead of failing a test so callers can run it concurrently with live work.
func (s *Stack) StopServiceGracefully(service string, grace time.Duration) (ServiceStopResult, error) {
	containerID, err := s.containerID(service)
	if err != nil {
		return ServiceStopResult{}, err
	}
	ctx, cancel := context.WithTimeout(context.Background(), grace+30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "docker", composeStopArgs(s.composeFileArgs(), service, grace)...)
	cmd.Dir = s.WorkDir
	cmd.Env = s.composeEnv()
	out, err := cmd.CombinedOutput()
	if err != nil {
		return ServiceStopResult{}, fmt.Errorf("docker compose stop %s: %w: %s", service, err, out)
	}
	exitCode, err := containerExitCode(containerID)
	if err != nil {
		return ServiceStopResult{}, err
	}
	return ServiceStopResult{ContainerID: containerID, ExitCode: exitCode}, nil
}

// StartGateway starts the previously stopped gateway after catalog admission.
// Heartbeats begin as soon as the process is up; starting before
// GET /{version}/healthz 503s them.
func (s *Stack) StartGateway(t *testing.T) {
	t.Helper()
	WaitRouterCatalogAdmitted(t, s, 5*time.Minute)
	s.StartService(t, gatewayComposeService)
}

// StartService starts a previously stopped compose service.
func (s *Stack) StartService(t *testing.T, service string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, "docker", append(append([]string{"compose"}, s.composeFileArgs()...), "start", service)...)
	cmd.Dir = s.WorkDir
	cmd.Env = s.composeEnv()
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("docker compose start %s: %v\n%s", service, err, out)
	}
}

// PauseService freezes a compose service (fault injection; process stays up).
func (s *Stack) PauseService(t *testing.T, service string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, "docker", append(append([]string{"compose"}, s.composeFileArgs()...), "pause", service)...)
	cmd.Dir = s.WorkDir
	cmd.Env = s.composeEnv()
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("docker compose pause %s: %v\n%s", service, err, out)
	}
}

// UnpauseService resumes a previously paused compose service.
func (s *Stack) UnpauseService(t *testing.T, service string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, "docker", append(append([]string{"compose"}, s.composeFileArgs()...), "unpause", service)...)
	cmd.Dir = s.WorkDir
	cmd.Env = s.composeEnv()
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("docker compose unpause %s: %v\n%s", service, err, out)
	}
}

// WaitComposeLogsContain polls compose logs until needle appears.
func (s *Stack) WaitComposeLogsContain(t *testing.T, timeout time.Duration, needle string, services ...string) string {
	t.Helper()
	if timeout <= 0 {
		timeout = 2 * time.Minute
	}
	var last string
	ok := AssertEventually(t, timeout, 2*time.Second, func() bool {
		out, err := s.ComposeLogsTail(400, services...)
		if err != nil {
			last = err.Error()
			return false
		}
		last = out
		return strings.Contains(out, needle)
	})
	require.True(t, ok, "compose logs missing %q within %s\n%s", needle, timeout, last)
	return last
}

// ComposeLogs returns tail logs for optional services (all services when empty).
func (s *Stack) ComposeLogs(services ...string) (string, error) {
	return s.ComposeLogsTail(120, services...)
}

// ComposeLogsTail is ComposeLogs with an explicit --tail line count.
func (s *Stack) ComposeLogsTail(tail int, services ...string) (string, error) {
	if tail <= 0 {
		tail = 120
	}
	return s.composeLogs(tail, services)
}

// ComposeLogsAll returns the full log buffer (no --tail). One-shot warns stay
// visible after later SSE/debug noise that would evict a short tail window.
func (s *Stack) ComposeLogsAll(services ...string) (string, error) {
	return s.composeLogs(0, services)
}

// ComposeLogsContain reports whether needle appears anywhere in those services'
// full logs.
func (s *Stack) ComposeLogsContain(needle string, services ...string) (bool, error) {
	out, err := s.ComposeLogsAll(services...)
	if err != nil {
		return false, err
	}
	return strings.Contains(out, needle), nil
}

func (s *Stack) composeLogs(tail int, services []string) (string, error) {
	args := append(append([]string{"compose"}, s.composeFileArgs()...), "logs", "--no-color")
	if tail > 0 {
		args = append(args, "--tail", strconv.Itoa(tail))
	}
	args = append(args, services...)
	cmd := exec.Command("docker", args...)
	cmd.Dir = s.WorkDir
	cmd.Env = s.composeEnv()
	out, err := cmd.CombinedOutput()
	return string(out), err
}

// RequireServicesRunning asserts docker compose reports each service as running.
func (s *Stack) RequireServicesRunning(t *testing.T, services ...string) {
	t.Helper()
	running, err := s.runningServices()
	require.NoError(t, err)
	for _, name := range services {
		require.Contains(t, running, name, "service %s not running; running=%v", name, running)
	}
}

// ServiceImage is the image name of the running container (Config.Image).
func (s *Stack) ServiceImage(t *testing.T, service string) string {
	t.Helper()
	cmd := exec.Command("docker", append(append([]string{"compose"}, s.composeFileArgs()...), "ps", "-aq", service)...)
	cmd.Dir = s.WorkDir
	cmd.Env = s.composeEnv()
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "docker compose ps -q %s\n%s", service, out)
	id := strings.TrimSpace(string(out))
	if i := strings.IndexByte(id, '\n'); i >= 0 {
		id = id[:i]
	}
	require.NotEmpty(t, id, "no container for %s", service)
	inspect := exec.Command("docker", "inspect", "-f", "{{.Config.Image}}", id)
	img, err := inspect.CombinedOutput()
	require.NoError(t, err, "docker inspect %s\n%s", id, img)
	return strings.TrimSpace(string(img))
}

func (s *Stack) ServiceRunning(service string) (bool, error) {
	running, err := s.runningServices()
	if err != nil {
		return false, err
	}
	_, ok := running[service]
	return ok, nil
}

func (s *Stack) runningServices() (map[string]struct{}, error) {
	cmd := exec.Command("docker", append(append([]string{"compose"}, s.composeFileArgs()...), "ps", "--status", "running", "--format", "{{.Service}}")...)
	cmd.Dir = s.WorkDir
	cmd.Env = s.composeEnv()
	out, err := cmd.CombinedOutput()
	if err != nil {
		return nil, fmt.Errorf("docker compose ps: %w: %s", err, out)
	}
	set := make(map[string]struct{})
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		set[line] = struct{}{}
	}
	return set, nil
}
