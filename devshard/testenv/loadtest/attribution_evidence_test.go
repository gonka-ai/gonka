package loadtest

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"devshard/testenv/mockchain/ledgerface"
	"github.com/stretchr/testify/require"
)

func parseLogTime(t *testing.T, value string) time.Time {
	t.Helper()
	at, err := time.Parse(time.RFC3339Nano, value)
	require.NoError(t, err)
	return at
}

func readLogSliceForNodes(t *testing.T, nodes map[string]string, lines ...string) *attributionEvidence {
	t.Helper()
	path := filepath.Join(t.TempDir(), "compose.log")
	require.NoError(t, os.WriteFile(path, []byte(strings.Join(lines, "\n")+"\n"), 0o644))
	evidence := &attributionEvidence{}
	require.NoError(t, evidence.readCompose(path, nodes))
	return evidence
}

// Request 000139 was refused by each of its three executors on plain v7.
// A projected settlement contains only those three inferences and one miss
// per executor, so missing a record cannot be concealed by another request.
func realClientMissInputs(t *testing.T) InvariantInputs {
	t.Helper()
	nodes := map[string]string{"mock-openai-0": "versiond-0", "mock-openai-2": "versiond-2", "mock-openai-4": "versiond-4"}
	evidence := readLogSliceForNodes(t, nodes,
		// v7 run, compose.log:229
		`mock-openai-0-1                 | {"msg":"mock ML attribution fault","time":"2026-12-23T22:45:47.804321485Z","started_at":"2026-12-23T22:45:47.804283005Z","load_request":"faults-attribution-1515-000139","request_id":"21bb68a0dc58486598bff3242ad471f3","seed":104,"kind":"client","status":422}`,
		// v7 run, compose.log:314
		`mock-openai-2-1                 | {"msg":"mock ML attribution fault","time":"2026-12-23T22:45:47.829281513Z","started_at":"2026-12-23T22:45:47.829242153Z","load_request":"faults-attribution-1515-000139","request_id":"21bb68a0dc58486598bff3242ad471f3","seed":105,"kind":"client","status":422}`,
		// v7 run, compose.log:633
		`mock-openai-4-1                 | {"msg":"mock ML attribution fault","time":"2026-12-23T22:45:47.783139144Z","started_at":"2026-12-23T22:45:47.783093663Z","load_request":"faults-attribution-1515-000139","request_id":"21bb68a0dc58486598bff3242ad471f3","seed":103,"kind":"client","status":422}`,
		// v7 run, compose.log:7481
		`gateway-1                       | {"time":"2026-12-23T22:45:47.770564469Z","level":"INFO","msg":"nonce committed","request":"21bb68a0dc58486598bff3242ad471f3","escrow":"1","nonce":103,"host":"8x3625qu","slot":3,"role":"primary","reason":"primary","input_bytes":231,"max_tokens":32}`,
		// v7 run, compose.log:7486
		`gateway-1                       | {"time":"2026-12-23T22:45:47.787451357Z","level":"INFO","msg":"attempt finished","request":"21bb68a0dc58486598bff3242ad471f3","escrow":"1","nonce":103,"host":"8x3625qu","terminal":"sse_truncated","nonce_finished":false,"state_divergent":false,"local_fault":false,"gateway_pressure":false,"content_chunks":1,"stream_chunks":2,"output_bytes":136,"usage_tokens":0,"chat_frames":4,"chat_frames_signed":3,"chat_frame_token_counts":[0,0,0],"receipt_ms":12,"first_token_ms":15,"attempt_ms":16}`,
		// v7 run, compose.log:7500
		`gateway-1                       | {"time":"2026-12-23T22:45:47.790720917Z","level":"INFO","msg":"nonce committed","request":"21bb68a0dc58486598bff3242ad471f3","escrow":"1","nonce":104,"host":"tzcjuypg","slot":0,"role":"speculative","reason":"attempt_failed","input_bytes":231,"max_tokens":32}`,
		// v7 run, compose.log:7519
		`gateway-1                       | {"time":"2026-12-23T22:45:47.811291131Z","level":"INFO","msg":"attempt finished","request":"21bb68a0dc58486598bff3242ad471f3","escrow":"1","nonce":104,"host":"tzcjuypg","terminal":"sse_truncated","nonce_finished":false,"state_divergent":false,"local_fault":false,"gateway_pressure":false,"content_chunks":1,"stream_chunks":2,"output_bytes":136,"usage_tokens":0,"chat_frames":4,"chat_frames_signed":3,"chat_frame_token_counts":[0,0,0],"receipt_ms":14,"first_token_ms":17,"attempt_ms":20}`,
		// v7 run, compose.log:7538
		`gateway-1                       | {"time":"2026-12-23T22:45:47.815190139Z","level":"INFO","msg":"nonce committed","request":"21bb68a0dc58486598bff3242ad471f3","escrow":"1","nonce":105,"host":"5fnwz6p4","slot":1,"role":"speculative","reason":"attempt_failed","input_bytes":231,"max_tokens":32}`,
		// v7 run, compose.log:7665
		`gateway-1                       | {"time":"2026-12-23T22:45:47.833472325Z","level":"INFO","msg":"attempt finished","request":"21bb68a0dc58486598bff3242ad471f3","escrow":"1","nonce":105,"host":"5fnwz6p4","terminal":"sse_truncated","nonce_finished":false,"state_divergent":false,"local_fault":false,"gateway_pressure":false,"content_chunks":1,"stream_chunks":2,"output_bytes":136,"usage_tokens":0,"chat_frames":4,"chat_frames_signed":3,"chat_frame_token_counts":[0,0,0],"receipt_ms":14,"first_token_ms":16,"attempt_ms":18}`,
		// v7 run, compose.log:2715
		`versiond-0-1                    | {"time":"2026-12-23T22:45:47.805996466Z","level":"INFO","msg":"devshard request terminal","binary_version":"0.2.18-v7-loadtest","request_id":"21bb68a0dc58486598bff3242ad471f3","escrow_id":"1","stage":"terminal","where":"request.terminal","binary":"0.2.18-v7-loadtest","version":"v7","mode":"standalone","reason":"process_response_err","terminal":"execution_no_finish","inference_id":104,"nonce":104,"failure_where":"runtime.execute","request_id":"21bb68a0dc58486598bff3242ad471f3"}`,
		// v7 run, compose.log:3344
		`versiond-2-1                    | {"time":"2026-12-23T22:45:47.830802212Z","level":"INFO","msg":"devshard request terminal","binary_version":"0.2.18-v7-loadtest","request_id":"21bb68a0dc58486598bff3242ad471f3","escrow_id":"1","stage":"terminal","where":"request.terminal","binary":"0.2.18-v7-loadtest","version":"v7","mode":"standalone","reason":"process_response_err","terminal":"execution_no_finish","inference_id":105,"nonce":105,"failure_where":"runtime.execute","request_id":"21bb68a0dc58486598bff3242ad471f3"}`,
		// v7 run, compose.log:3830
		`versiond-4-1                    | {"time":"2026-12-23T22:45:47.784564161Z","level":"INFO","msg":"devshard request terminal","binary_version":"0.2.18-v7-loadtest","request_id":"21bb68a0dc58486598bff3242ad471f3","escrow_id":"1","stage":"terminal","where":"request.terminal","binary":"0.2.18-v7-loadtest","version":"v7","mode":"standalone","reason":"process_response_err","terminal":"execution_no_finish","inference_id":103,"nonce":103,"failure_where":"runtime.execute","request_id":"21bb68a0dc58486598bff3242ad471f3"}`,
		// v7 run, compose.log:39390
		`gateway-1                       | {"time":"2026-12-23T22:47:22.087146109Z","level":"INFO","msg":"timeout_completed","stage":"timeout_completed","escrow":"1","nonce":105,"host":"5fnwz6p4","reason":"execution"}`,
		// v7 run, compose.log:39894
		`gateway-1                       | {"time":"2026-12-23T22:47:23.054257889Z","level":"INFO","msg":"timeout_completed","stage":"timeout_completed","escrow":"1","nonce":104,"host":"tzcjuypg","reason":"execution"}`,
		// v7 run, compose.log:40337
		`gateway-1                       | {"time":"2026-12-23T22:47:24.040928345Z","level":"INFO","msg":"timeout_completed","stage":"timeout_completed","escrow":"1","nonce":103,"host":"8x3625qu","reason":"execution"}`,
	)
	// v7 run, requests.jsonl:131
	var request RequestResult
	require.NoError(t, json.Unmarshal([]byte(`{"client_refusal_status":422,"request_id":"faults-attribution-1515-000139","gateway_request_id":"21bb68a0dc58486598bff3242ad471f3","started_at":"2026-12-23T22:45:47.764812558Z","duration":69109532,"status":503,"outcome":"error","error":"{\"error\":{\"message\":\"upstream hosts are overloaded; retry the request\"}}\n","error_category":"http_503","model":"model-a","max_tokens":32}`), &request))
	// v7 run, run-inputs.json, invariants.attribution.sealed_inferences["1"]["103".."105"].
	var records map[string]DebugInference
	require.NoError(t, json.Unmarshal([]byte(`{"103":{"status":"timed_out","executor_slot":3,"model":"model-a","actual_cost":0,"reserved_cost":26300,"started_at":0},"104":{"status":"timed_out","executor_slot":0,"model":"model-a","actual_cost":0,"reserved_cost":26300,"started_at":0},"105":{"status":"timed_out","executor_slot":1,"model":"model-a","actual_cost":0,"reserved_cost":26300,"started_at":0}}`), &records))
	started := parseLogTime(t, "2026-12-23T22:45:30.235884763Z")
	evidence.GatewayFirst = parseLogTime(t, "2026-12-23T22:45:24.478007005Z")
	evidence.CapturedAt = parseLogTime(t, "2026-12-23T23:07:36.728476599Z")
	evidence.JournalComplete, evidence.VotesComplete = true, true
	evidence.InferenceReads = map[string]attributionInferenceRead{"1": {At: parseLogTime(t, "2026-12-23T23:08:20.941464134Z"), Nonce: 1057, Sealed: true, Source: "gateway_retained_storage"}}
	evidence.SealedInferences = map[string]map[string]DebugInference{"1": records}
	return InvariantInputs{
		Started: started, Workload: 12 * time.Minute, Attribution: evidence,
		ClientErrorsEnabled: true, ExpectedClientRefusalStatuses: []int{422},
		Settings: invariantSettings{Cases: map[string]string{clientErrorAnswered4xx: "client-error-costs-the-host-nothing"}},
		Hosts: []InvariantHost{
			{ID: "versiond-0", Participant: "gonka1d0j4qgy563m760wmgacpehquc4uwkttzcjuypg"},
			{ID: "versiond-2", Participant: "gonka1lf565ahhlhut5cwj099gkw9t5uvp6n5fnwz6p4"},
			{ID: "versiond-4", Participant: "gonka14c6fjrwjfu47xqua8yrzv42sdce3k28x3625qu"},
		},
		NodeHosts: nodes, Requests: []RequestResult{request},
		Escrows: []ledgerface.EscrowView{{ID: 1, Settled: true}},
		SettleTxs: []ledgerface.TxView{{Settle: &ledgerface.SettleTxView{EscrowID: 1, Nonce: 1057, HostStats: []ledgerface.SettleHostStatView{
			{SlotID: 0, Missed: 1}, {SlotID: 1, Missed: 1}, {SlotID: 3, Missed: 1},
		}}}},
		Metrics: []MetricsSample{
			{At: started, Target: gatewayService, Values: map[string]float64{"process_start_time_seconds": 1798065923.68}},
			{At: evidence.CapturedAt, Target: gatewayService, Values: map[string]float64{"process_start_time_seconds": 1798065923.68}},
		},
		DapiHosts: []DapiHostSample{{At: evidence.CapturedAt, Hosts: map[string]DapiHostRow{
			"versiond-0": {Allocations: 1, NodeAllocations: map[string]uint64{"mock-openai-0": 1}},
			"versiond-2": {Allocations: 1, NodeAllocations: map[string]uint64{"mock-openai-2": 1}},
			"versiond-4": {Allocations: 1, NodeAllocations: map[string]uint64{"mock-openai-4": 1}},
		}}},
	}
}

// 1. Load a recorded ML HTTP 422 refusal that returns HTTP 503, with three timed-out attempts and one miss per executor.
// 2. Require four violations, no missing evidence, and XFAIL for the known bug.
// 3. Remove one sealed inference and require XFAIL plus a separate failure for the missing record.
func TestRealKnownClientMissKeepsMissingEvidenceFailure(t *testing.T) {
	in := realClientMissInputs(t)
	cases := []Case{{ID: "client-error-costs-the-host-nothing", KnownBug: "#1903"}}
	checks, table := evalClientErrorAnswered4xx(newInvariantContext(in))
	require.Empty(t, table.(penaltyResult).Unavailable)
	require.Len(t, table.(penaltyResult).Violations, 4)
	require.Equal(t, "XFAIL", markKnownBugs(checks, cases, false)[0].Status)

	// The independent source gap must be reported even alongside observed #1903.
	delete(in.Attribution.SealedInferences["1"], "104")
	checks, table = evalClientErrorAnswered4xx(newInvariantContext(in))
	require.Contains(t, table.(penaltyResult).Unavailable, "1/104: missing inference or mismatched executor slot")
	marked := markKnownBugs(checks, cases, false)
	require.Len(t, marked, 2)
	require.Equal(t, "XFAIL", marked[0].Status)
	require.Equal(t, statusFix, reportStatus(marked[1]))
	require.Contains(t, marked[1].Details, "1/104: missing inference or mismatched executor slot")
}

// 1. Load a recorded client refusal with three timed-out attempts and one miss per executor.
// 2. Add a negative validation vote unrelated to the known client refusal bug.
// 3. Require XFAIL for the known bug and a separate failure for the negative vote.
func TestRealKnownClientMissKeepsUnrelatedViolationFailure(t *testing.T) {
	in := realClientMissInputs(t)
	cases := []Case{{ID: "client-error-costs-the-host-nothing", KnownBug: "#1903"}}
	// Introduce a separate negative vote, which #1903 does not cause.
	in.Attribution.Negative = []attributionNonce{{Escrow: "1", Nonce: "103"}}
	checks, table := evalClientErrorAnswered4xx(newInvariantContext(in))
	require.Contains(t, table.(penaltyResult).Violations, "1/103: negative validation published")
	marked := markKnownBugs(checks, cases, false)
	require.Len(t, marked, 2)
	require.Equal(t, "XFAIL", marked[0].Status)
	require.Equal(t, statusFix, reportStatus(marked[1]))
	require.Contains(t, marked[1].Details, "1/103: negative validation published")
}

//  1. Load evidence from a run of faults-attribution on devshard/v7 with #1903.
//     The 2/257 refusal finished with an error stream while independent empty executions reached the withholding threshold.
//  2. Supply a projected final settlement containing only the three finished refusal inferences with zero penalties.
//  3. Require both the fault-window restriction check and the client refusal check to pass.
func TestRealNeutralClientRefusalDuringEmptyRestriction(t *testing.T) {
	nodes := map[string]string{"mock-openai-2": "versiond-2", "mock-openai-3": "versiond-3", "mock-openai-4": "versiond-4"}
	evidence := readLogSliceForNodes(t, nodes,
		// v7+#1903 run, compose.log:56
		`mock-openai-3-1  | {"msg":"mock ML attribution fault","time":"2026-12-23T22:20:25.41780663Z","started_at":"2026-12-23T22:20:25.41777635Z","load_request":"faults-attribution-1515-000503","request_id":"b5ba168fb0a7f2d28634c58ef32e0fdf","seed":258,"kind":"client","status":422}`,
		// v7+#1903 run, compose.log:313
		`mock-openai-2-1  | {"msg":"mock ML attribution fault","time":"2026-12-23T22:20:23.36522266Z","started_at":"2026-12-23T22:20:22.649229816Z","load_request":"faults-attribution-1515-000481","request_id":"274e3443efedd36a7794338356f2101f","seed":257,"kind":"empty_execution","status":200}`,
		// v7+#1903 run, compose.log:314
		`mock-openai-2-1  | {"msg":"mock ML attribution fault","time":"2026-12-23T22:20:23.675792839Z","started_at":"2026-12-23T22:20:23.149026961Z","load_request":"faults-attribution-1515-000485","request_id":"b2e2bd610163b390d68465caf6e6c95e","seed":261,"kind":"empty_execution","status":200}`,
		// v7+#1903 run, compose.log:315
		`mock-openai-2-1  | {"msg":"mock ML attribution fault","time":"2026-12-23T22:20:23.728547332Z","started_at":"2026-12-23T22:20:23.528822387Z","load_request":"faults-attribution-1515-000488","request_id":"95ae703be20d0556339911ee9116e78a","seed":245,"kind":"empty_execution","status":200}`,
		// v7+#1903 run, compose.log:316
		`mock-openai-2-1  | {"msg":"mock ML attribution fault","time":"2026-12-23T22:20:24.171159865Z","started_at":"2026-12-23T22:20:23.902346235Z","load_request":"faults-attribution-1515-000491","request_id":"1ade433ba9e46cd8264d8cf51b4d0c84","seed":249,"kind":"empty_execution","status":200}`,
		// v7+#1903 run, compose.log:317
		`mock-openai-2-1  | {"msg":"mock ML attribution fault","time":"2026-12-23T22:20:24.782797658Z","started_at":"2026-12-23T22:20:24.270780756Z","load_request":"faults-attribution-1515-000494","request_id":"00f84a5e7549d456c6d7f440a5d4a3a4","seed":253,"kind":"empty_execution","status":200}`,
		// v7+#1903 run, compose.log:318
		`mock-openai-2-1  | {"msg":"mock ML attribution fault","time":"2026-12-23T22:20:24.931969091Z","started_at":"2026-12-23T22:20:24.653978495Z","load_request":"faults-attribution-1515-000497","request_id":"816f1f75f9a14957f03ccc738f3d76f9","seed":265,"kind":"empty_execution","status":200}`,
		// v7+#1903 run, compose.log:319
		`mock-openai-2-1  | {"msg":"mock ML attribution fault","time":"2026-12-23T22:20:25.193462734Z","started_at":"2026-12-23T22:20:25.025953889Z","load_request":"faults-attribution-1515-000500","request_id":"196e69a4106cf047f7b669b4e34c1825","seed":269,"kind":"empty_execution","status":200}`,
		// v7+#1903 run, compose.log:320
		`mock-openai-2-1  | {"msg":"mock ML attribution fault","time":"2026-12-23T22:20:25.417993032Z","started_at":"2026-12-23T22:20:25.417969552Z","load_request":"faults-attribution-1515-000503","request_id":"b5ba168fb0a7f2d28634c58ef32e0fdf","seed":257,"kind":"client","status":422}`,
		// v7+#1903 run, compose.log:474
		`mock-openai-4-1                 | {"msg":"mock ML attribution fault","time":"2026-12-23T22:20:25.467579175Z","started_at":"2026-12-23T22:20:25.467549335Z","load_request":"faults-attribution-1515-000503","request_id":"b5ba168fb0a7f2d28634c58ef32e0fdf","seed":259,"kind":"client","status":422}`,
		// v7+#1903 run, compose.log:35119
		`gateway-1                       | {"time":"2026-12-23T22:20:22.637177183Z","level":"INFO","msg":"nonce committed","request":"274e3443efedd36a7794338356f2101f","escrow":"1","nonce":257,"host":"lfxpy829","slot":1,"role":"primary","reason":"primary","input_bytes":225,"max_tokens":32}`,
		// v7+#1903 run, compose.log:35523
		`gateway-1                       | {"time":"2026-12-23T22:20:23.137372492Z","level":"INFO","msg":"nonce committed","request":"b2e2bd610163b390d68465caf6e6c95e","escrow":"1","nonce":261,"host":"lfxpy829","slot":1,"role":"primary","reason":"primary","input_bytes":225,"max_tokens":32}`,
		// v7+#1903 run, compose.log:35595
		`gateway-1                       | {"time":"2026-12-23T22:20:23.382953785Z","level":"INFO","msg":"attempt finished","request":"274e3443efedd36a7794338356f2101f","escrow":"1","nonce":257,"host":"lfxpy829","terminal":"empty_stream","nonce_finished":true,"state_divergent":false,"local_fault":false,"gateway_pressure":false,"content_chunks":0,"stream_chunks":3,"output_bytes":352,"usage_tokens":0,"max_gap_ms":0,"max_gap_at_chunk":2,"mean_gap_ms":0,"chat_frames":3,"chat_frames_signed":3,"chat_frame_token_counts":[0,0,0],"last_chunk_head":"data: {\"choices\":[{\"delta\":{},\"finish_reason\":\"stop\",\"index\":0}],\"created\":1798064423,\"id\":\"devshard-1-257\",\"model\":\"model-a\",\"object\":\"chat.completion.chunk\"}\n\n","first_chunk_head":"data: {\"choices\":[{\"delta\":{\"role\":\"assistant\"},\"finish_reason\":null,\"index\":0}],\"created\":1798064423,\"id\":\"devshard-1-257\",\"model\":\"model-a\",\"object\":\"chat.completion.chunk\"}\n\n","finish_reason":"stop","receipt_ms":12,"first_token_ms":728,"attempt_ms":744}`,
		// v7+#1903 run, compose.log:35772
		`gateway-1                       | {"time":"2026-12-23T22:20:23.510053652Z","level":"INFO","msg":"nonce committed","request":"95ae703be20d0556339911ee9116e78a","escrow":"2","nonce":245,"host":"lfxpy829","slot":1,"role":"primary","reason":"primary","input_bytes":225,"max_tokens":32}`,
		// v7+#1903 run, compose.log:35906
		`gateway-1                       | {"time":"2026-12-23T22:20:23.684163118Z","level":"INFO","msg":"attempt finished","request":"b2e2bd610163b390d68465caf6e6c95e","escrow":"1","nonce":261,"host":"lfxpy829","terminal":"empty_stream","nonce_finished":true,"state_divergent":false,"local_fault":false,"gateway_pressure":false,"content_chunks":0,"stream_chunks":3,"output_bytes":352,"usage_tokens":0,"max_gap_ms":0,"max_gap_at_chunk":2,"mean_gap_ms":0,"chat_frames":3,"chat_frames_signed":3,"chat_frame_token_counts":[0,0,0],"last_chunk_head":"data: {\"choices\":[{\"delta\":{},\"finish_reason\":\"stop\",\"index\":0}],\"created\":1798064423,\"id\":\"devshard-1-261\",\"model\":\"model-a\",\"object\":\"chat.completion.chunk\"}\n\n","first_chunk_head":"data: {\"choices\":[{\"delta\":{\"role\":\"assistant\"},\"finish_reason\":null,\"index\":0}],\"created\":1798064423,\"id\":\"devshard-1-261\",\"model\":\"model-a\",\"object\":\"chat.completion.chunk\"}\n\n","finish_reason":"stop","receipt_ms":13,"first_token_ms":539,"attempt_ms":546}`,
		// v7+#1903 run, compose.log:36010
		`gateway-1                       | {"time":"2026-12-23T22:20:23.738582946Z","level":"INFO","msg":"attempt finished","request":"95ae703be20d0556339911ee9116e78a","escrow":"2","nonce":245,"host":"lfxpy829","terminal":"empty_stream","nonce_finished":true,"state_divergent":false,"local_fault":false,"gateway_pressure":false,"content_chunks":0,"stream_chunks":3,"output_bytes":352,"usage_tokens":0,"max_gap_ms":0,"max_gap_at_chunk":2,"mean_gap_ms":0,"chat_frames":3,"chat_frames_signed":3,"chat_frame_token_counts":[0,0,0],"last_chunk_head":"data: {\"choices\":[{\"delta\":{},\"finish_reason\":\"stop\",\"index\":0}],\"created\":1798064423,\"id\":\"devshard-2-245\",\"model\":\"model-a\",\"object\":\"chat.completion.chunk\"}\n\n","first_chunk_head":"data: {\"choices\":[{\"delta\":{\"role\":\"assistant\"},\"finish_reason\":null,\"index\":0}],\"created\":1798064423,\"id\":\"devshard-2-245\",\"model\":\"model-a\",\"object\":\"chat.completion.chunk\"}\n\n","finish_reason":"stop","receipt_ms":17,"first_token_ms":219,"attempt_ms":228}`,
		// v7+#1903 run, compose.log:36118
		`gateway-1                       | {"time":"2026-12-23T22:20:23.887589417Z","level":"INFO","msg":"nonce committed","request":"1ade433ba9e46cd8264d8cf51b4d0c84","escrow":"2","nonce":249,"host":"lfxpy829","slot":1,"role":"primary","reason":"primary","input_bytes":225,"max_tokens":32}`,
		// v7+#1903 run, compose.log:36411
		`gateway-1                       | {"time":"2026-12-23T22:20:24.180917436Z","level":"INFO","msg":"attempt finished","request":"1ade433ba9e46cd8264d8cf51b4d0c84","escrow":"2","nonce":249,"host":"lfxpy829","terminal":"empty_stream","nonce_finished":true,"state_divergent":false,"local_fault":false,"gateway_pressure":false,"content_chunks":0,"stream_chunks":3,"output_bytes":352,"usage_tokens":0,"max_gap_ms":0,"max_gap_at_chunk":2,"mean_gap_ms":0,"chat_frames":3,"chat_frames_signed":3,"chat_frame_token_counts":[0,0,0],"last_chunk_head":"data: {\"choices\":[{\"delta\":{},\"finish_reason\":\"stop\",\"index\":0}],\"created\":1798064424,\"id\":\"devshard-2-249\",\"model\":\"model-a\",\"object\":\"chat.completion.chunk\"}\n\n","first_chunk_head":"data: {\"choices\":[{\"delta\":{\"role\":\"assistant\"},\"finish_reason\":null,\"index\":0}],\"created\":1798064424,\"id\":\"devshard-2-249\",\"model\":\"model-a\",\"object\":\"chat.completion.chunk\"}\n\n","finish_reason":"stop","receipt_ms":14,"first_token_ms":284,"attempt_ms":292}`,
		// v7+#1903 run, compose.log:36483
		`gateway-1                       | {"time":"2026-12-23T22:20:24.259012926Z","level":"INFO","msg":"nonce committed","request":"00f84a5e7549d456c6d7f440a5d4a3a4","escrow":"2","nonce":253,"host":"lfxpy829","slot":1,"role":"primary","reason":"primary","input_bytes":225,"max_tokens":32}`,
		// v7+#1903 run, compose.log:36775
		`gateway-1                       | {"time":"2026-12-23T22:20:24.634329751Z","level":"INFO","msg":"nonce committed","request":"816f1f75f9a14957f03ccc738f3d76f9","escrow":"1","nonce":265,"host":"lfxpy829","slot":1,"role":"primary","reason":"primary","input_bytes":225,"max_tokens":32}`,
		// v7+#1903 run, compose.log:37035
		`gateway-1                       | {"time":"2026-12-23T22:20:24.793094274Z","level":"INFO","msg":"attempt finished","request":"00f84a5e7549d456c6d7f440a5d4a3a4","escrow":"2","nonce":253,"host":"lfxpy829","terminal":"empty_stream","nonce_finished":true,"state_divergent":false,"local_fault":false,"gateway_pressure":false,"content_chunks":0,"stream_chunks":3,"output_bytes":352,"usage_tokens":0,"max_gap_ms":0,"max_gap_at_chunk":2,"mean_gap_ms":0,"chat_frames":3,"chat_frames_signed":3,"chat_frame_token_counts":[0,0,0],"last_chunk_head":"data: {\"choices\":[{\"delta\":{},\"finish_reason\":\"stop\",\"index\":0}],\"created\":1798064424,\"id\":\"devshard-2-253\",\"model\":\"model-a\",\"object\":\"chat.completion.chunk\"}\n\n","first_chunk_head":"data: {\"choices\":[{\"delta\":{\"role\":\"assistant\"},\"finish_reason\":null,\"index\":0}],\"created\":1798064424,\"id\":\"devshard-2-253\",\"model\":\"model-a\",\"object\":\"chat.completion.chunk\"}\n\n","finish_reason":"stop","receipt_ms":12,"first_token_ms":525,"attempt_ms":533}`,
		// v7+#1903 run, compose.log:37177
		`gateway-1                       | {"time":"2026-12-23T22:20:24.940308769Z","level":"INFO","msg":"attempt finished","request":"816f1f75f9a14957f03ccc738f3d76f9","escrow":"1","nonce":265,"host":"lfxpy829","terminal":"empty_stream","nonce_finished":true,"state_divergent":false,"local_fault":false,"gateway_pressure":false,"content_chunks":0,"stream_chunks":3,"output_bytes":352,"usage_tokens":0,"max_gap_ms":0,"max_gap_at_chunk":2,"mean_gap_ms":0,"chat_frames":3,"chat_frames_signed":3,"chat_frame_token_counts":[0,0,0],"last_chunk_head":"data: {\"choices\":[{\"delta\":{},\"finish_reason\":\"stop\",\"index\":0}],\"created\":1798064424,\"id\":\"devshard-1-265\",\"model\":\"model-a\",\"object\":\"chat.completion.chunk\"}\n\n","first_chunk_head":"data: {\"choices\":[{\"delta\":{\"role\":\"assistant\"},\"finish_reason\":null,\"index\":0}],\"created\":1798064424,\"id\":\"devshard-1-265\",\"model\":\"model-a\",\"object\":\"chat.completion.chunk\"}\n\n","finish_reason":"stop","receipt_ms":20,"first_token_ms":298,"attempt_ms":305}`,
		// v7+#1903 run, compose.log:37362
		`gateway-1                       | {"time":"2026-12-23T22:20:25.013022768Z","level":"INFO","msg":"nonce committed","request":"196e69a4106cf047f7b669b4e34c1825","escrow":"1","nonce":269,"host":"lfxpy829","slot":1,"role":"primary","reason":"primary","input_bytes":225,"max_tokens":32}`,
		// v7+#1903 run, compose.log:37448
		`gateway-1                       | {"time":"2026-12-23T22:20:25.205411126Z","level":"INFO","msg":"attempt finished","request":"196e69a4106cf047f7b669b4e34c1825","escrow":"1","nonce":269,"host":"lfxpy829","terminal":"empty_stream","nonce_finished":true,"state_divergent":false,"local_fault":false,"gateway_pressure":false,"content_chunks":0,"stream_chunks":3,"output_bytes":352,"usage_tokens":0,"max_gap_ms":0,"max_gap_at_chunk":2,"mean_gap_ms":0,"chat_frames":3,"chat_frames_signed":3,"chat_frame_token_counts":[0,0,0],"last_chunk_head":"data: {\"choices\":[{\"delta\":{},\"finish_reason\":\"stop\",\"index\":0}],\"created\":1798064425,\"id\":\"devshard-1-269\",\"model\":\"model-a\",\"object\":\"chat.completion.chunk\"}\n\n","first_chunk_head":"data: {\"choices\":[{\"delta\":{\"role\":\"assistant\"},\"finish_reason\":null,\"index\":0}],\"created\":1798064425,\"id\":\"devshard-1-269\",\"model\":\"model-a\",\"object\":\"chat.completion.chunk\"}\n\n","finish_reason":"stop","receipt_ms":13,"first_token_ms":181,"attempt_ms":192}`,
		// v7+#1903 run, compose.log:37616
		`gateway-1                       | {"time":"2026-12-23T22:20:25.389313044Z","level":"INFO","msg":"nonce committed","request":"b5ba168fb0a7f2d28634c58ef32e0fdf","escrow":"2","nonce":257,"host":"lfxpy829","slot":1,"role":"primary","reason":"primary_suspicious","input_bytes":231,"max_tokens":32}`,
		// v7+#1903 run, compose.log:37721
		`gateway-1                       | {"time":"2026-12-23T22:20:25.401840641Z","level":"INFO","msg":"nonce committed","request":"b5ba168fb0a7f2d28634c58ef32e0fdf","escrow":"2","nonce":258,"host":"srqkwrf2","slot":2,"role":"speculative","reason":"primary_suspicious","input_bytes":231,"max_tokens":32}`,
		// v7+#1903 run, compose.log:37757
		`gateway-1                       | {"time":"2026-12-23T22:20:25.429048735Z","level":"INFO","msg":"attempt finished","request":"b5ba168fb0a7f2d28634c58ef32e0fdf","escrow":"2","nonce":258,"host":"srqkwrf2","terminal":"error_stream","nonce_finished":true,"state_divergent":false,"local_fault":false,"gateway_pressure":false,"content_chunks":1,"stream_chunks":2,"output_bytes":136,"usage_tokens":0,"chat_frames":4,"chat_frames_signed":4,"chat_frame_token_counts":[0,0,0,0],"receipt_ms":16,"first_token_ms":18,"attempt_ms":26}`,
		// v7+#1903 run, compose.log:37767
		`gateway-1                       | {"time":"2026-12-23T22:20:25.448247395Z","level":"INFO","msg":"attempt finished","request":"b5ba168fb0a7f2d28634c58ef32e0fdf","escrow":"2","nonce":257,"host":"lfxpy829","terminal":"error_stream","nonce_finished":true,"state_divergent":false,"local_fault":false,"gateway_pressure":false,"content_chunks":1,"stream_chunks":2,"output_bytes":136,"usage_tokens":0,"chat_frames":4,"chat_frames_signed":4,"chat_frame_token_counts":[0,0,0,0],"receipt_ms":28,"first_token_ms":31,"attempt_ms":41}`,
		// v7+#1903 run, compose.log:37768
		`gateway-1                       | {"time":"2026-12-23T22:20:25.448388196Z","level":"INFO","msg":"nonce committed","request":"b5ba168fb0a7f2d28634c58ef32e0fdf","escrow":"2","nonce":259,"host":"w2wqrhth","slot":3,"role":"speculative","reason":"suspicious_host","input_bytes":231,"max_tokens":32}`,
		// v7+#1903 run, compose.log:37772
		`gateway-1                       | {"time":"2026-12-23T22:20:25.480302214Z","level":"INFO","msg":"attempt finished","request":"b5ba168fb0a7f2d28634c58ef32e0fdf","escrow":"2","nonce":259,"host":"w2wqrhth","terminal":"error_stream","nonce_finished":true,"state_divergent":false,"local_fault":false,"gateway_pressure":false,"content_chunks":1,"stream_chunks":2,"output_bytes":136,"usage_tokens":0,"chat_frames":4,"chat_frames_signed":4,"chat_frame_token_counts":[0,0,0,0],"receipt_ms":16,"first_token_ms":21,"attempt_ms":30}`,
		// v7+#1903 run, compose.log:38474
		`gateway-1                       | {"time":"2026-12-23T22:20:26.089047382Z","level":"WARN","msg":"host withheld from routing","host":"lfxpy829","model":"model-a","reason":"consecutive_failures","ejection_count":1,"consecutive_failures":5,"failure_rate":0.04388661357738867,"failure_volume":113.82677814738206,"withheld_for_ms":30000}`,
	)
	var requests []RequestResult
	for _, line := range []string{
		// v7+#1903 run, requests.jsonl:486
		`{"request_id":"faults-attribution-1515-000481","gateway_request_id":"274e3443efedd36a7794338356f2101f","started_at":"2026-12-23T22:20:22.624147421Z","duration":2064094794,"status":200,"outcome":"completed","model":"model-a","max_tokens":32}`,
		// v7+#1903 run, requests.jsonl:487
		`{"request_id":"faults-attribution-1515-000485","gateway_request_id":"b2e2bd610163b390d68465caf6e6c95e","started_at":"2026-12-23T22:20:23.124040168Z","duration":1733185945,"status":200,"outcome":"completed","model":"model-a","max_tokens":32}`,
		// v7+#1903 run, requests.jsonl:490
		`{"request_id":"faults-attribution-1515-000491","gateway_request_id":"1ade433ba9e46cd8264d8cf51b4d0c84","started_at":"2026-12-23T22:20:23.874879538Z","duration":1274801867,"status":200,"outcome":"completed","model":"model-a","max_tokens":32}`,
		// v7+#1903 run, requests.jsonl:493
		`{"client_refusal_status":422,"request_id":"faults-attribution-1515-000503","gateway_request_id":"b5ba168fb0a7f2d28634c58ef32e0fdf","started_at":"2026-12-23T22:20:25.374562946Z","duration":106881839,"status":422,"outcome":"error","error":"{\"error\":{\"message\":\"an upstream host rejected the request: invalid test prompt\"}}\n","error_category":"http_422","model":"model-a","max_tokens":32}`,
		// v7+#1903 run, requests.jsonl:495
		`{"request_id":"faults-attribution-1515-000494","gateway_request_id":"00f84a5e7549d456c6d7f440a5d4a3a4","started_at":"2026-12-23T22:20:24.24979428Z","duration":1491052449,"status":200,"outcome":"completed","model":"model-a","max_tokens":32}`,
		// v7+#1903 run, requests.jsonl:499
		`{"request_id":"faults-attribution-1515-000497","gateway_request_id":"816f1f75f9a14957f03ccc738f3d76f9","started_at":"2026-12-23T22:20:24.624857063Z","duration":1464676804,"status":200,"outcome":"completed","model":"model-a","max_tokens":32}`,
		// v7+#1903 run, requests.jsonl:500
		`{"request_id":"faults-attribution-1515-000488","gateway_request_id":"95ae703be20d0556339911ee9116e78a","started_at":"2026-12-23T22:20:23.499310272Z","duration":2616439680,"status":200,"outcome":"completed","model":"model-a","max_tokens":32}`,
		// v7+#1903 run, requests.jsonl:503
		`{"request_id":"faults-attribution-1515-000500","gateway_request_id":"196e69a4106cf047f7b669b4e34c1825","started_at":"2026-12-23T22:20:24.999403601Z","duration":1554789929,"status":200,"outcome":"completed","model":"model-a","max_tokens":32}`,
	} {
		var request RequestResult
		require.NoError(t, json.Unmarshal([]byte(line), &request))
		requests = append(requests, request)
	}
	started := parseLogTime(t, "2026-12-23T22:19:22.365500748Z")
	start, end := parseLogTime(t, "2026-12-23T22:20:22.623905219Z"), parseLogTime(t, "2026-12-23T22:21:52.625307058Z") // events.json, empty-execution
	evidence.GatewayFirst = parseLogTime(t, "2026-12-23T22:19:16.577775151Z")
	evidence.CapturedAt = parseLogTime(t, "2026-12-23T22:41:29.053129068Z")
	evidence.JournalComplete, evidence.VotesComplete = true, true
	// v7+#1903 run, run-inputs.json, invariants.attribution.sealed_inferences["2"]["257".."259"].
	var records map[string]DebugInference
	require.NoError(t, json.Unmarshal([]byte(`{"257":{"status":"finished","executor_slot":1,"model":"model-a","actual_cost":0,"reserved_cost":26300,"started_at":0},"258":{"status":"finished","executor_slot":2,"model":"model-a","actual_cost":0,"reserved_cost":26300,"started_at":0},"259":{"status":"finished","executor_slot":3,"model":"model-a","actual_cost":0,"reserved_cost":26300,"started_at":0}}`), &records))
	evidence.InferenceReads = map[string]attributionInferenceRead{"2": {At: parseLogTime(t, "2026-12-23T22:42:14.904613779Z"), Nonce: 922, Sealed: true, Source: "gateway_retained_storage"}}
	evidence.SealedInferences = map[string]map[string]DebugInference{"2": records}
	in := InvariantInputs{
		Started: started, Workload: 3 * time.Minute, Attribution: evidence,
		Settings: invariantSettings{Grace: 190 * time.Second}, ClientErrorsEnabled: true, ExpectedClientRefusalStatuses: []int{422},
		Hosts: []InvariantHost{
			{ID: "versiond-2", Participant: "gonka1ulgucx0hwwxwp65kyru3pwsh3u5c7slfxpy829"},
			{ID: "versiond-3", Participant: "gonka1k50z38kkudhn37eal2ttmzmfyujatssrqkwrf2"},
			{ID: "versiond-4", Participant: "gonka1lhnyqmj6rqv3cly2hnh8jqgfcvdl86w2wqrhth"},
		},
		NodeHosts: nodes, Requests: requests,
		Events:    []EventRecord{{ID: "empty-execution", Action: mlFaultAction, Target: "mock-openai-2", StartedAt: &start, EndedAt: &end, Params: map[string]any{"patch": map[string]any{"empty_execution_stream": true}}}},
		Escrows:   []ledgerface.EscrowView{{ID: 2, Settled: true}},
		SettleTxs: []ledgerface.TxView{{Settle: &ledgerface.SettleTxView{EscrowID: 2, Nonce: 922, HostStats: []ledgerface.SettleHostStatView{{SlotID: 1}, {SlotID: 2}, {SlotID: 3}}}}},
		Metrics: []MetricsSample{
			{At: started, Target: gatewayService, Values: map[string]float64{"process_start_time_seconds": 1798064355.76}},
			{At: evidence.CapturedAt, Target: gatewayService, Values: map[string]float64{"process_start_time_seconds": 1798064355.76}},
		},
		DapiHosts: []DapiHostSample{{At: evidence.CapturedAt, Hosts: map[string]DapiHostRow{
			"versiond-2": {Allocations: 8, NodeAllocations: map[string]uint64{"mock-openai-2": 8}},
			"versiond-3": {Allocations: 1, NodeAllocations: map[string]uint64{"mock-openai-3": 1}},
			"versiond-4": {Allocations: 1, NodeAllocations: map[string]uint64{"mock-openai-4": 1}},
		}}},
	}
	checkPenalty(t, in, quarantineOnlyInFaultWindows, "")
	checkPenalty(t, in, clientErrorAnswered4xx, "")
}

// 1. Load a completed HTTP 400 refusal and the executor's full inference list from a resident escrow.
// 2. Supply matching host statistics at later nonces and an inference read with no signature quorum.
// 3. Require the inference and host statistics to establish zero penalties without missing evidence.
// 4. Keep only two host samples from the four-slot group and require the evidence to be insufficient.
func TestRealResidentRefusalWithoutLatestSignatureQuorum(t *testing.T) {
	nodes := map[string]string{"mock-openai-3": "versiond-3"}
	evidence := readLogSliceForNodes(t, nodes,
		// v7+#1903 run, compose.log:287
		`mock-openai-3-1  | {"msg":"mock ML attribution fault","time":"2026-12-23T22:27:41.650037377Z","started_at":"2026-12-23T22:27:41.649982297Z","load_request":"faults-attribution-1515-003993","request_id":"88dea57dee129e9186b3a8fc9a7ffe3b","seed":102,"kind":"client","status":400}`,
		// v7+#1903 run, compose.log:77666
		`versiond-3-1                    | {"time":"2026-12-23T22:27:41.654974268Z","level":"INFO","msg":"devshard request terminal","binary_version":"0.2.18-v7-loadtest","request_id":"88dea57dee129e9186b3a8fc9a7ffe3b","escrow_id":"6","stage":"terminal","where":"request.terminal","binary":"0.2.18-v7-loadtest","version":"v7","mode":"standalone","reason":"ok","terminal":"finish_published","inference_id":102,"nonce":102,"request_id":"88dea57dee129e9186b3a8fc9a7ffe3b"}`,
		// v7+#1903 run, compose.log:164111
		`gateway-1                       | {"time":"2026-12-23T22:27:41.632052432Z","level":"INFO","msg":"nonce committed","request":"88dea57dee129e9186b3a8fc9a7ffe3b","escrow":"6","nonce":102,"host":"srqkwrf2","slot":2,"role":"primary","reason":"primary","input_bytes":231,"max_tokens":32}`,
		// v7+#1903 run, compose.log:164113
		`gateway-1                       | {"time":"2026-12-23T22:27:41.660344843Z","level":"INFO","msg":"attempt finished","request":"88dea57dee129e9186b3a8fc9a7ffe3b","escrow":"6","nonce":102,"host":"srqkwrf2","terminal":"error_stream","nonce_finished":true,"state_divergent":false,"local_fault":false,"gateway_pressure":false,"content_chunks":1,"stream_chunks":2,"output_bytes":136,"usage_tokens":0,"chat_frames":4,"chat_frames_signed":4,"chat_frame_token_counts":[0,0,0,0],"receipt_ms":17,"first_token_ms":20,"attempt_ms":26}`,
	)
	var request RequestResult
	// v7+#1903 run, requests.jsonl:3983
	require.NoError(t, json.Unmarshal([]byte(`{"client_refusal_status":400,"request_id":"faults-attribution-1515-003993","gateway_request_id":"88dea57dee129e9186b3a8fc9a7ffe3b","started_at":"2026-12-23T22:27:41.624869998Z","duration":35892129,"status":400,"outcome":"error","error":"{\"error\":{\"message\":\"an upstream host rejected the request: invalid test prompt\"}}\n","error_category":"http_400","model":"model-a","max_tokens":32}`), &request))
	// v7+#1903 run, run-inputs.json, invariants.inferences["6"], projected to its complete executor_slot=2 list.
	var records map[string]DebugInference
	require.NoError(t, json.Unmarshal([]byte(`{
		"30":{"status":"finished","executor_slot":2,"model":"model-a","actual_cost":9600,"reserved_cost":25700,"started_at":1798064840},
		"34":{"status":"finished","executor_slot":2,"model":"model-a","actual_cost":9600,"reserved_cost":25700,"started_at":1798064852},
		"38":{"status":"finished","executor_slot":2,"model":"model-a","actual_cost":9600,"reserved_cost":25700,"started_at":1798064852},
		"42":{"status":"finished","executor_slot":2,"model":"model-a","actual_cost":9600,"reserved_cost":25700,"started_at":1798064854},
		"46":{"status":"finished","executor_slot":2,"model":"model-a","actual_cost":9600,"reserved_cost":25700,"started_at":1798064854},
		"50":{"status":"finished","executor_slot":2,"model":"model-a","actual_cost":9600,"reserved_cost":25700,"started_at":1798064855},
		"54":{"status":"finished","executor_slot":2,"model":"model-a","actual_cost":9600,"reserved_cost":25700,"started_at":1798064855},
		"58":{"status":"finished","executor_slot":2,"model":"model-a","actual_cost":9600,"reserved_cost":25700,"started_at":1798064856},
		"62":{"status":"finished","executor_slot":2,"model":"model-a","actual_cost":9600,"reserved_cost":25700,"started_at":1798064856},
		"66":{"status":"finished","executor_slot":2,"model":"model-a","actual_cost":9600,"reserved_cost":25700,"started_at":1798064857},
		"70":{"status":"finished","executor_slot":2,"model":"model-a","actual_cost":9600,"reserved_cost":25700,"started_at":1798064857},
		"74":{"status":"finished","executor_slot":2,"model":"model-a","actual_cost":9600,"reserved_cost":25700,"started_at":1798064857},
		"78":{"status":"finished","executor_slot":2,"model":"model-a","actual_cost":9600,"reserved_cost":25700,"started_at":1798064858},
		"82":{"status":"finished","executor_slot":2,"model":"model-a","actual_cost":9600,"reserved_cost":25700,"started_at":1798064858},
		"86":{"status":"finished","executor_slot":2,"model":"model-a","actual_cost":9600,"reserved_cost":25700,"started_at":1798064859},
		"90":{"status":"finished","executor_slot":2,"model":"model-a","actual_cost":9600,"reserved_cost":25700,"started_at":1798064859},
		"94":{"status":"finished","executor_slot":2,"model":"model-a","actual_cost":9600,"reserved_cost":25700,"started_at":1798064860},
		"98":{"status":"finished","executor_slot":2,"model":"model-a","actual_cost":9600,"reserved_cost":25700,"started_at":1798064860},
		"102":{"status":"finished","executor_slot":2,"model":"model-a","actual_cost":0,"reserved_cost":26300,"started_at":1798064861},
		"106":{"status":"finished","executor_slot":2,"model":"model-a","actual_cost":9600,"reserved_cost":25700,"started_at":1798064861},
		"110":{"status":"finished","executor_slot":2,"model":"model-a","actual_cost":9600,"reserved_cost":25700,"started_at":1798064862},
		"114":{"status":"finished","executor_slot":2,"model":"model-a","actual_cost":0,"reserved_cost":26300,"started_at":1798064862},
		"118":{"status":"finished","executor_slot":2,"model":"model-a","actual_cost":9600,"reserved_cost":25700,"started_at":1798064863},
		"122":{"status":"finished","executor_slot":2,"model":"model-a","actual_cost":9600,"reserved_cost":25700,"started_at":1798064863},
		"126":{"status":"finished","executor_slot":2,"model":"model-a","actual_cost":9600,"reserved_cost":25700,"started_at":1798064864},
		"130":{"status":"finished","executor_slot":2,"model":"model-a","actual_cost":0,"reserved_cost":26300,"started_at":1798064864},
		"134":{"status":"finished","executor_slot":2,"model":"model-a","actual_cost":9600,"reserved_cost":25700,"started_at":1798064865},
		"138":{"status":"finished","executor_slot":2,"model":"model-a","actual_cost":9600,"reserved_cost":25700,"started_at":1798064865},
		"142":{"status":"finished","executor_slot":2,"model":"model-a","actual_cost":9600,"reserved_cost":25700,"started_at":1798064866},
		"146":{"status":"finished","executor_slot":2,"model":"model-a","actual_cost":9600,"reserved_cost":25700,"started_at":1798064866},
		"150":{"status":"finished","executor_slot":2,"model":"model-a","actual_cost":9600,"reserved_cost":25700,"started_at":1798064867},
		"154":{"status":"finished","executor_slot":2,"model":"model-a","actual_cost":9600,"reserved_cost":25700,"started_at":1798064867},
		"158":{"status":"finished","executor_slot":2,"model":"model-a","actual_cost":9600,"reserved_cost":25700,"started_at":1798064868},
		"162":{"status":"finished","executor_slot":2,"model":"model-a","actual_cost":9600,"reserved_cost":25700,"started_at":1798064868},
		"166":{"status":"finished","executor_slot":2,"model":"model-a","actual_cost":9600,"reserved_cost":25700,"started_at":1798064869},
		"170":{"status":"finished","executor_slot":2,"model":"model-a","actual_cost":9600,"reserved_cost":25700,"started_at":1798064869},
		"174":{"status":"finished","executor_slot":2,"model":"model-a","actual_cost":9600,"reserved_cost":25700,"started_at":1798064870},
		"178":{"status":"finished","executor_slot":2,"model":"model-a","actual_cost":9600,"reserved_cost":25700,"started_at":1798064870},
		"182":{"status":"finished","executor_slot":2,"model":"model-a","actual_cost":9600,"reserved_cost":25700,"started_at":1798064871},
		"186":{"status":"finished","executor_slot":2,"model":"model-a","actual_cost":9600,"reserved_cost":25700,"started_at":1798064871},
		"190":{"status":"finished","executor_slot":2,"model":"model-a","actual_cost":9600,"reserved_cost":25700,"started_at":1798064872},
		"194":{"status":"finished","executor_slot":2,"model":"model-a","actual_cost":9600,"reserved_cost":25700,"started_at":1798064872},
		"198":{"status":"finished","executor_slot":2,"model":"model-a","actual_cost":9600,"reserved_cost":25700,"started_at":1798064872},
		"202":{"status":"finished","executor_slot":2,"model":"model-a","actual_cost":9600,"reserved_cost":25700,"started_at":1798064873},
		"206":{"status":"finished","executor_slot":2,"model":"model-a","actual_cost":9600,"reserved_cost":25700,"started_at":1798064873},
		"210":{"status":"finished","executor_slot":2,"model":"model-a","actual_cost":9600,"reserved_cost":25700,"started_at":1798064874},
		"214":{"status":"finished","executor_slot":2,"model":"model-a","actual_cost":9600,"reserved_cost":25700,"started_at":1798064874},
		"218":{"status":"finished","executor_slot":2,"model":"model-a","actual_cost":9600,"reserved_cost":25700,"started_at":1798064875},
		"222":{"status":"finished","executor_slot":2,"model":"model-a","actual_cost":9600,"reserved_cost":25700,"started_at":1798064875},
		"226":{"status":"finished","executor_slot":2,"model":"model-a","actual_cost":9600,"reserved_cost":25700,"started_at":1798064876},
		"230":{"status":"finished","executor_slot":2,"model":"model-a","actual_cost":9600,"reserved_cost":25700,"started_at":1798064876},
		"234":{"status":"finished","executor_slot":2,"model":"model-a","actual_cost":9600,"reserved_cost":25700,"started_at":1798064877},
		"238":{"status":"finished","executor_slot":2,"model":"model-a","actual_cost":9600,"reserved_cost":25700,"started_at":1798064877},
		"242":{"status":"finished","executor_slot":2,"model":"model-a","actual_cost":9600,"reserved_cost":25700,"started_at":1798064878},
		"246":{"status":"finished","executor_slot":2,"model":"model-a","actual_cost":9600,"reserved_cost":25700,"started_at":1798064878},
		"250":{"status":"finished","executor_slot":2,"model":"model-a","actual_cost":9600,"reserved_cost":25700,"started_at":1798064879},
		"254":{"status":"finished","executor_slot":2,"model":"model-a","actual_cost":9600,"reserved_cost":25700,"started_at":1798064879},
		"258":{"status":"finished","executor_slot":2,"model":"model-a","actual_cost":9600,"reserved_cost":25700,"started_at":1798064880},
		"262":{"status":"finished","executor_slot":2,"model":"model-a","actual_cost":9600,"reserved_cost":25700,"started_at":1798064880},
		"266":{"status":"finished","executor_slot":2,"model":"model-a","actual_cost":9600,"reserved_cost":25700,"started_at":1798064881},
		"270":{"status":"finished","executor_slot":2,"model":"model-a","actual_cost":9600,"reserved_cost":25700,"started_at":1798064881},
		"274":{"status":"finished","executor_slot":2,"model":"model-a","actual_cost":9600,"reserved_cost":25700,"started_at":1798064882},
		"278":{"status":"finished","executor_slot":2,"model":"model-a","actual_cost":9600,"reserved_cost":25700,"started_at":1798064882},
		"282":{"status":"finished","executor_slot":2,"model":"model-a","actual_cost":9600,"reserved_cost":25700,"started_at":1798064883},
		"286":{"status":"finished","executor_slot":2,"model":"model-a","actual_cost":9600,"reserved_cost":25700,"started_at":1798064883},
		"290":{"status":"finished","executor_slot":2,"model":"model-a","actual_cost":9600,"reserved_cost":25700,"started_at":1798064884},
		"294":{"status":"finished","executor_slot":2,"model":"model-a","actual_cost":9600,"reserved_cost":25700,"started_at":1798064884},
		"298":{"status":"finished","executor_slot":2,"model":"model-a","actual_cost":9600,"reserved_cost":25700,"started_at":1798064885},
		"302":{"status":"finished","executor_slot":2,"model":"model-a","actual_cost":9600,"reserved_cost":25700,"started_at":1798064885},
		"306":{"status":"finished","executor_slot":2,"model":"model-a","actual_cost":9600,"reserved_cost":25700,"started_at":1798064886},
		"310":{"status":"finished","executor_slot":2,"model":"model-a","actual_cost":9600,"reserved_cost":25700,"started_at":1798064886},
		"314":{"status":"finished","executor_slot":2,"model":"model-a","actual_cost":9600,"reserved_cost":25700,"started_at":1798064887},
		"318":{"status":"finished","executor_slot":2,"model":"model-a","actual_cost":9600,"reserved_cost":25700,"started_at":1798064887},
		"322":{"status":"finished","executor_slot":2,"model":"model-a","actual_cost":9600,"reserved_cost":25700,"started_at":1798064888},
		"326":{"status":"finished","executor_slot":2,"model":"model-a","actual_cost":9600,"reserved_cost":25700,"started_at":1798064888},
		"330":{"status":"finished","executor_slot":2,"model":"model-a","actual_cost":9600,"reserved_cost":25700,"started_at":1798064889},
		"334":{"status":"finished","executor_slot":2,"model":"model-a","actual_cost":9600,"reserved_cost":25700,"started_at":1798064889},
		"338":{"status":"finished","executor_slot":2,"model":"model-a","actual_cost":9600,"reserved_cost":25700,"started_at":1798064890},
		"342":{"status":"finished","executor_slot":2,"model":"model-a","actual_cost":9600,"reserved_cost":25700,"started_at":1798064890},
		"346":{"status":"finished","executor_slot":2,"model":"model-a","actual_cost":9600,"reserved_cost":25700,"started_at":1798064891},
		"350":{"status":"finished","executor_slot":2,"model":"model-a","actual_cost":9600,"reserved_cost":25700,"started_at":1798064891},
		"354":{"status":"finished","executor_slot":2,"model":"model-a","actual_cost":9600,"reserved_cost":25700,"started_at":1798064892},
		"358":{"status":"finished","executor_slot":2,"model":"model-a","actual_cost":9600,"reserved_cost":25700,"started_at":1798064892},
		"362":{"status":"finished","executor_slot":2,"model":"model-a","actual_cost":9600,"reserved_cost":25700,"started_at":1798064892},
		"366":{"status":"finished","executor_slot":2,"model":"model-a","actual_cost":9600,"reserved_cost":25700,"started_at":1798064893},
		"370":{"status":"finished","executor_slot":2,"model":"model-a","actual_cost":9600,"reserved_cost":25700,"started_at":1798064894},
		"374":{"status":"finished","executor_slot":2,"model":"model-a","actual_cost":0,"reserved_cost":26300,"started_at":1798064894},
		"378":{"status":"finished","executor_slot":2,"model":"model-a","actual_cost":9600,"reserved_cost":25700,"started_at":1798064895},
		"382":{"status":"finished","executor_slot":2,"model":"model-a","actual_cost":9600,"reserved_cost":25700,"started_at":1798064895},
		"386":{"status":"finished","executor_slot":2,"model":"model-a","actual_cost":9600,"reserved_cost":25700,"started_at":1798064895},
		"390":{"status":"finished","executor_slot":2,"model":"model-a","actual_cost":9600,"reserved_cost":25700,"started_at":1798064896},
		"394":{"status":"finished","executor_slot":2,"model":"model-a","actual_cost":9600,"reserved_cost":25700,"started_at":1798064897},
		"398":{"status":"finished","executor_slot":2,"model":"model-a","actual_cost":9600,"reserved_cost":25700,"started_at":1798064897},
		"402":{"status":"finished","executor_slot":2,"model":"model-a","actual_cost":9600,"reserved_cost":25700,"started_at":1798064897},
		"406":{"status":"finished","executor_slot":2,"model":"model-a","actual_cost":9600,"reserved_cost":25700,"started_at":1798064898},
		"410":{"status":"finished","executor_slot":2,"model":"model-a","actual_cost":9600,"reserved_cost":25700,"started_at":1798064899},
		"414":{"status":"finished","executor_slot":2,"model":"model-a","actual_cost":9600,"reserved_cost":25700,"started_at":1798064899},
		"418":{"status":"finished","executor_slot":2,"model":"model-a","actual_cost":9600,"reserved_cost":25700,"started_at":1798064900},
		"422":{"status":"finished","executor_slot":2,"model":"model-a","actual_cost":9600,"reserved_cost":25700,"started_at":1798064900},
		"426":{"status":"finished","executor_slot":2,"model":"model-a","actual_cost":9600,"reserved_cost":25700,"started_at":1798064901},
		"430":{"status":"finished","executor_slot":2,"model":"model-a","actual_cost":9600,"reserved_cost":25700,"started_at":1798064901},
		"434":{"status":"finished","executor_slot":2,"model":"model-a","actual_cost":9600,"reserved_cost":25700,"started_at":1798064901},
		"470":{"status":"finished","executor_slot":2,"model":"model-a","actual_cost":9600,"reserved_cost":25700,"started_at":1798064963},
		"506":{"status":"finished","executor_slot":2,"model":"model-a","actual_cost":9600,"reserved_cost":25700,"started_at":1798065063},
		"526":{"status":"finished","executor_slot":2,"model":"model-a","actual_cost":9600,"reserved_cost":25700,"started_at":1798065117},
		"550":{"status":"finished","executor_slot":2,"model":"model-a","actual_cost":9600,"reserved_cost":25700,"started_at":1798065184},
		"554":{"status":"finished","executor_slot":2,"model":"model-a","actual_cost":9600,"reserved_cost":25700,"started_at":1798065204},
		"582":{"status":"finished","executor_slot":2,"model":"model-a","actual_cost":9600,"reserved_cost":25700,"started_at":1798065266},
		"606":{"status":"finished","executor_slot":2,"model":"model-a","actual_cost":9600,"reserved_cost":25700,"started_at":1798065333},
		"626":{"status":"finished","executor_slot":2,"model":"model-a","actual_cost":9600,"reserved_cost":25700,"started_at":1798065387},
		"650":{"status":"finished","executor_slot":2,"model":"model-a","actual_cost":9600,"reserved_cost":25700,"started_at":1798065453},
		"658":{"status":"finished","executor_slot":2,"model":"model-a","actual_cost":9600,"reserved_cost":25700,"started_at":1798065471},
		"662":{"status":"finished","executor_slot":2,"model":"model-a","actual_cost":9600,"reserved_cost":25700,"started_at":1798065482},
		"682":{"status":"finished","executor_slot":2,"model":"model-a","actual_cost":9600,"reserved_cost":25700,"started_at":1798065537},
		"706":{"status":"finished","executor_slot":2,"model":"model-a","actual_cost":9600,"reserved_cost":25700,"started_at":1798065603}
	}`), &records))
	var stats []HostStatsSample
	for _, line := range []string{
		// v7+#1903 run, host-stats.jsonl:1003
		`{"at":"2026-12-23T22:41:27.95921871Z","host":"versiond-0","participant":"gonka1tt64z9ehpaxhv2crqezqxwxxx5wtshn3v2g94m","kind":"shard","escrow_id":"6","nonce":717,"state_root":"v7","host_stats":{"0":{"missed":0,"invalid":0,"cost":1027200},"1":{"missed":0,"invalid":0,"cost":1200000},"2":{"missed":0,"invalid":0,"cost":1065600},"3":{"missed":0,"invalid":0,"cost":1137900}},"group":[{"SlotID":0,"ValidatorAddress":"gonka1tt64z9ehpaxhv2crqezqxwxxx5wtshn3v2g94m"},{"SlotID":1,"ValidatorAddress":"gonka1ulgucx0hwwxwp65kyru3pwsh3u5c7slfxpy829"},{"SlotID":2,"ValidatorAddress":"gonka1k50z38kkudhn37eal2ttmzmfyujatssrqkwrf2"},{"SlotID":3,"ValidatorAddress":"gonka1lhnyqmj6rqv3cly2hnh8jqgfcvdl86w2wqrhth"}]}`,
		// v7+#1903 run, host-stats.jsonl:1011
		`{"at":"2026-12-23T22:41:27.95916479Z","host":"versiond-2","participant":"gonka1ulgucx0hwwxwp65kyru3pwsh3u5c7slfxpy829","kind":"shard","escrow_id":"6","nonce":717,"state_root":"v7","host_stats":{"0":{"missed":0,"invalid":0,"cost":1027200},"1":{"missed":0,"invalid":0,"cost":1200000},"2":{"missed":0,"invalid":0,"cost":1065600},"3":{"missed":0,"invalid":0,"cost":1137900}},"group":[{"SlotID":0,"ValidatorAddress":"gonka1tt64z9ehpaxhv2crqezqxwxxx5wtshn3v2g94m"},{"SlotID":1,"ValidatorAddress":"gonka1ulgucx0hwwxwp65kyru3pwsh3u5c7slfxpy829"},{"SlotID":2,"ValidatorAddress":"gonka1k50z38kkudhn37eal2ttmzmfyujatssrqkwrf2"},{"SlotID":3,"ValidatorAddress":"gonka1lhnyqmj6rqv3cly2hnh8jqgfcvdl86w2wqrhth"}]}`,
		// v7+#1903 run, host-stats.jsonl:1015
		`{"at":"2026-12-23T22:41:27.95918539Z","host":"versiond-3","participant":"gonka1k50z38kkudhn37eal2ttmzmfyujatssrqkwrf2","kind":"shard","escrow_id":"6","nonce":718,"state_root":"v7","host_stats":{"0":{"missed":0,"invalid":0,"cost":1027200},"1":{"missed":0,"invalid":0,"cost":1200000},"2":{"missed":0,"invalid":0,"cost":1065600},"3":{"missed":0,"invalid":0,"cost":1137900}},"group":[{"SlotID":0,"ValidatorAddress":"gonka1tt64z9ehpaxhv2crqezqxwxxx5wtshn3v2g94m"},{"SlotID":1,"ValidatorAddress":"gonka1ulgucx0hwwxwp65kyru3pwsh3u5c7slfxpy829"},{"SlotID":2,"ValidatorAddress":"gonka1k50z38kkudhn37eal2ttmzmfyujatssrqkwrf2"},{"SlotID":3,"ValidatorAddress":"gonka1lhnyqmj6rqv3cly2hnh8jqgfcvdl86w2wqrhth"}]}`,
		// v7+#1903 run, host-stats.jsonl:1019
		`{"at":"2026-12-23T22:41:27.959135709Z","host":"versiond-4","participant":"gonka1lhnyqmj6rqv3cly2hnh8jqgfcvdl86w2wqrhth","kind":"shard","escrow_id":"6","nonce":723,"state_root":"v7","host_stats":{"0":{"missed":0,"invalid":0,"cost":1027200},"1":{"missed":0,"invalid":0,"cost":1200000},"2":{"missed":0,"invalid":0,"cost":1065600},"3":{"missed":0,"invalid":0,"cost":1137900}},"group":[{"SlotID":0,"ValidatorAddress":"gonka1tt64z9ehpaxhv2crqezqxwxxx5wtshn3v2g94m"},{"SlotID":1,"ValidatorAddress":"gonka1ulgucx0hwwxwp65kyru3pwsh3u5c7slfxpy829"},{"SlotID":2,"ValidatorAddress":"gonka1k50z38kkudhn37eal2ttmzmfyujatssrqkwrf2"},{"SlotID":3,"ValidatorAddress":"gonka1lhnyqmj6rqv3cly2hnh8jqgfcvdl86w2wqrhth"}]}`,
	} {
		var row HostStatsSample
		require.NoError(t, json.Unmarshal([]byte(line), &row))
		stats = append(stats, row)
	}
	evidence.CapturedAt = parseLogTime(t, "2026-12-23T22:41:29.053129068Z")
	// v7+#1903 run, run-inputs.json, invariants.attribution.inference_reads["6"].
	require.NoError(t, json.Unmarshal([]byte(`{"6":{"at":"2026-12-23T22:41:54.379608678Z","nonce":0,"sealed":false,"error":"current state not signed by a quorum at the inference nonce"}}`), &evidence.InferenceReads))
	in := InvariantInputs{
		Attribution: evidence, Requests: []RequestResult{request}, HostStats: stats,
		Hosts: []InvariantHost{
			{ID: "versiond-0", Participant: "gonka1tt64z9ehpaxhv2crqezqxwxxx5wtshn3v2g94m"},
			{ID: "versiond-2", Participant: "gonka1ulgucx0hwwxwp65kyru3pwsh3u5c7slfxpy829"},
			{ID: "versiond-3", Participant: "gonka1k50z38kkudhn37eal2ttmzmfyujatssrqkwrf2"},
			{ID: "versiond-4", Participant: "gonka1lhnyqmj6rqv3cly2hnh8jqgfcvdl86w2wqrhth"},
		},
		NodeHosts: nodes, Inferences: map[string]map[string]DebugInference{"6": records},
		Devshards: []GatewayDevshard{{ID: "6", Resident: true, Nonce: 724}},
	}
	c := newInvariantContext(in)
	result := penaltyResult{}
	require.Len(t, evidence.Commits, 1)
	require.True(t, c.judgePenaltyNonce(newPenaltyIndex(c), &result, evidence.Commits[0], false, true), result.Unavailable)
	require.Empty(t, result.Unavailable)
	require.Empty(t, result.Violations)

	// Two agreeing hosts are below the quorum of a four-slot group.
	in.HostStats = in.HostStats[:2]
	c = newInvariantContext(in)
	result = penaltyResult{}
	require.False(t, c.judgePenaltyNonce(newPenaltyIndex(c), &result, evidence.Commits[0], false, true))
	require.NotEmpty(t, result.Unavailable)
}

// 1. Load three recorded client refusal misses with matching settlement and accounting counters.
// 2. Require the honest-host and miss attribution checks to pass, and both client miss checks to report XFAIL.
// 3. Remove the ML refusal for one charged nonce and require both honest-host miss checks to fail for it.
// 4. Set its settlement and accounting miss counters to zero, leaving its timed-out record in place.
// 5. Require the honest-host and attribution checks to pass again, with XFAIL only for the other two misses.
func TestRealHonestClientMissesBelongToClientCase(t *testing.T) {
	in := realClientMissInputs(t)
	const caseID = "client-error-costs-the-host-nothing"
	in.Settings.Cases["misses-only-in-fault-windows.client_error_misses_gateway"] = caseID
	in.Settings.Cases["misses-only-in-fault-windows.client_error_misses_chain"] = caseID
	// v7 run, host-stats.jsonl:3
	var sample HostStatsSample
	require.NoError(t, json.Unmarshal([]byte(`{"at":"2026-12-23T22:45:30.244121985Z","host":"versiond-0","participant":"gonka1d0j4qgy563m760wmgacpehquc4uwkttzcjuypg","kind":"shard","escrow_id":"1","nonce":8,"state_root":"v7","host_stats":{"0":{"missed":0,"invalid":0,"cost":0},"1":{"missed":0,"invalid":0,"cost":0},"2":{"missed":0,"invalid":0,"cost":0},"3":{"missed":0,"invalid":0,"cost":0}},"group":[{"SlotID":0,"ValidatorAddress":"gonka1d0j4qgy563m760wmgacpehquc4uwkttzcjuypg"},{"SlotID":1,"ValidatorAddress":"gonka1lf565ahhlhut5cwj099gkw9t5uvp6n5fnwz6p4"},{"SlotID":2,"ValidatorAddress":"gonka1e3j847qjujhtzdxu3u5fqe2lhk0p4wr7aydjqr"},{"SlotID":3,"ValidatorAddress":"gonka14c6fjrwjfu47xqua8yrzv42sdce3k28x3625qu"}]}`), &sample))
	in.HostStats = []HostStatsSample{sample}
	// Project the baseline and final accounting counters onto the three
	// observed misses in this fixture, retaining the real snapshot times
	// from accounting-snapshots.jsonl:1 and :10 of the same run.
	baseline := AccountingSnapshot{At: parseLogTime(t, "2026-12-23T22:45:30.23963005Z"), Label: "baseline", EpochIndex: 1}
	final := AccountingSnapshot{At: parseLogTime(t, "2026-12-23T23:07:35.69339151Z"), Label: "final", EpochIndex: 1}
	for _, host := range in.Hosts {
		baseline.Participants = append(baseline.Participants, accountingParticipant{Participant: host.Participant, Model: "model-a"})
		final.Participants = append(final.Participants, accountingParticipant{Participant: host.Participant, Model: "model-a", ProtocolMisses: 1, CrossChecks: accountingCrossChecks{HostMissed: 1}})
	}
	in.Accounting = []AccountingSnapshot{baseline, final}
	cases := []Case{{ID: caseID, KnownBug: "#1903"}}
	checks, _ := evalMissesOnlyInFaultWindows(newInvariantContext(in))
	marked := markKnownBugs(checks, cases, false)
	for _, name := range []string{"honest_misses_gateway", "honest_misses_chain", "misses_attributed"} {
		require.True(t, checksNamed(t, marked, "misses-only-in-fault-windows."+name)[0].Passed)
	}
	for _, name := range []string{"client_error_misses_gateway", "client_error_misses_chain"} {
		check := checksNamed(t, marked, "misses-only-in-fault-windows."+name)[0]
		require.Equal(t, "XFAIL", check.Status)
		require.Contains(t, check.Details, "1/104")
	}

	// Keeping the miss but removing its matching ML execution refusal
	// destroys the causal proof, so that miss must still be a strict failure.
	for i, fault := range in.Attribution.Faults {
		if fault.Seed != nil && *fault.Seed == 104 {
			in.Attribution.Faults = append(in.Attribution.Faults[:i], in.Attribution.Faults[i+1:]...)
			break
		}
	}
	checks, _ = evalMissesOnlyInFaultWindows(newInvariantContext(in))
	marked = markKnownBugs(checks, cases, false)
	for _, name := range []string{"honest_misses_gateway", "honest_misses_chain"} {
		check := checksNamed(t, marked, "misses-only-in-fault-windows."+name)[0]
		require.Equal(t, statusFix, reportStatus(check))
		require.Contains(t, check.Details, "1/104")
	}

	// A timed_out record need not be a charged miss. Mutate the projected
	// settlement/accounting for slot 0 to model a timeout closed by a drain
	// refund: the record remains timed_out, but both real counter interfaces
	// agree that no miss was charged. The other two slots still reproduce #1903.
	in.SettleTxs[0].Settle.HostStats[0].Missed = 0
	in.Accounting[1].Participants[0].ProtocolMisses = 0
	in.Accounting[1].Participants[0].CrossChecks.HostMissed = 0
	checks, _ = evalMissesOnlyInFaultWindows(newInvariantContext(in))
	marked = markKnownBugs(checks, cases, false)
	for _, name := range []string{"honest_misses_gateway", "honest_misses_chain", "misses_attributed"} {
		require.True(t, checksNamed(t, marked, "misses-only-in-fault-windows."+name)[0].Passed)
	}
	for _, name := range []string{"client_error_misses_gateway", "client_error_misses_chain"} {
		check := checksNamed(t, marked, "misses-only-in-fault-windows."+name)[0]
		require.Equal(t, "XFAIL", check.Status)
		require.NotContains(t, check.Details, "1/104")
	}
}

// Project five observed candidate attempts that precede the first withholding
// edge (three empty streams and two truncated client refusals). The slice
// exercises mixed origins without assigning exact counter inputs. Later
// client refusals precede the transport cutoff and half-open retry edges.
func realTransportRestrictionInputs(t *testing.T) InvariantInputs {
	t.Helper()
	nodes := map[string]string{"mock-openai-2": "versiond-2"}
	evidence := readLogSliceForNodes(t, nodes,
		// v7 run, compose.log:386
		`mock-openai-2-1                 | {"msg":"mock ML attribution fault","time":"2026-12-23T22:46:31.641784374Z","started_at":"2026-12-23T22:46:31.043957295Z","load_request":"faults-attribution-1515-000485","request_id":"31ea6d947aa44b5e5afcb03abf01bbc3","seed":257,"kind":"empty_execution","status":200}`,
		// v7 run, compose.log:387
		`mock-openai-2-1                 | {"msg":"mock ML attribution fault","time":"2026-12-23T22:46:32.122994864Z","started_at":"2026-12-23T22:46:31.531744507Z","load_request":"faults-attribution-1515-000489","request_id":"2e1cebd74877cd18efebbfd8390c3501","seed":261,"kind":"empty_execution","status":200}`,
		// v7 run, compose.log:414
		`mock-openai-2-1                 | {"msg":"mock ML attribution fault","time":"2026-12-23T22:46:32.351988947Z","started_at":"2026-12-23T22:46:32.351951107Z","load_request":"faults-attribution-1515-000495","request_id":"46287c767957cef8d3fa6ab695d9ff63","seed":277,"kind":"client","status":422}`,
		// v7 run, compose.log:483
		`mock-openai-2-1                 | {"msg":"mock ML attribution fault","time":"2026-12-23T22:46:32.429397935Z","started_at":"2026-12-23T22:46:31.91268053Z","load_request":"faults-attribution-1515-000492","request_id":"ec6709b5b68bffab4fe1f3573d2790ce","seed":265,"kind":"empty_execution","status":200}`,
		// v7 run, compose.log:500
		`mock-openai-2-1                 | {"msg":"mock ML attribution fault","time":"2026-12-23T22:46:33.302899106Z","started_at":"2026-12-23T22:46:33.302845505Z","load_request":"faults-attribution-1515-000503","request_id":"fd3eea867b9c02100d1c6bb6cfb2c6cc","seed":269,"kind":"client","status":422}`,
		// v7 run, compose.log:812
		`mock-openai-2-1                 | {"msg":"mock ML attribution fault","time":"2026-12-23T22:46:37.075264338Z","started_at":"2026-12-23T22:46:37.075238097Z","load_request":"faults-attribution-1515-000533","request_id":"c1cdf6a995026ec7e6bda9c581331d2b","seed":309,"kind":"client","status":422}`,
		// v7 run, compose.log:1378
		`mock-openai-2-1                 | {"msg":"mock ML attribution fault","time":"2026-12-23T22:47:13.061002331Z","started_at":"2026-12-23T22:47:13.06096749Z","load_request":"faults-attribution-1515-000821","request_id":"a482f6e4a13c5f8ec7b64b9dd06ffb3a","seed":501,"kind":"client","status":422}`,
		// v7 run, compose.log:22280
		`gateway-1                       | {"time":"2026-12-23T22:46:31.022113108Z","level":"INFO","msg":"nonce committed","request":"31ea6d947aa44b5e5afcb03abf01bbc3","escrow":"2","nonce":257,"host":"5fnwz6p4","slot":1,"role":"primary","reason":"primary","input_bytes":225,"max_tokens":32}`,
		// v7 run, compose.log:22622
		`gateway-1                       | {"time":"2026-12-23T22:46:31.520829973Z","level":"INFO","msg":"nonce committed","request":"2e1cebd74877cd18efebbfd8390c3501","escrow":"2","nonce":261,"host":"5fnwz6p4","slot":1,"role":"primary","reason":"primary","input_bytes":225,"max_tokens":32}`,
		// v7 run, compose.log:22688
		`gateway-1                       | {"time":"2026-12-23T22:46:31.65208618Z","level":"INFO","msg":"attempt finished","request":"31ea6d947aa44b5e5afcb03abf01bbc3","escrow":"2","nonce":257,"host":"5fnwz6p4","terminal":"empty_stream","nonce_finished":true,"state_divergent":false,"local_fault":false,"gateway_pressure":false,"content_chunks":0,"stream_chunks":3,"output_bytes":352,"usage_tokens":0,"max_gap_ms":0,"max_gap_at_chunk":2,"mean_gap_ms":0,"chat_frames":3,"chat_frames_signed":3,"chat_frame_token_counts":[0,0,0],"last_chunk_head":"data: {\"choices\":[{\"delta\":{},\"finish_reason\":\"stop\",\"index\":0}],\"created\":1798065991,\"id\":\"devshard-2-257\",\"model\":\"model-a\",\"object\":\"chat.completion.chunk\"}\n\n","first_chunk_head":"data: {\"choices\":[{\"delta\":{\"role\":\"assistant\"},\"finish_reason\":null,\"index\":0}],\"created\":1798065991,\"id\":\"devshard-2-257\",\"model\":\"model-a\",\"object\":\"chat.completion.chunk\"}\n\n","finish_reason":"stop","receipt_ms":22,"first_token_ms":620,"attempt_ms":629}`,
		// v7 run, compose.log:22786
		`gateway-1                       | {"time":"2026-12-23T22:46:31.89630533Z","level":"INFO","msg":"nonce committed","request":"ec6709b5b68bffab4fe1f3573d2790ce","escrow":"2","nonce":265,"host":"5fnwz6p4","slot":1,"role":"primary","reason":"primary","input_bytes":225,"max_tokens":32}`,
		// v7 run, compose.log:22834
		`gateway-1                       | {"time":"2026-12-23T22:46:32.131310086Z","level":"INFO","msg":"attempt finished","request":"2e1cebd74877cd18efebbfd8390c3501","escrow":"2","nonce":261,"host":"5fnwz6p4","terminal":"empty_stream","nonce_finished":true,"state_divergent":false,"local_fault":false,"gateway_pressure":false,"content_chunks":0,"stream_chunks":3,"output_bytes":352,"usage_tokens":0,"max_gap_ms":0,"max_gap_at_chunk":2,"mean_gap_ms":0,"chat_frames":3,"chat_frames_signed":3,"chat_frame_token_counts":[0,0,0],"last_chunk_head":"data: {\"choices\":[{\"delta\":{},\"finish_reason\":\"stop\",\"index\":0}],\"created\":1798065992,\"id\":\"devshard-2-261\",\"model\":\"model-a\",\"object\":\"chat.completion.chunk\"}\n\n","first_chunk_head":"data: {\"choices\":[{\"delta\":{\"role\":\"assistant\"},\"finish_reason\":null,\"index\":0}],\"created\":1798065992,\"id\":\"devshard-2-261\",\"model\":\"model-a\",\"object\":\"chat.completion.chunk\"}\n\n","finish_reason":"stop","receipt_ms":10,"first_token_ms":603,"attempt_ms":609}`,
		// v7 run, compose.log:22983
		`gateway-1                       | {"time":"2026-12-23T22:46:32.337421449Z","level":"INFO","msg":"nonce committed","request":"46287c767957cef8d3fa6ab695d9ff63","escrow":"1","nonce":277,"host":"5fnwz6p4","slot":1,"role":"speculative","reason":"attempt_failed","input_bytes":231,"max_tokens":32}`,
		// v7 run, compose.log:23003
		`gateway-1                       | {"time":"2026-12-23T22:46:32.359377278Z","level":"INFO","msg":"attempt finished","request":"46287c767957cef8d3fa6ab695d9ff63","escrow":"1","nonce":277,"host":"5fnwz6p4","terminal":"sse_truncated","nonce_finished":false,"state_divergent":false,"local_fault":false,"gateway_pressure":false,"content_chunks":1,"stream_chunks":2,"output_bytes":136,"usage_tokens":0,"chat_frames":4,"chat_frames_signed":3,"chat_frame_token_counts":[0,0,0],"receipt_ms":15,"first_token_ms":18,"attempt_ms":21}`,
		// v7 run, compose.log:23010
		`gateway-1                       | {"time":"2026-12-23T22:46:32.438667328Z","level":"INFO","msg":"attempt finished","request":"ec6709b5b68bffab4fe1f3573d2790ce","escrow":"2","nonce":265,"host":"5fnwz6p4","terminal":"empty_stream","nonce_finished":true,"state_divergent":false,"local_fault":false,"gateway_pressure":false,"content_chunks":0,"stream_chunks":3,"output_bytes":352,"usage_tokens":0,"max_gap_ms":0,"max_gap_at_chunk":2,"mean_gap_ms":0,"chat_frames":3,"chat_frames_signed":3,"chat_frame_token_counts":[0,0,0],"last_chunk_head":"data: {\"choices\":[{\"delta\":{},\"finish_reason\":\"stop\",\"index\":0}],\"created\":1798065992,\"id\":\"devshard-2-265\",\"model\":\"model-a\",\"object\":\"chat.completion.chunk\"}\n\n","first_chunk_head":"data: {\"choices\":[{\"delta\":{\"role\":\"assistant\"},\"finish_reason\":null,\"index\":0}],\"created\":1798065992,\"id\":\"devshard-2-265\",\"model\":\"model-a\",\"object\":\"chat.completion.chunk\"}\n\n","finish_reason":"stop","receipt_ms":16,"first_token_ms":534,"attempt_ms":541}`,
		// v7 run, compose.log:23207
		`gateway-1                       | {"time":"2026-12-23T22:46:33.26893293Z","level":"INFO","msg":"nonce committed","request":"fd3eea867b9c02100d1c6bb6cfb2c6cc","escrow":"2","nonce":269,"host":"5fnwz6p4","slot":1,"role":"primary","reason":"primary","input_bytes":231,"max_tokens":32}`,
		// v7 run, compose.log:23300
		`gateway-1                       | {"time":"2026-12-23T22:46:33.309417825Z","level":"INFO","msg":"attempt finished","request":"fd3eea867b9c02100d1c6bb6cfb2c6cc","escrow":"2","nonce":269,"host":"5fnwz6p4","terminal":"sse_truncated","nonce_finished":false,"state_divergent":false,"local_fault":false,"gateway_pressure":false,"content_chunks":1,"stream_chunks":2,"output_bytes":136,"usage_tokens":0,"chat_frames":4,"chat_frames_signed":3,"chat_frame_token_counts":[0,0,0],"receipt_ms":33,"first_token_ms":36,"attempt_ms":40}`,
		// v7 run, compose.log:23486
		`gateway-1                       | {"time":"2026-12-23T22:46:33.650738722Z","level":"WARN","msg":"host denied the crown","host":"5fnwz6p4","model":"model-a","strikes":3}`,
		// v7 run, compose.log:23487
		`gateway-1                       | {"time":"2026-12-23T22:46:33.650750603Z","level":"WARN","msg":"host withheld from routing","host":"5fnwz6p4","model":"model-a","reason":"consecutive_failures","ejection_count":1,"consecutive_failures":5,"failure_rate":0.1156322428489687,"failure_volume":127.51341559818616,"withheld_for_ms":30000}`,
		// v7 run, compose.log:24438
		`gateway-1                       | {"time":"2026-12-23T22:46:37.046534426Z","level":"INFO","msg":"nonce committed","request":"c1cdf6a995026ec7e6bda9c581331d2b","escrow":"1","nonce":309,"host":"5fnwz6p4","slot":1,"role":"speculative","reason":"attempt_failed","input_bytes":231,"max_tokens":32}`,
		// v7 run, compose.log:24488
		`gateway-1                       | {"time":"2026-12-23T22:46:37.081417733Z","level":"INFO","msg":"attempt finished","request":"c1cdf6a995026ec7e6bda9c581331d2b","escrow":"1","nonce":309,"host":"5fnwz6p4","terminal":"sse_truncated","nonce_finished":false,"state_divergent":false,"local_fault":false,"gateway_pressure":false,"content_chunks":1,"stream_chunks":2,"output_bytes":136,"usage_tokens":0,"chat_frames":4,"chat_frames_signed":3,"chat_frame_token_counts":[0,0,0],"receipt_ms":29,"first_token_ms":32,"attempt_ms":34}`,
		// v7 run, compose.log:24502
		`gateway-1                       | {"time":"2026-12-23T22:46:37.082095261Z","level":"WARN","msg":"host cut off after transport faults","host":"5fnwz6p4","model":"model-a","reason":"consecutive_transport_faults","backoff_count":1,"cut_off_for_ms":5635}`,
		// v7 run, compose.log:26048
		`gateway-1                       | {"time":"2026-12-23T22:46:40.027221992Z","level":"WARN","msg":"nonce burned for nobody","escrow":"1","nonce":329,"host":"5fnwz6p4","reason":"participant_cut_off_no_send","burned_during_request":"30d82264c22bf91c93df6e9ae46cfaea"}`,
		// v7 run, compose.log:37670
		`gateway-1                       | {"time":"2026-12-23T22:47:13.032871989Z","level":"INFO","msg":"nonce committed","request":"a482f6e4a13c5f8ec7b64b9dd06ffb3a","escrow":"2","nonce":501,"host":"5fnwz6p4","slot":1,"role":"primary","reason":"primary_suspicious","input_bytes":231,"max_tokens":32}`,
		// v7 run, compose.log:37676
		`gateway-1                       | {"time":"2026-12-23T22:47:13.069656476Z","level":"INFO","msg":"attempt finished","request":"a482f6e4a13c5f8ec7b64b9dd06ffb3a","escrow":"2","nonce":501,"host":"5fnwz6p4","terminal":"sse_truncated","nonce_finished":false,"state_divergent":false,"local_fault":false,"gateway_pressure":false,"content_chunks":1,"stream_chunks":2,"output_bytes":136,"usage_tokens":0,"chat_frames":4,"chat_frames_signed":3,"chat_frame_token_counts":[0,0,0],"receipt_ms":27,"first_token_ms":31,"attempt_ms":36}`,
		// v7 run, compose.log:37680
		`gateway-1                       | {"time":"2026-12-23T22:47:13.094767101Z","level":"WARN","msg":"host cut off after transport faults","host":"5fnwz6p4","model":"model-a","reason":"half_open_probe_failed","backoff_count":2,"cut_off_for_ms":9062}`,
		// v7 run, compose.log:93451
		`gateway-1                       | {"time":"2026-12-23T22:51:49.191896944Z","level":"INFO","msg":"timeout_completed","stage":"timeout_completed","escrow":"1","nonce":329,"host":"5fnwz6p4","reason":"refused"}`,
	)
	var requests []RequestResult
	for _, line := range []string{
		// v7 run, requests.jsonl:485
		`{"client_refusal_status":422,"request_id":"faults-attribution-1515-000495","gateway_request_id":"46287c767957cef8d3fa6ab695d9ff63","started_at":"2026-12-23T22:46:32.264707719Z","duration":95775292,"status":503,"outcome":"error","error":"{\"error\":{\"message\":\"upstream hosts are overloaded; retry the request\"}}\n","error_category":"http_503","model":"model-a","max_tokens":32}`,
		// v7 run, requests.jsonl:488
		`{"request_id":"faults-attribution-1515-000485","gateway_request_id":"31ea6d947aa44b5e5afcb03abf01bbc3","started_at":"2026-12-23T22:46:31.014547615Z","duration":1796717754,"status":200,"outcome":"completed","model":"model-a","max_tokens":32}`,
		// v7 run, requests.jsonl:491
		`{"client_refusal_status":422,"request_id":"faults-attribution-1515-000503","gateway_request_id":"fd3eea867b9c02100d1c6bb6cfb2c6cc","started_at":"2026-12-23T22:46:33.264592917Z","duration":139802151,"status":503,"outcome":"error","error":"{\"error\":{\"message\":\"upstream hosts are overloaded; retry the request\"}}\n","error_category":"http_503","model":"model-a","max_tokens":32}`,
		// v7 run, requests.jsonl:492
		`{"request_id":"faults-attribution-1515-000489","gateway_request_id":"2e1cebd74877cd18efebbfd8390c3501","started_at":"2026-12-23T22:46:31.513820287Z","duration":1929783021,"status":200,"outcome":"completed","model":"model-a","max_tokens":32}`,
		// v7 run, requests.jsonl:493
		`{"request_id":"faults-attribution-1515-000492","gateway_request_id":"ec6709b5b68bffab4fe1f3573d2790ce","started_at":"2026-12-23T22:46:31.889141802Z","duration":1762032806,"status":200,"outcome":"completed","model":"model-a","max_tokens":32}`,
		// v7 run, requests.jsonl:522
		`{"client_refusal_status":422,"request_id":"faults-attribution-1515-000533","gateway_request_id":"c1cdf6a995026ec7e6bda9c581331d2b","started_at":"2026-12-23T22:46:37.014350393Z","duration":68225514,"status":503,"outcome":"error","error":"{\"error\":{\"message\":\"upstream hosts are overloaded; retry the request\"}}\n","error_category":"http_503","model":"model-a","max_tokens":32}`,
		// v7 run, requests.jsonl:812
		`{"client_refusal_status":422,"request_id":"faults-attribution-1515-000821","gateway_request_id":"a482f6e4a13c5f8ec7b64b9dd06ffb3a","started_at":"2026-12-23T22:47:13.014322083Z","duration":80970105,"status":503,"outcome":"error","error":"{\"error\":{\"message\":\"upstream hosts are overloaded; retry the request\"}}\n","error_category":"http_503","model":"model-a","max_tokens":32}`,
	} {
		var request RequestResult
		require.NoError(t, json.Unmarshal([]byte(line), &request))
		requests = append(requests, request)
	}
	started := parseLogTime(t, "2026-12-23T22:45:30.235884763Z")
	start, end := parseLogTime(t, "2026-12-23T22:46:30.513620722Z"), parseLogTime(t, "2026-12-23T22:48:00.516676357Z") // events.json, empty-execution
	evidence.GatewayFirst = parseLogTime(t, "2026-12-23T22:45:24.478007005Z")
	evidence.CapturedAt = parseLogTime(t, "2026-12-23T23:07:36.728476599Z")
	evidence.JournalComplete, evidence.VotesComplete = true, true
	return InvariantInputs{
		Started: started, Workload: 3 * time.Minute, Attribution: evidence,
		Settings:  invariantSettings{Grace: 190 * time.Second, Cases: map[string]string{clientErrorAnswered4xx: "client-error-costs-the-host-nothing"}},
		Hosts:     []InvariantHost{{ID: "versiond-2", Participant: "gonka1lf565ahhlhut5cwj099gkw9t5uvp6n5fnwz6p4"}},
		NodeHosts: nodes, Requests: requests,
		Escrows: []ledgerface.EscrowView{{ID: 1, ModelID: "model-a"}},
		Events:  []EventRecord{{ID: "empty-execution", Action: mlFaultAction, Target: "mock-openai-2", StartedAt: &start, EndedAt: &end, Params: map[string]any{"patch": map[string]any{"empty_execution_stream": true}}}},
		Metrics: []MetricsSample{
			{At: started, Target: gatewayService, Values: map[string]float64{"process_start_time_seconds": 1798065923.68}},
			{At: evidence.CapturedAt, Target: gatewayService, Values: map[string]float64{"process_start_time_seconds": 1798065923.68}},
		},
		DapiHosts: []DapiHostSample{{At: evidence.CapturedAt, Hosts: map[string]DapiHostRow{
			"versiond-2": {Allocations: 7, NodeAllocations: map[string]uint64{"mock-openai-2": 7}},
		}}},
	}
}

// 1. Load three empty streams and two truncated client refusals preceding crown denial and withholding.
// 2. Keep the first two restrictions and remove the burn records.
// 3. Require the restriction check to pass for the mixed causes within the fault window.
func TestRealMixedEmptyAndClientRestriction(t *testing.T) {
	in := realTransportRestrictionInputs(t)
	// Retain the crown/withhold edge but omit the later cutoff episode.
	in.Attribution.Restrictions = in.Attribution.Restrictions[:2]
	in.Attribution.Burns = nil
	checkPenalty(t, in, quarantineOnlyInFaultWindows, "")
}

// 1. Load the mixed restriction evidence with later truncated client refusals, transport cutoffs, and a burn.
// 2. Require no missing evidence and a passing fault-window restriction check.
// 3. Require a separate XFAIL for the client refusal consequences, naming both the transport cutoff and the failed half-open probe.
func TestRealTransportAndHalfOpenClientRestriction(t *testing.T) {
	in := realTransportRestrictionInputs(t)
	checks, table := evalQuarantineOnlyInFaultWindows(newInvariantContext(in))
	require.Empty(t, table.(penaltyResult).Unavailable)
	marked := markKnownBugs(checks, []Case{{ID: "client-error-costs-the-host-nothing", KnownBug: "#1903"}}, false)
	require.Len(t, marked, 2)
	require.True(t, marked[0].Passed)
	require.Equal(t, "XFAIL", marked[1].Status)
	require.Contains(t, marked[1].Details, "consecutive_transport_faults")
	require.Contains(t, marked[1].Details, "half_open_probe_failed")
}

// 1. Load a recorded client refusal, transport cutoff, and burned nonce that times out after the fault grace period.
// 2. Supply a settlement with that single miss and accounting snapshots that first show the miss later.
// 3. Require the miss attribution check to pass.
// 4. Require the gateway client miss check to report XFAIL for the burned nonce and its cutoff reason.
func TestRealLateBurnMissBelongsToClientCutoff(t *testing.T) {
	in := realTransportRestrictionInputs(t)
	const caseID = "client-error-costs-the-host-nothing"
	in.Settings.Cases["misses-only-in-fault-windows.client_error_misses_gateway"] = caseID
	in.Settings.Cases["misses-only-in-fault-windows.client_error_misses_chain"] = caseID
	// v7 run, host-stats.jsonl:3
	var sample HostStatsSample
	require.NoError(t, json.Unmarshal([]byte(`{"at":"2026-12-23T22:45:30.244121985Z","host":"versiond-0","participant":"gonka1d0j4qgy563m760wmgacpehquc4uwkttzcjuypg","kind":"shard","escrow_id":"1","nonce":8,"state_root":"v7","host_stats":{"0":{"missed":0,"invalid":0,"cost":0},"1":{"missed":0,"invalid":0,"cost":0},"2":{"missed":0,"invalid":0,"cost":0},"3":{"missed":0,"invalid":0,"cost":0}},"group":[{"SlotID":0,"ValidatorAddress":"gonka1d0j4qgy563m760wmgacpehquc4uwkttzcjuypg"},{"SlotID":1,"ValidatorAddress":"gonka1lf565ahhlhut5cwj099gkw9t5uvp6n5fnwz6p4"},{"SlotID":2,"ValidatorAddress":"gonka1e3j847qjujhtzdxu3u5fqe2lhk0p4wr7aydjqr"},{"SlotID":3,"ValidatorAddress":"gonka14c6fjrwjfu47xqua8yrzv42sdce3k28x3625qu"}]}`), &sample))
	in.HostStats = []HostStatsSample{sample}
	// Project the settlement to the burn only. The actual record is from
	// v7 run, run-inputs.json, invariants.attribution.sealed_inferences["1"]["329"].
	var records map[string]DebugInference
	require.NoError(t, json.Unmarshal([]byte(`{"329":{"status":"timed_out","executor_slot":1,"model":"model-a","actual_cost":0,"reserved_cost":6000,"started_at":0}}`), &records))
	in.Attribution.InferenceReads = map[string]attributionInferenceRead{"1": {At: parseLogTime(t, "2026-12-23T23:08:20.941464134Z"), Nonce: 1057, Sealed: true, Source: "gateway_retained_storage"}}
	in.Attribution.SealedInferences = map[string]map[string]DebugInference{"1": records}
	in.Escrows = []ledgerface.EscrowView{{ID: 1, ModelID: "model-a", Settled: true}}
	in.SettleTxs = []ledgerface.TxView{{Settle: &ledgerface.SettleTxView{EscrowID: 1, Nonce: 1057, HostStats: []ledgerface.SettleHostStatView{{SlotID: 1, Missed: 1}}}}}
	// The observed burn at 22:46:40 times out at 22:51:49, after grace.
	// Project the resulting counter onto the later delayed-replay:end+grace
	// to disconnected-replay:end+grace interval (accounting-snapshots.jsonl:7-8).
	before := parseLogTime(t, "2026-12-23T22:52:40.250196904Z")
	after := parseLogTime(t, "2026-12-23T22:53:40.244066977Z")
	participant := in.Hosts[0].Participant
	in.Accounting = []AccountingSnapshot{
		{At: parseLogTime(t, "2026-12-23T22:45:30.23963005Z"), Label: "baseline", EpochIndex: 1, Participants: []accountingParticipant{{Participant: participant, Model: "model-a"}}},
		{At: before, Label: "delayed-replay:end+grace", EpochIndex: 1, Participants: []accountingParticipant{{Participant: participant, Model: "model-a"}}},
		{At: after, Label: "disconnected-replay:end+grace", EpochIndex: 1, Participants: []accountingParticipant{{Participant: participant, Model: "model-a", ProtocolMisses: 1, CrossChecks: accountingCrossChecks{HostMissed: 1}}}},
	}
	checks, _ := evalMissesOnlyInFaultWindows(newInvariantContext(in))
	marked := markKnownBugs(checks, []Case{{ID: caseID, KnownBug: "#1903"}}, false)
	require.True(t, checksNamed(t, marked, "misses-only-in-fault-windows.misses_attributed")[0].Passed)
	check := checksNamed(t, marked, "misses-only-in-fault-windows.client_error_misses_gateway")[0]
	require.Equal(t, "XFAIL", check.Status)
	require.Contains(t, check.Details, "1/329")
	require.Contains(t, check.Details, "participant_cut_off_no_send")
}

// 1. Load a plain v7 client refusal with a truncated stream, a completed timeout, and the resident executor's full inference list.
// 2. Supply matching host statistics with nonzero miss counters and an inference read with no signature quorum.
// 3. Require penalty attribution to report a charged timeout without missing evidence, and mark the known bug as XFAIL.
func TestRealResidentClientMissWithoutLatestSignatureQuorum(t *testing.T) {
	nodes := map[string]string{"mock-openai-3": "versiond-3"}
	evidence := readLogSliceForNodes(t, nodes,
		// v7 run, compose.log:2276
		`mock-openai-3-1                 | {"msg":"mock ML attribution fault","time":"2026-12-23T22:53:37.287656233Z","started_at":"2026-12-23T22:53:37.287628392Z","load_request":"faults-attribution-1515-003895","request_id":"603053b8e657aa7904a0189e629e560f","seed":106,"kind":"client","status":422}`,
		// v7 run, compose.log:74887
		`versiond-3-1                    | {"time":"2026-12-23T22:53:37.290538706Z","level":"INFO","msg":"devshard request terminal","binary_version":"0.2.18-v7-loadtest","request_id":"603053b8e657aa7904a0189e629e560f","escrow_id":"6","stage":"terminal","where":"request.terminal","binary":"0.2.18-v7-loadtest","version":"v7","mode":"standalone","reason":"process_response_err","terminal":"execution_no_finish","inference_id":106,"nonce":106,"failure_where":"runtime.execute","request_id":"603053b8e657aa7904a0189e629e560f"}`,
		// v7 run, compose.log:100710
		`gateway-1                       | {"time":"2026-12-23T22:53:37.273735271Z","level":"INFO","msg":"nonce committed","request":"603053b8e657aa7904a0189e629e560f","escrow":"6","nonce":106,"host":"r7aydjqr","slot":2,"role":"primary","reason":"primary","input_bytes":231,"max_tokens":32}`,
		// v7 run, compose.log:100712
		`gateway-1                       | {"time":"2026-12-23T22:53:37.294415031Z","level":"INFO","msg":"attempt finished","request":"603053b8e657aa7904a0189e629e560f","escrow":"6","nonce":106,"host":"r7aydjqr","terminal":"sse_truncated","nonce_finished":false,"state_divergent":false,"local_fault":false,"gateway_pressure":false,"content_chunks":1,"stream_chunks":2,"output_bytes":136,"usage_tokens":0,"chat_frames":4,"chat_frames_signed":3,"chat_frame_token_counts":[0,0,0],"receipt_ms":13,"first_token_ms":17,"attempt_ms":19}`,
		// v7 run, compose.log:105192
		`gateway-1                       | {"time":"2026-12-23T22:55:18.033638219Z","level":"INFO","msg":"timeout_completed","stage":"timeout_completed","escrow":"6","nonce":106,"host":"r7aydjqr","reason":"execution"}`,
	)
	var request RequestResult
	// v7 run, requests.jsonl:3886
	require.NoError(t, json.Unmarshal([]byte(`{"client_refusal_status":422,"request_id":"faults-attribution-1515-003895","gateway_request_id":"603053b8e657aa7904a0189e629e560f","started_at":"2026-12-23T22:53:37.264774206Z","duration":85505115,"status":503,"outcome":"error","error":"{\"error\":{\"message\":\"upstream hosts are overloaded; retry the request\"}}\n","error_category":"http_503","model":"model-a","max_tokens":32}`), &request))
	// v7 run, run-inputs.json, invariants.inferences["6"], projected to its complete executor_slot=2 list.
	var records map[string]DebugInference
	require.NoError(t, json.Unmarshal([]byte(`{
		"30":{"status":"finished","executor_slot":2,"model":"model-a","actual_cost":9600,"reserved_cost":25700,"started_at":1798066399},
		"34":{"status":"finished","executor_slot":2,"model":"model-a","actual_cost":9600,"reserved_cost":25700,"started_at":1798066407},
		"38":{"status":"finished","executor_slot":2,"model":"model-a","actual_cost":9600,"reserved_cost":25700,"started_at":1798066408},
		"42":{"status":"finished","executor_slot":2,"model":"model-a","actual_cost":9600,"reserved_cost":25700,"started_at":1798066408},
		"46":{"status":"timed_out","executor_slot":2,"model":"model-a","actual_cost":0,"reserved_cost":26300,"started_at":0},
		"50":{"status":"timed_out","executor_slot":2,"model":"model-a","actual_cost":0,"reserved_cost":26300,"started_at":0},
		"54":{"status":"finished","executor_slot":2,"model":"model-a","actual_cost":9600,"reserved_cost":25700,"started_at":1798066410},
		"58":{"status":"finished","executor_slot":2,"model":"model-a","actual_cost":9600,"reserved_cost":25700,"started_at":1798066410},
		"62":{"status":"finished","executor_slot":2,"model":"model-a","actual_cost":9600,"reserved_cost":25700,"started_at":1798066410},
		"66":{"status":"finished","executor_slot":2,"model":"model-a","actual_cost":9600,"reserved_cost":25700,"started_at":1798066411},
		"70":{"status":"finished","executor_slot":2,"model":"model-a","actual_cost":9600,"reserved_cost":25700,"started_at":1798066411},
		"74":{"status":"finished","executor_slot":2,"model":"model-a","actual_cost":9600,"reserved_cost":25700,"started_at":1798066412},
		"78":{"status":"finished","executor_slot":2,"model":"model-a","actual_cost":9600,"reserved_cost":25700,"started_at":1798066412},
		"82":{"status":"finished","executor_slot":2,"model":"model-a","actual_cost":9600,"reserved_cost":25700,"started_at":1798066413},
		"86":{"status":"finished","executor_slot":2,"model":"model-a","actual_cost":9600,"reserved_cost":25700,"started_at":1798066413},
		"90":{"status":"timed_out","executor_slot":2,"model":"model-a","actual_cost":0,"reserved_cost":26300,"started_at":0},
		"94":{"status":"finished","executor_slot":2,"model":"model-a","actual_cost":9600,"reserved_cost":25700,"started_at":1798066414},
		"98":{"status":"finished","executor_slot":2,"model":"model-a","actual_cost":9600,"reserved_cost":25700,"started_at":1798066415},
		"102":{"status":"finished","executor_slot":2,"model":"model-a","actual_cost":9600,"reserved_cost":25700,"started_at":1798066415},
		"106":{"status":"timed_out","executor_slot":2,"model":"model-a","actual_cost":0,"reserved_cost":26300,"started_at":0},
		"110":{"status":"finished","executor_slot":2,"model":"model-a","actual_cost":9600,"reserved_cost":25700,"started_at":1798066416},
		"114":{"status":"finished","executor_slot":2,"model":"model-a","actual_cost":9600,"reserved_cost":25700,"started_at":1798066416},
		"118":{"status":"finished","executor_slot":2,"model":"model-a","actual_cost":9600,"reserved_cost":25700,"started_at":1798066417},
		"122":{"status":"timed_out","executor_slot":2,"model":"model-a","actual_cost":0,"reserved_cost":26300,"started_at":0},
		"126":{"status":"finished","executor_slot":2,"model":"model-a","actual_cost":9600,"reserved_cost":25700,"started_at":1798066418},
		"130":{"status":"finished","executor_slot":2,"model":"model-a","actual_cost":9600,"reserved_cost":25700,"started_at":1798066418},
		"134":{"status":"finished","executor_slot":2,"model":"model-a","actual_cost":9600,"reserved_cost":25700,"started_at":1798066419},
		"138":{"status":"finished","executor_slot":2,"model":"model-a","actual_cost":9600,"reserved_cost":25700,"started_at":1798066419},
		"142":{"status":"timed_out","executor_slot":2,"model":"model-a","actual_cost":0,"reserved_cost":26300,"started_at":0},
		"146":{"status":"finished","executor_slot":2,"model":"model-a","actual_cost":9600,"reserved_cost":25700,"started_at":1798066420},
		"150":{"status":"finished","executor_slot":2,"model":"model-a","actual_cost":9600,"reserved_cost":25700,"started_at":1798066421},
		"154":{"status":"finished","executor_slot":2,"model":"model-a","actual_cost":9600,"reserved_cost":25700,"started_at":1798066421},
		"158":{"status":"finished","executor_slot":2,"model":"model-a","actual_cost":9600,"reserved_cost":25700,"started_at":1798066422},
		"162":{"status":"finished","executor_slot":2,"model":"model-a","actual_cost":9600,"reserved_cost":25700,"started_at":1798066422},
		"166":{"status":"finished","executor_slot":2,"model":"model-a","actual_cost":9600,"reserved_cost":25700,"started_at":1798066423},
		"170":{"status":"finished","executor_slot":2,"model":"model-a","actual_cost":9600,"reserved_cost":25700,"started_at":1798066423},
		"174":{"status":"finished","executor_slot":2,"model":"model-a","actual_cost":9600,"reserved_cost":25700,"started_at":1798066424},
		"178":{"status":"finished","executor_slot":2,"model":"model-a","actual_cost":9600,"reserved_cost":25700,"started_at":1798066424},
		"182":{"status":"finished","executor_slot":2,"model":"model-a","actual_cost":9600,"reserved_cost":25700,"started_at":1798066425},
		"186":{"status":"finished","executor_slot":2,"model":"model-a","actual_cost":9600,"reserved_cost":25700,"started_at":1798066425},
		"190":{"status":"finished","executor_slot":2,"model":"model-a","actual_cost":9600,"reserved_cost":25700,"started_at":1798066426},
		"194":{"status":"finished","executor_slot":2,"model":"model-a","actual_cost":9600,"reserved_cost":25700,"started_at":1798066426},
		"198":{"status":"finished","executor_slot":2,"model":"model-a","actual_cost":9600,"reserved_cost":25700,"started_at":1798066427},
		"202":{"status":"finished","executor_slot":2,"model":"model-a","actual_cost":9600,"reserved_cost":25700,"started_at":1798066427},
		"206":{"status":"finished","executor_slot":2,"model":"model-a","actual_cost":9600,"reserved_cost":25700,"started_at":1798066428},
		"210":{"status":"timed_out","executor_slot":2,"model":"model-a","actual_cost":0,"reserved_cost":26300,"started_at":0},
		"214":{"status":"finished","executor_slot":2,"model":"model-a","actual_cost":9600,"reserved_cost":25700,"started_at":1798066428},
		"218":{"status":"finished","executor_slot":2,"model":"model-a","actual_cost":9600,"reserved_cost":25700,"started_at":1798066429},
		"222":{"status":"finished","executor_slot":2,"model":"model-a","actual_cost":9600,"reserved_cost":25700,"started_at":1798066429},
		"226":{"status":"finished","executor_slot":2,"model":"model-a","actual_cost":9600,"reserved_cost":25700,"started_at":1798066430},
		"230":{"status":"finished","executor_slot":2,"model":"model-a","actual_cost":9600,"reserved_cost":25700,"started_at":1798066430},
		"234":{"status":"finished","executor_slot":2,"model":"model-a","actual_cost":9600,"reserved_cost":25700,"started_at":1798066431},
		"238":{"status":"finished","executor_slot":2,"model":"model-a","actual_cost":9600,"reserved_cost":25700,"started_at":1798066431},
		"242":{"status":"finished","executor_slot":2,"model":"model-a","actual_cost":9600,"reserved_cost":25700,"started_at":1798066432},
		"246":{"status":"finished","executor_slot":2,"model":"model-a","actual_cost":9600,"reserved_cost":25700,"started_at":1798066432},
		"250":{"status":"finished","executor_slot":2,"model":"model-a","actual_cost":9600,"reserved_cost":25700,"started_at":1798066433},
		"254":{"status":"finished","executor_slot":2,"model":"model-a","actual_cost":9600,"reserved_cost":25700,"started_at":1798066433},
		"258":{"status":"finished","executor_slot":2,"model":"model-a","actual_cost":9600,"reserved_cost":25700,"started_at":1798066434},
		"262":{"status":"finished","executor_slot":2,"model":"model-a","actual_cost":9600,"reserved_cost":25700,"started_at":1798066434},
		"266":{"status":"finished","executor_slot":2,"model":"model-a","actual_cost":9600,"reserved_cost":25700,"started_at":1798066435},
		"270":{"status":"finished","executor_slot":2,"model":"model-a","actual_cost":9600,"reserved_cost":25700,"started_at":1798066435},
		"274":{"status":"finished","executor_slot":2,"model":"model-a","actual_cost":9600,"reserved_cost":25700,"started_at":1798066436},
		"278":{"status":"finished","executor_slot":2,"model":"model-a","actual_cost":9600,"reserved_cost":25700,"started_at":1798066436},
		"282":{"status":"finished","executor_slot":2,"model":"model-a","actual_cost":9600,"reserved_cost":25700,"started_at":1798066436},
		"286":{"status":"finished","executor_slot":2,"model":"model-a","actual_cost":9600,"reserved_cost":25700,"started_at":1798066437},
		"290":{"status":"finished","executor_slot":2,"model":"model-a","actual_cost":9600,"reserved_cost":25700,"started_at":1798066437},
		"294":{"status":"finished","executor_slot":2,"model":"model-a","actual_cost":9600,"reserved_cost":25700,"started_at":1798066438},
		"298":{"status":"finished","executor_slot":2,"model":"model-a","actual_cost":9600,"reserved_cost":25700,"started_at":1798066438},
		"302":{"status":"finished","executor_slot":2,"model":"model-a","actual_cost":9600,"reserved_cost":25700,"started_at":1798066439},
		"306":{"status":"finished","executor_slot":2,"model":"model-a","actual_cost":9600,"reserved_cost":25700,"started_at":1798066439},
		"310":{"status":"timed_out","executor_slot":2,"model":"model-a","actual_cost":0,"reserved_cost":26300,"started_at":0},
		"314":{"status":"finished","executor_slot":2,"model":"model-a","actual_cost":9600,"reserved_cost":25700,"started_at":1798066440},
		"318":{"status":"finished","executor_slot":2,"model":"model-a","actual_cost":9600,"reserved_cost":25700,"started_at":1798066441},
		"322":{"status":"finished","executor_slot":2,"model":"model-a","actual_cost":9600,"reserved_cost":25700,"started_at":1798066441},
		"326":{"status":"timed_out","executor_slot":2,"model":"model-a","actual_cost":0,"reserved_cost":26300,"started_at":0},
		"330":{"status":"timed_out","executor_slot":2,"model":"model-a","actual_cost":0,"reserved_cost":26300,"started_at":0},
		"334":{"status":"timed_out","executor_slot":2,"model":"model-a","actual_cost":0,"reserved_cost":26300,"started_at":0},
		"338":{"status":"timed_out","executor_slot":2,"model":"model-a","actual_cost":0,"reserved_cost":26300,"started_at":0},
		"342":{"status":"finished","executor_slot":2,"model":"model-a","actual_cost":9600,"reserved_cost":25700,"started_at":1798066443},
		"346":{"status":"finished","executor_slot":2,"model":"model-a","actual_cost":9600,"reserved_cost":25700,"started_at":1798066444},
		"350":{"status":"finished","executor_slot":2,"model":"model-a","actual_cost":9600,"reserved_cost":25700,"started_at":1798066444},
		"354":{"status":"finished","executor_slot":2,"model":"model-a","actual_cost":9600,"reserved_cost":25700,"started_at":1798066445},
		"358":{"status":"finished","executor_slot":2,"model":"model-a","actual_cost":9600,"reserved_cost":25700,"started_at":1798066445},
		"362":{"status":"finished","executor_slot":2,"model":"model-a","actual_cost":9600,"reserved_cost":25700,"started_at":1798066446},
		"366":{"status":"timed_out","executor_slot":2,"model":"model-a","actual_cost":0,"reserved_cost":26300,"started_at":0},
		"370":{"status":"finished","executor_slot":2,"model":"model-a","actual_cost":9600,"reserved_cost":25700,"started_at":1798066446},
		"374":{"status":"finished","executor_slot":2,"model":"model-a","actual_cost":9600,"reserved_cost":25700,"started_at":1798066447},
		"378":{"status":"finished","executor_slot":2,"model":"model-a","actual_cost":9600,"reserved_cost":25700,"started_at":1798066447},
		"382":{"status":"finished","executor_slot":2,"model":"model-a","actual_cost":9600,"reserved_cost":25700,"started_at":1798066448},
		"386":{"status":"finished","executor_slot":2,"model":"model-a","actual_cost":9600,"reserved_cost":25700,"started_at":1798066448},
		"390":{"status":"finished","executor_slot":2,"model":"model-a","actual_cost":9600,"reserved_cost":25700,"started_at":1798066449},
		"394":{"status":"finished","executor_slot":2,"model":"model-a","actual_cost":9600,"reserved_cost":25700,"started_at":1798066449},
		"398":{"status":"finished","executor_slot":2,"model":"model-a","actual_cost":9600,"reserved_cost":25700,"started_at":1798066450},
		"402":{"status":"finished","executor_slot":2,"model":"model-a","actual_cost":9600,"reserved_cost":25700,"started_at":1798066450},
		"406":{"status":"finished","executor_slot":2,"model":"model-a","actual_cost":9600,"reserved_cost":25700,"started_at":1798066451},
		"410":{"status":"finished","executor_slot":2,"model":"model-a","actual_cost":9600,"reserved_cost":25700,"started_at":1798066451},
		"414":{"status":"finished","executor_slot":2,"model":"model-a","actual_cost":9600,"reserved_cost":25700,"started_at":1798066452},
		"418":{"status":"finished","executor_slot":2,"model":"model-a","actual_cost":9600,"reserved_cost":25700,"started_at":1798066452},
		"422":{"status":"finished","executor_slot":2,"model":"model-a","actual_cost":9600,"reserved_cost":25700,"started_at":1798066453},
		"426":{"status":"finished","executor_slot":2,"model":"model-a","actual_cost":9600,"reserved_cost":25700,"started_at":1798066453},
		"430":{"status":"finished","executor_slot":2,"model":"model-a","actual_cost":9600,"reserved_cost":25700,"started_at":1798066454},
		"434":{"status":"finished","executor_slot":2,"model":"model-a","actual_cost":9600,"reserved_cost":25700,"started_at":1798066454},
		"438":{"status":"finished","executor_slot":2,"model":"model-a","actual_cost":9600,"reserved_cost":25700,"started_at":1798066455},
		"442":{"status":"finished","executor_slot":2,"model":"model-a","actual_cost":9600,"reserved_cost":25700,"started_at":1798066455},
		"446":{"status":"finished","executor_slot":2,"model":"model-a","actual_cost":9600,"reserved_cost":25700,"started_at":1798066456},
		"450":{"status":"finished","executor_slot":2,"model":"model-a","actual_cost":9600,"reserved_cost":25700,"started_at":1798066456},
		"454":{"status":"finished","executor_slot":2,"model":"model-a","actual_cost":9600,"reserved_cost":25700,"started_at":1798066457},
		"458":{"status":"finished","executor_slot":2,"model":"model-a","actual_cost":9600,"reserved_cost":25700,"started_at":1798066457},
		"462":{"status":"finished","executor_slot":2,"model":"model-a","actual_cost":9600,"reserved_cost":25700,"started_at":1798066458},
		"466":{"status":"finished","executor_slot":2,"model":"model-a","actual_cost":9600,"reserved_cost":25700,"started_at":1798066458},
		"470":{"status":"finished","executor_slot":2,"model":"model-a","actual_cost":9600,"reserved_cost":25700,"started_at":1798066459},
		"474":{"status":"finished","executor_slot":2,"model":"model-a","actual_cost":9600,"reserved_cost":25700,"started_at":1798066459},
		"478":{"status":"finished","executor_slot":2,"model":"model-a","actual_cost":9600,"reserved_cost":25700,"started_at":1798066460},
		"482":{"status":"finished","executor_slot":2,"model":"model-a","actual_cost":9600,"reserved_cost":25700,"started_at":1798066460},
		"486":{"status":"finished","executor_slot":2,"model":"model-a","actual_cost":9600,"reserved_cost":25700,"started_at":1798066461},
		"490":{"status":"timed_out","executor_slot":2,"model":"model-a","actual_cost":0,"reserved_cost":26300,"started_at":0},
		"494":{"status":"finished","executor_slot":2,"model":"model-a","actual_cost":9600,"reserved_cost":25700,"started_at":1798066462},
		"498":{"status":"finished","executor_slot":2,"model":"model-a","actual_cost":9600,"reserved_cost":25700,"started_at":1798066462},
		"502":{"status":"finished","executor_slot":2,"model":"model-a","actual_cost":9600,"reserved_cost":25700,"started_at":1798066463},
		"506":{"status":"finished","executor_slot":2,"model":"model-a","actual_cost":9600,"reserved_cost":25700,"started_at":1798066463},
		"510":{"status":"finished","executor_slot":2,"model":"model-a","actual_cost":9600,"reserved_cost":25700,"started_at":1798066463},
		"514":{"status":"finished","executor_slot":2,"model":"model-a","actual_cost":9600,"reserved_cost":25700,"started_at":1798066464},
		"518":{"status":"finished","executor_slot":2,"model":"model-a","actual_cost":9600,"reserved_cost":25700,"started_at":1798066464},
		"522":{"status":"timed_out","executor_slot":2,"model":"model-a","actual_cost":0,"reserved_cost":26300,"started_at":0},
		"526":{"status":"finished","executor_slot":2,"model":"model-a","actual_cost":9600,"reserved_cost":25700,"started_at":1798066465},
		"530":{"status":"finished","executor_slot":2,"model":"model-a","actual_cost":9600,"reserved_cost":25700,"started_at":1798066466},
		"534":{"status":"finished","executor_slot":2,"model":"model-a","actual_cost":9600,"reserved_cost":25700,"started_at":1798066466},
		"538":{"status":"finished","executor_slot":2,"model":"model-a","actual_cost":9600,"reserved_cost":25700,"started_at":1798066467},
		"542":{"status":"timed_out","executor_slot":2,"model":"model-a","actual_cost":0,"reserved_cost":26300,"started_at":0},
		"546":{"status":"finished","executor_slot":2,"model":"model-a","actual_cost":9600,"reserved_cost":25700,"started_at":1798066467},
		"550":{"status":"finished","executor_slot":2,"model":"model-a","actual_cost":9600,"reserved_cost":25700,"started_at":1798066468},
		"554":{"status":"finished","executor_slot":2,"model":"model-a","actual_cost":9600,"reserved_cost":25700,"started_at":1798066468},
		"558":{"status":"finished","executor_slot":2,"model":"model-a","actual_cost":9600,"reserved_cost":25700,"started_at":1798066469},
		"562":{"status":"finished","executor_slot":2,"model":"model-a","actual_cost":9600,"reserved_cost":25700,"started_at":1798066471},
		"590":{"status":"finished","executor_slot":2,"model":"model-a","actual_cost":9600,"reserved_cost":25700,"started_at":1798066510},
		"638":{"status":"finished","executor_slot":2,"model":"model-a","actual_cost":9600,"reserved_cost":25700,"started_at":1798066560},
		"642":{"status":"finished","executor_slot":2,"model":"model-a","actual_cost":9600,"reserved_cost":25700,"started_at":1798066579},
		"658":{"status":"finished","executor_slot":2,"model":"model-a","actual_cost":9600,"reserved_cost":25700,"started_at":1798066618},
		"662":{"status":"finished","executor_slot":2,"model":"model-a","actual_cost":9600,"reserved_cost":25700,"started_at":1798066629},
		"698":{"status":"finished","executor_slot":2,"model":"model-a","actual_cost":9600,"reserved_cost":25700,"started_at":1798066735},
		"718":{"status":"finished","executor_slot":2,"model":"model-a","actual_cost":9600,"reserved_cost":25700,"started_at":1798066783},
		"754":{"status":"finished","executor_slot":2,"model":"model-a","actual_cost":9600,"reserved_cost":25700,"started_at":1798066881},
		"758":{"status":"finished","executor_slot":2,"model":"model-a","actual_cost":9600,"reserved_cost":25700,"started_at":1798066901},
		"778":{"status":"finished","executor_slot":2,"model":"model-a","actual_cost":9600,"reserved_cost":25700,"started_at":1798066955},
		"802":{"status":"finished","executor_slot":2,"model":"model-a","actual_cost":9600,"reserved_cost":25700,"started_at":1798067020},
		"822":{"status":"finished","executor_slot":2,"model":"model-a","actual_cost":9600,"reserved_cost":25700,"started_at":1798067075},
		"854":{"status":"finished","executor_slot":2,"model":"model-a","actual_cost":9600,"reserved_cost":25700,"started_at":1798067159},
		"858":{"status":"finished","executor_slot":2,"model":"model-a","actual_cost":9600,"reserved_cost":25700,"started_at":1798067171}
	}`), &records))
	in := InvariantInputs{
		Attribution: evidence, Requests: []RequestResult{request}, NodeHosts: nodes,
		Inferences: map[string]map[string]DebugInference{"6": records},
		Devshards:  []GatewayDevshard{{ID: "6", Resident: true, Nonce: 880}},
		Settings:   invariantSettings{Cases: map[string]string{clientErrorAnswered4xx: "client-error-costs-the-host-nothing"}},
	}
	for _, line := range []string{
		// v7 run, host-stats.jsonl:998
		`{"at":"2026-12-23T23:07:35.731160455Z","host":"versiond-0","participant":"gonka1d0j4qgy563m760wmgacpehquc4uwkttzcjuypg","kind":"shard","escrow_id":"6","nonce":880,"state_root":"v7","host_stats":{"0":{"missed":13,"invalid":0,"cost":1296000},"1":{"missed":12,"invalid":0,"cost":1334400},"2":{"missed":16,"invalid":0,"cost":1267200},"3":{"missed":13,"invalid":0,"cost":1368300}},"group":[{"SlotID":0,"ValidatorAddress":"gonka1d0j4qgy563m760wmgacpehquc4uwkttzcjuypg"},{"SlotID":1,"ValidatorAddress":"gonka1lf565ahhlhut5cwj099gkw9t5uvp6n5fnwz6p4"},{"SlotID":2,"ValidatorAddress":"gonka1e3j847qjujhtzdxu3u5fqe2lhk0p4wr7aydjqr"},{"SlotID":3,"ValidatorAddress":"gonka14c6fjrwjfu47xqua8yrzv42sdce3k28x3625qu"}]}`,
		// v7 run, host-stats.jsonl:1006
		`{"at":"2026-12-23T23:07:35.731207576Z","host":"versiond-2","participant":"gonka1lf565ahhlhut5cwj099gkw9t5uvp6n5fnwz6p4","kind":"shard","escrow_id":"6","nonce":869,"state_root":"v7","host_stats":{"0":{"missed":13,"invalid":0,"cost":1296000},"1":{"missed":12,"invalid":0,"cost":1334400},"2":{"missed":16,"invalid":0,"cost":1267200},"3":{"missed":13,"invalid":0,"cost":1368300}},"group":[{"SlotID":0,"ValidatorAddress":"gonka1d0j4qgy563m760wmgacpehquc4uwkttzcjuypg"},{"SlotID":1,"ValidatorAddress":"gonka1lf565ahhlhut5cwj099gkw9t5uvp6n5fnwz6p4"},{"SlotID":2,"ValidatorAddress":"gonka1e3j847qjujhtzdxu3u5fqe2lhk0p4wr7aydjqr"},{"SlotID":3,"ValidatorAddress":"gonka14c6fjrwjfu47xqua8yrzv42sdce3k28x3625qu"}]}`,
		// v7 run, host-stats.jsonl:1010
		`{"at":"2026-12-23T23:07:35.731281937Z","host":"versiond-3","participant":"gonka1e3j847qjujhtzdxu3u5fqe2lhk0p4wr7aydjqr","kind":"shard","escrow_id":"6","nonce":879,"state_root":"v7","host_stats":{"0":{"missed":13,"invalid":0,"cost":1296000},"1":{"missed":12,"invalid":0,"cost":1334400},"2":{"missed":16,"invalid":0,"cost":1267200},"3":{"missed":13,"invalid":0,"cost":1368300}},"group":[{"SlotID":0,"ValidatorAddress":"gonka1d0j4qgy563m760wmgacpehquc4uwkttzcjuypg"},{"SlotID":1,"ValidatorAddress":"gonka1lf565ahhlhut5cwj099gkw9t5uvp6n5fnwz6p4"},{"SlotID":2,"ValidatorAddress":"gonka1e3j847qjujhtzdxu3u5fqe2lhk0p4wr7aydjqr"},{"SlotID":3,"ValidatorAddress":"gonka14c6fjrwjfu47xqua8yrzv42sdce3k28x3625qu"}]}`,
		// v7 run, host-stats.jsonl:1014
		`{"at":"2026-12-23T23:07:35.730756571Z","host":"versiond-4","participant":"gonka14c6fjrwjfu47xqua8yrzv42sdce3k28x3625qu","kind":"shard","escrow_id":"6","nonce":869,"state_root":"v7","host_stats":{"0":{"missed":13,"invalid":0,"cost":1296000},"1":{"missed":12,"invalid":0,"cost":1334400},"2":{"missed":16,"invalid":0,"cost":1267200},"3":{"missed":13,"invalid":0,"cost":1368300}},"group":[{"SlotID":0,"ValidatorAddress":"gonka1d0j4qgy563m760wmgacpehquc4uwkttzcjuypg"},{"SlotID":1,"ValidatorAddress":"gonka1lf565ahhlhut5cwj099gkw9t5uvp6n5fnwz6p4"},{"SlotID":2,"ValidatorAddress":"gonka1e3j847qjujhtzdxu3u5fqe2lhk0p4wr7aydjqr"},{"SlotID":3,"ValidatorAddress":"gonka14c6fjrwjfu47xqua8yrzv42sdce3k28x3625qu"}]}`,
	} {
		var row HostStatsSample
		require.NoError(t, json.Unmarshal([]byte(line), &row))
		in.HostStats = append(in.HostStats, row)
		in.Hosts = append(in.Hosts, InvariantHost{ID: row.Host, Participant: row.Participant})
	}
	evidence.CapturedAt = parseLogTime(t, "2026-12-23T23:07:36.728476599Z")
	// v7 run, run-inputs.json, invariants.attribution.inference_reads["6"].
	require.NoError(t, json.Unmarshal([]byte(`{"6":{"at":"2026-12-23T23:08:00.671881752Z","nonce":0,"sealed":false,"error":"current state not signed by a quorum at the inference nonce"}}`), &evidence.InferenceReads))
	// v7 run, dapi-host-stats.jsonl:134
	var binding DapiHostSample
	require.NoError(t, json.Unmarshal([]byte(`{"at":"2026-12-23T23:07:35.903171831Z","hosts":{"versiond-0":{"challenged":false,"nodes":["mock-openai-0"],"allocations":1569,"node_allocations":{"mock-openai-0":1569},"challenge_rejections":0,"acquire_errors":0},"versiond-1":{"challenged":false,"nodes":["mock-openai-1"],"allocations":304,"node_allocations":{"mock-openai-1":304},"challenge_rejections":0,"acquire_errors":0},"versiond-2":{"challenged":false,"nodes":["mock-openai-2"],"allocations":1691,"node_allocations":{"mock-openai-2":1691},"challenge_rejections":0,"acquire_errors":0},"versiond-3":{"challenged":false,"nodes":["mock-openai-3"],"allocations":1952,"node_allocations":{"mock-openai-3":1952},"challenge_rejections":0,"acquire_errors":900},"versiond-4":{"challenged":false,"nodes":["mock-openai-4"],"allocations":1883,"node_allocations":{"mock-openai-4":1883},"challenge_rejections":0,"acquire_errors":414}}}`), &binding))
	in.DapiHosts = []DapiHostSample{binding}
	c := newInvariantContext(in)
	result := penaltyResult{Observed: 1}
	require.Len(t, evidence.Commits, 1)
	require.False(t, c.judgePenaltyNonce(newPenaltyIndex(c), &result, evidence.Commits[0], false, true))
	checks, table := result.check(c, clientErrorAnswered4xx, "no penalties")
	require.Empty(t, table.(penaltyResult).Unavailable)
	require.Contains(t, table.(penaltyResult).Violations, "6/106: timed_out with a miss")
	require.Equal(t, "XFAIL", markKnownBugs(checks, []Case{{ID: "client-error-costs-the-host-nothing", KnownBug: "#1903"}}, false)[0].Status)
}

// Test flow:
//  1. Load a withholding and its return, and the 32 terminal attempts explaining the next rate-based withholding.
//  2. Require client-only attribution with enough matching evidence for both published masses.
//  3. Add a pre-reset empty execution and require it to be excluded from this cohort.
//  4. Move its terminal to the reset boundary and require mixed attribution within the fault grace.
//  5. Remove the prior duration, return, or complete journal evidence and require unavailable attribution.
//  6. Check a zero streak, missing sample evidence, missing rate aggregates, and an unknown reason.
func TestRealFailureRateRestriction(t *testing.T) {
	nodes := map[string]string{"mock-openai-2": "versiond-2"}
	evidence := readLogSliceForNodes(t, nodes,
		// v7 run, compose.log:2118
		`mock-openai-2-1                 | {"msg":"mock ML attribution fault","time":"2026-12-24T00:15:06.308979609Z","started_at":"2026-12-24T00:15:06.308944048Z","load_request":"faults-attribution-1515-001362","request_id":"9c70508b3502a28e180cf34eca17a85d","seed":69,"kind":"client","status":400}`,
		// v7 run, compose.log:2188
		`mock-openai-2-1                 | {"msg":"mock ML attribution fault","time":"2026-12-24T00:15:09.801204694Z","started_at":"2026-12-24T00:15:09.801161013Z","load_request":"faults-attribution-1515-001390","request_id":"ef367670087a89c53ce36acd7b9627a3","seed":97,"kind":"client","status":400}`,
		// v7 run, compose.log:2231
		`mock-openai-2-1                 | {"msg":"mock ML attribution fault","time":"2026-12-24T00:15:12.711031854Z","started_at":"2026-12-24T00:15:12.710984253Z","load_request":"faults-attribution-1515-001413","request_id":"7094a128f58985c59c600f5c790ac688","seed":121,"kind":"client","status":422}`,
		// v7 run, compose.log:2233
		`mock-openai-2-1                 | {"msg":"mock ML attribution fault","time":"2026-12-24T00:15:20.926578542Z","started_at":"2026-12-24T00:15:20.926541381Z","load_request":"faults-attribution-1515-001479","request_id":"70943666602b5ef8e792cabc60d1bee4","seed":189,"kind":"client","status":422}`,
		// v7 run, compose.log:2234
		`mock-openai-2-1                 | {"msg":"mock ML attribution fault","time":"2026-12-24T00:15:21.175141944Z","started_at":"2026-12-24T00:15:21.175102823Z","load_request":"faults-attribution-1515-001481","request_id":"dd0f9c64c4b75efd7966b8ae3c288873","seed":193,"kind":"client","status":400}`,
		// v7 run, compose.log:33257
		`gateway-1                       | {"time":"2026-12-24T00:13:51.342404308Z","level":"WARN","msg":"host withheld from routing","host":"g9vq73hl","model":"model-a","reason":"consecutive_failures","ejection_count":2,"consecutive_failures":42,"failure_rate":1,"failure_volume":1,"withheld_for_ms":60000}`,
		// v7 run, compose.log:61514
		`gateway-1                       | {"time":"2026-12-24T00:15:04.410284206Z","level":"INFO","msg":"nonce committed","request":"643170a414ec230dcf05595f4bb02a50","escrow":"3","nonce":49,"host":"g9vq73hl","slot":1,"role":"primary","reason":"primary_suspicious","input_bytes":225,"max_tokens":32}`,
		// v7 run, compose.log:62309
		`gateway-1                       | {"time":"2026-12-24T00:15:05.628267016Z","level":"INFO","msg":"attempt finished","request":"643170a414ec230dcf05595f4bb02a50","escrow":"3","nonce":49,"host":"g9vq73hl","terminal":"lost","nonce_finished":true,"state_divergent":false,"local_fault":false,"gateway_pressure":false,"content_chunks":32,"stream_chunks":35,"output_bytes":5887,"usage_tokens":8,"usage_prompt_tokens":88,"max_gap_ms":190,"max_gap_at_chunk":27,"mean_gap_ms":27,"chat_frames":10,"chat_frames_signed":3,"chat_frame_token_counts":[0,32,32],"receipt_ms":21,"first_token_ms":258,"first_content_ms":258,"attempt_ms":1217}`,
		// v7 run, compose.log:62311
		`gateway-1                       | {"time":"2026-12-24T00:15:05.628340137Z","level":"INFO","msg":"host back in routing","host":"g9vq73hl","model":"model-a","ejection_count":2}`,
		// v7 run, compose.log:62327
		`gateway-1                       | {"time":"2026-12-24T00:15:05.788176898Z","level":"INFO","msg":"nonce committed","request":"91fc00247a2f779a238813113a5d5f50","escrow":"3","nonce":65,"host":"g9vq73hl","slot":1,"role":"primary","reason":"primary","input_bytes":225,"max_tokens":32}`,
		// v7 run, compose.log:62365
		`gateway-1                       | {"time":"2026-12-24T00:15:06.292505223Z","level":"INFO","msg":"nonce committed","request":"9c70508b3502a28e180cf34eca17a85d","escrow":"3","nonce":69,"host":"g9vq73hl","slot":1,"role":"primary","reason":"primary","input_bytes":231,"max_tokens":32}`,
		// v7 run, compose.log:62506
		`gateway-1                       | {"time":"2026-12-24T00:15:06.313668702Z","level":"INFO","msg":"attempt finished","request":"9c70508b3502a28e180cf34eca17a85d","escrow":"3","nonce":69,"host":"g9vq73hl","terminal":"sse_truncated","nonce_finished":false,"state_divergent":false,"local_fault":false,"gateway_pressure":false,"content_chunks":1,"stream_chunks":2,"output_bytes":135,"usage_tokens":0,"chat_frames":4,"chat_frames_signed":3,"chat_frame_token_counts":[0,0,0],"receipt_ms":16,"first_token_ms":18,"attempt_ms":20}`,
		// v7 run, compose.log:62534
		`gateway-1                       | {"time":"2026-12-24T00:15:06.788053769Z","level":"INFO","msg":"nonce committed","request":"dc66f452cba9207762ba571ca2b70304","escrow":"3","nonce":73,"host":"g9vq73hl","slot":1,"role":"primary","reason":"primary","input_bytes":225,"max_tokens":32}`,
		// v7 run, compose.log:62545
		`gateway-1                       | {"time":"2026-12-24T00:15:07.203920817Z","level":"INFO","msg":"attempt finished","request":"91fc00247a2f779a238813113a5d5f50","escrow":"3","nonce":65,"host":"g9vq73hl","terminal":"won","nonce_finished":true,"state_divergent":false,"local_fault":false,"gateway_pressure":false,"content_chunks":32,"stream_chunks":35,"output_bytes":5887,"usage_tokens":8,"usage_prompt_tokens":88,"max_gap_ms":146,"max_gap_at_chunk":22,"mean_gap_ms":24,"chat_frames":10,"chat_frames_signed":3,"chat_frame_token_counts":[0,32,32],"receipt_ms":28,"first_token_ms":580,"first_content_ms":580,"attempt_ms":1415}`,
		// v7 run, compose.log:62553
		`gateway-1                       | {"time":"2026-12-24T00:15:07.290405512Z","level":"INFO","msg":"nonce committed","request":"1fc898b325b4b9899f615576b742a943","escrow":"3","nonce":77,"host":"g9vq73hl","slot":1,"role":"primary","reason":"primary","input_bytes":225,"max_tokens":32}`,
		// v7 run, compose.log:62565
		`gateway-1                       | {"time":"2026-12-24T00:15:07.786307301Z","level":"INFO","msg":"nonce committed","request":"f4c63e426a542a9a069a877920bf0afd","escrow":"3","nonce":81,"host":"g9vq73hl","slot":1,"role":"primary","reason":"primary","input_bytes":225,"max_tokens":32}`,
		// v7 run, compose.log:62580
		`gateway-1                       | {"time":"2026-12-24T00:15:08.104943293Z","level":"INFO","msg":"attempt finished","request":"dc66f452cba9207762ba571ca2b70304","escrow":"3","nonce":73,"host":"g9vq73hl","terminal":"won","nonce_finished":true,"state_divergent":false,"local_fault":false,"gateway_pressure":false,"content_chunks":32,"stream_chunks":35,"output_bytes":5887,"usage_tokens":8,"usage_prompt_tokens":88,"max_gap_ms":152,"max_gap_at_chunk":2,"mean_gap_ms":25,"chat_frames":10,"chat_frames_signed":3,"chat_frame_token_counts":[0,32,32],"receipt_ms":17,"first_token_ms":442,"first_content_ms":442,"attempt_ms":1316}`,
		// v7 run, compose.log:62585
		`gateway-1                       | {"time":"2026-12-24T00:15:08.287134627Z","level":"INFO","msg":"nonce committed","request":"ddda80931a0ffb09995c064c5e9b3f67","escrow":"3","nonce":85,"host":"g9vq73hl","slot":1,"role":"primary","reason":"primary","input_bytes":225,"max_tokens":32}`,
		// v7 run, compose.log:62611
		`gateway-1                       | {"time":"2026-12-24T00:15:08.772233375Z","level":"INFO","msg":"attempt finished","request":"1fc898b325b4b9899f615576b742a943","escrow":"3","nonce":77,"host":"g9vq73hl","terminal":"won","nonce_finished":true,"state_divergent":false,"local_fault":false,"gateway_pressure":false,"content_chunks":32,"stream_chunks":35,"output_bytes":5887,"usage_tokens":8,"usage_prompt_tokens":88,"max_gap_ms":198,"max_gap_at_chunk":17,"mean_gap_ms":26,"chat_frames":10,"chat_frames_signed":3,"chat_frame_token_counts":[0,32,32],"receipt_ms":17,"first_token_ms":566,"first_content_ms":566,"attempt_ms":1481}`,
		// v7 run, compose.log:62613
		`gateway-1                       | {"time":"2026-12-24T00:15:08.785728847Z","level":"INFO","msg":"nonce committed","request":"2981650dc18bfac47095d5d1446e28de","escrow":"3","nonce":89,"host":"g9vq73hl","slot":1,"role":"primary","reason":"primary","input_bytes":225,"max_tokens":32}`,
		// v7 run, compose.log:62644
		`gateway-1                       | {"time":"2026-12-24T00:15:09.208140648Z","level":"INFO","msg":"attempt finished","request":"f4c63e426a542a9a069a877920bf0afd","escrow":"3","nonce":81,"host":"g9vq73hl","terminal":"won","nonce_finished":true,"state_divergent":false,"local_fault":false,"gateway_pressure":false,"content_chunks":32,"stream_chunks":35,"output_bytes":5887,"usage_tokens":8,"usage_prompt_tokens":88,"max_gap_ms":210,"max_gap_at_chunk":2,"mean_gap_ms":33,"chat_frames":10,"chat_frames_signed":3,"chat_frame_token_counts":[0,32,32],"receipt_ms":11,"first_token_ms":280,"first_content_ms":280,"attempt_ms":1421}`,
		// v7 run, compose.log:62647
		`gateway-1                       | {"time":"2026-12-24T00:15:09.287463303Z","level":"INFO","msg":"nonce committed","request":"63309be2572b71c87aa54aa8479ad50d","escrow":"3","nonce":93,"host":"g9vq73hl","slot":1,"role":"primary","reason":"primary","input_bytes":225,"max_tokens":32}`,
		// v7 run, compose.log:62651
		`gateway-1                       | {"time":"2026-12-24T00:15:09.419515711Z","level":"INFO","msg":"attempt finished","request":"ddda80931a0ffb09995c064c5e9b3f67","escrow":"3","nonce":85,"host":"g9vq73hl","terminal":"won","nonce_finished":true,"state_divergent":false,"local_fault":false,"gateway_pressure":false,"content_chunks":32,"stream_chunks":35,"output_bytes":5887,"usage_tokens":8,"usage_prompt_tokens":88,"max_gap_ms":178,"max_gap_at_chunk":22,"mean_gap_ms":26,"chat_frames":10,"chat_frames_signed":3,"chat_frame_token_counts":[0,32,32],"receipt_ms":14,"first_token_ms":221,"first_content_ms":221,"attempt_ms":1132}`,
		// v7 run, compose.log:62662
		`gateway-1                       | {"time":"2026-12-24T00:15:09.785553277Z","level":"INFO","msg":"nonce committed","request":"ef367670087a89c53ce36acd7b9627a3","escrow":"3","nonce":97,"host":"g9vq73hl","slot":1,"role":"primary","reason":"primary","input_bytes":231,"max_tokens":32}`,
		// v7 run, compose.log:62664
		`gateway-1                       | {"time":"2026-12-24T00:15:09.806559794Z","level":"INFO","msg":"attempt finished","request":"ef367670087a89c53ce36acd7b9627a3","escrow":"3","nonce":97,"host":"g9vq73hl","terminal":"sse_truncated","nonce_finished":false,"state_divergent":false,"local_fault":false,"gateway_pressure":false,"content_chunks":1,"stream_chunks":2,"output_bytes":135,"usage_tokens":0,"chat_frames":4,"chat_frames_signed":3,"chat_frame_token_counts":[0,0,0],"receipt_ms":16,"first_token_ms":19,"attempt_ms":20}`,
		// v7 run, compose.log:62685
		`gateway-1                       | {"time":"2026-12-24T00:15:10.112400321Z","level":"INFO","msg":"attempt finished","request":"2981650dc18bfac47095d5d1446e28de","escrow":"3","nonce":89,"host":"g9vq73hl","terminal":"won","nonce_finished":true,"state_divergent":false,"local_fault":false,"gateway_pressure":false,"content_chunks":32,"stream_chunks":35,"output_bytes":5887,"usage_tokens":8,"usage_prompt_tokens":88,"max_gap_ms":193,"max_gap_at_chunk":2,"mean_gap_ms":27,"chat_frames":10,"chat_frames_signed":3,"chat_frame_token_counts":[0,32,32],"receipt_ms":14,"first_token_ms":375,"first_content_ms":375,"attempt_ms":1326}`,
		// v7 run, compose.log:62692
		`gateway-1                       | {"time":"2026-12-24T00:15:10.287085331Z","level":"INFO","msg":"nonce committed","request":"16c2cea9abdbe5b321c742c211c84836","escrow":"3","nonce":101,"host":"g9vq73hl","slot":1,"role":"primary","reason":"primary","input_bytes":225,"max_tokens":32}`,
		// v7 run, compose.log:62699
		`gateway-1                       | {"time":"2026-12-24T00:15:10.452442794Z","level":"INFO","msg":"attempt finished","request":"63309be2572b71c87aa54aa8479ad50d","escrow":"3","nonce":93,"host":"g9vq73hl","terminal":"won","nonce_finished":true,"state_divergent":false,"local_fault":false,"gateway_pressure":false,"content_chunks":32,"stream_chunks":35,"output_bytes":5887,"usage_tokens":8,"usage_prompt_tokens":88,"max_gap_ms":191,"max_gap_at_chunk":22,"mean_gap_ms":30,"chat_frames":10,"chat_frames_signed":3,"chat_frame_token_counts":[0,32,32],"receipt_ms":18,"first_token_ms":119,"first_content_ms":119,"attempt_ms":1161}`,
		// v7 run, compose.log:62711
		`gateway-1                       | {"time":"2026-12-24T00:15:10.789002508Z","level":"INFO","msg":"nonce committed","request":"6906eb38b792b71c8ca79bc27a74a388","escrow":"3","nonce":105,"host":"g9vq73hl","slot":1,"role":"primary","reason":"primary","input_bytes":225,"max_tokens":32}`,
		// v7 run, compose.log:62909
		`gateway-1                       | {"time":"2026-12-24T00:15:11.287595288Z","level":"INFO","msg":"nonce committed","request":"68132cb50a2044de1f60873c36b65abd","escrow":"3","nonce":109,"host":"g9vq73hl","slot":1,"role":"primary","reason":"primary","input_bytes":225,"max_tokens":32}`,
		// v7 run, compose.log:63008
		`gateway-1                       | {"time":"2026-12-24T00:15:11.394072849Z","level":"INFO","msg":"attempt finished","request":"16c2cea9abdbe5b321c742c211c84836","escrow":"3","nonce":101,"host":"g9vq73hl","terminal":"won","nonce_finished":true,"state_divergent":false,"local_fault":false,"gateway_pressure":false,"content_chunks":32,"stream_chunks":35,"output_bytes":5921,"usage_tokens":8,"usage_prompt_tokens":88,"max_gap_ms":162,"max_gap_at_chunk":7,"mean_gap_ms":26,"chat_frames":10,"chat_frames_signed":3,"chat_frame_token_counts":[0,32,32],"receipt_ms":18,"first_token_ms":208,"first_content_ms":208,"attempt_ms":1106}`,
		// v7 run, compose.log:63077
		`gateway-1                       | {"time":"2026-12-24T00:15:11.786140188Z","level":"INFO","msg":"nonce committed","request":"2646f20e590c78d47f0be6114a813c2b","escrow":"3","nonce":113,"host":"g9vq73hl","slot":1,"role":"primary","reason":"primary","input_bytes":225,"max_tokens":32}`,
		// v7 run, compose.log:63100
		`gateway-1                       | {"time":"2026-12-24T00:15:11.962570257Z","level":"INFO","msg":"attempt finished","request":"6906eb38b792b71c8ca79bc27a74a388","escrow":"3","nonce":105,"host":"g9vq73hl","terminal":"won","nonce_finished":true,"state_divergent":false,"local_fault":false,"gateway_pressure":false,"content_chunks":32,"stream_chunks":35,"output_bytes":5921,"usage_tokens":8,"usage_prompt_tokens":88,"max_gap_ms":221,"max_gap_at_chunk":2,"mean_gap_ms":26,"chat_frames":10,"chat_frames_signed":3,"chat_frame_token_counts":[0,32,32],"receipt_ms":17,"first_token_ms":265,"first_content_ms":265,"attempt_ms":1172}`,
		// v7 run, compose.log:63108
		`gateway-1                       | {"time":"2026-12-24T00:15:12.285486857Z","level":"INFO","msg":"nonce committed","request":"f802b64121e2748180eb27ba076b42e4","escrow":"3","nonce":117,"host":"g9vq73hl","slot":1,"role":"primary","reason":"primary","input_bytes":225,"max_tokens":32}`,
		// v7 run, compose.log:63151
		`gateway-1                       | {"time":"2026-12-24T00:15:12.694322745Z","level":"INFO","msg":"nonce committed","request":"7094a128f58985c59c600f5c790ac688","escrow":"3","nonce":121,"host":"g9vq73hl","slot":1,"role":"speculative","reason":"attempt_failed","input_bytes":231,"max_tokens":32}`,
		// v7 run, compose.log:63163
		`gateway-1                       | {"time":"2026-12-24T00:15:12.715589785Z","level":"INFO","msg":"attempt finished","request":"7094a128f58985c59c600f5c790ac688","escrow":"3","nonce":121,"host":"g9vq73hl","terminal":"sse_truncated","nonce_finished":false,"state_divergent":false,"local_fault":false,"gateway_pressure":false,"content_chunks":1,"stream_chunks":2,"output_bytes":136,"usage_tokens":0,"chat_frames":4,"chat_frames_signed":3,"chat_frame_token_counts":[0,0,0],"receipt_ms":16,"first_token_ms":19,"attempt_ms":21}`,
		// v7 run, compose.log:63166
		`gateway-1                       | {"time":"2026-12-24T00:15:12.722985868Z","level":"INFO","msg":"attempt finished","request":"68132cb50a2044de1f60873c36b65abd","escrow":"3","nonce":109,"host":"g9vq73hl","terminal":"won","nonce_finished":true,"state_divergent":false,"local_fault":false,"gateway_pressure":false,"content_chunks":32,"stream_chunks":35,"output_bytes":5921,"usage_tokens":8,"usage_prompt_tokens":88,"max_gap_ms":190,"max_gap_at_chunk":17,"mean_gap_ms":28,"chat_frames":10,"chat_frames_signed":3,"chat_frame_token_counts":[0,32,32],"receipt_ms":16,"first_token_ms":454,"first_content_ms":454,"attempt_ms":1434}`,
		// v7 run, compose.log:63181
		`gateway-1                       | {"time":"2026-12-24T00:15:13.035128787Z","level":"INFO","msg":"nonce committed","request":"5a4c8de26a4501ecb6bc43ba362e5ee3","escrow":"3","nonce":125,"host":"g9vq73hl","slot":1,"role":"primary","reason":"primary","input_bytes":225,"max_tokens":32}`,
		// v7 run, compose.log:63339
		`gateway-1                       | {"time":"2026-12-24T00:15:13.057094475Z","level":"INFO","msg":"attempt finished","request":"2646f20e590c78d47f0be6114a813c2b","escrow":"3","nonce":113,"host":"g9vq73hl","terminal":"won","nonce_finished":true,"state_divergent":false,"local_fault":false,"gateway_pressure":false,"content_chunks":32,"stream_chunks":35,"output_bytes":5921,"usage_tokens":8,"usage_prompt_tokens":88,"max_gap_ms":208,"max_gap_at_chunk":12,"mean_gap_ms":28,"chat_frames":10,"chat_frames_signed":3,"chat_frame_token_counts":[0,32,32],"receipt_ms":16,"first_token_ms":272,"first_content_ms":272,"attempt_ms":1265}`,
		// v7 run, compose.log:63355
		`gateway-1                       | {"time":"2026-12-24T00:15:13.536526039Z","level":"INFO","msg":"nonce committed","request":"8de44da76f6e9997239688fad502cb35","escrow":"3","nonce":129,"host":"g9vq73hl","slot":1,"role":"primary","reason":"primary","input_bytes":225,"max_tokens":32}`,
		// v7 run, compose.log:63501
		`gateway-1                       | {"time":"2026-12-24T00:15:13.851358988Z","level":"INFO","msg":"attempt finished","request":"f802b64121e2748180eb27ba076b42e4","escrow":"3","nonce":117,"host":"g9vq73hl","terminal":"won","nonce_finished":true,"state_divergent":false,"local_fault":false,"gateway_pressure":false,"content_chunks":32,"stream_chunks":35,"output_bytes":5921,"usage_tokens":8,"usage_prompt_tokens":88,"max_gap_ms":167,"max_gap_at_chunk":2,"mean_gap_ms":27,"chat_frames":10,"chat_frames_signed":3,"chat_frame_token_counts":[0,32,32],"receipt_ms":17,"first_token_ms":627,"first_content_ms":627,"attempt_ms":1565}`,
		// v7 run, compose.log:63505
		`gateway-1                       | {"time":"2026-12-24T00:15:14.04136709Z","level":"INFO","msg":"nonce committed","request":"9dd55a9ebefd29b163ee914231530dac","escrow":"3","nonce":133,"host":"g9vq73hl","slot":1,"role":"primary","reason":"primary","input_bytes":225,"max_tokens":32}`,
		// v7 run, compose.log:63512
		`gateway-1                       | {"time":"2026-12-24T00:15:14.251205735Z","level":"INFO","msg":"attempt finished","request":"5a4c8de26a4501ecb6bc43ba362e5ee3","escrow":"3","nonce":125,"host":"g9vq73hl","terminal":"won","nonce_finished":true,"state_divergent":false,"local_fault":false,"gateway_pressure":false,"content_chunks":32,"stream_chunks":35,"output_bytes":5921,"usage_tokens":8,"usage_prompt_tokens":88,"max_gap_ms":195,"max_gap_at_chunk":2,"mean_gap_ms":26,"chat_frames":10,"chat_frames_signed":3,"chat_frame_token_counts":[0,32,32],"receipt_ms":20,"first_token_ms":316,"first_content_ms":316,"attempt_ms":1215}`,
		// v7 run, compose.log:63610
		`gateway-1                       | {"time":"2026-12-24T00:15:14.536658993Z","level":"INFO","msg":"nonce committed","request":"5255d9ab5272f4d2e695c739738a5905","escrow":"3","nonce":137,"host":"g9vq73hl","slot":1,"role":"primary","reason":"primary","input_bytes":225,"max_tokens":32}`,
		// v7 run, compose.log:63617
		`gateway-1                       | {"time":"2026-12-24T00:15:14.690731409Z","level":"INFO","msg":"attempt finished","request":"8de44da76f6e9997239688fad502cb35","escrow":"3","nonce":129,"host":"g9vq73hl","terminal":"won","nonce_finished":true,"state_divergent":false,"local_fault":false,"gateway_pressure":false,"content_chunks":32,"stream_chunks":35,"output_bytes":5921,"usage_tokens":8,"usage_prompt_tokens":88,"max_gap_ms":228,"max_gap_at_chunk":7,"mean_gap_ms":29,"chat_frames":10,"chat_frames_signed":3,"chat_frame_token_counts":[0,32,32],"receipt_ms":16,"first_token_ms":152,"first_content_ms":152,"attempt_ms":1153}`,
		// v7 run, compose.log:63643
		`gateway-1                       | {"time":"2026-12-24T00:15:15.042505975Z","level":"INFO","msg":"nonce committed","request":"04aa10c19ad397f90ca88c3725c9cc64","escrow":"3","nonce":141,"host":"g9vq73hl","slot":1,"role":"primary","reason":"primary","input_bytes":225,"max_tokens":32}`,
		// v7 run, compose.log:64481
		`gateway-1                       | {"time":"2026-12-24T00:15:15.540266626Z","level":"INFO","msg":"nonce committed","request":"79f2a8061dcc20a910fc3d407b4590a2","escrow":"3","nonce":145,"host":"g9vq73hl","slot":1,"role":"primary","reason":"primary","input_bytes":225,"max_tokens":32}`,
		// v7 run, compose.log:64483
		`gateway-1                       | {"time":"2026-12-24T00:15:15.581586451Z","level":"INFO","msg":"attempt finished","request":"9dd55a9ebefd29b163ee914231530dac","escrow":"3","nonce":133,"host":"g9vq73hl","terminal":"won","nonce_finished":true,"state_divergent":false,"local_fault":false,"gateway_pressure":false,"content_chunks":32,"stream_chunks":35,"output_bytes":5921,"usage_tokens":8,"usage_prompt_tokens":88,"max_gap_ms":252,"max_gap_at_chunk":12,"mean_gap_ms":32,"chat_frames":10,"chat_frames_signed":3,"chat_frame_token_counts":[0,32,32],"receipt_ms":19,"first_token_ms":443,"first_content_ms":443,"attempt_ms":1540}`,
		// v7 run, compose.log:64490
		`gateway-1                       | {"time":"2026-12-24T00:15:15.754865005Z","level":"INFO","msg":"attempt finished","request":"5255d9ab5272f4d2e695c739738a5905","escrow":"3","nonce":137,"host":"g9vq73hl","terminal":"won","nonce_finished":true,"state_divergent":false,"local_fault":false,"gateway_pressure":false,"content_chunks":32,"stream_chunks":35,"output_bytes":5921,"usage_tokens":8,"usage_prompt_tokens":88,"max_gap_ms":226,"max_gap_at_chunk":2,"mean_gap_ms":32,"chat_frames":10,"chat_frames_signed":3,"chat_frame_token_counts":[0,32,32],"receipt_ms":18,"first_token_ms":101,"first_content_ms":101,"attempt_ms":1217}`,
		// v7 run, compose.log:64518
		`gateway-1                       | {"time":"2026-12-24T00:15:16.05073318Z","level":"INFO","msg":"nonce committed","request":"fb85974c8c687d2704a1508cde5c379c","escrow":"3","nonce":149,"host":"g9vq73hl","slot":1,"role":"primary","reason":"primary","input_bytes":225,"max_tokens":32}`,
		// v7 run, compose.log:64528
		`gateway-1                       | {"time":"2026-12-24T00:15:16.180580963Z","level":"INFO","msg":"attempt finished","request":"04aa10c19ad397f90ca88c3725c9cc64","escrow":"3","nonce":141,"host":"g9vq73hl","terminal":"won","nonce_finished":true,"state_divergent":false,"local_fault":false,"gateway_pressure":false,"content_chunks":32,"stream_chunks":35,"output_bytes":5921,"usage_tokens":8,"usage_prompt_tokens":88,"max_gap_ms":186,"max_gap_at_chunk":12,"mean_gap_ms":26,"chat_frames":10,"chat_frames_signed":3,"chat_frame_token_counts":[0,32,32],"receipt_ms":22,"first_token_ms":213,"first_content_ms":213,"attempt_ms":1137}`,
		// v7 run, compose.log:64538
		`gateway-1                       | {"time":"2026-12-24T00:15:16.537093702Z","level":"INFO","msg":"nonce committed","request":"d2464910f2fca206f05a374704128b5a","escrow":"3","nonce":153,"host":"g9vq73hl","slot":1,"role":"primary","reason":"primary","input_bytes":225,"max_tokens":32}`,
		// v7 run, compose.log:64558
		`gateway-1                       | {"time":"2026-12-24T00:15:16.917994956Z","level":"INFO","msg":"attempt finished","request":"79f2a8061dcc20a910fc3d407b4590a2","escrow":"3","nonce":145,"host":"g9vq73hl","terminal":"won","nonce_finished":true,"state_divergent":false,"local_fault":false,"gateway_pressure":false,"content_chunks":32,"stream_chunks":35,"output_bytes":5921,"usage_tokens":8,"usage_prompt_tokens":88,"max_gap_ms":193,"max_gap_at_chunk":27,"mean_gap_ms":30,"chat_frames":10,"chat_frames_signed":3,"chat_frame_token_counts":[0,32,32],"receipt_ms":17,"first_token_ms":327,"first_content_ms":327,"attempt_ms":1377}`,
		// v7 run, compose.log:64577
		`gateway-1                       | {"time":"2026-12-24T00:15:17.03818359Z","level":"INFO","msg":"nonce committed","request":"0803851cf3a59d024c14369d17ca5ba5","escrow":"3","nonce":157,"host":"g9vq73hl","slot":1,"role":"primary","reason":"primary","input_bytes":225,"max_tokens":32}`,
		// v7 run, compose.log:64590
		`gateway-1                       | {"time":"2026-12-24T00:15:17.226664955Z","level":"INFO","msg":"attempt finished","request":"fb85974c8c687d2704a1508cde5c379c","escrow":"3","nonce":149,"host":"g9vq73hl","terminal":"won","nonce_finished":true,"state_divergent":false,"local_fault":false,"gateway_pressure":false,"content_chunks":32,"stream_chunks":35,"output_bytes":5921,"usage_tokens":8,"usage_prompt_tokens":88,"max_gap_ms":222,"max_gap_at_chunk":7,"mean_gap_ms":28,"chat_frames":10,"chat_frames_signed":3,"chat_frame_token_counts":[0,32,32],"receipt_ms":22,"first_token_ms":204,"first_content_ms":204,"attempt_ms":1175}`,
		// v7 run, compose.log:64602
		`gateway-1                       | {"time":"2026-12-24T00:15:17.536421607Z","level":"INFO","msg":"nonce committed","request":"3cd649cbd1010a1bf7043af8baf98836","escrow":"3","nonce":161,"host":"g9vq73hl","slot":1,"role":"primary","reason":"primary","input_bytes":225,"max_tokens":32}`,
		// v7 run, compose.log:64610
		`gateway-1                       | {"time":"2026-12-24T00:15:17.705593194Z","level":"INFO","msg":"attempt finished","request":"d2464910f2fca206f05a374704128b5a","escrow":"3","nonce":153,"host":"g9vq73hl","terminal":"won","nonce_finished":true,"state_divergent":false,"local_fault":false,"gateway_pressure":false,"content_chunks":32,"stream_chunks":35,"output_bytes":5921,"usage_tokens":8,"usage_prompt_tokens":88,"max_gap_ms":232,"max_gap_at_chunk":12,"mean_gap_ms":28,"chat_frames":10,"chat_frames_signed":3,"chat_frame_token_counts":[0,32,32],"receipt_ms":17,"first_token_ms":197,"first_content_ms":197,"attempt_ms":1167}`,
		// v7 run, compose.log:64636
		`gateway-1                       | {"time":"2026-12-24T00:15:18.040721731Z","level":"INFO","msg":"nonce committed","request":"5a1733375aa33c33ab094e0892f39984","escrow":"3","nonce":165,"host":"g9vq73hl","slot":1,"role":"primary","reason":"primary","input_bytes":225,"max_tokens":32}`,
		// v7 run, compose.log:64652
		`gateway-1                       | {"time":"2026-12-24T00:15:18.538031497Z","level":"INFO","msg":"nonce committed","request":"32f144163b22808a830d62037c4ac62f","escrow":"3","nonce":169,"host":"g9vq73hl","slot":1,"role":"primary","reason":"primary","input_bytes":225,"max_tokens":32}`,
		// v7 run, compose.log:64654
		`gateway-1                       | {"time":"2026-12-24T00:15:18.607083956Z","level":"INFO","msg":"attempt finished","request":"3cd649cbd1010a1bf7043af8baf98836","escrow":"3","nonce":161,"host":"g9vq73hl","terminal":"won","nonce_finished":true,"state_divergent":false,"local_fault":false,"gateway_pressure":false,"content_chunks":32,"stream_chunks":35,"output_bytes":5921,"usage_tokens":8,"usage_prompt_tokens":88,"max_gap_ms":125,"max_gap_at_chunk":17,"mean_gap_ms":23,"chat_frames":10,"chat_frames_signed":3,"chat_frame_token_counts":[0,32,32],"receipt_ms":18,"first_token_ms":270,"first_content_ms":270,"attempt_ms":1070}`,
		// v7 run, compose.log:64660
		`gateway-1                       | {"time":"2026-12-24T00:15:18.771894773Z","level":"INFO","msg":"attempt finished","request":"0803851cf3a59d024c14369d17ca5ba5","escrow":"3","nonce":157,"host":"g9vq73hl","terminal":"won","nonce_finished":true,"state_divergent":false,"local_fault":false,"gateway_pressure":false,"content_chunks":32,"stream_chunks":35,"output_bytes":5921,"usage_tokens":8,"usage_prompt_tokens":88,"max_gap_ms":216,"max_gap_at_chunk":2,"mean_gap_ms":31,"chat_frames":10,"chat_frames_signed":3,"chat_frame_token_counts":[0,32,32],"receipt_ms":29,"first_token_ms":647,"first_content_ms":647,"attempt_ms":1733}`,
		// v7 run, compose.log:64696
		`gateway-1                       | {"time":"2026-12-24T00:15:19.034332372Z","level":"INFO","msg":"nonce committed","request":"29e7160205936039f18c50801a0b470e","escrow":"3","nonce":173,"host":"g9vq73hl","slot":1,"role":"primary","reason":"primary","input_bytes":225,"max_tokens":32}`,
		// v7 run, compose.log:64709
		`gateway-1                       | {"time":"2026-12-24T00:15:19.157910205Z","level":"INFO","msg":"attempt finished","request":"5a1733375aa33c33ab094e0892f39984","escrow":"3","nonce":165,"host":"g9vq73hl","terminal":"won","nonce_finished":true,"state_divergent":false,"local_fault":false,"gateway_pressure":false,"content_chunks":32,"stream_chunks":35,"output_bytes":5921,"usage_tokens":8,"usage_prompt_tokens":88,"max_gap_ms":226,"max_gap_at_chunk":2,"mean_gap_ms":25,"chat_frames":10,"chat_frames_signed":3,"chat_frame_token_counts":[0,32,32],"receipt_ms":14,"first_token_ms":234,"first_content_ms":234,"attempt_ms":1116}`,
		// v7 run, compose.log:64725
		`gateway-1                       | {"time":"2026-12-24T00:15:19.537756766Z","level":"INFO","msg":"nonce committed","request":"5be8d45ba6c2985d28e17f2815fdb703","escrow":"3","nonce":177,"host":"g9vq73hl","slot":1,"role":"primary","reason":"primary","input_bytes":225,"max_tokens":32}`,
		// v7 run, compose.log:64752
		`gateway-1                       | {"time":"2026-12-24T00:15:20.073585326Z","level":"INFO","msg":"attempt finished","request":"29e7160205936039f18c50801a0b470e","escrow":"3","nonce":173,"host":"g9vq73hl","terminal":"won","nonce_finished":true,"state_divergent":false,"local_fault":false,"gateway_pressure":false,"content_chunks":32,"stream_chunks":35,"output_bytes":5921,"usage_tokens":8,"usage_prompt_tokens":88,"max_gap_ms":156,"max_gap_at_chunk":12,"mean_gap_ms":23,"chat_frames":10,"chat_frames_signed":3,"chat_frame_token_counts":[0,32,32],"receipt_ms":13,"first_token_ms":232,"first_content_ms":232,"attempt_ms":1039}`,
		// v7 run, compose.log:64780
		`gateway-1                       | {"time":"2026-12-24T00:15:20.812706578Z","level":"INFO","msg":"attempt finished","request":"5be8d45ba6c2985d28e17f2815fdb703","escrow":"3","nonce":177,"host":"g9vq73hl","terminal":"won","nonce_finished":true,"state_divergent":false,"local_fault":false,"gateway_pressure":false,"content_chunks":32,"stream_chunks":35,"output_bytes":5921,"usage_tokens":8,"usage_prompt_tokens":88,"max_gap_ms":247,"max_gap_at_chunk":22,"mean_gap_ms":30,"chat_frames":10,"chat_frames_signed":3,"chat_frame_token_counts":[0,32,32],"receipt_ms":15,"first_token_ms":220,"first_content_ms":220,"attempt_ms":1274}`,
		// v7 run, compose.log:64786
		`gateway-1                       | {"time":"2026-12-24T00:15:20.912399022Z","level":"INFO","msg":"nonce committed","request":"70943666602b5ef8e792cabc60d1bee4","escrow":"3","nonce":189,"host":"g9vq73hl","slot":1,"role":"primary","reason":"primary","input_bytes":231,"max_tokens":32}`,
		// v7 run, compose.log:64788
		`gateway-1                       | {"time":"2026-12-24T00:15:20.931471477Z","level":"INFO","msg":"attempt finished","request":"70943666602b5ef8e792cabc60d1bee4","escrow":"3","nonce":189,"host":"g9vq73hl","terminal":"sse_truncated","nonce_finished":false,"state_divergent":false,"local_fault":false,"gateway_pressure":false,"content_chunks":1,"stream_chunks":2,"output_bytes":136,"usage_tokens":0,"chat_frames":4,"chat_frames_signed":3,"chat_frame_token_counts":[0,0,0],"receipt_ms":14,"first_token_ms":16,"attempt_ms":18}`,
		// v7 run, compose.log:64796
		`gateway-1                       | {"time":"2026-12-24T00:15:21.007885698Z","level":"INFO","msg":"attempt finished","request":"32f144163b22808a830d62037c4ac62f","escrow":"3","nonce":169,"host":"g9vq73hl","terminal":"won","nonce_finished":true,"state_divergent":false,"local_fault":false,"gateway_pressure":false,"content_chunks":32,"stream_chunks":35,"output_bytes":5921,"usage_tokens":8,"usage_prompt_tokens":88,"max_gap_ms":157,"max_gap_at_chunk":27,"mean_gap_ms":25,"chat_frames":10,"chat_frames_signed":3,"chat_frame_token_counts":[0,32,32],"receipt_ms":14,"first_token_ms":1602,"first_content_ms":1602,"attempt_ms":2469}`,
		// v7 run, compose.log:64804
		`gateway-1                       | {"time":"2026-12-24T00:15:21.161601431Z","level":"INFO","msg":"nonce committed","request":"dd0f9c64c4b75efd7966b8ae3c288873","escrow":"3","nonce":193,"host":"g9vq73hl","slot":1,"role":"primary","reason":"primary","input_bytes":231,"max_tokens":32}`,
		// v7 run, compose.log:64807
		`gateway-1                       | {"time":"2026-12-24T00:15:21.179832716Z","level":"INFO","msg":"attempt finished","request":"dd0f9c64c4b75efd7966b8ae3c288873","escrow":"3","nonce":193,"host":"g9vq73hl","terminal":"sse_truncated","nonce_finished":false,"state_divergent":false,"local_fault":false,"gateway_pressure":false,"content_chunks":1,"stream_chunks":2,"output_bytes":136,"usage_tokens":0,"chat_frames":4,"chat_frames_signed":3,"chat_frame_token_counts":[0,0,0],"receipt_ms":13,"first_token_ms":16,"attempt_ms":18}`,
		// v7 run, compose.log:64808
		`gateway-1                       | {"time":"2026-12-24T00:15:21.179888637Z","level":"WARN","msg":"host withheld from routing","host":"g9vq73hl","model":"model-a","reason":"failure_rate","ejection_count":3,"consecutive_failures":1,"failure_rate":0.15627829024958803,"failure_volume":31.738216915808383,"withheld_for_ms":60000}`,
	)
	var requests []RequestResult
	for _, line := range []string{
		// v7 run, requests.jsonl:1345
		`{"request_id":"faults-attribution-1515-001347","gateway_request_id":"643170a414ec230dcf05595f4bb02a50","started_at":"2026-12-24T00:15:04.405392431Z","duration":1170389673,"status":200,"outcome":"completed","model":"model-a","max_tokens":32}`,
		// v7 run, requests.jsonl:1353
		`{"client_refusal_status":400,"request_id":"faults-attribution-1515-001362","gateway_request_id":"9c70508b3502a28e180cf34eca17a85d","started_at":"2026-12-24T00:15:06.280380326Z","duration":33317776,"status":400,"outcome":"error","error":"{\"error\":{\"message\":\"an upstream host rejected the request: invalid test prompt\"}}\n","error_category":"http_400","model":"model-a","max_tokens":32}`,
		// v7 run, requests.jsonl:1359
		`{"request_id":"faults-attribution-1515-001358","gateway_request_id":"91fc00247a2f779a238813113a5d5f50","started_at":"2026-12-24T00:15:05.780755975Z","duration":1423683967,"status":200,"outcome":"completed","model":"model-a","max_tokens":32}`,
		// v7 run, requests.jsonl:1364
		`{"request_id":"faults-attribution-1515-001366","gateway_request_id":"dc66f452cba9207762ba571ca2b70304","started_at":"2026-12-24T00:15:06.779678715Z","duration":1325743063,"status":200,"outcome":"completed","model":"model-a","max_tokens":32}`,
		// v7 run, requests.jsonl:1369
		`{"request_id":"faults-attribution-1515-001370","gateway_request_id":"1fc898b325b4b9899f615576b742a943","started_at":"2026-12-24T00:15:07.280411879Z","duration":1492340262,"status":200,"outcome":"completed","model":"model-a","max_tokens":32}`,
		// v7 run, requests.jsonl:1375
		`{"request_id":"faults-attribution-1515-001374","gateway_request_id":"f4c63e426a542a9a069a877920bf0afd","started_at":"2026-12-24T00:15:07.780376955Z","duration":1428171978,"status":200,"outcome":"completed","model":"model-a","max_tokens":32}`,
		// v7 run, requests.jsonl:1376
		`{"request_id":"faults-attribution-1515-001378","gateway_request_id":"ddda80931a0ffb09995c064c5e9b3f67","started_at":"2026-12-24T00:15:08.280051467Z","duration":1139894529,"status":200,"outcome":"completed","model":"model-a","max_tokens":32}`,
		// v7 run, requests.jsonl:1378
		`{"client_refusal_status":400,"request_id":"faults-attribution-1515-001390","gateway_request_id":"ef367670087a89c53ce36acd7b9627a3","started_at":"2026-12-24T00:15:09.779986334Z","duration":27142506,"status":400,"outcome":"error","error":"{\"error\":{\"message\":\"an upstream host rejected the request: invalid test prompt\"}}\n","error_category":"http_400","model":"model-a","max_tokens":32}`,
		// v7 run, requests.jsonl:1383
		`{"request_id":"faults-attribution-1515-001382","gateway_request_id":"2981650dc18bfac47095d5d1446e28de","started_at":"2026-12-24T00:15:08.779855381Z","duration":1333004266,"status":200,"outcome":"completed","model":"model-a","max_tokens":32}`,
		// v7 run, requests.jsonl:1386
		`{"request_id":"faults-attribution-1515-001386","gateway_request_id":"63309be2572b71c87aa54aa8479ad50d","started_at":"2026-12-24T00:15:09.279738856Z","duration":1173525428,"status":200,"outcome":"completed","model":"model-a","max_tokens":32}`,
		// v7 run, requests.jsonl:1393
		`{"request_id":"faults-attribution-1515-001394","gateway_request_id":"16c2cea9abdbe5b321c742c211c84836","started_at":"2026-12-24T00:15:10.280627898Z","duration":1114011237,"status":200,"outcome":"completed","model":"model-a","max_tokens":32}`,
		// v7 run, requests.jsonl:1396
		`{"request_id":"faults-attribution-1515-001398","gateway_request_id":"6906eb38b792b71c8ca79bc27a74a388","started_at":"2026-12-24T00:15:10.78029473Z","duration":1182788173,"status":200,"outcome":"completed","model":"model-a","max_tokens":32}`,
		// v7 run, requests.jsonl:1403
		`{"request_id":"faults-attribution-1515-001402","gateway_request_id":"68132cb50a2044de1f60873c36b65abd","started_at":"2026-12-24T00:15:11.280573089Z","duration":1442878425,"status":200,"outcome":"completed","model":"model-a","max_tokens":32}`,
		// v7 run, requests.jsonl:1404
		`{"client_refusal_status":422,"request_id":"faults-attribution-1515-001413","gateway_request_id":"7094a128f58985c59c600f5c790ac688","started_at":"2026-12-24T00:15:12.654634818Z","duration":88499758,"status":503,"outcome":"error","error":"{\"error\":{\"message\":\"upstream hosts are overloaded; retry the request\"}}\n","error_category":"http_503","model":"model-a","max_tokens":32}`,
		// v7 run, requests.jsonl:1407
		`{"request_id":"faults-attribution-1515-001406","gateway_request_id":"2646f20e590c78d47f0be6114a813c2b","started_at":"2026-12-24T00:15:11.779903358Z","duration":1277139636,"status":200,"outcome":"completed","model":"model-a","max_tokens":32}`,
		// v7 run, requests.jsonl:1413
		`{"request_id":"faults-attribution-1515-001410","gateway_request_id":"f802b64121e2748180eb27ba076b42e4","started_at":"2026-12-24T00:15:12.280588082Z","duration":1571336112,"status":200,"outcome":"completed","model":"model-a","max_tokens":32}`,
		// v7 run, requests.jsonl:1415
		`{"request_id":"faults-attribution-1515-001416","gateway_request_id":"5a4c8de26a4501ecb6bc43ba362e5ee3","started_at":"2026-12-24T00:15:13.030810658Z","duration":1220827082,"status":200,"outcome":"completed","model":"model-a","max_tokens":32}`,
		// v7 run, requests.jsonl:1419
		`{"request_id":"faults-attribution-1515-001420","gateway_request_id":"8de44da76f6e9997239688fad502cb35","started_at":"2026-12-24T00:15:13.53037661Z","duration":1160822965,"status":200,"outcome":"completed","model":"model-a","max_tokens":32}`,
		// v7 run, requests.jsonl:1426
		`{"request_id":"faults-attribution-1515-001424","gateway_request_id":"9dd55a9ebefd29b163ee914231530dac","started_at":"2026-12-24T00:15:14.030597848Z","duration":1551523689,"status":200,"outcome":"completed","model":"model-a","max_tokens":32}`,
		// v7 run, requests.jsonl:1428
		`{"request_id":"faults-attribution-1515-001428","gateway_request_id":"5255d9ab5272f4d2e695c739738a5905","started_at":"2026-12-24T00:15:14.530598484Z","duration":1224814367,"status":200,"outcome":"completed","model":"model-a","max_tokens":32}`,
		// v7 run, requests.jsonl:1432
		`{"request_id":"faults-attribution-1515-001432","gateway_request_id":"04aa10c19ad397f90ca88c3725c9cc64","started_at":"2026-12-24T00:15:15.030643521Z","duration":1152637633,"status":200,"outcome":"completed","model":"model-a","max_tokens":32}`,
		// v7 run, requests.jsonl:1438
		`{"request_id":"faults-attribution-1515-001436","gateway_request_id":"79f2a8061dcc20a910fc3d407b4590a2","started_at":"2026-12-24T00:15:15.530299553Z","duration":1390774477,"status":200,"outcome":"completed","model":"model-a","max_tokens":32}`,
		// v7 run, requests.jsonl:1441
		`{"request_id":"faults-attribution-1515-001440","gateway_request_id":"fb85974c8c687d2704a1508cde5c379c","started_at":"2026-12-24T00:15:16.041787039Z","duration":1185375362,"status":200,"outcome":"completed","model":"model-a","max_tokens":32}`,
		// v7 run, requests.jsonl:1444
		`{"request_id":"faults-attribution-1515-001444","gateway_request_id":"d2464910f2fca206f05a374704128b5a","started_at":"2026-12-24T00:15:16.529760499Z","duration":1176263060,"status":200,"outcome":"completed","model":"model-a","max_tokens":32}`,
		// v7 run, requests.jsonl:1447
		`{"request_id":"faults-attribution-1515-001452","gateway_request_id":"3cd649cbd1010a1bf7043af8baf98836","started_at":"2026-12-24T00:15:17.530548621Z","duration":1077066501,"status":200,"outcome":"completed","model":"model-a","max_tokens":32}`,
		// v7 run, requests.jsonl:1449
		`{"request_id":"faults-attribution-1515-001448","gateway_request_id":"0803851cf3a59d024c14369d17ca5ba5","started_at":"2026-12-24T00:15:17.032094202Z","duration":1740424698,"status":200,"outcome":"completed","model":"model-a","max_tokens":32}`,
		// v7 run, requests.jsonl:1454
		`{"request_id":"faults-attribution-1515-001456","gateway_request_id":"5a1733375aa33c33ab094e0892f39984","started_at":"2026-12-24T00:15:18.030784059Z","duration":1127574111,"status":200,"outcome":"completed","model":"model-a","max_tokens":32}`,
		// v7 run, requests.jsonl:1461
		`{"request_id":"faults-attribution-1515-001464","gateway_request_id":"29e7160205936039f18c50801a0b470e","started_at":"2026-12-24T00:15:19.029646959Z","duration":1044436333,"status":200,"outcome":"completed","model":"model-a","max_tokens":32}`,
		// v7 run, requests.jsonl:1465
		`{"request_id":"faults-attribution-1515-001468","gateway_request_id":"5be8d45ba6c2985d28e17f2815fdb703","started_at":"2026-12-24T00:15:19.530793568Z","duration":1282452496,"status":200,"outcome":"completed","model":"model-a","max_tokens":32}`,
		// v7 run, requests.jsonl:1468
		`{"client_refusal_status":422,"request_id":"faults-attribution-1515-001479","gateway_request_id":"70943666602b5ef8e792cabc60d1bee4","started_at":"2026-12-24T00:15:20.905356462Z","duration":80197944,"status":503,"outcome":"error","error":"{\"error\":{\"message\":\"upstream hosts are overloaded; retry the request\"}}\n","error_category":"http_503","model":"model-a","max_tokens":32}`,
		// v7 run, requests.jsonl:1469
		`{"request_id":"faults-attribution-1515-001460","gateway_request_id":"32f144163b22808a830d62037c4ac62f","started_at":"2026-12-24T00:15:18.53033817Z","duration":2478006533,"status":200,"outcome":"completed","model":"model-a","max_tokens":32}`,
		// v7 run, requests.jsonl:1472
		`{"client_refusal_status":400,"request_id":"faults-attribution-1515-001481","gateway_request_id":"dd0f9c64c4b75efd7966b8ae3c288873","started_at":"2026-12-24T00:15:21.155135238Z","duration":25226844,"status":400,"outcome":"error","error":"{\"error\":{\"message\":\"an upstream host rejected the request: invalid test prompt\"}}\n","error_category":"http_400","model":"model-a","max_tokens":32}`,
	} {
		var request RequestResult
		require.NoError(t, json.Unmarshal([]byte(line), &request))
		requests = append(requests, request)
	}
	require.Len(t, evidence.Restrictions, 3)
	previous := evidence.Restrictions[0]
	require.Equal(t, int64(60000), previous.WithheldForMS)
	// Keep the previous edge as context for the one under judgment.
	started := previous.At.Add(time.Nanosecond)
	evidence.CapturedAt = parseLogTime(t, "2026-12-24T00:34:22.658536617Z")
	evidence.JournalComplete, evidence.VotesComplete = true, true
	in := InvariantInputs{
		Started: started, Workload: 4 * time.Minute, Attribution: evidence,
		Settings:  invariantSettings{Grace: 190 * time.Second, Cases: map[string]string{clientErrorAnswered4xx: "client-error-costs-the-host-nothing"}},
		Hosts:     []InvariantHost{{ID: "versiond-2", Participant: "gonka19vfu6hq89yrgtfvcmk3kzyf6y90ku2g9vq73hl"}},
		NodeHosts: nodes, Requests: requests,
		Metrics: []MetricsSample{
			{At: started, Target: gatewayService, Values: map[string]float64{"process_start_time_seconds": 100}},
			{At: evidence.CapturedAt, Target: gatewayService, Values: map[string]float64{"process_start_time_seconds": 100}},
		},
		DapiHosts: []DapiHostSample{{At: evidence.CapturedAt, Hosts: map[string]DapiHostRow{
			"versiond-2": {Allocations: 7, NodeAllocations: map[string]uint64{"mock-openai-2": 7}},
		}}},
	}
	restrictionIndex := len(evidence.Restrictions) - 1
	restriction := evidence.Restrictions[restrictionIndex]
	require.Equal(t, failureRate, restriction.Reason)
	require.Equal(t, uint64(1), restriction.FailureCount)
	require.Equal(t, 0.15627829024958803, restriction.FailureRate)
	require.Equal(t, 31.738216915808383, restriction.FailureVolume)
	context := newInvariantContext(in)
	index := newPenaltyIndex(context)
	require.True(t, index.knownClientRestrictions[restriction])
	checks, table := evalQuarantineOnlyInFaultWindows(context)
	require.Empty(t, table.(penaltyResult).Unavailable)
	require.Len(t, checks, 2)
	require.True(t, checks[0].Passed, checks[0].Details)
	require.Contains(t, checks[1].Details, failureRate)
	for _, request := range requests {
		if request.ClientRefusalStatus != 0 {
			require.False(t, index.anonymousConsequence(restriction.Host, restriction.Model, request.StartedAt, time.Time{}))
		}
	}
	t.Run("pre-reset and boundary failures", func(t *testing.T) {
		empty := readLogSliceForNodes(t, nodes,
			// v7 run, compose.log:2112
			`mock-openai-2-1                 | {"msg":"mock ML attribution fault","time":"2026-12-24T00:14:40.018650027Z","started_at":"2026-12-24T00:14:39.68888131Z","load_request":"faults-attribution-1515-001149","request_id":"317549b80f61bba90bea9c1981f288b2","seed":845,"kind":"empty_execution","status":200}`,
			// v7 run, compose.log:50848
			`gateway-1                       | {"time":"2026-12-24T00:14:39.667472789Z","level":"INFO","msg":"nonce committed","request":"317549b80f61bba90bea9c1981f288b2","escrow":"1","nonce":845,"host":"g9vq73hl","slot":1,"role":"primary","reason":"primary_suspicious","input_bytes":225,"max_tokens":32}`,
			// v7 run, compose.log:50880
			`gateway-1                       | {"time":"2026-12-24T00:14:40.03127329Z","level":"INFO","msg":"attempt finished","request":"317549b80f61bba90bea9c1981f288b2","escrow":"1","nonce":845,"host":"g9vq73hl","terminal":"empty_stream","nonce_finished":true,"state_divergent":false,"local_fault":false,"gateway_pressure":false,"content_chunks":0,"stream_chunks":3,"output_bytes":352,"usage_tokens":0,"max_gap_ms":0,"max_gap_at_chunk":2,"mean_gap_ms":0,"chat_frames":3,"chat_frames_signed":3,"chat_frame_token_counts":[0,0,0],"last_chunk_head":"data: {\"choices\":[{\"delta\":{},\"finish_reason\":\"stop\",\"index\":0}],\"created\":1798071279,\"id\":\"devshard-1-845\",\"model\":\"model-a\",\"object\":\"chat.completion.chunk\"}\n\n","first_chunk_head":"data: {\"choices\":[{\"delta\":{\"role\":\"assistant\"},\"finish_reason\":null,\"index\":0}],\"created\":1798071279,\"id\":\"devshard-1-845\",\"model\":\"model-a\",\"object\":\"chat.completion.chunk\"}\n\n","finish_reason":"stop","receipt_ms":21,"first_token_ms":351,"attempt_ms":363}`,
		)
		var request RequestResult
		// v7 run, requests.jsonl:1150
		require.NoError(t, json.Unmarshal([]byte(`{"request_id":"faults-attribution-1515-001149","gateway_request_id":"317549b80f61bba90bea9c1981f288b2","started_at":"2026-12-24T00:14:39.654920568Z","duration":1657207079,"status":200,"outcome":"completed","model":"model-a","max_tokens":32}`), &request))
		mixed := *evidence
		mixed.Faults = append(slices.Clone(evidence.Faults), empty.Faults...)
		mixed.Commits = append(slices.Clone(evidence.Commits), empty.Commits...)
		mixed.Terminals = append(slices.Clone(evidence.Terminals), empty.Terminals...)
		changed := in
		changed.Attribution = &mixed
		changed.Requests = append(slices.Clone(requests), request)
		// v7 run, events.json:14
		start := parseLogTime(t, "2026-12-24T00:13:16.154476407Z")
		// v7 run, events.json:15
		end := parseLogTime(t, "2026-12-24T00:14:46.158071109Z")
		changed.Events = []EventRecord{{ID: "empty-execution", Action: mlFaultAction, Target: "mock-openai-2", StartedAt: &start, EndedAt: &end, Params: map[string]any{"patch": map[string]any{"empty_execution_stream": true}}}}
		beforeReset := newPenaltyIndex(newInvariantContext(changed))
		require.True(t, beforeReset.knownClientRestrictions[restriction])
		mixed.Terminals[len(mixed.Terminals)-1].At = previous.At.Add(time.Duration(previous.WithheldForMS) * time.Millisecond)
		atReset := newPenaltyIndex(newInvariantContext(changed))
		require.True(t, atReset.classifiedRestrictions[restriction])
		require.False(t, atReset.knownClientRestrictions[restriction])
		checkPenalty(t, changed, quarantineOnlyInFaultWindows, "")
		changed.Settings.Grace = 0
		_, table := evalQuarantineOnlyInFaultWindows(newInvariantContext(changed))
		require.NotEmpty(t, table.(penaltyResult).Unavailable)
	})
	t.Run("zero consecutive streak", func(t *testing.T) {
		changed := *evidence
		changed.Restrictions = slices.Clone(evidence.Restrictions)
		changed.Restrictions[restrictionIndex].FailureCount = 0
		withRate := in
		withRate.Attribution = &changed
		index := newPenaltyIndex(newInvariantContext(withRate))
		require.True(t, index.knownClientRestrictions[changed.Restrictions[restrictionIndex]])
	})
	for _, missing := range []string{"client evidence", "successful sample", "aggregates", "incorrect reason", "prior duration", "prior withholding", "return", "journal gap"} {
		t.Run(missing, func(t *testing.T) {
			incomplete := *evidence
			incomplete.Restrictions = append([]routingRestriction(nil), evidence.Restrictions...)
			switch missing {
			case "client evidence":
				incomplete.Faults = evidence.Faults[1:]
			case "successful sample":
				for _, terminal := range evidence.Terminals {
					if terminal.Terminal != terminalWon {
						continue
					}
					isMissing := func(candidate attributionAttempt) bool {
						return candidate.attributionNonce == terminal.attributionNonce
					}
					incomplete.Terminals = slices.DeleteFunc(slices.Clone(evidence.Terminals), isMissing)
					incomplete.Commits = slices.DeleteFunc(slices.Clone(evidence.Commits), isMissing)
					break
				}
			case "aggregates":
				incomplete.Restrictions[restrictionIndex].FailureVolume = 0
			case "incorrect reason":
				incomplete.Restrictions[restrictionIndex].Reason = "unrecognized"
			case "prior duration":
				incomplete.Restrictions[0].WithheldForMS = 0
			case "prior withholding":
				incomplete.Restrictions = incomplete.Restrictions[1:]
			case "return":
				incomplete.Restrictions = slices.Delete(incomplete.Restrictions, 1, 2)
			case "journal gap":
				incomplete.JournalComplete = false
			}
			changed := in
			changed.Attribution = &incomplete
			_, table := evalQuarantineOnlyInFaultWindows(newInvariantContext(changed))
			require.NotEmpty(t, table.(penaltyResult).Unavailable)
		})
	}
}

// Test flow:
// 1. Read the recorded withholding transitions through the barrier, then remove the prior duration and rate aggregates.
// 2. Require the raw journal to restore the missing fields into the matching saved transitions.
// 3. Require a missing raw file or a different saved transition to fail recovery.
func TestSavedWithholdingEvidenceRecoveredFromJournal(t *testing.T) {
	lines := []string{
		// v7 run, compose.log:33257
		`gateway-1                       | {"time":"2026-12-24T00:13:51.342404308Z","level":"WARN","msg":"host withheld from routing","host":"g9vq73hl","model":"model-a","reason":"consecutive_failures","ejection_count":2,"consecutive_failures":42,"failure_rate":1,"failure_volume":1,"withheld_for_ms":60000}`,
		// v7 run, compose.log:62311
		`gateway-1                       | {"time":"2026-12-24T00:15:05.628340137Z","level":"INFO","msg":"host back in routing","host":"g9vq73hl","model":"model-a","ejection_count":2}`,
		// v7 run, compose.log:64807
		`gateway-1                       | {"time":"2026-12-24T00:15:21.179832716Z","level":"INFO","msg":"attempt finished","request":"dd0f9c64c4b75efd7966b8ae3c288873","escrow":"3","nonce":193,"host":"g9vq73hl","terminal":"sse_truncated","nonce_finished":false,"state_divergent":false,"local_fault":false,"gateway_pressure":false,"content_chunks":1,"stream_chunks":2,"output_bytes":136,"usage_tokens":0,"chat_frames":4,"chat_frames_signed":3,"chat_frame_token_counts":[0,0,0],"receipt_ms":13,"first_token_ms":16,"attempt_ms":18}`,
		// v7 run, compose.log:64808
		`gateway-1                       | {"time":"2026-12-24T00:15:21.179888637Z","level":"WARN","msg":"host withheld from routing","host":"g9vq73hl","model":"model-a","reason":"failure_rate","ejection_count":3,"consecutive_failures":1,"failure_rate":0.15627829024958803,"failure_volume":31.738216915808383,"withheld_for_ms":60000}`,
		// v7 run, compose.log:111262
		`gateway-1                       | {"time":"2026-12-24T00:34:22.659486987Z","level":"WARN","msg":"request refused","request":"8a7d6e0c5b8e3d187065c7a823ee3833","model":"loadtest-attribution-barrier-DFD3ARN4AAGCOZPYFXBHY7J323","api_key_id":"admin","status":400,"reason":"unsupported_model","messages":1,"nodes":5,"max_members":2,"tools":0,"normalize_us":99}`,
	}
	path := filepath.Join(t.TempDir(), "compose.log")
	require.NoError(t, os.WriteFile(path, []byte(strings.Join(lines, "\n")+"\n"), 0o644))
	evidence := &attributionEvidence{
		BarrierRequest: "8a7d6e0c5b8e3d187065c7a823ee3833",
		CapturedAt:     parseLogTime(t, "2026-12-24T00:34:22.658536617Z"),
	}
	require.NoError(t, evidence.readCompose(path, nil))
	require.True(t, evidence.JournalComplete)
	require.Len(t, evidence.Restrictions, 3)
	original := slices.Clone(evidence.Restrictions)
	evidence.Restrictions[0].WithheldForMS = 0
	require.Error(t, evidence.restoreWithholdingEvidence(filepath.Join(t.TempDir(), "missing.log"), nil))
	require.NoError(t, evidence.restoreWithholdingEvidence(path, nil))
	require.Equal(t, original, evidence.Restrictions)
	evidence.Restrictions[2].FailureRate, evidence.Restrictions[2].FailureVolume = 0, 0
	require.NoError(t, evidence.restoreWithholdingEvidence(path, nil))
	require.Equal(t, original, evidence.Restrictions)
	evidence.Restrictions[0].WithheldForMS = 0
	evidence.Restrictions[0].Host = "different"
	require.Error(t, evidence.restoreWithholdingEvidence(path, nil))
}
