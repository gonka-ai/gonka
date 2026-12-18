package e2e

import (
	"testing"

	"devshard/e2e/testutil"
	"devshard/internal/e2econfig"

	"github.com/stretchr/testify/require"
)

// Test flow:
//  1. Start the three-host environment with every executor storing and signing its real answer but streaming a changed one.
//  2. Send one streaming completion.
//  3. Assert the client received the changed answer, so the swap reached the wire.
//  4. Keep sending streaming completions, whose diffs carry the queued Finish, until the gateway judges a stream.
//  5. Assert the gateway judged the swapped stream a mismatch against the signed Finish and bound none.
func TestE2E_ServedBindingCatchesAStreamTheExecutorDidNotSign(t *testing.T) {
	for _, header := range []bool{false, true} {
		t.Run(timeoutClockSubtest(header), func(t *testing.T) {
			runServedBindingCatchesAStreamTheExecutorDidNotSign(t, header)
		})
	}
}

func runServedBindingCatchesAStreamTheExecutorDidNotSign(t *testing.T, header bool) {
	env, client := startGatewayEnv(t, withHeightsyncTimeoutClock(e2eEnvOptions{hostEnv: map[string]string{
		e2econfig.StubInferenceTamperedStreamEnv: "true",
		"DEVSHARD_LOGPROBS_OPTIMIZATION_ENABLED": "true",
	}}, header))
	requireHostTimeoutClock(t, client, env, header)

	stream := testutil.SendStreamingCompletion(t, client, env.clientURL, "served binding against a swapped stream")
	testutil.DebugLogf(t, "client stream: %v", stream.Events)
	require.True(t, testutil.StreamCarries(stream, "tampered"), "the swapped answer never reached the client: %v", stream.Events)

	bindings := testutil.WaitServedBindingsWhileServing(t, client, env.clientURL, servedBindingWindow, func(bindings testutil.ServedBindings) bool {
		return bindings["mismatch"] >= 1
	})
	require.GreaterOrEqual(t, bindings["mismatch"], float64(1), "a stream the executor did not sign must be a mismatch: %v", bindings)
	require.Zero(t, bindings["bound"], "no swapped stream may bind: %v", bindings)
}
