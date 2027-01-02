//go:build testenvci

package citest

import (
	"testing"
	"time"

	cosrv "devshard/chainoracle/server"
	"devshard/testenv/citest/harness"
	"devshard/testenv/config"

	"github.com/stretchr/testify/require"
)

func TestVersiondWarmCutoverBoot(t *testing.T) {
	harness.SkipUnlessEnv(t, "TESTENV_CITEST")
	harness.RequireDocker(t)

	env := bootVersiondRollingStack(t, "citest-versiond-warm-cutover-boot-*", true,
		func(stack *harness.Stack, _ *config.File) {
			harness.PatchComposeInsertEnvAfter(t, stack.ComposePath, "VERSIOND_POLL_INTERVAL",
				`VERSIOND_RECOVERY_TIMEOUT: "30s"`)
			harness.PatchComposeEnvKey(t, stack.ComposePath, "VERSIOND_NON_HA_VERSIONS", `""`)
		})
	client := harness.GatewayChatClient()

	harness.Step(t, "devshardd public health is 200 via the router while recovery may be draining")
	versionHealth := env.eps.RouterHTTP + "/" + env.cfg.Versiond.VersionName + "/healthz"
	harness.WaitGETOK(t, client, versionHealth, 5*time.Minute,
		"devshardd public /healthz after warm-cutover boot", env.stack)

	harness.Step(t, "both versiond hosts report the child running with the booted sha")
	requireAllVersiondRunningSHA(t, env.stack, env.hosts, env.cfg.Versiond.VersionName, env.oldVersion.SHA256)

	chat := harness.PostGatewayChatCompletion(t, client, env.eps.GatewayHTTP, harness.TestenvAdminAPIKey,
		harness.ChatCompletionRequest{
			Model:     "test-model",
			MaxTokens: 32,
			Messages: []harness.ChatMessage{{
				Role:    "user",
				Content: "warm-cutover boot smoke",
			}},
		})
	harness.RequireMockOpenAIContent(t, chat.Choices[0].Message.Content)
}

func TestVersiondWarmCutoverOverlapWaitsThenServes(t *testing.T) {
	harness.SkipUnlessEnv(t, "TESTENV_CITEST")
	harness.RequireDocker(t)

	env := bootVersiondRollingStack(t, "citest-versiond-warm-cutover-overlap-*", true,
		func(stack *harness.Stack, _ *config.File) {
			harness.PatchComposeInsertEnvAfter(t, stack.ComposePath, "VERSIOND_POLL_INTERVAL",
				`VERSIOND_RECOVERY_TIMEOUT: "30s"`)
			harness.PatchComposeEnvKey(t, stack.ComposePath, "VERSIOND_NON_HA_VERSIONS", `""`)
		})
	client := harness.GatewayChatClient()
	t.Cleanup(func() {
		if t.Failed() {
			harness.DumpComposeLogs(t, env.stack, "versiond-0", "versiond-1", "versiond-router")
		}
	})

	targetHost := env.hosts[0]
	otherHost := env.hosts[1]
	harness.Step(t, "stopping %s so the sha flip overlaps only on %s", otherHost, targetHost)
	env.stack.StopService(t, otherHost)
	probeURL := harness.RouterSessionURL(env.eps.RouterHTTP,
		env.cfg.Versiond.VersionName, "warm-pin", "/healthz")
	pinned := harness.AssertEventually(t, 60*time.Second, 250*time.Millisecond, func() bool {
		upstream, err := harness.GetResponseHeader(client, probeURL, harness.StickyUpstreamHeader)
		return err == nil && harness.HostIDForUpstream(env.cfg, upstream) == targetHost
	})
	require.True(t, pinned, "router did not withdraw stopped host %s", otherHost)

	harness.Step(t, "publishing new archive sha through mock-dapi /versions")
	harness.PatchTestenvVersions(t, client, env.eps.MockDapiHTTP, []cosrv.Version{env.newVersion})

	versionName := env.cfg.Versiond.VersionName
	newSHA := env.newVersion.SHA256
	oldSHA := env.oldVersion.SHA256
	swapped := harness.AssertEventually(t, 3*time.Minute, 200*time.Millisecond, func() bool {
		entries, err := harness.TryVersiondHealth(env.stack, targetHost)
		if err != nil {
			return false
		}
		return harness.HasVersiondHealthEntry(entries, versionName, "running", newSHA)
	})
	require.True(t, swapped,
		"new sha %s never reached running on %s (warm wait may have aborted the swap); "+
			"see versiond-0 logs for \"warm cutover\" / \"warm-cutover wait timed out\"",
		newSHA, targetHost)

	harness.Step(t, "new traffic succeeds after the warm-cutover swap")
	after := harness.PostGatewayChatCompletion(t, client, env.eps.GatewayHTTP, harness.TestenvAdminAPIKey,
		harness.ChatCompletionRequest{
			Model:     "test-model",
			MaxTokens: 64,
			Messages: []harness.ChatMessage{{
				Role:    "user",
				Content: "warm-cutover after swap",
			}},
		})
	harness.RequireMockOpenAIContent(t, after.Choices[0].Message.Content)

	harness.Step(t, "old sha is fully retired (no lingering draining child)")
	requireNoOldDraining(t, env.stack, []string{targetHost}, versionName, oldSHA)
}
