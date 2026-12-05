package e2e

import (
	"context"
	"fmt"
	"net/http"
	"testing"
	"time"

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
//  2. Stop slot 1, send completions until one of its nonces is timed out while it is down, then start it again as a new container without a volume, so it comes back with an empty store and reopens the escrow from the chain.
//  3. Send one more completion, finalize the session and assert it finalizes with a signature quorum.
//
// It fails until a host pulls the diffs it is missing as soon as it meets the gap. The gateway pushes only what follows its cursor, the host answers that it cannot reconcile the gap below it, and no refusal vote is left on slot 1 whose recovery could carry the escrow's beginning, so slot 1 never signs and three slots cannot reach quorum without it.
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
	awaitTimedOutInference(t, client, env.escrowURL(), storageLossSlot, refusalTimeoutLandsWithin)

	env.hostControlURLs[storageLossSlot] = containerURL(ctx, t, env.startHost(ctx, t, storageLossSlot), "8080/tcp")
	continued := testutil.SendCompletionRaw(t, client, env.clientURL, "after storage loss", testutil.AdminAPIKey)
	testutil.RequireOpenAINonStreamingCompletion(t, continued)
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
