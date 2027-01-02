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

// See devshard/docs/testenv.md#stack-lifecycle.
type Stack struct {
	WorkDir        string
	TestenvDir     string
	ConfigPath     string
	ComposePath    string
	Timeout        time.Duration
	Observability  bool
	ObsProfile     ObsProfile
	payloadEnv     map[string]string
	ProxyOverlay   bool
	ComposeProject string
}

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

func RequireDocker(t *testing.T) {
	t.Helper()
	if _, err := exec.LookPath("docker"); err != nil {
		t.Skip("docker not on PATH")
	}
}

func RequireLinuxDevshardd(t *testing.T, testenvDir string) {
	t.Helper()
	devsharddPath := filepath.Join(testenvDir, "..", "..", "build", "devshardd")
	if _, err := os.Stat(devsharddPath); err != nil {
		t.Skipf("linux devshardd binary missing at %s (run: make -C testenv build-devshardd)", devsharddPath)
	}
}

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

func (s *Stack) LoadConfig(t *testing.T) *config.File {
	t.Helper()
	cfg, err := config.Load(s.ConfigPath)
	require.NoError(t, err)
	return cfg
}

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

func (s *Stack) RouterHTTP(t *testing.T) string {
	t.Helper()
	return "http://" + s.composePublishedAddr(t, "versiond-router", 8080)
}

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

func (s *Stack) Up(t *testing.T) {
	t.Helper()
	s.upAfterCatalog(t, ComposeBuildEnabled())
}

func (s *Stack) UpBuild(t *testing.T) {
	t.Helper()
	s.upAfterCatalog(t, true)
}

func (s *Stack) UpServices(t *testing.T, build bool, services ...string) {
	t.Helper()
	s.composeUp(t, build, services)
}

func (s *Stack) UpWithObservability(t *testing.T, cfg *config.File) {
	t.Helper()
	s.PrepareObservabilityOverlay(t, cfg)
	s.upAfterCatalog(t, ComposeBuildEnabled())
}

func ComposeBuildEnabled() bool {
	return os.Getenv("TESTENV_CITEST_BUILD") == "1"
}

func keepStackEnabled() bool {
	return os.Getenv(keepStackEnv) == "1"
}

func dumpLogsOnExitEnabled() bool {
	return os.Getenv(dumpLogsOnExitEnv) == "1"
}

func (s *Stack) UpInfra(t *testing.T, build bool) {
	t.Helper()
	s.ensureProxyOverlay(t)
	infra := withoutComposeService(s.composeServiceNames(t), gatewayComposeService)
	require.NotEmpty(t, infra, "compose has no services besides %s", gatewayComposeService)
	s.composeUp(t, build, infra)
}

func (s *Stack) UpGateway(t *testing.T) {
	t.Helper()
	s.composeUp(t, false, []string{gatewayComposeService})
}

// See devshard/docs/testenv.md#stack-lifecycle.
func (s *Stack) upAfterCatalog(t *testing.T, build bool) {
	t.Helper()
	s.UpInfra(t, build)
	WaitRouterCatalogAdmitted(t, s, 5*time.Minute)
	s.UpGateway(t)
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

// See devshard/docs/testenv.md#stack-lifecycle.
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

type ServiceStopResult struct {
	ContainerID string
	ExitCode    int
}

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

func (s *Stack) StartGateway(t *testing.T) {
	t.Helper()
	WaitRouterCatalogAdmitted(t, s, 5*time.Minute)
	s.StartService(t, gatewayComposeService)
}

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

func (s *Stack) ComposeLogs(services ...string) (string, error) {
	return s.ComposeLogsTail(120, services...)
}

func (s *Stack) ComposeLogsTail(tail int, services ...string) (string, error) {
	if tail <= 0 {
		tail = 120
	}
	return s.composeLogs(tail, services)
}

func (s *Stack) ComposeLogsAll(services ...string) (string, error) {
	return s.composeLogs(0, services)
}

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

func (s *Stack) RequireServicesRunning(t *testing.T, services ...string) {
	t.Helper()
	running, err := s.runningServices()
	require.NoError(t, err)
	for _, name := range services {
		require.Contains(t, running, name, "service %s not running; running=%v", name, running)
	}
}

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
