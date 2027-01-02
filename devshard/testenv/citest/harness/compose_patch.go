package harness

import (
	"fmt"
	"os"
	"os/exec"
	"regexp"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

const (
	EnvVersiondImage       = "TESTENV_VERSIOND_IMAGE"
	EnvVersiondRouterImage = "TESTENV_VERSIOND_ROUTER_IMAGE"

	composeVersiondImageLatest       = "devshard-versiond:latest"
	composeVersiondRouterImageLatest = "devshard-versiond-router:latest"
)

func PinVersiondImagesFromEnv(t *testing.T, composePath string) {
	t.Helper()
	versiond := strings.TrimSpace(os.Getenv(EnvVersiondImage))
	router := strings.TrimSpace(os.Getenv(EnvVersiondRouterImage))
	if versiond == "" && router == "" {
		return
	}
	if versiond == "" || router == "" {
		t.Fatalf("set both %s and %s to pin baseline infra (got versiond=%q router=%q)",
			EnvVersiondImage, EnvVersiondRouterImage, versiond, router)
	}
	requireDockerImage(t, versiond)
	requireDockerImage(t, router)

	body, err := os.ReadFile(composePath)
	require.NoError(t, err)
	updated, err := pinVersiondCompose(string(body), versiond, router)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(composePath, []byte(updated), 0o644))
}

func requireDockerImage(t *testing.T, image string) {
	t.Helper()
	cmd := exec.Command("docker", "image", "inspect", "-f", "{{.Id}}", image)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("docker image %s missing (%v)\nrebuild: make -C testenv build-baseline-infra\n%s", image, err, out)
	}
}

func pinVersiondCompose(text, versiondImage, routerImage string) (string, error) {
	if !strings.Contains(text, "image: "+composeVersiondImageLatest) {
		return "", fmt.Errorf("compose: missing image: %s", composeVersiondImageLatest)
	}
	if !strings.Contains(text, "image: "+composeVersiondRouterImageLatest) {
		return "", fmt.Errorf("compose: missing image: %s", composeVersiondRouterImageLatest)
	}
	text, err := dropComposeBuildBeforeImage(text, composeVersiondImageLatest)
	if err != nil {
		return "", err
	}
	text, err = dropComposeBuildBeforeImage(text, composeVersiondRouterImageLatest)
	if err != nil {
		return "", err
	}
	text = strings.ReplaceAll(text, "image: "+composeVersiondImageLatest, "image: "+versiondImage)
	text = strings.ReplaceAll(text, "image: "+composeVersiondRouterImageLatest, "image: "+routerImage)
	return text, nil
}

func PinVersiondServiceImage(t *testing.T, composePath, service, image string) {
	t.Helper()
	requireDockerImage(t, image)
	body, err := os.ReadFile(composePath)
	require.NoError(t, err)
	updated, err := pinComposeServiceImage(string(body), service, image, composeVersiondImageLatest)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(composePath, []byte(updated), 0o644))
}

func PinVersiondRouterServiceImage(t *testing.T, composePath, image string) {
	t.Helper()
	requireDockerImage(t, image)
	body, err := os.ReadFile(composePath)
	require.NoError(t, err)
	updated, err := pinComposeServiceImage(string(body), "versiond-router", image, composeVersiondRouterImageLatest)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(composePath, []byte(updated), 0o644))
}

func PatchComposeServiceImage(t *testing.T, composePath, service, image string) {
	t.Helper()
	body, err := os.ReadFile(composePath)
	require.NoError(t, err)

	lines := strings.Split(string(body), "\n")
	start := -1
	for i, line := range lines {
		if line == "  "+service+":" {
			start = i
			break
		}
	}
	require.GreaterOrEqual(t, start, 0, "compose %s: service %q not found", composePath, service)

	imageLine := regexp.MustCompile(`^(\s*image:\s*).*$`)
	for i := start + 1; i < len(lines); i++ {
		if trimmed := strings.TrimLeft(lines[i], " "); trimmed != "" &&
			len(lines[i])-len(trimmed) <= 2 {
			break
		}
		if match := imageLine.FindStringSubmatch(lines[i]); match != nil {
			lines[i] = match[1] + image
			require.NoError(t, os.WriteFile(composePath, []byte(strings.Join(lines, "\n")), 0o644))
			return
		}
	}
	t.Fatalf("compose %s: service %q has no image entry", composePath, service)
}

func pinComposeServiceImage(text, service, image, latestImage string) (string, error) {
	marker := "\n  " + service + ":\n"
	start := strings.Index(text, marker)
	if start < 0 {
		return "", fmt.Errorf("compose: service %s not found", service)
	}
	rest := text[start+len(marker):]
	next := regexp.MustCompile(`\n  [A-Za-z0-9_-]+:\n`).FindStringIndex(rest)
	end := len(text)
	if next != nil {
		end = start + len(marker) + next[0]
	}
	block := text[start:end]
	buildRe := regexp.MustCompile(`(?m)^    build:\n(?:      [^\n]+\n)+`)
	updated := buildRe.ReplaceAllString(block, "")
	if updated == block {
		return "", fmt.Errorf("compose: service %s has no build: block", service)
	}
	latest := "image: " + latestImage
	if !strings.Contains(updated, latest) {
		return "", fmt.Errorf("compose: service %s missing %s", service, latestImage)
	}
	updated = strings.Replace(updated, latest, "image: "+image, 1)
	return text[:start] + updated + text[end:], nil
}

func pinVersiondServiceImage(text, service, image string) (string, error) {
	return pinComposeServiceImage(text, service, image, composeVersiondImageLatest)
}

func dropComposeBuildBeforeImage(text, image string) (string, error) {
	re := regexp.MustCompile(`(?m)^    build:\n(?:      [^\n]+\n)+    image: ` + regexp.QuoteMeta(image) + `\n`)
	updated := re.ReplaceAllString(text, "    image: "+image+"\n")
	if updated == text {
		return "", fmt.Errorf("compose: no build+image %q block to drop", image)
	}
	return updated, nil
}

func PatchComposeEnvKey(t *testing.T, composePath, key, value string) {
	t.Helper()
	body, err := os.ReadFile(composePath)
	require.NoError(t, err)
	re := regexp.MustCompile(`(?m)^(\s*` + regexp.QuoteMeta(key) + `:\s*).*$`)
	require.True(t, re.Match(body), "compose %s: env key %q not found", composePath, key)
	updated := re.ReplaceAll(body, []byte("${1}"+value))
	require.NoError(t, os.WriteFile(composePath, updated, 0o644))
}

// See devshard/docs/testenv.md#compose-patching.
func PatchRouterHADeployment(t *testing.T, composePath string, ha bool) {
	t.Helper()
	value := `""`
	if ha {
		value = `"true"`
	}
	PatchComposeEnvKey(t, composePath, "GONKA_HA", value)
}

func PatchVersiondStorageMode(t *testing.T, composePath, mode string) {
	t.Helper()
	PatchComposeEnvKey(t, composePath, "DEVSHARD_STORAGE_MODE", mode)
}

func PatchComposeUseRandomHostPorts(t *testing.T, composePath string) {
	t.Helper()
	body, err := os.ReadFile(composePath)
	require.NoError(t, err)
	re := regexp.MustCompile(`(?m)^(\s*-\s*")([0-9]+):([0-9]+)(".*)$`)
	require.True(t, re.Match(body), "compose %s: no host-published port lines found", composePath)
	updated := re.ReplaceAll(body, []byte("${1}127.0.0.1::${3}${4}"))
	require.NoError(t, os.WriteFile(composePath, updated, 0o644))
}

func PatchComposeRemoveEnvKey(t *testing.T, composePath, key string) {
	t.Helper()
	body, err := os.ReadFile(composePath)
	require.NoError(t, err)
	re := regexp.MustCompile(`(?m)^\s*` + regexp.QuoteMeta(key) + `:\s*.*\n?`)
	require.True(t, re.Match(body), "compose %s: env key %q not found", composePath, key)
	updated := re.ReplaceAll(body, nil)
	require.NoError(t, os.WriteFile(composePath, updated, 0o644))
}

func PatchComposeInsertEnvAfter(t *testing.T, composePath, afterKey string, lines ...string) {
	t.Helper()
	body, err := os.ReadFile(composePath)
	require.NoError(t, err)
	re := regexp.MustCompile(`(?m)^(\s*)` + regexp.QuoteMeta(afterKey) + `:\s*.*$`)
	loc := re.FindIndex(body)
	require.NotNil(t, loc, "compose %s: env key %q not found", composePath, afterKey)
	lineEnd := loc[1]
	if lineEnd < len(body) && body[lineEnd] == '\n' {
		lineEnd++
	}
	indent := string(re.FindSubmatch(body[loc[0]:loc[1]])[1])
	var insert strings.Builder
	for _, line := range lines {
		insert.WriteString(indent)
		insert.WriteString(line)
		insert.WriteByte('\n')
	}
	updated := append([]byte{}, body[:lineEnd]...)
	updated = append(updated, []byte(insert.String())...)
	updated = append(updated, body[lineEnd:]...)
	require.NoError(t, os.WriteFile(composePath, updated, 0o644))
}

func PatchComposeInsertEnvAfterAll(t *testing.T, composePath, afterKey string, lines ...string) {
	t.Helper()
	body, err := os.ReadFile(composePath)
	require.NoError(t, err)
	re := regexp.MustCompile(`(?m)^(\s*)` + regexp.QuoteMeta(afterKey) + `:\s*.*$`)
	locs := re.FindAllIndex(body, -1)
	require.NotEmpty(t, locs, "compose %s: env key %q not found", composePath, afterKey)
	for i := len(locs) - 1; i >= 0; i-- {
		loc := locs[i]
		lineEnd := loc[1]
		if lineEnd < len(body) && body[lineEnd] == '\n' {
			lineEnd++
		}
		indent := string(re.FindSubmatch(body[loc[0]:loc[1]])[1])
		var insert strings.Builder
		for _, line := range lines {
			insert.WriteString(indent)
			insert.WriteString(line)
			insert.WriteByte('\n')
		}
		updated := append([]byte{}, body[:lineEnd]...)
		updated = append(updated, []byte(insert.String())...)
		updated = append(updated, body[lineEnd:]...)
		body = updated
	}
	require.NoError(t, os.WriteFile(composePath, body, 0o644))
}

var mockDapiHTTPOriginRe = regexp.MustCompile(`(?m)^\s*(?:DEVSHARD_PUBLIC_API|VERSIOND_ORACLE_URL):\s*(http://mock-dapi:\d+)`)

func mockDapiHTTPOriginFromCompose(body []byte) string {
	m := mockDapiHTTPOriginRe.FindSubmatch(body)
	if m == nil {
		return ""
	}
	return string(m[1])
}

// See devshard/docs/testenv.md#compose-patching.
func EnableHeightSyncCompose(t *testing.T, composePath string) {
	t.Helper()
	body, err := os.ReadFile(composePath)
	require.NoError(t, err)
	require.NotContains(t, string(body), "DEVSHARD_CHAINORACLE_URL:",
		"default compose must not set DEVSHARD_CHAINORACLE_URL; citest-height-sync patches the dapi origin")
	origin := mockDapiHTTPOriginFromCompose(body)
	require.NotEmpty(t, origin, "compose %s: no mock-dapi HTTP origin on DEVSHARD_PUBLIC_API / VERSIOND_ORACLE_URL", composePath)
	PatchComposeInsertEnvAfterAll(t, composePath, "VERSIOND_ORACLE_URL",
		"DEVSHARD_CHAINORACLE_URL: "+origin,
		"DEVSHARD_LOG_LEVEL: debug",
	)
	PatchComposeInsertEnvAfterAll(t, composePath, "DEVSHARD_PUBLIC_API",
		"DEVSHARD_CHAINORACLE_URL: "+origin,
		"DEVSHARD_LOG_LEVEL: debug",
	)
}

func DisableHostRPCStatsCompose(t *testing.T, composePath string) {
	t.Helper()
	PatchComposeInsertEnvAfterAll(t, composePath, "DEVSHARD_PUBLIC_API", `DEVSHARD_GATEWAY_RPC_STATS_ENABLED: "false"`)
}

func EnableLegacyDapiCompose(t *testing.T, composePath string) {
	t.Helper()
	PatchComposeInsertEnvAfterAll(t, composePath, "MOCK_DAPI_HTTP_ADDR",
		`MOCK_DAPI_OMIT_BLOCK_ROUTES: "1"`,
	)
}

// See devshard/docs/testenv.md#compose-patching.
func PatchComposeServiceEnv(t *testing.T, composePath, service, key, value string) string {
	t.Helper()
	body, err := os.ReadFile(composePath)
	require.NoError(t, err)

	lines := strings.Split(string(body), "\n")
	start := -1
	for i, line := range lines {
		if line == "  "+service+":" {
			start = i
			break
		}
	}
	require.GreaterOrEqual(t, start, 0, "compose %s: service %q not found", composePath, service)

	entry := regexp.MustCompile(`^(\s+` + regexp.QuoteMeta(key) + `:\s*)(.*)$`)
	for i := start + 1; i < len(lines); i++ {
		if trimmed := strings.TrimLeft(lines[i], " "); trimmed != "" &&
			len(lines[i])-len(trimmed) <= 2 {
			break
		}
		m := entry.FindStringSubmatch(lines[i])
		if m == nil {
			continue
		}
		lines[i] = m[1] + value
		require.NoError(t, os.WriteFile(composePath, []byte(strings.Join(lines, "\n")), 0o644))
		return strings.TrimSpace(m[2])
	}
	t.Fatalf("compose %s: service %q has no %q entry", composePath, service, key)
	return ""
}

func PatchVersiondServiceBinaryMount(t *testing.T, composePath, service, hostPath string) {
	t.Helper()
	body, err := os.ReadFile(composePath)
	require.NoError(t, err)

	lines := strings.Split(string(body), "\n")
	start := -1
	for i, line := range lines {
		if line == "  "+service+":" {
			start = i
			break
		}
	}
	require.GreaterOrEqual(t, start, 0, "compose %s: service %q not found", composePath, service)

	volume := regexp.MustCompile(`^(\s*-\s*)[^:]+:/opt/devshard/devshardd:ro$`)
	for i := start + 1; i < len(lines); i++ {
		if trimmed := strings.TrimLeft(lines[i], " "); trimmed != "" &&
			len(lines[i])-len(trimmed) <= 2 {
			break
		}
		match := volume.FindStringSubmatch(lines[i])
		if match == nil {
			continue
		}
		lines[i] = match[1] + hostPath + ":/opt/devshard/devshardd:ro"
		require.NoError(t, os.WriteFile(composePath, []byte(strings.Join(lines, "\n")), 0o644))
		return
	}
	t.Fatalf("compose %s: service %q has no devshardd binary mount", composePath, service)
}

func PatchComposeServiceInsertEnv(t *testing.T, composePath, service, afterKey string, lines ...string) {
	t.Helper()
	require.NotEmpty(t, lines, "compose %s: no env lines to insert into %q", composePath, service)
	body, err := os.ReadFile(composePath)
	require.NoError(t, err)

	fileLines := strings.Split(string(body), "\n")
	start := -1
	for i, line := range fileLines {
		if line == "  "+service+":" {
			start = i
			break
		}
	}
	require.GreaterOrEqual(t, start, 0, "compose %s: service %q not found", composePath, service)

	after := regexp.MustCompile(`^(\s+)` + regexp.QuoteMeta(afterKey) + `:\s*.*$`)
	for i := start + 1; i < len(fileLines); i++ {
		if trimmed := strings.TrimLeft(fileLines[i], " "); trimmed != "" &&
			len(fileLines[i])-len(trimmed) <= 2 {
			break
		}
		m := after.FindStringSubmatch(fileLines[i])
		if m == nil {
			continue
		}
		indent := m[1]
		insert := make([]string, 0, len(lines))
		for _, line := range lines {
			insert = append(insert, indent+line)
		}
		updated := append([]string{}, fileLines[:i+1]...)
		updated = append(updated, insert...)
		updated = append(updated, fileLines[i+1:]...)
		require.NoError(t, os.WriteFile(composePath, []byte(strings.Join(updated, "\n")), 0o644))
		return
	}
	t.Fatalf("compose %s: service %q has no %q entry to insert after", composePath, service, afterKey)
}
