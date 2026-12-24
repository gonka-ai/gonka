package loadtest

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"runtime/debug"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"devshard/types"

	"github.com/stretchr/testify/require"
)

// Test flow:
//  1. Select the resident escrow comparisons with no settlement transaction.
//  2. Require the selected results and explicit omissions, then remove the nonce limit evidence.
func TestResidentEscrowSubcheckSelection(t *testing.T) {
	input := passingInputs()
	input.Devshards = []GatewayDevshard{{ID: "11", Active: true, Resident: true, Nonce: 50}}
	input.SettleTxs = nil
	input.ChainMaxNonce = 1000
	input.Settings.Checks = []string{residentSettleCountCheck, residentMaxNonceCheck, residentRootCheck, residentForkCheck}
	for _, host := range input.Hosts {
		input.Metrics = append(input.Metrics, processSample(host.ID+"/devshardd", time.Minute, 1, 100, 1<<20), processSample(host.ID+"/devshardd", 2*time.Minute, 1, 100, 1<<20))
	}
	checks, report := evaluateInvariants(input)
	require.Len(t, checks, len(input.Settings.Checks))
	require.Empty(t, failedChecks(checks))
	for _, name := range input.Settings.Checks {
		require.Len(t, checksNamed(t, checks, name), 1)
	}
	scope := report.Tables["scope"].(map[string]any)
	for _, name := range []string{"escrow-accounting-reconciles.balance", "escrow-accounting-reconciles.settled_nonce", "escrow-accounting-reconciles.cost_matches_inferences", "honest-hosts-agree-on-state.settle_root_matches"} {
		require.Contains(t, scope["not_evaluated"], name)
	}
	input.ChainMaxNonce = 0
	checks, _ = evaluateInvariants(input)
	result := checksNamed(t, checks, residentMaxNonceCheck)
	require.Len(t, result, 1)
	require.False(t, result[0].Passed)
	require.Equal(t, statusNotJudged, result[0].Status)
	input.Metrics = nil
	checks, _ = evaluateInvariants(input)
	result = checksNamed(t, checks, residentForkCheck)
	require.False(t, result[0].Passed)
	require.Equal(t, statusNotJudged, result[0].Status)
}

// Test flow:
//  1. Check valid zero and upper-edge ratios against the two distinct allowed intervals.
//  2. Reject negative, NaN and out-of-range values and a misspelled subcheck selection.
func TestMoneyScenarioRatioBoundaries(t *testing.T) {
	scenario, err := LoadScenario("scenarios/dispute-honest-smoke.yaml")
	require.NoError(t, err)
	for _, example := range []struct {
		value          float64
		departureValid bool
		unmatchedValid bool
	}{
		{0, true, true},
		{0.5, true, true},
		{1, true, false},
		{-0.01, false, false},
		{1.01, false, false},
		{math.NaN(), false, false},
		{math.Inf(1), false, false},
	} {
		request := scenario.Workload.Request
		request.ClientLeaveRatio = example.value
		require.Equal(t, example.departureValid, request.validate(false) == nil, "client ratio %v", example.value)
		candidate := scenario
		candidate.Assertions.Invariants.MoneyUnmatched = example.value
		require.Equal(t, example.unmatchedValid, candidate.validateInvariants(candidate.Duration()) == nil, "ambiguity ratio %v", example.value)
	}
	scenario.Assertions.Invariants.Checks = []string{"escrow-accounting-reconciles.unknown"}
	require.ErrorContains(t, scenario.Validate(), "unknown assertions.invariants.checks entry")
}

// Test flow:
//  1. Bind a grouped-only event to a participant and require that participant to remain honest.
//  2. Add a real usage fault and require the same participant to be attributed to the fault window.
func TestMoneyGroupingDoesNotImplyFaultyHost(t *testing.T) {
	const participant = "participant-a"
	const host = "versiond-4"
	const node = "mock-openai-4"
	from := time.Unix(1_800_000_000, 0).UTC()
	to := from.Add(time.Minute)
	patch := map[string]any{"tokens_per_chunk": 32}
	input := InvariantInputs{Started: from, Workload: time.Minute, Hosts: []InvariantHost{{ID: host, Participant: participant}}, NodeHosts: map[string]string{node: host}, Events: []EventRecord{{ID: "grouped", Action: "ml_fault", Target: node, Params: map[string]any{"patch": patch}, StartedAt: &from, EndedAt: &to}}}
	grouped := newInvariantContext(input)
	require.True(t, grouped.honest[participant])
	require.Empty(t, grouped.windows)
	patch["overclaim_output_rate"] = 0.25
	faulted := newInvariantContext(input)
	require.False(t, faulted.honest[participant])
	require.Len(t, faulted.windows, 1)
	require.Equal(t, participant, faulted.windows[0].Participant)
}

// Test flow:
//  1. Read two valid empty-transaction SQL rows within the configured parser budget.
//  2. Reduce the row and byte budgets so either kind of truncation must return an error.
func TestMoneyDiffHistoryBudgetRejectsPartialEvidence(t *testing.T) {
	const rowCount = 2
	root := strings.Repeat("a", 64)
	rows := fmt.Sprintf("7\t1\t%s\t\n7\t2\t%s\t\n", root, root)
	journal, err := scanMoneyDiffsWithinLimits("postgres-a", strings.NewReader(rows), rowCount, len(rows))
	require.NoError(t, err)
	require.Len(t, journal.Roots["7"], rowCount)
	_, err = scanMoneyDiffsWithinLimits("postgres-a", strings.NewReader(rows), rowCount-1, len(rows))
	require.ErrorContains(t, err, "diff history exceeds collection limit")
	_, err = scanMoneyDiffsWithinLimits("postgres-a", strings.NewReader(rows), rowCount, len(rows)-1)
	require.ErrorContains(t, err, "diff history exceeds collection limit")
}

// Test flow:
//  1. Make both mock journal reads unavailable in a signed evidence fixture.
//  2. Require deterministic complete diagnostics and an unjudged monetary check.
func TestMoneyMissingJournalsAreReportedTogether(t *testing.T) {
	input := moneyFixture(t)
	input.MLExecutions.Nodes = nil
	input.MLExecutions.Errors = map[string]string{"ml-b": "connection refused", "ml-a": "missing snapshot"}
	checks, _ := evalPaidOutputWithinProduced(newInvariantContext(input))
	require.False(t, checks[0].Passed)
	require.Equal(t, statusNotJudged, checks[0].Status)
	require.Equal(t, "ml-a journal unavailable: missing snapshot; ml-b journal unavailable: connection refused", checks[0].Details)
}

// Test flow:
//  1. Select the money evaluators with no saved end-state evidence.
//  2. Require every selected evaluator to remain unjudged.
func TestMoneyChecksCannotPassWithoutEndEvidence(t *testing.T) {
	for _, evaluator := range invariantEvaluators {
		if !isMoneyCheck(evaluator.name) {
			continue
		}
		checks, _ := evaluator.fn(newInvariantContext(InvariantInputs{}))
		require.Len(t, checks, 1, evaluator.name)
		require.False(t, checks[0].Passed, evaluator.name)
		require.Equal(t, statusNotJudged, checks[0].Status, evaluator.name)
	}
}

// Test flow:
//  1. Load a wave and construct actual event records matching each configured patch.
//  2. Remove one configured event and change a target to require rejection of incomplete or contradictory evidence.
func TestMoneyEventEvidenceMatchesScenario(t *testing.T) {
	scenario, err := LoadScenario("scenarios/dispute-wave-smoke.yaml")
	require.NoError(t, err)
	var observed []EventRecord
	start := time.Unix(1_800_000_000, 0).UTC()
	for _, configured := range scenario.Workload.Events {
		from, err := time.ParseDuration(configured.At)
		require.NoError(t, err)
		to, err := time.ParseDuration(configured.Until)
		require.NoError(t, err)
		started, ended := start.Add(from), start.Add(to)
		observed = append(observed, EventRecord{ID: configured.ID, Action: configured.Action, Target: configured.Target, Params: configured.Params, StartedAt: &started, EndedAt: &ended})
	}
	require.NoError(t, moneyEventProof(scenario, observed))
	require.ErrorContains(t, moneyEventProof(scenario, observed[:1]), "no unique applied event")
	observed[1].Target = "mock-openai-5"
	require.ErrorContains(t, moneyEventProof(scenario, observed), "no unique applied event")
}

// Test flow:
//  1. Retain the complete honest and refunded evidence, then add a faulty execution with no Finish on a different node.
//  2. Require the unexpected fault to be detected even though it incurred no charge.
func TestMoneyFaultLeakageIncludesUnchargedExecutions(t *testing.T) {
	input := moneyFixture(t)
	journal := input.MLExecutions.Nodes["ml-a"]
	leaked := input.MLExecutions.Nodes["ml-b"].Records[0]
	leaked.RequestID = "uncommitted-fault"
	journal.Records = append(journal.Records, leaked)
	input.MLExecutions.Nodes["ml-a"] = journal
	checks, _ := evalDisputesChargeOnlyTheGuilty(newInvariantContext(input))
	require.False(t, checks[0].Passed)
	require.Contains(t, checks[0].Details, "uncommitted-fault output_overclaim outside configured ml-a window")
}

// Test flow:
//  1. Read the actual build-v7 recipe and resolve its manifest path with the build loader.
//  2. Require the version-specific artifact and validate the corresponding linker stamps.
func TestMoneyV7ManifestArtifactAndStamps(t *testing.T) {
	makefile, err := os.ReadFile("../Makefile")
	require.NoError(t, err)
	_, recipe, found := strings.Cut(string(makefile), "\nbuild-v7:")
	require.True(t, found)
	recipe, _, _ = strings.Cut(recipe, "\n\n")
	match := regexp.MustCompile("'devshardd: ([^']+)'").FindStringSubmatch(recipe)
	require.Len(t, match, 2)
	const versionedArtifact = "devshardd-v7"
	require.Equal(t, versionedArtifact, match[1])
	require.Contains(t, recipe, "cp ../../build/devshardd ../../build/"+versionedArtifact)
	manifest := filepath.Join(t.TempDir(), "v7.yaml")
	const binaryVersion = "0.2.18-v7-loadtest"
	content := fmt.Sprintf("name: v7\nprotocol: v7\nbinary_version: %s\ndevshardd: %s\nimages: {versiond: test, versiond_router: test, gateway: test}\n", binaryVersion, match[1])
	require.NoError(t, os.WriteFile(manifest, []byte(content), 0o600))
	build, err := LoadBuild(manifest)
	require.NoError(t, err)
	require.Equal(t, filepath.Join(filepath.Dir(manifest), versionedArtifact), build.Devshardd)
	validFlags := "-X main.Version=v7 -X main.BinaryVersion=" + binaryVersion + " -X devshard/types.buildStateRootProtocolVersion=v7"
	require.NoError(t, checkMoneyBuildStamps(build, []debug.BuildSetting{{Key: "-ldflags", Value: validFlags}}))
	for _, flags := range []string{"", strings.Replace(validFlags, "main.Version=v7", "main.Version=v2", 1), strings.Replace(validFlags, "buildStateRootProtocolVersion=v7", "buildStateRootProtocolVersion=v2", 1), strings.Replace(validFlags, binaryVersion, "dev-log", 1)} {
		require.Error(t, checkMoneyBuildStamps(build, []debug.BuildSetting{{Key: "-ldflags", Value: flags}}))
	}
}

// Test flow:
//  1. Return a resident escrow with an open Finished dispute from the real debug response reducer.
//  2. Supply closure at the next observation and require the wait to end after one poll.
//  3. Keep the dispute open through the observation budget and require bounded completion.
func TestMoneyDisputeDrainWaitsForOpenFinishedRecord(t *testing.T) {
	for _, closes := range []bool{true, false} {
		t.Run(fmt.Sprint(closes), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				const escrowID = "7"
				const observationBudget = 25 * time.Second
				previous := http.DefaultTransport
				t.Cleanup(func() { http.DefaultTransport = previous })
				observations := 0
				http.DefaultTransport = moneyFixtureTransport(func(request *http.Request) (*http.Response, error) {
					var payload any
					switch request.URL.Path {
					case "/v1/admin/devshards":
						payload = map[string]any{"devshards": []map[string]any{{"id": escrowID, "active": true, "runtime": map[string]any{"nonce": 9}}}}
					case "/devshard/7/v1/debug/state":
						payload = moneyEscrow{ID: escrowID, Nonce: 9}
					case "/devshard/7/v1/debug/inferences":
						observations++
						record := types.InferenceRecord{Status: types.StatusFinished, UsageChallenged: true}
						if closes && observations >= 2 {
							record.Status = types.StatusInvalidated
							record.UsageChallengeClosure = types.UsageChallengeClosure_USAGE_CHALLENGE_CLOSURE_CPU
						}
						payload = map[string]any{"escrow_id": escrowID, "inferences": []moneyGatewayInference{{Nonce: 3, Record: record}}}
					default:
						return nil, fmt.Errorf("unexpected debug request %s", request.URL.Path)
					}
					wire, err := json.Marshal(payload)
					if err != nil {
						return nil, err
					}
					return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(string(wire)))}, nil
				})
				run := invariantRun{scenario: Scenario{DrainTimeout: observationBudget.String()}, gatewayURL: "http://fixture.invalid"}
				started := time.Now()
				run.observeDisputeDrain(context.Background())
				if closes {
					require.Equal(t, 2, observations)
					require.Equal(t, disputeObservationEvery, time.Since(started))
				} else {
					require.Equal(t, 3, observations)
					require.Equal(t, observationBudget, time.Since(started))
				}
			})
		})
	}
}
