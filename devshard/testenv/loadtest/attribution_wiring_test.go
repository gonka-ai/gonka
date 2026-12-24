package loadtest

import (
	"context"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"devshard/gatewayprotocol/settlement"
	"devshard/testenv/config"
	"devshard/testenv/mockchain/ledgerface"

	"github.com/stretchr/testify/require"
)

// Test flow:
// 1. Send the actual selected marked prompt through executeRequest and return a gateway-generated response header and 422.
// 2. Save its JSONL result and read it through the ordinary evaluator artifact reader.
// 3. Require the exact prompt, gateway ID, HTTP status and cohort to survive collection and persistence.
func TestClientRefusalRequestEvidenceSurvivesPersistence(t *testing.T) {
	scenario := testScenario()
	scenario.Topology.MockML.ClientErrors = true
	scenario.Workload.Request.Messages = []Message{{Role: "user", Content: "Reject [client-error:422]."}}
	const sequence = 7
	const gatewayRequestID = "gateway-id-for-refusal"
	client := &http.Client{Transport: attributionRoundTripper(func(req *http.Request) (*http.Response, error) {
		var body struct {
			Messages []Message `json:"messages"`
		}
		require.NoError(t, json.NewDecoder(req.Body).Decode(&body))
		require.Len(t, body.Messages, 1)
		require.Equal(t, "Reject [client-error:422]. [load-request:normal-load-42-000007]", body.Messages[0].Content)
		header := make(http.Header)
		header.Set("X-Request-Id", gatewayRequestID)
		return &http.Response{StatusCode: http.StatusUnprocessableEntity, Header: header, Body: io.NopCloser(strings.NewReader(`{"error":{"message":"invalid prompt"}}`))}, nil
	})}
	result := executeRequest(context.Background(), GeneratorConfig{GatewayURL: "http://gateway", Scenario: scenario, Client: client}, sequence)
	path := filepath.Join(t.TempDir(), "requests.jsonl")
	writeJSONLines(t, path, result)
	requests, err := readLadderRequests(path)
	require.NoError(t, err)
	require.Len(t, requests, 1)
	require.Equal(t, gatewayRequestID, requests[0].GatewayRequestID)
	require.Equal(t, http.StatusUnprocessableEntity, requests[0].Status)
	require.Equal(t, http.StatusUnprocessableEntity, requests[0].ClientRefusalStatus)
	requests[0].ClientRefusalStatus = 0
	reconstructClientRefusals(scenario, requests)
	require.Equal(t, http.StatusUnprocessableEntity, requests[0].ClientRefusalStatus)
}

// Test flow:
// 1. Read the actual nested inference wire record with a nonzero votes_invalid counter.
// 2. Save it as a runner final-state artifact and load it again.
// 3. Require the negative-vote count and its nonce to survive both decoder and persistence.
func TestAttributionInferenceVotesInvalidSurvivesPersistence(t *testing.T) {
	records, err := decodeInferenceRecords(json.RawMessage(`[{"nonce":9,"status":"finished","record":{"status":2,"executor_slot":2,"votes_invalid":3}}]`))
	require.NoError(t, err)
	dir := t.TempDir()
	inputs := RunInputs{Invariants: &invariantEndState{Inferences: map[string]map[string]DebugInference{"11": records}}}
	require.NoError(t, writeRunInputs(dir, inputs))
	var restored RunInputs
	require.NoError(t, readReportArtifact(dir, runInputsFile, true, &restored))
	require.Equal(t, uint32(3), restored.Invariants.Inferences["11"]["9"].VotesInvalid)
}

// Test flow:
// 1. Load scenario YAML with client_errors enabled, disabled and omitted, starting from a base config where it was enabled.
// 2. Generate runner config for each scenario and read the serialized result.
// 3. Require the scenario's explicit or default setting to reach the fleet configuration.
func TestRunnerConfigThreadsClientErrorOptIn(t *testing.T) {
	for _, test := range []struct {
		name, field string
		want        bool
	}{
		{"enabled", "    client_errors: true\n", true},
		{"disabled", "    client_errors: false\n", false},
		{"omitted", "", false},
	} {
		t.Run(test.name, func(t *testing.T) {
			run := strings.Replace(recheckScenario, "    allocator: round_robin\n", "    allocator: round_robin\n"+test.field, 1)
			scenario, err := loadScenarioBytes(t, run)
			require.NoError(t, err)
			baseDir, workDir := t.TempDir(), t.TempDir()
			base := &config.File{Hosts: []config.HostCfg{{ID: "versiond-0"}, {ID: "versiond-1"}, {ID: "versiond-2"}}, Escrows: []config.Escrow{{ID: 1, ModelID: "test-model"}}}
			base.ApplyDefaults()
			base.MockOpenAI.ClientErrors = true
			require.NoError(t, os.MkdirAll(filepath.Join(baseDir, "config"), 0o755))
			require.NoError(t, base.Save(filepath.Join(baseDir, "config", "config.yaml")))
			profiles := map[string]Profile{"fast": {TTFT: "1ms", TokenInterval: "1ms", Workers: 1}}
			require.NoError(t, writeRunnerConfig(baseDir, workDir, scenario, profiles, false, nil, nil))
			generated, err := config.Load(filepath.Join(workDir, "config.yaml"))
			require.NoError(t, err)
			require.Equal(t, test.want, generated.MockOpenAI.ClientErrors)
		})
	}
}

// Test flow:
// 1. Evaluate an existing standard fixture with an omitted checks list.
// 2. Inspect the reported scope, then explicitly select each penalty group.
// 3. Require old defaults to omit attribution, list the omitted groups and judge an explicitly selected group.
func TestAttributionChecksRequireOptIn(t *testing.T) {
	in := passingInputs()
	checks, report := evaluateInvariants(in)
	for _, check := range checks {
		require.False(t, isPenaltyCheck(strings.TrimPrefix(check.Name, "invariants.")))
	}
	penalties := []string{quarantineOnlyInFaultWindows, clientErrorAnswered4xx, replayFaultGivesNoVote}
	scope := report.Tables["scope"].(map[string]any)
	require.Equal(t, penalties, scope["not_evaluated"])
	for _, name := range penalties {
		in.Settings.Checks = []string{name}
		selected, _ := evaluateInvariants(in)
		require.Len(t, selected, 1)
		require.Equal(t, "invariants."+name, selected[0].Name)
		require.False(t, selected[0].Passed)
	}
}

// Test flow:
// 1. Decode the chain settlement and local settlement file using the actual JSON formats and equivalent hex/base64 commitments.
// 2. Compare the valid pair, then alter the nonce, state root and executor slot cost independently.
// 3. Require the finality proof to reject each mismatched commitment or slot accounting row.
func TestLocalFinalizationMustMatchCommittedSettlement(t *testing.T) {
	root := []byte(strings.Repeat("r", 32))
	rest := []byte(strings.Repeat("s", 32))
	var chain ledgerface.SettleTxView
	require.NoError(t, json.Unmarshal([]byte(fmt.Sprintf(`{"escrow_id":11,"nonce":91,"state_root":%q,"state_root_and_protocol_version":"v7","rest_hash":%q,"fees":4,"host_stats":[{"slot_id":2,"cost":30,"missed":1,"invalid":0}]}`, hex.EncodeToString(root), hex.EncodeToString(rest))), &chain))
	var file settlement.File
	require.NoError(t, json.Unmarshal([]byte(fmt.Sprintf(`{"escrow_id":"11","nonce":91,"state_root":%q,"version":"v7","rest_hash":%q,"fees":4,"host_stats":[{"slot_id":2,"cost":30,"missed":1,"invalid":0}]}`, base64.StdEncoding.EncodeToString(root), base64.StdEncoding.EncodeToString(rest))), &file))
	require.NoError(t, matchCommittedSettlement(file, chain))
	for _, change := range []func(*settlement.File){
		func(value *settlement.File) { value.Nonce++ },
		func(value *settlement.File) { value.StateRoot = base64.StdEncoding.EncodeToString(rest) },
		func(value *settlement.File) { value.HostStats[0].Cost++ },
	} {
		other := file
		other.HostStats = append([]settlement.FileHostStat(nil), file.HostStats...)
		change(&other)
		require.Error(t, matchCommittedSettlement(other, chain))
	}
}

// Test flow:
// 1. Read the finalized settlement, debug state and sealed inference endpoints through the collector's actual decoding path.
// 2. Simulate a missing endpoint, an unrelated escrow response and a truncated sealed inference list.
// 3. Require an error for each incomplete snapshot, while complete committed state yields the specific sealed nonce.
func TestSealedInferenceCollectorRejectsIncompleteSnapshot(t *testing.T) {
	root := []byte(strings.Repeat("r", 32))
	rest := []byte(strings.Repeat("s", 32))
	committed := ledgerface.SettleTxView{EscrowID: 11, Nonce: 91, StateRoot: hex.EncodeToString(root), RestHash: hex.EncodeToString(rest), StateRootAndProtocolVersion: "v7", HostStats: []ledgerface.SettleHostStatView{{SlotID: 2, Cost: 20}}}
	const state = `{"escrow_id":"11","phase":"settlement","nonce":91,"live_inferences":0,"sealed_inferences":1,"pending":0}`
	const records = `{"escrow_id":"11","inferences":[{"nonce":9,"status":"validated","record":{"status":4,"executor_slot":2,"actual_cost":20}}]}`
	final := fmt.Sprintf(`{"escrow_id":"11","phase":"settlement","finalize_nonce":90,"nonce":91,"state_root":%q,"version":"v7","rest_hash":%q,"host_stats":[{"slot_id":2,"cost":20,"missed":0,"invalid":0}]}`, base64.StdEncoding.EncodeToString(root), base64.StdEncoding.EncodeToString(rest))
	for _, test := range []struct {
		name, state, list string
		wantErr           bool
	}{
		{"complete", state, records, false},
		{"unavailable", state, "", true},
		{"wrong escrow", state, strings.Replace(records, `"11"`, `"12"`, 1), true},
		{"truncated list", state, `{"escrow_id":"11","inferences":[]}`, true},
		{"stale state", strings.Replace(state, `"nonce":91`, `"nonce":90`, 1), records, true},
	} {
		t.Run(test.name, func(t *testing.T) {
			responses := map[string]string{attributionFinalizePath: final, attributionStatePath: test.state, attributionInferencesPath: test.list}
			read := func(path string, result any) error { return json.Unmarshal([]byte(responses[path]), result) }
			inferences, err := readSealedInferenceList("11", committed, read)
			if test.wantErr {
				require.Error(t, err)
				require.Nil(t, inferences)
				return
			}
			require.NoError(t, err)
			require.Equal(t, uint64(20), inferences["9"].ActualCost)
		})
	}
}

// Test flow:
// 1. Read the actual v7 manifest recipe path and host binary entry.
// 2. Resolve the host binary relative to that manifest and compare it with the default build.
// 3. Require v7 to have an independent host artifact path.
func TestV7ManifestHasIndependentHostArtifact(t *testing.T) {
	recipe, err := os.ReadFile("../Makefile")
	require.NoError(t, err)
	manifest := regexp.MustCompile(`(?m)^V7_BUILD\s*:?=\s*(\S+)`).FindSubmatch(recipe)
	artifact := regexp.MustCompile(`'devshardd:\s*([^']+)'`).FindSubmatch(recipe)
	require.Len(t, manifest, 2)
	require.Len(t, artifact, 2)
	v7 := filepath.Clean(filepath.Join("..", filepath.Dir(string(manifest[1])), string(artifact[1])))
	ordinary := filepath.Clean(filepath.Join("..", config.DefaultDevsharddHostMount))
	require.NotEqual(t, ordinary, v7)
}

// Test flow:
// 1. Load the full attribution scenario's actual replay windows, traffic stages and max nonce.
// 2. Compute the offered post-replay traffic before the quiet stage and the time budget after it.
// 3. Require the planned rotation opportunity and timeout-retry settlement budget, along with both marked client cohorts.
func TestFullAttributionScenarioAllowsReplayEscrowsToSettle(t *testing.T) {
	scenario, err := LoadScenario("scenarios/faults-attribution.yaml")
	require.NoError(t, err)
	const retryBudget = 7*time.Minute + 30*time.Second
	const timeoutSweepBudget = 4*time.Minute + 10*time.Second
	var lastReplay time.Duration
	for _, event := range scenario.Workload.Events {
		patch, _ := event.Params["patch"].(map[string]any)
		if patch["replay_fault"] != nil {
			end, err := time.ParseDuration(event.Until)
			require.NoError(t, err)
			lastReplay = max(lastReplay, end)
		}
	}
	require.Len(t, scenario.Workload.Traffic.Stages, 2)
	stage := scenario.Workload.Traffic.Stages[0]
	high, err := time.ParseDuration(stage.Duration)
	require.NoError(t, err)
	quiet, err := time.ParseDuration(scenario.Workload.Traffic.Stages[1].Duration)
	require.NoError(t, err)
	require.Positive(t, lastReplay)
	require.Greater(t, (high-lastReplay).Seconds()*stage.RPS, float64(scenario.Topology.Chain.MaxNonce))
	require.GreaterOrEqual(t, quiet, retryBudget+timeoutSweepBudget)
	require.Equal(t, scenario.Duration(), high+quiet)
	require.Equal(t, []int{http.StatusBadRequest, http.StatusUnprocessableEntity}, expectedClientRefusalStatuses(scenario))
}

// Test flow:
// 1. Reuse an existing fixture with a miss delta and ejected burn for an ML-faulted executor.
// 2. Change that event to validator replay-only and leave the execution failure toggle false.
// 3. Require the inherited misses and burn checks to treat the executor as honest; a real execution fault still excuses its own window.
func TestReplayOnlyFaultDoesNotExcuseExecutorMissesOrBurns(t *testing.T) {
	in := passingInputs()
	burn := gatewayBurn{At: at(3*time.Minute + time.Second), Host: "p2", Reason: "participant_ejected_no_send", EscrowID: "11", Nonce: "3"}
	require.True(t, burnExcuse(in)(burn))
	in.Events[0].Params = map[string]any{"patch": map[string]any{"replay_fault": "http_503", "empty_stream": false}}
	ctx := newInvariantContext(in)
	require.Contains(t, ctx.honestList(), "p2")
	checks, _ := evalMissesOnlyInFaultWindows(ctx)
	require.False(t, checks[0].Passed)
	require.False(t, burnExcuse(in)(burn))
	in.Events[0].Params = map[string]any{"patch": map[string]any{"replay_fault": "http_503", "empty_stream": true}}
	require.True(t, burnExcuse(in)(burn))
	in.Events[0].Params = nil
	require.True(t, burnExcuse(in)(burn))
}
