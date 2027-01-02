package harness

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"devshard/testenv/config"

	"github.com/stretchr/testify/require"
)

const (
	RouterSlotUp    = "UP"
	RouterSlotDown  = "DOWN"
	RouterSlotDrain = "DRAIN"
)

type RouterSlot struct {
	Backend string
	Name    string
	Address string
	State   string
}

func RouterPool(t *testing.T, stack *Stack) []RouterSlot {
	t.Helper()
	slots, err := routerPool(stack)
	require.NoError(t, err)
	return slots
}

func routerPool(stack *Stack) ([]RouterSlot, error) {
	out, err := stack.ComposeExecOutput("versiond-router", routerPoolStatusBin)
	if err != nil {
		return nil, fmt.Errorf("pool-status: %w: %s", err, out)
	}
	return parseRouterPool(out), nil
}

const routerPoolStatusBin = "/usr/local/lib/versiond-router/pool-status"

const routerVersionMapQuery = `
map=${VERSIOND_ROUTER_VERSIONS_MAP:-/etc/haproxy/versions.map}
sock=${HAPROXY_RECONCILER_SOCKET:-/var/run/haproxy/reconciler.sock}
printf 'show map %s\n' "$map" | socat stdio "UNIX-CONNECT:$sock"
`

func parseRouterPool(out string) []RouterSlot {
	var slots []RouterSlot
	backend := ""
	for _, line := range strings.Split(out, "\n") {
		if line == "" {
			continue
		}
		if !strings.HasPrefix(line, " ") && !strings.HasPrefix(line, "\t") {
			backend = strings.TrimSpace(line)
			continue
		}
		fields := strings.Fields(line)
		if len(fields) != 3 {
			continue
		}
		slots = append(slots, RouterSlot{
			Backend: backend,
			Name:    fields[0],
			Address: fields[1],
			State:   fields[2],
		})
	}
	return slots
}

func WaitRouterVersionBackend(t *testing.T, stack *Stack, version string, timeout time.Duration) string {
	t.Helper()
	var backend string
	var lastErr error
	ok := AssertEventually(t, timeout, 250*time.Millisecond, func() bool {
		backend, lastErr = routerVersionBackend(stack, version)
		return lastErr == nil
	})
	require.True(t, ok, "router never mapped version %q to a backend: %v", version, lastErr)
	return backend
}

func SetRouterServerEnabled(t *testing.T, stack *Stack, backend, server string, enabled bool) {
	t.Helper()
	action := "disable"
	if enabled {
		action = "enable"
	}
	query := fmt.Sprintf(`sock=${HAPROXY_RECONCILER_SOCKET:-/var/run/haproxy/reconciler.sock}; printf '%s server %s/%s\n' | socat stdio "UNIX-CONNECT:$sock"`, action, backend, server)
	out, err := stack.ComposeExecOutput("versiond-router", "sh", "-c", query)
	require.NoError(t, err, "set router server %s/%s enabled=%t\n%s", backend, server, enabled, out)
}

func routerVersionBackend(stack *Stack, version string) (string, error) {
	out, err := stack.ComposeExecOutput("versiond-router", "sh", "-c", routerVersionMapQuery)
	if err != nil {
		return "", fmt.Errorf("show versions map: %w: %s", err, out)
	}
	return parseRouterVersionBackend(out, version)
}

func parseRouterVersionBackend(out, version string) (string, error) {
	backend := ""
	for _, line := range strings.Split(out, "\n") {
		fields := strings.Fields(line)
		if len(fields) < 3 || strings.HasPrefix(fields[0], "#") || fields[1] != version {
			continue
		}
		if backend != "" && backend != fields[2] {
			return "", fmt.Errorf("version %q maps to multiple backends: %q and %q", version, backend, fields[2])
		}
		backend = fields[2]
	}
	if backend == "" {
		return "", fmt.Errorf("version %q is not present in the router versions map", version)
	}
	return backend, nil
}

func RouterPoolHostState(t *testing.T, stack *Stack, cfg *config.File, backend string) map[string]string {
	t.Helper()
	byHost := make(map[string]string)
	for _, slot := range RouterPool(t, stack) {
		if slot.Backend != backend {
			continue
		}
		if host := HostIDForUpstream(cfg, slot.Address); host != "" {
			byHost[host] = slot.State
		}
	}
	return byHost
}

func WaitRouterPoolState(
	t *testing.T,
	stack *Stack,
	cfg *config.File,
	backend, host, wantState string,
	timeout time.Duration,
) {
	t.Helper()
	var last string
	ok := AssertEventually(t, timeout, 250*time.Millisecond, func() bool {
		slots, err := routerPool(stack)
		if err != nil {
			last = "unreachable"
			return false
		}
		last = ""
		for _, slot := range slots {
			if slot.Backend == backend && HostIDForUpstream(cfg, slot.Address) == host {
				last = slot.State
			}
		}
		return last == wantState
	})
	require.True(t, ok, "router never saw %s as %q in %s (last %q)", host, wantState, backend, last)
}

func RouterServingHosts(t *testing.T, stack *Stack, cfg *config.File, backend string) []string {
	t.Helper()
	var serving []string
	for host, state := range RouterPoolHostState(t, stack, cfg, backend) {
		if state == RouterSlotUp {
			serving = append(serving, host)
		}
	}
	return serving
}

func DescribeRouterPool(t *testing.T, stack *Stack, cfg *config.File) string {
	t.Helper()
	var b strings.Builder
	for _, slot := range RouterPool(t, stack) {
		host := HostIDForUpstream(cfg, slot.Address)
		if host == "" {
			host = "?"
		}
		fmt.Fprintf(&b, "%s/%s(%s)=%s ", slot.Backend, host, slot.Address, slot.State)
	}
	return strings.TrimSpace(b.String())
}
