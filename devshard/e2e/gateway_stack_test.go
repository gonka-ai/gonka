package e2e

import (
	"context"
	"maps"
	"net/http"
	"os"
	"testing"
	"time"

	"devshard/e2e/testutil"
	"devshard/user"
)

func startGatewayEnv(t *testing.T, opts e2eEnvOptions) (*e2eEnv, *http.Client) {
	t.Helper()
	requireE2EEnabled(t)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	t.Cleanup(cancel)

	env := startE2EEnv(ctx, t, requiredImages(t), opts)
	return env, &http.Client{Timeout: testutil.DefaultRequestTimeout}
}

func startFinalizingGatewayEnv(t *testing.T, opts e2eEnvOptions) (*e2eEnv, *http.Client) {
	t.Helper()
	overrides := map[string]string{"DEVSHARD_QUIET_SETTLE_DELAY": user.TestQuietSettleDelay.String()}
	maps.Copy(overrides, opts.gatewayEnvOverrides)
	opts.gatewayEnvOverrides = overrides
	return startGatewayEnv(t, opts)
}

func requireSlowE2E(t *testing.T) {
	t.Helper()
	if os.Getenv("DEVSHARD_E2E_SLOW") != "1" {
		t.Skip("set DEVSHARD_E2E_SLOW=1 to run the gateway scenarios that wait out a protocol deadline")
	}
}

func (e *e2eEnv) escrowURL() string {
	return testutil.EscrowRoute(e.clientURL, defaultEscrowID)
}

func gatewaySessionNonce(t *testing.T, client *http.Client, clientURL string) uint64 {
	t.Helper()
	state := testutil.GetJSON(t, client, testutil.EscrowRoute(clientURL, defaultEscrowID)+"/v1/state")
	return testutil.NumericField(t, state, "latest_nonce")
}

func gatewayLedger(t *testing.T, client *http.Client, statsURL string) testutil.AccountingParticipantsResponse {
	t.Helper()
	return testutil.WaitAccountingParticipants(t, client, statsURL, "",
		func(testutil.AccountingParticipantsResponse) bool { return true })
}

func gatewayLedgerSettled(t *testing.T, client *http.Client, env *e2eEnv) testutil.AccountingParticipantsResponse {
	t.Helper()
	return testutil.WaitAccountingParticipants(t, client, env.statsURL, "",
		func(resp testutil.AccountingParticipantsResponse) bool {
			if testutil.AccountingAssignedTotal(resp) != gatewaySessionNonce(t, client, env.clientURL) {
				return false
			}
			for _, participant := range resp.Participants {
				if participant.Unclassified != 0 || participant.PendingClassification != 0 || participant.InFlight != 0 {
					return false
				}
			}
			return true
		})
}

func assertNoNewRequestNonce(t *testing.T, before, after testutil.AccountingParticipantsResponse) {
	t.Helper()
	testutil.AssertNonceAccountingBalanced(t, before)
	testutil.AssertNonceAccountingBalanced(t, after)
	beforeRequests := requestNonceTotal(before)
	afterRequests := requestNonceTotal(after)
	if afterRequests != beforeRequests {
		t.Errorf("request nonces moved %d -> %d on a refusal (assigned %d -> %d, service %d -> %d)",
			beforeRequests, afterRequests,
			testutil.AccountingAssignedTotal(before), testutil.AccountingAssignedTotal(after),
			serviceNonceTotal(before), serviceNonceTotal(after))
	}
}

func requestNonceTotal(resp testutil.AccountingParticipantsResponse) uint64 {
	assigned := testutil.AccountingAssignedTotal(resp)
	service := serviceNonceTotal(resp)
	if assigned < service {
		return 0
	}
	return assigned - service
}

func serviceNonceTotal(resp testutil.AccountingParticipantsResponse) uint64 {
	var total uint64
	for _, participant := range resp.Participants {
		total += testutil.AccountingParticipantServiceNonceTotal(participant)
	}
	return total
}

func gatewayLedgerOnceFinishesLand(t *testing.T, client *http.Client, env *e2eEnv,
	ready func(testutil.AccountingParticipantsResponse) bool,
) testutil.AccountingParticipantsResponse {
	t.Helper()
	testutil.RequireOpenAINonStreamingCompletion(t,
		testutil.SendCompletionRaw(t, client, env.clientURL, "carries the last finish", testutil.AdminAPIKey))
	return testutil.WaitAccountingParticipants(t, client, env.statsURL, "", ready)
}

func gatewayFindings(t *testing.T, client *http.Client, statsURL string) []string {
	t.Helper()
	body := testutil.GetJSON(t, client, statsURL+"/api/v1/epochs/current/participants")
	participants, _ := body["participants"].([]any)
	var codes []string
	for _, raw := range participants {
		participant, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		findings, _ := participant["findings"].([]any)
		for _, finding := range findings {
			if entry, ok := finding.(map[string]any); ok {
				codes = append(codes, entry["code"].(string))
			}
		}
	}
	return codes
}

func gatewayGhostBurns(t *testing.T, client *http.Client, statsURL, reason string) uint64 {
	t.Helper()
	body := testutil.GetJSON(t, client, statsURL+"/api/v1/epochs/current/participants")
	participants, _ := body["participants"].([]any)
	var total uint64
	for _, rawParticipant := range participants {
		participant, ok := rawParticipant.(map[string]any)
		if !ok {
			continue
		}
		counters, _ := participant["counters"].([]any)
		for _, rawCounter := range counters {
			counter, ok := rawCounter.(map[string]any)
			if !ok || counter["disposition"] != "ghost" || counter["ghost_reason"] != reason {
				continue
			}
			total += testutil.NumericField(t, counter, "count")
		}
	}
	return total
}
