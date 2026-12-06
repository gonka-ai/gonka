package e2e

import (
	"context"
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"devshard/e2e/testutil"
)

const (
	storageLossSlot            = 1
	storageLossMaxCompletions  = 3 * e2eHostCount
	storageLossWhileDown       = 3
	finishedInferenceStatus    = "finished"
	storageLossScenarioTimeout = 5 * time.Minute
)

// Test flow:
//  1. Start the three-host environment on the short-deadline chain config and send completions until slot 1 has finished an inference, so its store holds the escrow's diffs and the gateway's catch-up cursor for it is past nonce 1.
//  2. Stop slot 1 and send completions. Wait until every inference slot 1 executed has finished or timed out. Those votes run while the container is stopped: a vote after the empty restart reads tip 0, and the verifier sends the journal from nonce 1.
//  3. Start slot 1 again as a new container without a volume, so it comes back with an empty store. Send no completion after that. A new nonce can be dispatched to slot 1, and its refusal vote would teach the empty store the same way.
//  4. Finalize the session and assert a signature quorum.
//
// It fails until a host pulls the diffs it is missing as soon as it meets the gap. The gateway pushes only what follows its cursor, the host answers that it cannot reconcile the gap below it, and slot 1 never signs, so three slots cannot reach quorum without it. Gossip recovery fetches that gap only on its 60s tick, after finalize has already returned.
func TestE2E_AHostThatLostItsStorageIsTaughtTheEscrowAgain(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), storageLossScenarioTimeout)
	t.Cleanup(cancel)
	env, client := startGatewayEnv(t, timeoutProtocolEnvOptions())

	sendUntilSlotFinishedAnInference(t, client, env, storageLossSlot)
	env.stopHost(ctx, t, storageLossSlot)
	for request := range storageLossWhileDown {
		response := testutil.SendCompletionRaw(t, client, env.clientURL, fmt.Sprintf("while slot %d is down %d", storageLossSlot, request), testutil.AdminAPIKey)
		testutil.RequireOpenAINonStreamingCompletion(t, response)
	}
	awaitSlotDownVotesFinished(t, client, env.escrowURL(), storageLossSlot, executionTimeoutLandsWithin)

	env.hostControlURLs[storageLossSlot] = containerURL(ctx, t, env.startHost(ctx, t, storageLossSlot), "8080/tcp")
	testutil.FinalizeSession(t, client, env.escrowURL())
	testutil.RequireFinalized(t, client, env.escrowURL())
}

// sendUntilSlotFinishedAnInference sends completions until slot has executed one to its finish, which it can only do holding every diff before that nonce.
func sendUntilSlotFinishedAnInference(t *testing.T, client *http.Client, env *e2eEnv, slot uint64) {
	t.Helper()
	for request := range storageLossMaxCompletions {
		response := testutil.SendCompletionRaw(t, client, env.clientURL, fmt.Sprintf("before storage loss %d", request), testutil.AdminAPIKey)
		testutil.RequireOpenAINonStreamingCompletion(t, response)
		if slotFinishedAnInference(t, client, env.escrowURL(), slot) {
			return
		}
	}
	t.Fatalf("slot %d finished no inference in %d completions", slot, storageLossMaxCompletions)
}

func slotFinishedAnInference(t *testing.T, client *http.Client, escrowURL string, slot uint64) bool {
	t.Helper()
	inferences, _ := testutil.GetJSON(t, client, escrowURL+testutil.DebugInferencesRoute)["inferences"].([]any)
	for _, entry := range inferences {
		inference, ok := entry.(map[string]any)
		if !ok || inference["status"] != finishedInferenceStatus {
			continue
		}
		if record, ok := inference["record"].(map[string]any); ok && testutil.NumericField(t, record, "executor_slot") == slot {
			return true
		}
	}
	return false
}

// awaitSlotDownVotesFinished waits until slot has a timed-out inference and none of its inferences are still open.
func awaitSlotDownVotesFinished(t *testing.T, client *http.Client, escrowURL string, slot uint64, within time.Duration) {
	t.Helper()
	settled := assert.Eventually(t, func() bool {
		return slotDownVotesFinished(t, client, escrowURL, slot)
	}, within, time.Second, "slot %d votes should finish while the host is down", slot)
	require.True(t, settled, "slot %d votes should finish while the host is down: %v", slot,
		testutil.GetJSON(t, client, escrowURL+testutil.DebugInferencesRoute))
}

func slotDownVotesFinished(t *testing.T, client *http.Client, escrowURL string, slot uint64) bool {
	t.Helper()
	inferences, _ := testutil.GetJSON(t, client, escrowURL+testutil.DebugInferencesRoute)["inferences"].([]any)
	timedOut := false
	for _, entry := range inferences {
		inference, ok := entry.(map[string]any)
		if !ok {
			continue
		}
		record, ok := inference["record"].(map[string]any)
		if !ok || testutil.NumericField(t, record, "executor_slot") != slot {
			continue
		}
		switch inference["status"] {
		case finishedInferenceStatus:
		case testutil.InferenceStatusTimedOut:
			timedOut = true
		default:
			return false
		}
	}
	return timedOut
}
