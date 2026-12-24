package loadtest

import (
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"devshard/testenv/mockchain/ledgerface"
	"devshard/testenv/mockopenai"

	"github.com/stretchr/testify/require"
)

const penaltyLog = `gateway-1 | {"time":"2026-10-19T14:00:00Z","msg":"gateway started"}
gateway-1 | {"time":"2026-10-19T14:00:10Z","msg":"nonce committed","request":"gw-client","escrow":"11","nonce":7,"host":"00000002","slot":2,"role":"primary"}
gateway-1 | {"time":"2026-10-19T14:00:11Z","msg":"attempt finished","request":"gw-client","escrow":"11","nonce":7,"host":"00000002","terminal":"error_stream","nonce_finished":true}
gateway-1 | {"time":"2026-10-19T14:00:11Z","msg":"nonce committed","request":"gw-client","escrow":"11","nonce":8,"host":"00000003","slot":3,"role":"speculative"}
gateway-1 | {"time":"2026-10-19T14:00:12Z","msg":"attempt finished","request":"gw-client","escrow":"11","nonce":8,"host":"00000003","terminal":"error_stream","nonce_finished":true}
gateway-1 | {"time":"2026-10-19T14:00:13Z","msg":"nonce committed","request":"gw-replay","escrow":"11","nonce":9,"host":"00000002","slot":2,"role":"primary"}
gateway-1 | {"time":"2026-10-19T14:00:15Z","msg":"attempt finished","request":"gw-replay","escrow":"11","nonce":9,"host":"00000002","terminal":"won","nonce_finished":true}
gateway-1 | {"time":"2026-10-19T14:00:27.1Z","msg":"nonce committed","request":"gw-empty","escrow":"11","nonce":42,"host":"00000002","slot":2,"role":"primary"}
gateway-1 | {"time":"2026-10-19T14:00:27.9Z","msg":"attempt finished","request":"gw-empty","escrow":"11","nonce":42,"host":"00000002","terminal":"error_stream","nonce_finished":true}
gateway-1 | {"time":"2026-10-19T14:00:28Z","msg":"host denied the crown","host":"00000002","model":"model-a","strikes":3}
gateway-1 | {"time":"2026-10-19T14:00:30Z","msg":"host withheld from routing","host":"00000002","model":"model-a","reason":"consecutive_failures"}
gateway-1 | {"time":"2026-10-19T14:00:30Z","msg":"host cut off after transport faults","host":"00000002","model":"model-a","reason":"consecutive_transport_faults"}
gateway-1 | {"time":"2026-10-19T14:00:31Z","msg":"host blocked for state divergence","host":"00000002","request":"other","escrow":"11","nonce":45}
gateway-1 | {"time":"2026-10-19T14:00:38Z","msg":"nonce burned for nobody","escrow":"11","nonce":51,"host":"00000003","reason":"participant_catching_up_no_send"}
gateway-1 | {"time":"2026-10-19T14:00:40Z","msg":"nonce burned for nobody","escrow":"11","nonce":52,"host":"00000003","reason":"poc_unavailable_host"}
mock-openai-2-1 | {"msg":"mock ML attribution fault","time":"2026-10-19T14:00:11Z","started_at":"2026-10-19T14:00:10.1Z","load_request":"faults-attribution-1515-000001","seed":7,"request_id":"gw-client","kind":"client","status":422}
mock-openai-3-1 | {"msg":"mock ML attribution fault","time":"2026-10-19T14:00:12Z","started_at":"2026-10-19T14:00:11.1Z","load_request":"faults-attribution-1515-000001","seed":8,"request_id":"gw-client","kind":"client","status":422}
mock-openai-3-1 | {"msg":"mock ML attribution fault","time":"2026-10-19T14:00:25Z","started_at":"2026-10-19T14:00:23Z","load_request":"faults-attribution-1515-000002","seed":9,"kind":"replay","mode":"%s"%s}
mock-openai-2-1 | {"msg":"mock ML attribution fault","time":"2026-10-19T14:00:27.8Z","started_at":"2026-10-19T14:00:27.2Z","load_request":"faults-attribution-1515-000003","seed":42,"request_id":"gw-empty","kind":"empty_execution","status":200}
`

func penaltyFixture(t *testing.T, mode, status string) InvariantInputs {
	t.Helper()
	parseTime := func(s string) time.Time {
		at, err := time.Parse(time.RFC3339, "2026-10-19T14:00:"+s+"Z")
		require.NoError(t, err)
		return at
	}
	dir := t.TempDir()
	path := filepath.Join(dir, "compose.log")
	require.NoError(t, os.WriteFile(path, []byte(fmt.Sprintf(penaltyLog, mode, status)), 0o644))
	nodes := map[string]string{"mock-openai-2": "versiond-2", "mock-openai-3": "versiond-3"}
	evidence := &attributionEvidence{}
	require.NoError(t, evidence.readCompose(path, nodes))
	records, err := decodeInferenceRecords(json.RawMessage(`[
		{"nonce":7,"status":"finished","record":{"status":2,"executor_slot":2,"model":"model-a","actual_cost":10,"reserved_cost":30}},
		{"nonce":8,"status":"finished","record":{"status":2,"executor_slot":3,"model":"model-a","actual_cost":11,"reserved_cost":30}},
		{"nonce":9,"status":"validated","record":{"status":4,"executor_slot":2,"model":"model-a","actual_cost":20,"reserved_cost":40}},
		{"nonce":42,"status":"finished","record":{"status":2,"executor_slot":2,"model":"model-a","actual_cost":0,"reserved_cost":20}}
	]`))
	require.NoError(t, err)
	var in InvariantInputs
	require.NoError(t, json.Unmarshal([]byte(`{"SettleTxs":[{"hash":"ABC","seq":5,"type":"settle","settle":
		{"escrow_id":11,"nonce":91,"host_stats":[{"slot_id":2,"cost":30},{"slot_id":3,"cost":11}]}}],
		"Escrows":[{"id":11,"settled":true,"model_id":"model-a"}]}`), &in))
	require.NoError(t, json.Unmarshal([]byte(fmt.Sprintf(`[
		{"id":"empty-execution","action":"ml_fault","target":"mock-openai-2","started_at":"2026-10-19T14:00:27Z","ended_at":"2026-10-19T14:00:29Z","error":"","params":{"patch":{"empty_execution_stream":true}}},
		{"id":"replay-error","action":"ml_fault","target":"mock-openai-3","started_at":"2026-10-19T14:00:21Z","ended_at":"2026-10-19T14:00:24Z","error":"","params":{"patch":{"replay_fault":"%s"}}}
	]`, mode)), &in.Events))
	writeJSONLines(t, filepath.Join(dir, "requests.jsonl"),
		json.RawMessage(`{"request_id":"faults-attribution-1515-000001","gateway_request_id":"gw-client","model":"model-a","status":422,"started_at":"2026-10-19T14:00:09Z","outcome":"error","error_category":"http_422","duration":3000000000}`),
		json.RawMessage(`{"request_id":"faults-attribution-1515-000002","gateway_request_id":"gw-replay","model":"model-a","status":200,"started_at":"2026-10-19T14:00:12Z","outcome":"completed","duration":3000000000}`),
		json.RawMessage(`{"request_id":"faults-attribution-1515-000003","gateway_request_id":"gw-empty","model":"model-a","status":503,"started_at":"2026-10-19T14:00:27Z","outcome":"error","duration":1000000000}`))
	in.Requests, err = readLadderRequests(filepath.Join(dir, "requests.jsonl"))
	require.NoError(t, err)
	in.Started, in.Workload = parseTime("01"), time.Minute
	in.Settings = invariantSettings{Grace: 2 * time.Second}
	in.Hosts = []InvariantHost{
		{ID: "versiond-2", Participant: "gonka1participant00000002"},
		{ID: "versiond-3", Participant: "gonka1participant00000003"},
	}
	in.NodeHosts = nodes
	evidence.CapturedAt = in.Started.Add(in.Workload + 2*time.Second)
	evidence.JournalComplete, evidence.VotesComplete, evidence.RenderTimeOnly = true, true, false
	evidence.InferenceReads = map[string]attributionInferenceRead{"11": {At: evidence.CapturedAt, Nonce: 91, Sealed: true}}
	in.Metrics = []MetricsSample{
		{At: in.Started, Target: gatewayService, Values: map[string]float64{"process_start_time_seconds": 100}},
		{At: evidence.CapturedAt, Target: gatewayService, Values: map[string]float64{"process_start_time_seconds": 100}},
	}
	in.DapiHosts = []DapiHostSample{{At: evidence.CapturedAt, Hosts: map[string]DapiHostRow{
		"versiond-2": {Allocations: 5, NodeAllocations: map[string]uint64{"mock-openai-2": 5}},
		"versiond-3": {Allocations: 5, NodeAllocations: map[string]uint64{"mock-openai-3": 5}},
	}}}
	in.Attribution = evidence
	in.Inferences = map[string]map[string]DebugInference{"11": records}
	return in
}

func checkPenalty(t *testing.T, in InvariantInputs, name, problem string) {
	t.Helper()
	in.Settings.Checks = []string{name}
	checks, report := evaluateInvariants(in)
	require.Len(t, checks, 1)
	require.Equal(t, "invariants."+name, checks[0].Name)
	require.Contains(t, report.Tables, name)
	if problem == "" {
		require.True(t, checks[0].Passed, checks[0].Details)
		return
	}
	require.False(t, checks[0].Passed)
	require.Contains(t, checks[0].Details, problem)
}

// Test flow:
// 1. Read an execution fault and restriction journal from the load artifact.
// 2. Mutate restriction, event or source evidence.
// 3. Require only covered and attributable restrictions to pass.
func TestQuarantineOnlyInFaultWindows(t *testing.T) {
	for _, test := range []struct {
		name, problem string
		change        func(*InvariantInputs)
	}{
		{name: "four restrictions within window and grace"},
		{"unfaulted participant", "outside participant fault windows", func(in *InvariantInputs) {
			in.Attribution.Restrictions[0].Host = "00000003"
		}},
		{"before window", "outside participant fault windows", func(in *InvariantInputs) {
			in.Attribution.Restrictions[0].At = in.Events[0].StartedAt.Add(-time.Millisecond)
		}},
		{"past grace", "outside participant fault windows", func(in *InvariantInputs) {
			in.Attribution.Restrictions[0].At = in.Events[0].EndedAt.Add(in.Settings.Grace + time.Millisecond)
		}},
		{"validator fault is not an execution fault", "outside participant fault windows", func(in *InvariantInputs) {
			in.Attribution.Restrictions[0].Host = "00000003"
			in.Attribution.Restrictions[0].At = in.Events[1].StartedAt.Add(time.Second)
		}},
		{"ambiguous participant", "no unique participant", func(in *InvariantInputs) {
			in.Hosts = append(in.Hosts, InvariantHost{ID: "versiond-4", Participant: "gonka1duplicate00000002"})
		}},
		{"failed event", "incomplete routing fault window", func(in *InvariantInputs) {
			in.Events[0].Error = "revert failed"
		}},
		{"journal loss", "money_refused", func(in *InvariantInputs) {
			in.Attribution.GatewayError = attributionJournalError(parseDomainMetrics("devshard_gateway_journal_money_refused_total 1\n"))
		}},
		{"incomplete container log", "compose log incomplete", func(in *InvariantInputs) {
			in.Attribution.LogError = "compose log incomplete"
		}},
		{"journal starts after the workload", "does not cover workload start", func(in *InvariantInputs) {
			in.Attribution.GatewayFirst = in.Started.Add(time.Millisecond)
		}},
		{"gateway restarted under load", "gateway restarted", func(in *InvariantInputs) {
			for i, started := range []float64{100, 120} {
				in.Metrics = append(in.Metrics, MetricsSample{At: in.Started.Add(time.Duration(i+1) * time.Second), Target: gatewayService,
					Values: map[string]float64{"process_start_time_seconds": started}})
			}
		}},
		{"missing entry edge", "skipped work has no", func(in *InvariantInputs) {
			burn, ok, err := parseGatewayBurn(`gateway-1 | {"msg":"nonce burned for nobody","time":"2026-10-19T14:00:40Z","escrow":"11","nonce":54,"host":"00000003","reason":"participant_ejected_no_send"}`)
			require.NoError(t, err)
			require.True(t, ok)
			in.Attribution.Burns = []gatewayBurn{burn}
		}},
		{"chain absence has no transition log", "chain absence has no recorded start", func(in *InvariantInputs) {
			in.Attribution.Burns = []gatewayBurn{{At: in.Started.Add(time.Second), Host: "00000003", Reason: "participant_absent_from_chain_no_send"}}
		}},
		{"no transitions", "no attributable empty execution and routing restriction", func(in *InvariantInputs) {
			in.Attribution.Restrictions = nil
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			in := penaltyFixture(t, "http_503", `,"status":503`)
			if test.change != nil {
				test.change(&in)
			}
			checkPenalty(t, in, quarantineOnlyInFaultWindows, test.problem)
		})
	}
}

// Test flow:
// 1. Read a client refusal on redundant executor attempts and settlement records.
// 2. Mutate HTTP, inference, vote or routing evidence.
// 3. Require absence of penalties to be established for each attempt.
func TestClientErrorAnswered4xx(t *testing.T) {
	for _, test := range []struct {
		name, problem string
		change        func(*InvariantInputs)
	}{
		{name: "422 returned on both attempts"},
		{"400 returned", "", func(in *InvariantInputs) {
			in.Requests[0].Status = 400
			in.Attribution.Faults[0].Status = 400
			in.Attribution.Faults[1].Status = 400
		}},
		{"gateway maps rejection to 502", "client HTTP 502 after ML HTTP 422", func(in *InvariantInputs) {
			in.Requests[0].Status = 502
		}},
		{"gateway returns wrong client refusal", "client HTTP 400 after ML HTTP 422", func(in *InvariantInputs) {
			in.Requests[0].Status = http.StatusBadRequest
		}},
		{"different retry rejection", "different ML refusals", func(in *InvariantInputs) {
			in.Attribution.Faults[1].Status = 400
		}},
		{"open in the last list before a settlement without misses", "", func(in *InvariantInputs) {
			in.LastLiveInferences, in.Inferences = in.Inferences, map[string]map[string]DebugInference{}
			in.LastLiveInferences["11"]["8"] = DebugInference{Status: "started", ExecutorSlot: 3}
		}},
		{"open in the last list with ambiguous aggregate misses", "nonfinal inference status with aggregate penalties", func(in *InvariantInputs) {
			in.LastLiveInferences, in.Inferences = in.Inferences, map[string]map[string]DebugInference{}
			in.LastLiveInferences["11"]["8"] = DebugInference{Status: "started", ExecutorSlot: 3}
			in.LastLiveInferences["11"]["12"] = DebugInference{Status: "timed_out", ExecutorSlot: 3}
			in.LastLiveInferences["11"]["16"] = DebugInference{Status: "invalidated", ExecutorSlot: 3}
			in.SettleTxs[0].Settle.HostStats[1].Missed, in.SettleTxs[0].Settle.HostStats[1].Invalid = 1, 1
		}},
		{"open in the last list before a settlement with one miss more than was timed out by then", "11/8: settlement penalties disagree", func(in *InvariantInputs) {
			in.LastLiveInferences, in.Inferences = in.Inferences, map[string]map[string]DebugInference{}
			in.LastLiveInferences["11"]["8"] = DebugInference{Status: "started", ExecutorSlot: 3}
			in.LastLiveInferences["11"]["12"] = DebugInference{Status: "timed_out", ExecutorSlot: 3}
			in.SettleTxs[0].Settle.HostStats[1].Missed = 2
		}},
		{"open in the last list before a settlement with a miss", "11/8: settlement penalties disagree", func(in *InvariantInputs) {
			in.LastLiveInferences, in.Inferences = in.Inferences, map[string]map[string]DebugInference{}
			in.LastLiveInferences["11"]["8"] = DebugInference{Status: "started", ExecutorSlot: 3}
			in.SettleTxs[0].Settle.HostStats[1].Missed = 1
		}},
		{"open in the last list before a settlement with an invalid inference", "11/8: settlement penalties disagree", func(in *InvariantInputs) {
			in.LastLiveInferences, in.Inferences = in.Inferences, map[string]map[string]DebugInference{}
			in.LastLiveInferences["11"]["8"] = DebugInference{Status: "started", ExecutorSlot: 3}
			in.SettleTxs[0].Settle.HostStats[1].Invalid = 1
		}},
		{"open in the last list and only another escrow settled", "no unique settlement", func(in *InvariantInputs) {
			in.LastLiveInferences, in.Inferences = in.Inferences, map[string]map[string]DebugInference{}
			in.LastLiveInferences["11"]["8"] = DebugInference{Status: "started", ExecutorSlot: 3}
			in.SettleTxs[0].Settle.EscrowID = 12
		}},
		{"open in the last list and the settlement ended before it", "no unique settlement", func(in *InvariantInputs) {
			in.LastLiveInferences, in.Inferences = in.Inferences, map[string]map[string]DebugInference{}
			in.LastLiveInferences["11"]["8"] = DebugInference{Status: "started", ExecutorSlot: 3}
			in.SettleTxs[0].Settle.Nonce = 7
		}},
		{"open in the last list and the settlement was rejected", "undecodable chain transaction", func(in *InvariantInputs) {
			in.LastLiveInferences, in.Inferences = in.Inferences, map[string]map[string]DebugInference{}
			in.LastLiveInferences["11"]["8"] = DebugInference{Status: "started", ExecutorSlot: 3}
			in.SettleTxs[0].Error = "rejected"
		}},
		{"open in the last list with an applied negative vote", "11/8: applied negative validation", func(in *InvariantInputs) {
			in.LastLiveInferences, in.Inferences = in.Inferences, map[string]map[string]DebugInference{}
			in.LastLiveInferences["11"]["8"] = DebugInference{Status: "started", ExecutorSlot: 3, VotesInvalid: 1}
		}},
		{"open in the last list with a published negative vote", "11/8: negative validation published", func(in *InvariantInputs) {
			in.LastLiveInferences, in.Inferences = in.Inferences, map[string]map[string]DebugInference{}
			in.LastLiveInferences["11"]["8"] = DebugInference{Status: "started", ExecutorSlot: 3}
			require.NoError(t, in.Attribution.readValidationLine(logLineFields(`{"time":"2026-10-19T14:00:20Z","msg":"validation tx published","escrow_id":"11","inference_id":8,"result_valid":false}`)))
		}},
		{"timed out in the last list before a settlement without misses", "", func(in *InvariantInputs) {
			in.LastLiveInferences, in.Inferences = in.Inferences, map[string]map[string]DebugInference{}
			in.LastLiveInferences["11"]["8"] = DebugInference{Status: "timed_out", ExecutorSlot: 3}
		}},
		{"open in a list read after the settlement", "11/8: inference status started", func(in *InvariantInputs) {
			in.Inferences["11"]["8"] = DebugInference{Status: "started", ExecutorSlot: 3}
		}},
		{"punished retry", "11/8: timed_out with a miss", func(in *InvariantInputs) {
			in.Inferences["11"]["8"] = DebugInference{Status: "timed_out", ExecutorSlot: 3}
			in.SettleTxs[0].Settle.HostStats[1].Missed = 1
		}},
		{"challenged retry", "11/8: challenged", func(in *InvariantInputs) {
			in.Inferences["11"]["8"] = DebugInference{Status: "challenged", ExecutorSlot: 3}
		}},
		{"invalidated retry", "11/8: invalidated", func(in *InvariantInputs) {
			in.Inferences["11"]["8"] = DebugInference{Status: "invalidated", ExecutorSlot: 3}
		}},
		{"negative vote on retry", "negative validation published", func(in *InvariantInputs) {
			require.NoError(t, in.Attribution.readValidationLine(logLineFields(`{"time":"2026-10-19T14:00:20Z","msg":"validation tx published","escrow_id":"11","inference_id":8,"result_valid":false}`)))
		}},
		{"request blocks host", "host blocked for state divergence", func(in *InvariantInputs) {
			require.NoError(t, in.Attribution.readGatewayLine(logLineFields(`{"msg":"host blocked for state divergence","time":"2026-10-19T14:00:11Z","request":"gw-client","escrow":"11","nonce":7,"host":"00000002"}`)))
		}},
		{"concurrent restriction without request ID", "concurrent restriction has no request ID", func(in *InvariantInputs) {
			require.NoError(t, in.Attribution.readGatewayLine(logLineFields(`{"msg":"host withheld from routing","time":"2026-10-19T14:00:10.1Z","host":"00000002","model":"model-a","reason":"consecutive_failures"}`)))
		}},
		{"missing finish", "missing or ambiguous attempt terminal", func(in *InvariantInputs) {
			in.Attribution.Terminals = in.Attribution.Terminals[1:]
		}},
		{"ambiguous nonce", "missing or ambiguous escrow/nonce", func(in *InvariantInputs) {
			require.NoError(t, in.Attribution.readGatewayLine(logLineFields(`{"msg":"nonce committed","time":"2026-10-19T14:00:10Z","request":"gw-client","escrow":"12","nonce":7,"host":"00000002","slot":2}`)))
		}},
		{"missing gateway response ID", "missing or ambiguous gateway request ID", func(in *InvariantInputs) {
			in.Requests[0].GatewayRequestID = ""
		}},
		{"lost ML log", "logs have fewer faults", func(in *InvariantInputs) {
			in.Attribution.MockError = "logs have fewer faults"
		}},
		{"no rejected request", "no qualifying event", func(in *InvariantInputs) {
			in.Attribution.Faults = in.Attribution.Faults[2:]
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			in := penaltyFixture(t, "http_503", `,"status":503`)
			if test.change != nil {
				test.change(&in)
			}
			checkPenalty(t, in, clientErrorAnswered4xx, test.problem)
		})
	}
}

// Test flow:
// 1. Read a validator-local replay fault and signed settlement evidence.
// 2. Change the outcome, nonce state, payment or fault source.
// 3. Require proof of each replay fault without an executor penalty.
func TestReplayFaultGivesNoVote(t *testing.T) {
	for _, mode := range []struct{ name, status string }{
		{"delay", `,"status":504`}, {"disconnect", ""}, {"http_503", `,"status":503`},
	} {
		t.Run(mode.name, func(t *testing.T) {
			in := penaltyFixture(t, mode.name, mode.status)
			checkPenalty(t, in, replayFaultGivesNoVote, "")
		})
	}
	t.Run("replay of the gateway's own prompt is counted apart", func(t *testing.T) {
		in := penaltyFixture(t, "http_503", `,"status":503`)
		probe := in.Attribution.Faults[2]
		probe.Request, probe.GatewayProbe = "", true
		in.Attribution.Faults = append(in.Attribution.Faults, probe)
		checkPenalty(t, in, replayFaultGivesNoVote, "")
		_, table := evalReplayFaultGivesNoVote(newInvariantContext(in))
		require.Equal(t, penaltyResult{Observed: 1, Probes: 1}, table)
		in.Attribution.Faults[len(in.Attribution.Faults)-1].GatewayProbe = false
		checkPenalty(t, in, replayFaultGivesNoVote, "missing or ambiguous client request")
		in.Attribution.Faults = append(in.Attribution.Faults[:2:2], probe)
		checkPenalty(t, in, replayFaultGivesNoVote, "no attributable replay fault")
	})
	t.Run("unfinished validation leaves executor credit intact", func(t *testing.T) {
		in := penaltyFixture(t, "http_503", `,"status":503`)
		in.Inferences["11"]["9"] = DebugInference{Status: "finished", ExecutorSlot: 2, ActualCost: 20}
		checkPenalty(t, in, replayFaultGivesNoVote, "")
	})
	t.Run("last live list cannot establish settled replay credit", func(t *testing.T) {
		in := penaltyFixture(t, "http_503", `,"status":503`)
		in.LastLiveInferences, in.Inferences = in.Inferences, map[string]map[string]DebugInference{}
		checkPenalty(t, in, replayFaultGivesNoVote, "settlement credit cannot be attributed")
		in.SettleTxs[0].Settle.HostStats[0].Cost = 10
		checkPenalty(t, in, replayFaultGivesNoVote, "settled cost 10, want 30")
		in.LastLiveInferences["11"]["10"] = DebugInference{Status: "started", ExecutorSlot: 2, ReservedCost: 15}
		checkPenalty(t, in, replayFaultGivesNoVote, "settled cost 10, want 30")
		in.SettleTxs[0].Settle.HostStats[0].Cost = 45
		checkPenalty(t, in, replayFaultGivesNoVote, "settlement credit cannot be attributed")
		in.SettleTxs[0].Settle.HostStats[0].Cost = 46
		checkPenalty(t, in, replayFaultGivesNoVote, "settlement credit cannot be attributed")
	})
	t.Run("a list read after the settlement has no open inferences to allow for", func(t *testing.T) {
		in := penaltyFixture(t, "http_503", `,"status":503`)
		in.Inferences["11"]["10"] = DebugInference{Status: "started", ExecutorSlot: 2, ReservedCost: 15}
		in.SettleTxs[0].Settle.HostStats[0].Cost = 45
		checkPenalty(t, in, replayFaultGivesNoVote, "settlement credit cannot be attributed")
	})
	for _, test := range []struct {
		name, problem string
		change        func(*InvariantInputs)
	}{
		{"negative published even after a later pass", "negative validation published", func(in *InvariantInputs) {
			require.NoError(t, in.Attribution.readValidationLine(logLineFields(`{"time":"2026-10-19T14:00:25Z","msg":"devshardd: validation retry: validation submitted","escrow":"11","inference":9,"valid":false}`)))
		}},
		{"negative applied", "applied negative validation", func(in *InvariantInputs) {
			in.Inferences["11"]["9"] = DebugInference{Status: "validated", ExecutorSlot: 2, ActualCost: 20, VotesInvalid: 1}
		}},
		{"challenged", "11/9: challenged", func(in *InvariantInputs) {
			in.Inferences["11"]["9"] = DebugInference{Status: "challenged", ExecutorSlot: 2, ActualCost: 20}
		}},
		{"invalidated", "11/9: invalidated", func(in *InvariantInputs) {
			in.Inferences["11"]["9"] = DebugInference{Status: "invalidated", ExecutorSlot: 2, ActualCost: 20}
		}},
		{"no credit", "no executor credit", func(in *InvariantInputs) {
			in.Inferences["11"]["9"] = DebugInference{Status: "finished", ExecutorSlot: 2}
		}},
		{"credit missing in chain", "settled cost 10, want 30", func(in *InvariantInputs) {
			in.SettleTxs[0].Settle.HostStats[0].Cost = 10
		}},
		{"not settled", "no unique settlement", func(in *InvariantInputs) {
			in.SettleTxs = in.SettleTxs[:0]
		}},
		{"lost chain escrow record", "escrow settlement state unavailable", func(in *InvariantInputs) {
			in.Escrows = nil
		}},
		{"validation and execution on same participant", "does not match the attempt", func(in *InvariantInputs) {
			in.Hosts[1].Participant = in.Hosts[0].Participant
		}},
		{"missing inference", "missing inference", func(in *InvariantInputs) {
			delete(in.Inferences["11"], "9")
		}},
		{"lost event", "missing or ambiguous event record", func(in *InvariantInputs) {
			in.PlannedEvents = []Event{{ID: "replay-error", Action: "ml_fault", Target: "mock-openai-3"}}
			in.Events = in.Events[:1]
		}},
		{"not fired", "no attributable replay fault", func(in *InvariantInputs) {
			in.Attribution.Faults = in.Attribution.Faults[:2]
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			in := penaltyFixture(t, "http_503", `,"status":503`)
			test.change(&in)
			checkPenalty(t, in, replayFaultGivesNoVote, test.problem)
		})
	}
}

// Test flow:
// 1. Evaluate a saved retired-escrow inference list with a matching scenario and evidence boundary.
// 2. Recheck the same artifacts twice and compare the penalty verdicts and details with the live evaluation.
// 3. Repeat with missing settlement evidence and require the failure to survive recheck.
func TestPenaltyEvidenceSurvivesRecheck(t *testing.T) {
	for _, missingSettlement := range []bool{false, true} {
		in := penaltyFixture(t, "http_503", `,"status":503`)
		in.LastLiveInferences, in.Inferences = in.Inferences, nil
		in.Attribution.SealedInferences = in.LastLiveInferences
		if missingSettlement {
			in.SettleTxs = nil
		}
		dir := t.TempDir()
		const run = `schema_version: v1
scenario: faults-attribution
seed: 1515
topology:
  versiond_mode: multi
  storage: per_participant
  participants: 4
  chain: {escrow_amount: 1000000, max_nonce: 1000}
  mock_ml:
    allocator: round_robin
    nodes:
      - {name: mock-openai-2, profile: fast, host: versiond-2}
      - {name: mock-openai-3, profile: fast, host: versiond-3}
workload:
  max_in_flight: 4
  duration: 1m
  traffic: {type: constant, rps: 1}
  request:
    model: model-a
    max_tokens: 8
    messages: [{role: user, content: hi}]
  events:
    - {id: empty-execution, action: ml_fault, target: mock-openai-2, at: 26s, until: 28s, params: {patch: {empty_execution_stream: true}}}
    - {id: replay-error, action: ml_fault, target: mock-openai-3, at: 20s, until: 23s, params: {patch: {replay_fault: http_503}}}
assertions:
  requests: {http_status: 200, terminal_outcome: completed, error_rate: 0.1}
  invariants:
    enabled: true
    grace: 2s
    checks: [quarantine-only-in-fault-windows, client-error-answered-4xx, replay-fault-gives-no-vote]
drain_timeout: 1m
`
		scenario, err := loadScenarioBytes(t, run)
		require.NoError(t, err)
		in.Settings = resolveInvariantSettings(scenario)
		in.PlannedEvents = scenario.TimelineEvents()
		live, _ := evaluateInvariants(in)
		for _, check := range live {
			if !missingSettlement || check.Name == "invariants."+quarantineOnlyInFaultWindows {
				require.True(t, check.Passed, check.Details)
			} else {
				require.False(t, check.Passed)
			}
		}
		inputs := RunInputs{
			Started: in.Started, Hosts: in.Hosts,
			Invariants: &invariantEndState{Attribution: in.Attribution, Inferences: in.Inferences, LastLiveInferences: in.LastLiveInferences, SettleTxs: in.SettleTxs, Escrows: in.Escrows},
		}
		writeSavedRun(t, dir, in, inputs)
		metricInfo, err := os.Stat(filepath.Join(dir, "metrics.jsonl"))
		require.NoError(t, err)
		inputs.Invariants.MetricsBytes = metricInfo.Size()
		require.NoError(t, writeRunInputs(dir, inputs))
		require.NoError(t, os.WriteFile(filepath.Join(dir, "run.yaml"), []byte(run), 0o644))
		for range 2 {
			_, _, err := EvaluateSavedRun(dir, false, filepath.Join(dir, "check-history.json"))
			require.NoError(t, err)
			var assertions struct {
				Checks []AssertionResult `json:"checks"`
			}
			require.NoError(t, readReportArtifact(dir, "assertions.json", true, &assertions))
			report, err := WriteReport(dir)
			require.NoError(t, err)
			var actual []AssertionResult
			for _, check := range assertions.Checks {
				if isPenaltyCheck(strings.TrimPrefix(check.Name, "invariants.")) {
					actual = append(actual, check)
					require.Contains(t, report, "| "+check.Name+" |")
				}
			}
			require.Equal(t, live, actual)
		}
	}
}

// Test flow:
// 1. Retain the last live client inference list with a redundant open attempt.
// 2. Corrupt the slot identity, settlement uniqueness, committed state or later aggregate penalty.
// 3. Require the verdict to reject every incomplete or inconsistent settlement.
func TestClientRefusalSettlementEvidence(t *testing.T) {
	for _, test := range []struct {
		name   string
		mutate func(*InvariantInputs)
	}{
		{"wrong executor slot", func(in *InvariantInputs) {
			in.LastLiveInferences["11"]["8"] = DebugInference{Status: statusStarted, ExecutorSlot: 2}
		}},
		{"duplicate slot", func(in *InvariantInputs) {
			in.SettleTxs[0].Settle.HostStats = append(in.SettleTxs[0].Settle.HostStats, ledgerface.SettleHostStatView{SlotID: 3, Missed: 1})
		}},
		{"duplicate settlement", func(in *InvariantInputs) { in.SettleTxs = append(in.SettleTxs, in.SettleTxs[0]) }},
		{"unsettled escrow", func(in *InvariantInputs) { in.Escrows[0].Settled = false }},
		{"finished then missed", func(in *InvariantInputs) {
			in.LastLiveInferences["11"]["8"] = DebugInference{Status: statusFinished, ExecutorSlot: 3}
			in.SettleTxs[0].Settle.HostStats[1].Missed = 1
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			in := penaltyFixture(t, mockopenai.ReplayFaultHTTP503, `,"status":503`)
			in.LastLiveInferences, in.Inferences = in.Inferences, nil
			in.LastLiveInferences["11"]["8"] = DebugInference{Status: statusStarted, ExecutorSlot: 3}
			test.mutate(&in)
			checks, _ := evalClientErrorAnswered4xx(newInvariantContext(in))
			require.False(t, checks[0].Passed, checks[0].Details)
		})
	}
}

// Test flow:
// 1. Read a valid replay fault with settled credit from the real inference and chain artifact shapes.
// 2. Introduce inconsistent aggregate penalties, masked credit, additional unseen work or overflowing cost.
// 3. Require rejected or unavailable evidence, with additional work alone producing no violation.
func TestReplaySettlementReconciliation(t *testing.T) {
	for _, test := range []struct {
		name   string
		mutate func(*InvariantInputs)
	}{
		{"masked credit", func(in *InvariantInputs) {
			in.LastLiveInferences, in.Inferences = in.Inferences, nil
			in.LastLiveInferences["11"]["10"] = DebugInference{Status: statusStarted, ExecutorSlot: 2, ReservedCost: 20}
			in.SettleTxs[0].Settle.HostStats[0].Missed = 1
		}},
		{"miss despite final finished record", func(in *InvariantInputs) { in.SettleTxs[0].Settle.HostStats[0].Missed = 1 }},
		{"later unseen work", func(in *InvariantInputs) {
			in.LastLiveInferences, in.Inferences = in.Inferences, nil
			in.SettleTxs[0].Settle.HostStats[0].Cost = 45
		}},
		{"cost overflow", func(in *InvariantInputs) {
			previous := in.Inferences["11"]["7"]
			previous.ActualCost = math.MaxUint64
			in.Inferences["11"]["7"] = previous
			in.SettleTxs[0].Settle.HostStats[0].Cost = 19
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			in := penaltyFixture(t, mockopenai.ReplayFaultHTTP503, `,"status":503`)
			test.mutate(&in)
			checks, table := evalReplayFaultGivesNoVote(newInvariantContext(in))
			require.False(t, checks[0].Passed, checks[0].Details)
			if test.name == "later unseen work" {
				require.Empty(t, table.(penaltyResult).Violations)
			}
		})
	}
}

// Test flow:
// 1. Save a last-live snapshot missing a nonce that later completed in the same slot.
// 2. Save the verified sealed inference list and its exact signed cost.
// 3. Require the sealed records to establish replay credit despite incomplete earlier observations.
func TestReplayUsesSealedInferenceRecords(t *testing.T) {
	in := penaltyFixture(t, mockopenai.ReplayFaultHTTP503, `,"status":503`)
	in.LastLiveInferences, in.Inferences = in.Inferences, nil
	sealed := map[string]DebugInference{}
	for nonce, record := range in.LastLiveInferences["11"] {
		sealed[nonce] = record
	}
	sealed["10"] = DebugInference{Status: statusFinished, ExecutorSlot: 2, ActualCost: 15}
	in.Attribution.SealedInferences = map[string]map[string]DebugInference{"11": sealed}
	in.SettleTxs[0].Settle.HostStats[0].Cost = 45
	checkPenalty(t, in, replayFaultGivesNoVote, "")
}

// Test flow:
// 1. Read a routing restriction within the configured execution fault window.
// 2. Remove the actual empty-stream evidence or add a burn after an explicit restoration.
// 3. Require the check to reject both missing positive control and stale restriction history.
func TestQuarantineExecutionAndActiveRestriction(t *testing.T) {
	for _, test := range []struct {
		name, problem string
		mutate        func(*InvariantInputs)
	}{
		{"no execution hit", "no attributable empty execution", func(in *InvariantInputs) { in.Attribution.Faults = in.Attribution.Faults[:3] }},
		{"only unrelated divergence", "no attributable empty execution", func(in *InvariantInputs) {
			in.Attribution.Restrictions = in.Attribution.Restrictions[3:]
		}},
		{"burn after restoration", "skipped work has no unique active", func(in *InvariantInputs) {
			require.NoError(t, in.Attribution.readGatewayLine(logLineFields(`{"msg":"host back in routing","time":"2026-10-19T14:00:33Z","host":"00000002","model":"model-a"}`)))
			in.Attribution.Burns = append(in.Attribution.Burns, gatewayBurn{At: in.Events[0].EndedAt.Add(11 * time.Second), EscrowID: "11", Nonce: "54", Host: "00000002", Reason: burnEjected})
		}},
		{"burn without time", "burn lacks a timestamp", func(in *InvariantInputs) {
			in.Attribution.Burns = append(in.Attribution.Burns, gatewayBurn{EscrowID: "11", Nonce: "54", Host: "00000002", Reason: burnEjected})
		}},
		{"competing malformed request", "fault effect or restriction origin unavailable", func(in *InvariantInputs) { in.Attribution.Terminals[2].Terminal = "" }},
		{"unproved publication time", "transition has no unique", func(in *InvariantInputs) {
			in.Attribution.RenderTimeOnly = true
			in.Attribution.Restrictions[0].PrecedingRequest = ""
		}},
		{"anonymous transition after known request", "transition has no unique", func(in *InvariantInputs) {
			in.Attribution.RenderTimeOnly = true
			in.Attribution.Restrictions[0].PrecedingRequest = in.Requests[2].GatewayRequestID
		}},
		{"replay plus false execution setting", "outside participant fault windows", func(in *InvariantInputs) {
			in.Events[1].Params["patch"].(map[string]any)[emptyExecutionPatch] = false
			in.Attribution.Restrictions[0].Host = "00000003"
			in.Attribution.Restrictions[0].At = in.Events[1].StartedAt.Add(time.Second)
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			in := penaltyFixture(t, mockopenai.ReplayFaultHTTP503, `,"status":503`)
			test.mutate(&in)
			checkPenalty(t, in, quarantineOnlyInFaultWindows, test.problem)
		})
	}
}

// Test flow:
// 1. Read a malformed client request and two redundant executor attempts.
// 2. Add a post-terminal anonymous cutoff, a separate divergent attempt or a stale sentinel retry.
// 3. Require ambiguous attribution to fail, independent divergence to avoid a false accusation, and the sentinel retry to preserve a pass.
func TestClientRefusalMixedAttemptCauses(t *testing.T) {
	t.Run("post-terminal cutoff", func(t *testing.T) {
		in := penaltyFixture(t, mockopenai.ReplayFaultHTTP503, `,"status":503`)
		require.NoError(t, in.Attribution.readGatewayLine(logLineFields(`{"msg":"host cut off after transport faults","time":"2026-10-19T14:00:11.001Z","host":"00000002","model":"model-a","reason":"consecutive_transport_faults"}`)))
		checkPenalty(t, in, clientErrorAnswered4xx, "concurrent restriction has no request ID")
	})
	t.Run("independent state divergence", func(t *testing.T) {
		in := penaltyFixture(t, mockopenai.ReplayFaultHTTP503, `,"status":503`)
		in.Attribution.Faults = append(in.Attribution.Faults[:1:1], in.Attribution.Faults[2:]...)
		in.Inferences["11"]["8"] = DebugInference{Status: statusStarted, ExecutorSlot: 3}
		require.NoError(t, in.Attribution.readGatewayLine(logLineFields(`{"msg":"host blocked for state divergence","time":"2026-10-19T14:00:12.001Z","host":"00000003","request":"gw-client","escrow":"11","nonce":8}`)))
		checks, table := evalClientErrorAnswered4xx(newInvariantContext(in))
		require.False(t, checks[0].Passed)
		require.Empty(t, table.(penaltyResult).Violations)
	})
	t.Run("stale sentinel retry", func(t *testing.T) {
		in := penaltyFixture(t, mockopenai.ReplayFaultHTTP503, `,"status":503`)
		retry := in.Attribution.Faults[0]
		retry.Node = "mock-openai-3"
		retry.StartedAt = in.Started.Add(20 * time.Second)
		retry.At, retry.Upstream = retry.StartedAt, ""
		in.Attribution.Faults = append(in.Attribution.Faults, retry)
		checkPenalty(t, in, clientErrorAnswered4xx, "")
	})
}

// Test flow:
// 1. Read a valid replay window with a client hit and preserved settlement.
// 2. Add a probe outside its window, a missing second patch or a cancelled delay.
// 3. Require every replay fault record and planned window to be accounted for.
func TestReplayFaultWindowAndProbeScope(t *testing.T) {
	t.Run("probe outside window", func(t *testing.T) {
		in := penaltyFixture(t, mockopenai.ReplayFaultHTTP503, `,"status":503`)
		probe := in.Attribution.Faults[2]
		probe.Request, probe.GatewayProbe = "", true
		probe.StartedAt = in.Events[1].StartedAt.Add(-time.Second)
		probe.At = probe.StartedAt
		in.Attribution.Faults = append(in.Attribution.Faults, probe)
		checkPenalty(t, in, replayFaultGivesNoVote, "missing or ambiguous replay fault window")
	})
	t.Run("missing planned patch", func(t *testing.T) {
		in := penaltyFixture(t, mockopenai.ReplayFaultHTTP503, `,"status":503`)
		event := in.Events[1]
		event.ID = "second-replay"
		in.PlannedEvents = []Event{{ID: event.ID, Action: event.Action, Target: event.Target, Params: event.Params}}
		event.Params = nil
		in.Events = append(in.Events, event)
		checkPenalty(t, in, replayFaultGivesNoVote, "missing or ambiguous event record or parameters")
	})
	t.Run("cancelled delay", func(t *testing.T) {
		in := penaltyFixture(t, mockopenai.ReplayFaultDelay, "")
		in.Attribution.Faults[2].At = in.Attribution.Faults[2].StartedAt
		checkPenalty(t, in, replayFaultGivesNoVote, "no observed replay fault outcome")
	})
}

// Test flow:
// 1. Verify complete evidence for a replay and its settled executor payment.
// 2. Remove the journal boundary, vote publication proof or process identity, or make DAPI stale.
// 3. Require each missing source to prevent a pass.
func TestPenaltyEvidenceCoverage(t *testing.T) {
	for _, test := range []struct {
		name, problem string
		mutate        func(*InvariantInputs)
	}{
		{"missing gateway boundary", "no completed collection boundary", func(in *InvariantInputs) { in.Attribution.JournalComplete = false }},
		{"truncated request artifact", "request artifact does not contain the saved request count", func(in *InvariantInputs) {
			in.Attribution.BarrierRequest = "gateway-barrier"
			in.Attribution.RequestCount = len(in.Requests) + 1
		}},
		{"duplicate request artifact row", "request artifact contains a missing or duplicate request ID", func(in *InvariantInputs) {
			in.Attribution.BarrierRequest = "gateway-barrier"
			in.Attribution.RequestCount = len(in.Requests)
			in.Requests[2].RequestID = in.Requests[1].RequestID
		}},
		{"missing validator logs", "published validation vote evidence unavailable", func(in *InvariantInputs) { in.Attribution.VotesComplete = false }},
		{"missing process samples", "process identity does not cover", func(in *InvariantInputs) { in.Metrics = nil }},
		{"stale DAPI", "host stats unavailable at collection boundary", func(in *InvariantInputs) { in.DapiHosts[0].At = in.Started }},
		{"late restart", "gateway restarted", func(in *InvariantInputs) {
			in.Metrics = append(in.Metrics, MetricsSample{At: in.Attribution.CapturedAt.Add(time.Second), Target: gatewayService, Values: map[string]float64{"process_start_time_seconds": 200}})
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			in := penaltyFixture(t, mockopenai.ReplayFaultHTTP503, `,"status":503`)
			test.mutate(&in)
			checkPenalty(t, in, replayFaultGivesNoVote, test.problem)
		})
	}
}

// Test flow:
// 1. Observe the documented HTTP 503 after an established client refusal.
// 2. Mark the known defect and require that specific failure to become XFAIL.
// 3. Remove source evidence, then require the independent unavailability to remain a failure.
func TestClientKnownBugRequiresSpecificViolation(t *testing.T) {
	const caseID = "client-error-costs-the-host-nothing"
	in := penaltyFixture(t, mockopenai.ReplayFaultHTTP503, `,"status":503`)
	in.Settings.Cases = map[string]string{clientErrorAnswered4xx: caseID}
	in.Requests[0].Status = http.StatusServiceUnavailable
	cases := []Case{{ID: caseID, KnownBug: "#1903"}}
	checks, _ := evalClientErrorAnswered4xx(newInvariantContext(in))
	require.Equal(t, "XFAIL", markKnownBugs(checks, cases, false)[0].Status)
	in.Attribution.Faults[0].Status = http.StatusBadRequest
	in.Attribution.Faults[1].Status = http.StatusBadRequest
	checks, _ = evalClientErrorAnswered4xx(newInvariantContext(in))
	require.False(t, markKnownBugs(checks, cases, false)[0].Passed)
	in.Attribution.Faults[0].Status = http.StatusUnprocessableEntity
	in.Attribution.Faults[1].Status = http.StatusUnprocessableEntity
	in.Attribution.JournalComplete = false
	checks, _ = evalClientErrorAnswered4xx(newInvariantContext(in))
	require.False(t, markKnownBugs(checks, cases, false)[0].Passed)
}

// Test flow:
// 1. Configure both client-marker refusal cohorts and observe actual execution of one.
// 2. Add a sent request with the second marker and no corresponding ML refusal.
// 3. Require the absent cohort and missing selected request evidence to prevent a raw pass.
// 4. Supply a matched second-cohort execution and require both cohorts to pass together.
func TestEverySelectedClientRefusalMustBeObserved(t *testing.T) {
	in := penaltyFixture(t, mockopenai.ReplayFaultHTTP503, `,"status":503`)
	in.ClientErrorsEnabled = true
	in.ExpectedClientRefusalStatuses = []int{http.StatusBadRequest, http.StatusUnprocessableEntity}
	in.Requests[0].ClientRefusalStatus = http.StatusUnprocessableEntity
	in.Requests[1].ClientRefusalStatus = http.StatusBadRequest
	checkPenalty(t, in, clientErrorAnswered4xx, "selected client refusal has no matching ML execution evidence")
	in.Requests[1].ClientRefusalStatus = mockopenai.NoClientFaultStatus
	checkPenalty(t, in, clientErrorAnswered4xx, "no attributable client HTTP 400 refusal cohort")
	const secondRequest = "load-second-refusal"
	const secondGatewayRequest = "gw-second-refusal"
	const secondNonce = 10
	started := in.Started.Add(45 * time.Second)
	in.Requests = append(in.Requests, RequestResult{RequestID: secondRequest, GatewayRequestID: secondGatewayRequest, Model: "model-a", StartedAt: started, Status: http.StatusBadRequest, ClientRefusalStatus: http.StatusBadRequest})
	seed := secondNonce
	fault := in.Attribution.Faults[1]
	fault.Request, fault.Upstream, fault.Seed, fault.Status = secondRequest, secondGatewayRequest, &seed, http.StatusBadRequest
	fault.StartedAt, fault.At = started.Add(time.Second), started.Add(2*time.Second)
	in.Attribution.Faults = append(in.Attribution.Faults, fault)
	attempt := attributionAttempt{attributionNonce: attributionNonce{Escrow: "11", Nonce: strconv.Itoa(secondNonce)}, Request: secondGatewayRequest, Host: "00000003", Slot: "3", At: started}
	in.Attribution.Commits = append(in.Attribution.Commits, attempt)
	attempt.At = fault.At
	attempt.Terminal, attempt.NonceFinished = "error_stream", true
	in.Attribution.Terminals = append(in.Attribution.Terminals, attempt)
	in.Inferences["11"][strconv.Itoa(secondNonce)] = DebugInference{Status: statusFinished, ExecutorSlot: 3}
	checkPenalty(t, in, clientErrorAnswered4xx, "")
}

// Test flow:
// 1. Read an unsettled live escrow whose current nonce has matching slot stats from its host quorum.
// 2. Require the finished client refusals to be unpenalized.
// 3. Remove quorum evidence and fail the current read, requiring both to remain unavailable.
func TestLiveClientRefusalRequiresCurrentSlotProof(t *testing.T) {
	in := penaltyFixture(t, mockopenai.ReplayFaultHTTP503, `,"status":503`)
	in.SettleTxs = []ledgerface.TxView{}
	in.Escrows[0].Settled = false
	in.Attribution.InferenceReads["11"] = attributionInferenceRead{At: in.Attribution.CapturedAt, Nonce: 91}
	group := []HostSlot{{SlotID: 2, ValidatorAddress: in.Hosts[0].Participant}, {SlotID: 3, ValidatorAddress: in.Hosts[1].Participant}}
	for _, host := range in.Hosts {
		in.HostStats = append(in.HostStats, HostStatsSample{At: in.Attribution.CapturedAt, Host: host.ID, Participant: host.Participant, EscrowID: "11", Nonce: 91, StateRoot: strings.Repeat("a", 64), Group: group, HostStats: map[string]HostSlotStats{"2": {Cost: 30}, "3": {Cost: 11}}})
	}
	checkPenalty(t, in, clientErrorAnswered4xx, "")
	in.HostStats[1].StateRoot = strings.Repeat("b", 64)
	checkPenalty(t, in, clientErrorAnswered4xx, "current slot state roots disagree")
	in.HostStats = in.HostStats[:1]
	checkPenalty(t, in, clientErrorAnswered4xx, "current slot stats unavailable from a quorum")
	in.LastLiveInferences, in.Inferences = in.Inferences, nil
	in.Attribution.InferenceReads["11"] = attributionInferenceRead{At: in.Attribution.CapturedAt, Error: "resident list unreadable"}
	checkPenalty(t, in, clientErrorAnswered4xx, "current inference evidence unavailable")
}

// Test flow:
// 1. Read a representative group of replay faults, all assigned to the same executor settlement slot.
// 2. Require every nonce to be judged once against the aggregate signed credit.
// 3. Remove one unit of committed credit and require the replay assertion to fail.
func TestReplayManyFaultsInOneSettlementSlot(t *testing.T) {
	const additionalFaults = 100
	const firstNonce = 1000
	const finalNonce = 2000
	const creditPerInference = 1
	in := penaltyFixture(t, mockopenai.ReplayFaultHTTP503, `,"status":503`)
	for offset := range additionalFaults {
		seed := firstNonce + offset
		request := fmt.Sprintf("load-extra-%d", seed)
		gatewayRequest := fmt.Sprintf("gateway-extra-%d", seed)
		fault := in.Attribution.Faults[2]
		fault.Request, fault.Seed = request, &seed
		in.Attribution.Faults = append(in.Attribution.Faults, fault)
		in.Requests = append(in.Requests, RequestResult{RequestID: request, GatewayRequestID: gatewayRequest, StartedAt: in.Requests[1].StartedAt, Status: http.StatusOK})
		nonce := fmt.Sprint(seed)
		in.Attribution.Commits = append(in.Attribution.Commits, attributionAttempt{attributionNonce: attributionNonce{Escrow: "11", Nonce: nonce}, Request: gatewayRequest, Host: "00000002", Slot: "2", At: in.Attribution.Commits[2].At})
		in.Inferences["11"][nonce] = DebugInference{Status: statusValidated, ExecutorSlot: 2, ActualCost: creditPerInference}
	}
	in.SettleTxs[0].Settle.Nonce = finalNonce
	in.Attribution.InferenceReads["11"] = attributionInferenceRead{At: in.Attribution.CapturedAt, Nonce: finalNonce, Sealed: true}
	in.SettleTxs[0].Settle.HostStats[0].Cost += additionalFaults * creditPerInference
	checks, table := evalReplayFaultGivesNoVote(newInvariantContext(in))
	require.True(t, checks[0].Passed, checks[0].Details)
	require.Equal(t, additionalFaults+1, table.(penaltyResult).Observed)
	in.SettleTxs[0].Settle.HostStats[0].Cost--
	checkPenalty(t, in, replayFaultGivesNoVote, "settled cost")
}
