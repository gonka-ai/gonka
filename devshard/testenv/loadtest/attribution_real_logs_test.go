package loadtest

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"devshard/gatewayprotocol/settlement"
	"devshard/internal/testutil"
	"devshard/signing"
	"devshard/state"
	"devshard/storage"
	"devshard/testenv/mockchain/ledgerface"
	"devshard/types"
	"github.com/stretchr/testify/require"
)

func readPenaltyLogSlice(t *testing.T, lines ...string) *attributionEvidence {
	t.Helper()
	path := filepath.Join(t.TempDir(), "compose.log")
	require.NoError(t, os.WriteFile(path, []byte(strings.Join(lines, "\n")+"\n"), 0o644))
	evidence := &attributionEvidence{}
	require.NoError(t, evidence.readCompose(path, map[string]string{"mock-openai-2": "versiond-2", "mock-openai-3": "versiond-3"}))
	return evidence
}

func realRestrictionInputs(t *testing.T) InvariantInputs {
	t.Helper()
	evidence := readPenaltyLogSlice(t,
		// v7+#1903 run, compose.log:1051
		`mock-openai-2-1                 | {"msg":"mock ML attribution fault","time":"2026-12-23T19:47:39.131147454Z","started_at":"2026-12-23T19:47:39.131049453Z","load_request":"faults-attribution-1515-000342","request_id":"58177fc7d0e9e42f73713c783405f66c","seed":225,"kind":"client","status":400}`,
		// v7+#1903 run, compose.log:1055
		`mock-openai-2-1                 | {"msg":"mock ML attribution fault","time":"2026-12-23T19:47:56.745881406Z","started_at":"2026-12-23T19:47:56.502214064Z","load_request":"faults-attribution-1515-000481","request_id":"150c0688703f861a0721951d4bbc3d96","seed":293,"kind":"empty_execution","status":200}`,
		// v7+#1903 run, compose.log:1057
		`mock-openai-2-1                 | {"msg":"mock ML attribution fault","time":"2026-12-23T19:47:57.1080424Z","started_at":"2026-12-23T19:47:56.630539988Z","load_request":"faults-attribution-1515-000482","request_id":"80f223865622e27ca82f8a26fe6e762b","seed":205,"kind":"empty_execution","status":200}`,
		// v7+#1903 run, compose.log:1059
		`mock-openai-2-1                 | {"msg":"mock ML attribution fault","time":"2026-12-23T19:47:57.260098231Z","started_at":"2026-12-23T19:47:57.135206706Z","load_request":"faults-attribution-1515-000486","request_id":"f7eb76b73c1fdb262b34e84ff2d0a2c1","seed":209,"kind":"empty_execution","status":200}`,
		// v7+#1903 run, compose.log:1061
		`mock-openai-2-1                 | {"msg":"mock ML attribution fault","time":"2026-12-23T19:47:57.705899527Z","started_at":"2026-12-23T19:47:57.370952079Z","load_request":"faults-attribution-1515-000488","request_id":"a6d9a7e89db5ffb5783d69231a87948c","seed":213,"kind":"empty_execution","status":200}`,
		// v7+#1903 run, compose.log:1063
		`mock-openai-2-1                 | {"msg":"mock ML attribution fault","time":"2026-12-23T19:47:57.905284211Z","started_at":"2026-12-23T19:47:57.751815644Z","load_request":"faults-attribution-1515-000491","request_id":"d45ea4ac06303ed28902b60113886b80","seed":297,"kind":"empty_execution","status":200}`,
		// v7+#1903 run, compose.log:1073
		`mock-openai-2-1                 | {"msg":"mock ML attribution fault","time":"2026-12-23T19:47:58.304805306Z","started_at":"2026-12-23T19:47:58.13099639Z","load_request":"faults-attribution-1515-000494","request_id":"4359ec98e4c98887563138d4b9954301","seed":301,"kind":"empty_execution","status":200}`,
		// v7+#1903 run, compose.log:19669
		`gateway-1                       | {"time":"2026-12-23T19:47:39.113458415Z","level":"INFO","msg":"nonce committed","request":"58177fc7d0e9e42f73713c783405f66c","escrow":"1","nonce":225,"host":"ah9x7nn0","slot":1,"role":"primary","reason":"primary","input_bytes":231,"max_tokens":32}`,
		// v7+#1903 run, compose.log:19818
		`gateway-1                       | {"time":"2026-12-23T19:47:39.142248339Z","level":"INFO","msg":"attempt finished","request":"58177fc7d0e9e42f73713c783405f66c","escrow":"1","nonce":225,"host":"ah9x7nn0","terminal":"error_stream","nonce_finished":true,"state_divergent":false,"local_fault":false,"gateway_pressure":false,"content_chunks":1,"stream_chunks":2,"output_bytes":136,"usage_tokens":0,"chat_frames":4,"chat_frames_signed":4,"chat_frame_token_counts":[0,0,0,0],"receipt_ms":17,"first_token_ms":20,"attempt_ms":27}`,
		// v7+#1903 run, compose.log:33947
		`gateway-1                       | {"time":"2026-12-23T19:47:56.484496225Z","level":"INFO","msg":"nonce committed","request":"150c0688703f861a0721951d4bbc3d96","escrow":"1","nonce":293,"host":"ah9x7nn0","slot":1,"role":"primary","reason":"primary","input_bytes":225,"max_tokens":32}`,
		// v7+#1903 run, compose.log:34031
		`gateway-1                       | {"time":"2026-12-23T19:47:56.614565368Z","level":"INFO","msg":"nonce committed","request":"80f223865622e27ca82f8a26fe6e762b","escrow":"2","nonce":205,"host":"ah9x7nn0","slot":1,"role":"primary","reason":"primary","input_bytes":225,"max_tokens":32}`,
		// v7+#1903 run, compose.log:34143
		`gateway-1                       | {"time":"2026-12-23T19:47:56.756123801Z","level":"INFO","msg":"attempt finished","request":"150c0688703f861a0721951d4bbc3d96","escrow":"1","nonce":293,"host":"ah9x7nn0","terminal":"empty_stream","nonce_finished":true,"state_divergent":false,"local_fault":false,"gateway_pressure":false,"content_chunks":0,"stream_chunks":3,"output_bytes":352,"usage_tokens":0,"max_gap_ms":0,"max_gap_at_chunk":2,"mean_gap_ms":0,"chat_frames":3,"chat_frames_signed":3,"chat_frame_token_counts":[0,0,0],"last_chunk_head":"data: {\"choices\":[{\"delta\":{},\"finish_reason\":\"stop\",\"index\":0}],\"created\":1798055276,\"id\":\"devshard-1-293\",\"model\":\"model-a\",\"object\":\"chat.completion.chunk\"}\n\n","first_chunk_head":"data: {\"choices\":[{\"delta\":{\"role\":\"assistant\"},\"finish_reason\":null,\"index\":0}],\"created\":1798055276,\"id\":\"devshard-1-293\",\"model\":\"model-a\",\"object\":\"chat.completion.chunk\"}\n\n","finish_reason":"stop","receipt_ms":17,"first_token_ms":262,"attempt_ms":270}`,
		// v7+#1903 run, compose.log:34695
		`gateway-1                       | {"time":"2026-12-23T19:47:57.115273282Z","level":"INFO","msg":"nonce committed","request":"f7eb76b73c1fdb262b34e84ff2d0a2c1","escrow":"2","nonce":209,"host":"ah9x7nn0","slot":1,"role":"primary","reason":"primary","input_bytes":225,"max_tokens":32}`,
		// v7+#1903 run, compose.log:34696
		`gateway-1                       | {"time":"2026-12-23T19:47:57.12045938Z","level":"INFO","msg":"attempt finished","request":"80f223865622e27ca82f8a26fe6e762b","escrow":"2","nonce":205,"host":"ah9x7nn0","terminal":"empty_stream","nonce_finished":true,"state_divergent":false,"local_fault":false,"gateway_pressure":false,"content_chunks":0,"stream_chunks":3,"output_bytes":352,"usage_tokens":0,"max_gap_ms":0,"max_gap_at_chunk":2,"mean_gap_ms":0,"chat_frames":3,"chat_frames_signed":3,"chat_frame_token_counts":[0,0,0],"last_chunk_head":"data: {\"choices\":[{\"delta\":{},\"finish_reason\":\"stop\",\"index\":0}],\"created\":1798055277,\"id\":\"devshard-2-205\",\"model\":\"model-a\",\"object\":\"chat.completion.chunk\"}\n\n","first_chunk_head":"data: {\"choices\":[{\"delta\":{\"role\":\"assistant\"},\"finish_reason\":null,\"index\":0}],\"created\":1798055277,\"id\":\"devshard-2-205\",\"model\":\"model-a\",\"object\":\"chat.completion.chunk\"}\n\n","finish_reason":"stop","receipt_ms":15,"first_token_ms":494,"attempt_ms":504}`,
		// v7+#1903 run, compose.log:34977
		`gateway-1                       | {"time":"2026-12-23T19:47:57.270412827Z","level":"INFO","msg":"attempt finished","request":"f7eb76b73c1fdb262b34e84ff2d0a2c1","escrow":"2","nonce":209,"host":"ah9x7nn0","terminal":"empty_stream","nonce_finished":true,"state_divergent":false,"local_fault":false,"gateway_pressure":false,"content_chunks":0,"stream_chunks":3,"output_bytes":352,"usage_tokens":0,"max_gap_ms":0,"max_gap_at_chunk":2,"mean_gap_ms":0,"chat_frames":3,"chat_frames_signed":3,"chat_frame_token_counts":[0,0,0],"last_chunk_head":"data: {\"choices\":[{\"delta\":{},\"finish_reason\":\"stop\",\"index\":0}],\"created\":1798055277,\"id\":\"devshard-2-209\",\"model\":\"model-a\",\"object\":\"chat.completion.chunk\"}\n\n","first_chunk_head":"data: {\"choices\":[{\"delta\":{\"role\":\"assistant\"},\"finish_reason\":null,\"index\":0}],\"created\":1798055277,\"id\":\"devshard-2-209\",\"model\":\"model-a\",\"object\":\"chat.completion.chunk\"}\n\n","finish_reason":"stop","receipt_ms":17,"first_token_ms":145,"attempt_ms":154}`,
		// v7+#1903 run, compose.log:35212
		`gateway-1                       | {"time":"2026-12-23T19:47:57.359037345Z","level":"INFO","msg":"nonce committed","request":"a6d9a7e89db5ffb5783d69231a87948c","escrow":"2","nonce":213,"host":"ah9x7nn0","slot":1,"role":"primary","reason":"primary","input_bytes":225,"max_tokens":32}`,
		// v7+#1903 run, compose.log:35248
		`gateway-1                       | {"time":"2026-12-23T19:47:57.716394445Z","level":"INFO","msg":"attempt finished","request":"a6d9a7e89db5ffb5783d69231a87948c","escrow":"2","nonce":213,"host":"ah9x7nn0","terminal":"empty_stream","nonce_finished":true,"state_divergent":false,"local_fault":false,"gateway_pressure":false,"content_chunks":0,"stream_chunks":3,"output_bytes":352,"usage_tokens":0,"max_gap_ms":0,"max_gap_at_chunk":2,"mean_gap_ms":0,"chat_frames":3,"chat_frames_signed":3,"chat_frame_token_counts":[0,0,0],"last_chunk_head":"data: {\"choices\":[{\"delta\":{},\"finish_reason\":\"stop\",\"index\":0}],\"created\":1798055277,\"id\":\"devshard-2-213\",\"model\":\"model-a\",\"object\":\"chat.completion.chunk\"}\n\n","first_chunk_head":"data: {\"choices\":[{\"delta\":{\"role\":\"assistant\"},\"finish_reason\":null,\"index\":0}],\"created\":1798055277,\"id\":\"devshard-2-213\",\"model\":\"model-a\",\"object\":\"chat.completion.chunk\"}\n\n","finish_reason":"stop","receipt_ms":12,"first_token_ms":348,"attempt_ms":356}`,
		// v7+#1903 run, compose.log:35270
		`gateway-1                       | {"time":"2026-12-23T19:47:57.734837733Z","level":"INFO","msg":"nonce committed","request":"d45ea4ac06303ed28902b60113886b80","escrow":"1","nonce":297,"host":"ah9x7nn0","slot":1,"role":"primary","reason":"primary","input_bytes":225,"max_tokens":32}`,
		// v7+#1903 run, compose.log:35359
		`gateway-1                       | {"time":"2026-12-23T19:47:57.914405673Z","level":"INFO","msg":"attempt finished","request":"d45ea4ac06303ed28902b60113886b80","escrow":"1","nonce":297,"host":"ah9x7nn0","terminal":"empty_stream","nonce_finished":true,"state_divergent":false,"local_fault":false,"gateway_pressure":false,"content_chunks":0,"stream_chunks":3,"output_bytes":352,"usage_tokens":0,"max_gap_ms":0,"max_gap_at_chunk":2,"mean_gap_ms":0,"chat_frames":3,"chat_frames_signed":3,"chat_frame_token_counts":[0,0,0],"last_chunk_head":"data: {\"choices\":[{\"delta\":{},\"finish_reason\":\"stop\",\"index\":0}],\"created\":1798055277,\"id\":\"devshard-1-297\",\"model\":\"model-a\",\"object\":\"chat.completion.chunk\"}\n\n","first_chunk_head":"data: {\"choices\":[{\"delta\":{\"role\":\"assistant\"},\"finish_reason\":null,\"index\":0}],\"created\":1798055277,\"id\":\"devshard-1-297\",\"model\":\"model-a\",\"object\":\"chat.completion.chunk\"}\n\n","finish_reason":"stop","receipt_ms":17,"first_token_ms":171,"attempt_ms":179}`,
		// v7+#1903 run, compose.log:35634
		`gateway-1                       | {"time":"2026-12-23T19:47:58.11055008Z","level":"INFO","msg":"nonce committed","request":"4359ec98e4c98887563138d4b9954301","escrow":"1","nonce":301,"host":"ah9x7nn0","slot":1,"role":"primary","reason":"primary","input_bytes":225,"max_tokens":32}`,
		// v7+#1903 run, compose.log:35692
		`gateway-1                       | {"time":"2026-12-23T19:47:58.318154656Z","level":"INFO","msg":"attempt finished","request":"4359ec98e4c98887563138d4b9954301","escrow":"1","nonce":301,"host":"ah9x7nn0","terminal":"empty_stream","nonce_finished":true,"state_divergent":false,"local_fault":false,"gateway_pressure":false,"content_chunks":0,"stream_chunks":3,"output_bytes":352,"usage_tokens":0,"max_gap_ms":0,"max_gap_at_chunk":2,"mean_gap_ms":0,"chat_frames":3,"chat_frames_signed":3,"chat_frame_token_counts":[0,0,0],"last_chunk_head":"data: {\"choices\":[{\"delta\":{},\"finish_reason\":\"stop\",\"index\":0}],\"created\":1798055278,\"id\":\"devshard-1-301\",\"model\":\"model-a\",\"object\":\"chat.completion.chunk\"}\n\n","first_chunk_head":"data: {\"choices\":[{\"delta\":{\"role\":\"assistant\"},\"finish_reason\":null,\"index\":0}],\"created\":1798055278,\"id\":\"devshard-1-301\",\"model\":\"model-a\",\"object\":\"chat.completion.chunk\"}\n\n","finish_reason":"stop","receipt_ms":20,"first_token_ms":195,"attempt_ms":206}`,
		// v7+#1903 run, compose.log:36542
		`gateway-1                       | {"time":"2026-12-23T19:47:59.0029102Z","level":"WARN","msg":"host denied the crown","host":"ah9x7nn0","model":"model-a","strikes":3}`,
		// v7+#1903 run, compose.log:36730
		`gateway-1                       | {"time":"2026-12-23T19:47:59.144860997Z","level":"WARN","msg":"host withheld from routing","host":"ah9x7nn0","model":"model-a","reason":"consecutive_failures","ejection_count":1,"consecutive_failures":5,"failure_rate":0.042773434261962104,"failure_volume":116.85452365022759,"withheld_for_ms":30000}`,
	)
	var in InvariantInputs
	for _, line := range []string{
		// v7+#1903 run, requests.jsonl:333
		`{"client_refusal_status":400,"request_id":"faults-attribution-1515-000342","gateway_request_id":"58177fc7d0e9e42f73713c783405f66c","started_at":"2026-12-23T19:47:39.098227043Z","duration":44432980,"status":400,"outcome":"error","error":"{\"error\":{\"message\":\"an upstream host rejected the request: invalid test prompt\"}}\n","error_category":"http_400","model":"model-a","max_tokens":32}`,
		// v7+#1903 run, requests.jsonl:483
		`{"request_id":"faults-attribution-1515-000481","gateway_request_id":"150c0688703f861a0721951d4bbc3d96","started_at":"2026-12-23T19:47:56.473152097Z","duration":1542580596,"status":200,"outcome":"completed","model":"model-a","max_tokens":32}`,
		// v7+#1903 run, requests.jsonl:489
		`{"request_id":"faults-attribution-1515-000488","gateway_request_id":"a6d9a7e89db5ffb5783d69231a87948c","started_at":"2026-12-23T19:47:57.348164982Z","duration":1650335889,"status":200,"outcome":"completed","model":"model-a","max_tokens":32}`,
		// v7+#1903 run, requests.jsonl:490
		`{"request_id":"faults-attribution-1515-000491","gateway_request_id":"d45ea4ac06303ed28902b60113886b80","started_at":"2026-12-23T19:47:57.72302516Z","duration":1280410326,"status":200,"outcome":"completed","model":"model-a","max_tokens":32}`,
		// v7+#1903 run, requests.jsonl:491
		`{"request_id":"faults-attribution-1515-000486","gateway_request_id":"f7eb76b73c1fdb262b34e84ff2d0a2c1","started_at":"2026-12-23T19:47:57.098544894Z","duration":1967454296,"status":200,"outcome":"completed","model":"model-a","max_tokens":32}`,
		// v7+#1903 run, requests.jsonl:492
		`{"request_id":"faults-attribution-1515-000482","gateway_request_id":"80f223865622e27ca82f8a26fe6e762b","started_at":"2026-12-23T19:47:56.598102503Z","duration":2547253540,"status":200,"outcome":"completed","model":"model-a","max_tokens":32}`,
		// v7+#1903 run, requests.jsonl:497
		`{"request_id":"faults-attribution-1515-000494","gateway_request_id":"4359ec98e4c98887563138d4b9954301","started_at":"2026-12-23T19:47:58.098000299Z","duration":1683395340,"status":200,"outcome":"completed","model":"model-a","max_tokens":32}`,
	} {
		var request RequestResult
		require.NoError(t, json.Unmarshal([]byte(line), &request))
		in.Requests = append(in.Requests, request)
	}
	parse := func(value string) time.Time {
		at, err := time.Parse(time.RFC3339Nano, value)
		require.NoError(t, err)
		return at
	}
	// The actual execution window in events.json of the same run.
	start, end := parse("2026-12-23T19:47:56.473065176Z"), parse("2026-12-23T19:49:26.474420812Z")
	in.Events = []EventRecord{{ID: "empty-execution", Action: mlFaultAction, Target: "mock-openai-2", StartedAt: &start, EndedAt: &end, Params: map[string]any{"patch": map[string]any{"empty_execution_stream": true}}}}
	in.Started = parse("2026-12-23T19:46:56.472545186Z")
	in.Workload = time.Minute * 3
	in.Settings = invariantSettings{Grace: 190 * time.Second}
	in.Hosts = []InvariantHost{{ID: "versiond-2", Participant: "gonka13wyza5tt9kd6pr5q6kq8fy3qrtfe0uah9x7nn0"}}
	in.NodeHosts = map[string]string{"mock-openai-2": "versiond-2"}
	evidence.CapturedAt = parse("2026-12-23T20:09:03.045764632Z")
	// This slice deliberately contains only the relevant real lines. Set the
	// coverage facts from the complete saved run for the isolated judge test.
	evidence.GatewayFirst = parse("2026-12-23T19:46:50.480375841Z")
	evidence.JournalComplete, evidence.VotesComplete = true, true
	in.Attribution = evidence
	in.Metrics = []MetricsSample{
		{At: in.Started, Target: gatewayService, Values: map[string]float64{"process_start_time_seconds": 100}},
		{At: evidence.CapturedAt, Target: gatewayService, Values: map[string]float64{"process_start_time_seconds": 100}},
	}
	in.DapiHosts = []DapiHostSample{{At: evidence.CapturedAt, Hosts: map[string]DapiHostRow{"versiond-2": {Allocations: 7, NodeAllocations: map[string]uint64{"mock-openai-2": 7}}}}}
	return in
}

// The journal edges lack a request ID. Their cause window is bounded by the
// matched empty-execution attempts on the restricted host and model.
// 1. Load the recorded restriction evidence and keep only the empty-execution cohort.
// 2. Require it to be insufficient to explain the five-failure withholding transition.
func TestRealAnonymousCrownAndWithholdingEvidence(t *testing.T) {
	in := realRestrictionInputs(t)
	// For this check exercise only the independent empty-execution cohort.
	in.Attribution.Faults = in.Attribution.Faults[1:]
	in.Attribution.Commits = in.Attribution.Commits[1:]
	in.Attribution.Terminals = in.Attribution.Terminals[1:]
	in.Requests = in.Requests[1:]
	checkPenalty(t, in, quarantineOnlyInFaultWindows, "")
	// The gateway reported five consecutive failures. One observed empty
	// execution is not enough to establish the cause of that transition.
	in.Attribution.Faults = in.Attribution.Faults[:1]
	checkPenalty(t, in, quarantineOnlyInFaultWindows, "transition has no unique")
}

// The real 1/225 refusal predates the empty execution window. Its terminal
// and the restriction records are distinct. A later real success supplies
// the existing consecutive-strike reset evidence.
// 1. Load the recorded refusal, successful terminal, and missing final inference read.
// 2. Require the current inference evidence to remain unavailable and expose the restriction ambiguity when success evidence is removed.
func TestRealClientRefusalBeforeIndependentRestriction(t *testing.T) {
	in := realRestrictionInputs(t)
	// v7+#1903 run, run-inputs.json, invariants.last_live_inferences["1"]["225"].
	require.NoError(t, json.Unmarshal([]byte(`{"1":{"225":{"status":"finished","executor_slot":1,"model":"model-a","actual_cost":0,"reserved_cost":26300,"started_at":1798055257}}}`), &in.LastLiveInferences))
	// The saved final read failed after the escrow row was dropped. Preserve that independent evidence gap.
	// v7+#1903 run, run-inputs.json, invariants.attribution.inference_reads["1"].
	require.NoError(t, json.Unmarshal([]byte(`{"1":{"at":"2026-12-23T20:09:08.741872005Z","nonce":0,"sealed":false,"error":"GET http://127.0.0.1:38005/devshard/1/v1/finalize returned 404 Not Found: {\"error\":{\"message\":\"unknown devshard: 1\"}}"}}`), &in.Attribution.InferenceReads))
	// v7+#1903 run, compose.log:32650
	fields, err := strictAttributionFields(strings.TrimSpace(strings.SplitN(`gateway-1                       | {"time":"2026-12-23T19:47:54.986945095Z","level":"INFO","msg":"nonce committed","request":"a2e70524a3bf30322ed290dfa8a331d5","escrow":"1","nonce":285,"host":"ah9x7nn0","slot":1,"role":"primary","reason":"primary","input_bytes":225,"max_tokens":32}`, "|", 2)[1]))
	require.NoError(t, err)
	require.NoError(t, in.Attribution.readGatewayLine(fields))
	// v7+#1903 run, compose.log:33629
	fields, err = strictAttributionFields(strings.TrimSpace(strings.SplitN(`gateway-1                       | {"time":"2026-12-23T19:47:56.159055643Z","level":"INFO","msg":"attempt finished","request":"a2e70524a3bf30322ed290dfa8a331d5","escrow":"1","nonce":285,"host":"ah9x7nn0","terminal":"won","nonce_finished":true,"state_divergent":false,"local_fault":false,"gateway_pressure":false,"content_chunks":32,"stream_chunks":35,"output_bytes":5921,"usage_tokens":8,"usage_prompt_tokens":88,"max_gap_ms":240,"max_gap_at_chunk":17,"mean_gap_ms":28,"chat_frames":10,"chat_frames_signed":3,"chat_frame_token_counts":[0,32,32],"receipt_ms":14,"first_token_ms":182,"first_content_ms":182,"attempt_ms":1171}`, "|", 2)[1]))
	require.NoError(t, err)
	require.NoError(t, in.Attribution.readGatewayLine(fields))
	// v7+#1903 run, requests.jsonl:469
	var success RequestResult
	require.NoError(t, json.Unmarshal([]byte(`{"request_id":"faults-attribution-1515-000469","gateway_request_id":"a2e70524a3bf30322ed290dfa8a331d5","started_at":"2026-12-23T19:47:54.973561385Z","duration":1186122385,"status":200,"outcome":"completed","model":"model-a","max_tokens":32}`), &success))
	in.Requests = append(in.Requests, success)
	_, table := evalClientErrorAnswered4xx(newInvariantContext(in))
	require.Equal(t, 1, table.(penaltyResult).Observed)
	require.Equal(t, []string{"1/225: current inference evidence unavailable"}, table.(penaltyResult).Unavailable)
	for _, unavailable := range table.(penaltyResult).Unavailable {
		require.NotContains(t, unavailable, "concurrent restriction has no request ID")
	}
	// Missing an actual success still leaves the client/empty-fault ambiguity.
	in.Attribution.Terminals = in.Attribution.Terminals[:len(in.Attribution.Terminals)-1]
	_, table = evalClientErrorAnswered4xx(newInvariantContext(in))
	require.Contains(t, table.(penaltyResult).Unavailable, "1/225: current inference evidence unavailable")
	require.Contains(t, strings.Join(table.(penaltyResult).Unavailable, "\n"), "concurrent restriction has no request ID")
}

// Real host state was still advancing after the initial nonce 724 read;
// the live fixture uses the actual receipt line and the documented diagnostic
// response shape with a subsequent, consistently signed nonce. The saved
// run has no raw debug/signatures response, so the HTTP body is a unit fixture.
// 1. Feed the recorded receipt and diagnostic responses with an advanced nonce and matching quorum.
// 2. Require finality collection to read the newer nonce and retain the finished inference.
func TestResidentPenaltyReadAfterHeartbeat(t *testing.T) {
	evidence := readPenaltyLogSlice(t,
		// v7+#1903 run, compose.log:175815
		`gateway-1                       | {"time":"2026-12-23T20:08:44.112202328Z","level":"INFO","msg":"sse_devshard_receipt","subsystem":"transport","escrow":"6","host":"t67hadq5","event_key":"devshard_receipt","nonce":724,"has_state_sig":true,"state_sig_bytes":65,"has_state_hash":true,"state_hash_bytes":32,"has_executor_receipt":false,"executor_receipt_bytes":0,"confirmed_at":0}`,
	)
	evidence.CapturedAt = evidence.GatewayLast.Add(time.Second)
	evidence.InferenceReads = map[string]attributionInferenceRead{"6": {At: evidence.GatewayLast, Nonce: 724}}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/devshard/6/v1/state":
			fmt.Fprint(w, `{"nonce":725}`)
		case "/devshard/6/v1/debug/state":
			fmt.Fprint(w, `{"escrow_id":"6","nonce":725,"phase":"active","live_inferences":1,"sealed_inferences":0,"group":[{"SlotID":2,"ValidatorAddress":"participant"}],"host_stats":[{"slot":2,"Cost":0,"Missed":0,"Invalid":0}]}`)
		case "/devshard/6/v1/debug/inferences":
			fmt.Fprint(w, `{"escrow_id":"6","inferences":[{"nonce":102,"status":"finished","record":{"status":2,"executor_slot":2,"model":"model-a","reserved_cost":26300,"actual_cost":0}}]}`)
		case "/devshard/6/v1/debug/signatures":
			fmt.Fprint(w, `{"escrow_id":"6","highest_quorum_nonce":725,"has_quorum":true,"nonces":[{"nonce":725,"sig_weight":1,"quorum_threshold":1,"total_slots":1,"has_quorum":true}]}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	end := invariantEndState{Attribution: evidence, Devshards: []GatewayDevshard{{ID: "6", Resident: true, Nonce: 724}}}
	runner := &invariantRun{gatewayURL: server.URL}
	runner.collectAttributionFinality(context.Background(), &end)
	read := evidence.InferenceReads["6"]
	require.Empty(t, read.Error)
	require.Equal(t, uint64(725), read.Nonce)
	c := newInvariantContext(InvariantInputs{Attribution: evidence, Inferences: end.Inferences})
	records, _ := c.escrowInferences("6")
	require.Equal(t, "finished", records["102"].Status)
}

// A settled row was actually dropped by the gateway. The retained-session
// fixture below uses the protocol state machine to write a small finalized
// SQLite session because the historical run did not archive the session DB.
// 1. Build a finalized session from the recorded replay, then model the settled escrow as dropped.
// 2. Require collection to recover the sealed inference from retained storage and reject a mismatched committed root.
// 3. Require the delayed replay evidence to produce no vote.
func TestDroppedEscrowFinalityReadsRetainedSession(t *testing.T) {
	evidence := readPenaltyLogSlice(t,
		// v7+#1903 run, compose.log:687
		`mock-openai-3-1                 | {"msg":"mock ML attribution fault","time":"2026-12-23T19:50:00.38806155Z","started_at":"2026-12-23T19:49:58.387544084Z","load_request":"faults-attribution-1515-001441","request_id":"validate-119","seed":119,"kind":"replay","mode":"delay","status":504}`,
		// v7+#1903 run, compose.log:37367
		`versiond-2-1                    | {"time":"2026-12-23T19:49:58.279019783Z","level":"INFO","msg":"validation tx published","binary_version":"0.2.18-v7-loadtest","request_id":"validate-119","escrow_id":"3","stage":"vote_published","where":"host.publish_validation","binary":"0.2.18-v7-loadtest","version":"v7","mode":"standalone","reason":"ok","inference_id":119,"executor_address":"gonka1c3j7splvrhhuvmmyp5elga0fk4nr5f8rzr68cm","validator_slot":1,"validation_flow":"should_validate","validation_tx":"validation","validation_result":"valid","validation_reason":"","result_valid":true,"request_id":"validate-119"}`,
		// v7+#1903 run, compose.log:108741
		`gateway-1                       | {"time":"2026-12-23T19:49:56.485229163Z","level":"INFO","msg":"nonce committed","request":"014c8ab34d2afd3c52b710fb130fe4c5","escrow":"3","nonce":119,"host":"8rzr68cm","slot":3,"role":"primary","reason":"primary","input_bytes":225,"max_tokens":32}`,
		// v7+#1903 run, compose.log:108856
		`gateway-1                       | {"time":"2026-12-23T19:49:58.037707749Z","level":"INFO","msg":"attempt finished","request":"014c8ab34d2afd3c52b710fb130fe4c5","escrow":"3","nonce":119,"host":"8rzr68cm","terminal":"won","nonce_finished":true,"state_divergent":false,"local_fault":false,"gateway_pressure":false,"content_chunks":32,"stream_chunks":35,"output_bytes":5921,"usage_tokens":8,"usage_prompt_tokens":88,"max_gap_ms":292,"max_gap_at_chunk":22,"mean_gap_ms":34,"chat_frames":10,"chat_frames_signed":3,"chat_frame_token_counts":[0,32,32],"receipt_ms":13,"first_token_ms":367,"first_content_ms":367,"attempt_ms":1551}`,
		// v7+#1903 run, compose.log:146189
		`gateway-1                       | {"time":"2026-12-23T19:53:28.028924408Z","level":"INFO","msg":"settled escrow record dropped","escrow":"3"}`,
	)
	const id = "3"
	workDir := t.TempDir()
	creator := testutil.MustGenerateKey(t)
	t.Setenv("TESTENV_USER_PRIVATE_KEY", creator.PrivateKeyHex())
	hosts := []*signing.Secp256k1Signer{testutil.MustGenerateKey(t), testutil.MustGenerateKey(t), testutil.MustGenerateKey(t), testutil.MustGenerateKey(t)}
	group := testutil.MakeGroup(hosts)
	cfg := testutil.DefaultConfig(len(hosts))
	cfg.TokenPrice = 100
	store, err := storage.NewSQLite(filepath.Join(workDir, "data", "gateway", "escrow-"+id))
	require.NoError(t, err)
	require.NoError(t, store.CreateSession(storage.CreateSessionParams{EscrowID: id, Version: "v6", CreatorAddr: creator.Address(), Config: cfg, Group: group, InitialBalance: 100000}))
	sm, err := state.NewStateMachine(id, cfg, group, 100000, creator.Address(), signing.NewSecp256k1Verifier(), store, state.WithStateRootAndProtocolVersion("v6"))
	require.NoError(t, err)
	appendDiff := func(nonce uint64, txs []*types.DevshardTx) {
		root, err := sm.ApplyLocal(nonce, txs)
		require.NoError(t, err)
		diff := testutil.SignDiffWithRoot(t, creator, id, nonce, txs, root)
		require.NoError(t, store.AppendDiff(id, types.DiffRecord{Diff: diff, StateHash: root}))
	}
	// The replay hit in the log is nonce 119. Generate its finalized state
	// with the production state transitions, independently of the collector.
	for nonce := uint64(1); nonce < 119; nonce++ {
		appendDiff(nonce, nil)
	}
	const inferenceID = 119
	const inputLength = 225
	const maxTokens = 32
	promptHash := testutil.TestPromptHash[:]
	appendDiff(119, []*types.DevshardTx{{Tx: &types.DevshardTx_StartInference{StartInference: &types.MsgStartInference{InferenceId: inferenceID, PromptHash: promptHash, Model: "model-a", InputLength: inputLength, MaxTokens: maxTokens}}}})
	execSig := testutil.SignExecutorReceipt(t, hosts[3], id, inferenceID, promptHash, "model-a", inputLength, maxTokens)
	appendDiff(120, []*types.DevshardTx{{Tx: &types.DevshardTx_ConfirmStart{ConfirmStart: &types.MsgConfirmStart{InferenceId: inferenceID, ExecutorSig: execSig}}}})
	finish := &types.MsgFinishInference{InferenceId: inferenceID, ResponseHash: testutil.TestResponseHash, ServedHash: testutil.TestServedHash, InputTokens: 88, OutputTokens: 8, ExecutorSlot: 3, EscrowId: id}
	finish.ProposerSig = testutil.SignProposerTx(t, hosts[3], finish)
	appendDiff(121, []*types.DevshardTx{{Tx: &types.DevshardTx_FinishInference{FinishInference: finish}}})
	appendDiff(122, []*types.DevshardTx{{Tx: &types.DevshardTx_FinalizeRound{FinalizeRound: &types.MsgFinalizeRound{}}}})
	for nonce := uint64(123); nonce <= 122+uint64(len(hosts)); nonce++ {
		appendDiff(nonce, nil)
	}
	final := sm.SnapshotState()
	require.Equal(t, types.PhaseSettlement, final.Phase)
	require.NotEmpty(t, sm.ExportSealedNonces())
	payload, err := state.BuildSettlement(id, final, nil, final.LatestNonce)
	require.NoError(t, err)
	payload.HostStats = settlement.PresentStats(payload.HostStats)
	root, err := settlement.Root(*payload)
	require.NoError(t, err)
	committed := ledgerface.SettleTxView{EscrowID: 3, Nonce: final.LatestNonce, StateRoot: hex.EncodeToString(root), RestHash: hex.EncodeToString(payload.RestHash), StateRootAndProtocolVersion: payload.StateRootAndProtocolVersion, Fees: payload.Fees}
	for _, row := range settlement.HostStatsBySlot(payload.HostStats) {
		committed.HostStats = append(committed.HostStats, ledgerface.SettleHostStatView{SlotID: row.SlotID, Missed: row.Missed, Invalid: row.Invalid, Cost: row.Cost, RequiredValidations: row.RequiredValidations, CompletedValidations: row.CompletedValidations})
	}
	require.NoError(t, store.Close())
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, `{"error":{"message":"unknown devshard: 3"}}`, http.StatusNotFound)
	}))
	defer server.Close()
	evidence.InferenceReads = map[string]attributionInferenceRead{}
	end := invariantEndState{Attribution: evidence, Escrows: []ledgerface.EscrowView{{ID: 3, Settled: true}}, SettleTxs: []ledgerface.TxView{{Settle: &committed}}}
	runner := &invariantRun{gatewayURL: server.URL, compose: filepath.Join(workDir, "docker-compose.yml")}
	runner.collectAttributionFinality(context.Background(), &end)
	require.Empty(t, evidence.InferenceReads[id].Error)
	require.True(t, evidence.InferenceReads[id].Sealed)
	require.Contains(t, evidence.SealedInferences[id], "119")
	require.Equal(t, uint64(9600), evidence.SealedInferences[id]["119"].ActualCost)
	// v7+#1903 run, requests.jsonl:1443
	var replayRequest RequestResult
	require.NoError(t, json.Unmarshal([]byte(`{"request_id":"faults-attribution-1515-001441","gateway_request_id":"014c8ab34d2afd3c52b710fb130fe4c5","started_at":"2026-12-23T19:49:56.472848104Z","duration":1565293329,"status":200,"outcome":"completed","model":"model-a","max_tokens":32}`), &replayRequest))
	parse := func(value string) time.Time {
		at, err := time.Parse(time.RFC3339Nano, value)
		require.NoError(t, err)
		return at
	}
	start, stop := parse("2026-12-23T19:49:56.472732542Z"), parse("2026-12-23T19:50:56.477085225Z")
	evidence.CapturedAt = parse("2026-12-23T20:09:03.045764632Z")
	evidence.GatewayFirst = parse("2026-12-23T19:46:50.480375841Z")
	evidence.JournalComplete, evidence.VotesComplete = true, true
	in := InvariantInputs{Attribution: evidence, Started: parse("2026-12-23T19:46:56.472545186Z"), Workload: 5 * time.Minute,
		Requests: []RequestResult{replayRequest}, Escrows: end.Escrows, SettleTxs: end.SettleTxs,
		Hosts:     []InvariantHost{{ID: "versiond-3", Participant: "gonka1lcz0x0pt2hc8z6rva3ag5axjxqewfhug7lqtla"}, {ID: "versiond-4", Participant: "gonka1c3j7splvrhhuvmmyp5elga0fk4nr5f8rzr68cm"}},
		NodeHosts: map[string]string{"mock-openai-3": "versiond-3"},
		Events:    []EventRecord{{ID: "delayed-replay", Action: mlFaultAction, Target: "mock-openai-3", StartedAt: &start, EndedAt: &stop, Params: map[string]any{"patch": map[string]any{"replay_fault": "delay"}}}},
	}
	in.Metrics = []MetricsSample{{At: in.Started, Target: gatewayService, Values: map[string]float64{"process_start_time_seconds": 100}}, {At: evidence.CapturedAt, Target: gatewayService, Values: map[string]float64{"process_start_time_seconds": 100}}}
	in.DapiHosts = []DapiHostSample{{At: evidence.CapturedAt, Hosts: map[string]DapiHostRow{"versiond-3": {Allocations: 1, NodeAllocations: map[string]uint64{"mock-openai-3": 1}}}}}
	checkPenalty(t, in, replayFaultGivesNoVote, "")
	// A real drop line alone cannot authenticate a different committed state.
	committed.StateRoot = strings.Repeat("0", 64)
	runner.collectAttributionFinality(context.Background(), &end)
	require.NotEmpty(t, evidence.InferenceReads[id].Error)
	require.Empty(t, evidence.SealedInferences[id])
}

// The real host stats contain a protocol version in the harness state_root
// field. Even a matching quorum of those rows does not show hash agreement.
// 1. Feed three matching host-stat samples whose state_root contains a protocol version.
// 2. Require the samples not to establish a quorum for current slot statistics.
func TestHostStatsProtocolVersionIsNotRootEvidence(t *testing.T) {
	var in InvariantInputs
	for _, line := range []string{
		// v7+#1903 run, host-stats.jsonl:999
		`{"at":"2026-12-23T20:09:01.846575905Z","host":"versiond-0","participant":"gonka1sfgprp7c4eh2q69q5tpyx6qrp3hl2mt67hadq5","kind":"shard","escrow_id":"7","nonce":177,"state_root":"v7","host_stats":{"0":{"missed":0,"invalid":0,"cost":0},"1":{"missed":0,"invalid":0,"cost":0},"2":{"missed":0,"invalid":0,"cost":0},"3":{"missed":0,"invalid":0,"cost":5100}},"group":[{"SlotID":0,"ValidatorAddress":"gonka1sfgprp7c4eh2q69q5tpyx6qrp3hl2mt67hadq5"},{"SlotID":1,"ValidatorAddress":"gonka13wyza5tt9kd6pr5q6kq8fy3qrtfe0uah9x7nn0"},{"SlotID":2,"ValidatorAddress":"gonka1lcz0x0pt2hc8z6rva3ag5axjxqewfhug7lqtla"},{"SlotID":3,"ValidatorAddress":"gonka1c3j7splvrhhuvmmyp5elga0fk4nr5f8rzr68cm"}]}`,
		// v7+#1903 run, host-stats.jsonl:1007
		`{"at":"2026-12-23T20:09:01.846484304Z","host":"versiond-2","participant":"gonka13wyza5tt9kd6pr5q6kq8fy3qrtfe0uah9x7nn0","kind":"shard","escrow_id":"7","nonce":177,"state_root":"v7","host_stats":{"0":{"missed":0,"invalid":0,"cost":0},"1":{"missed":0,"invalid":0,"cost":0},"2":{"missed":0,"invalid":0,"cost":0},"3":{"missed":0,"invalid":0,"cost":5100}},"group":[{"SlotID":0,"ValidatorAddress":"gonka1sfgprp7c4eh2q69q5tpyx6qrp3hl2mt67hadq5"},{"SlotID":1,"ValidatorAddress":"gonka13wyza5tt9kd6pr5q6kq8fy3qrtfe0uah9x7nn0"},{"SlotID":2,"ValidatorAddress":"gonka1lcz0x0pt2hc8z6rva3ag5axjxqewfhug7lqtla"},{"SlotID":3,"ValidatorAddress":"gonka1c3j7splvrhhuvmmyp5elga0fk4nr5f8rzr68cm"}]}`,
		// v7+#1903 run, host-stats.jsonl:1015
		`{"at":"2026-12-23T20:09:01.846107099Z","host":"versiond-4","participant":"gonka1c3j7splvrhhuvmmyp5elga0fk4nr5f8rzr68cm","kind":"shard","escrow_id":"7","nonce":177,"state_root":"v7","host_stats":{"0":{"missed":0,"invalid":0,"cost":0},"1":{"missed":0,"invalid":0,"cost":0},"2":{"missed":0,"invalid":0,"cost":0},"3":{"missed":0,"invalid":0,"cost":5100}},"group":[{"SlotID":0,"ValidatorAddress":"gonka1sfgprp7c4eh2q69q5tpyx6qrp3hl2mt67hadq5"},{"SlotID":1,"ValidatorAddress":"gonka13wyza5tt9kd6pr5q6kq8fy3qrtfe0uah9x7nn0"},{"SlotID":2,"ValidatorAddress":"gonka1lcz0x0pt2hc8z6rva3ag5axjxqewfhug7lqtla"},{"SlotID":3,"ValidatorAddress":"gonka1c3j7splvrhhuvmmyp5elga0fk4nr5f8rzr68cm"}]}`,
	} {
		var sample HostStatsSample
		require.NoError(t, json.Unmarshal([]byte(line), &sample))
		in.HostStats = append(in.HostStats, sample)
		in.Hosts = append(in.Hosts, InvariantHost{ID: sample.Host, Participant: sample.Participant})
	}
	in.Attribution = &attributionEvidence{InferenceReads: map[string]attributionInferenceRead{"7": {At: in.HostStats[0].At, Nonce: 177}}}
	c := newInvariantContext(in)
	_, problem := c.livePenaltySlot(newPenaltyIndex(c), attributionNonce{Escrow: "7", Nonce: "1"}, 3)
	require.Contains(t, problem, "current slot stats unavailable from a quorum")
}

// A real v7 client refusal is followed by a transport cut-off. The gateway
// does not identify which request opened the breaker, but the client request
// bounds a possible contributor without treating it as an empty execution.
// 1. Feed a client refusal, truncated stream, and transport cutoff without a request ID.
// 2. Require the possible origin range to span the request start through the cutoff time.
// 3. Require neighboring log records not to supply a request ID.
func TestRealTransportCutoffHasConservativeOriginRange(t *testing.T) {
	evidence := readPenaltyLogSlice(t,
		// v7 run, compose.log:1151
		`mock-openai-2-1                 | {"msg":"mock ML attribution fault","time":"2026-12-23T20:13:51.731993121Z","started_at":"2026-12-23T20:13:51.731948201Z","load_request":"faults-attribution-1515-000679","request_id":"db28321a9283b359beb93b8c2a0dad50","seed":453,"kind":"client","status":422}`,
		// v7 run, compose.log:32622
		`gateway-1                       | {"time":"2026-12-23T20:13:51.628560435Z","level":"INFO","msg":"nonce committed","request":"db28321a9283b359beb93b8c2a0dad50","escrow":"1","nonce":453,"host":"mj6qg8wl","slot":1,"role":"primary","reason":"primary_suspicious","input_bytes":231,"max_tokens":32}`,
		// v7 run, compose.log:32840
		`gateway-1                       | {"time":"2026-12-23T20:13:51.737058938Z","level":"INFO","msg":"attempt finished","request":"db28321a9283b359beb93b8c2a0dad50","escrow":"1","nonce":453,"host":"mj6qg8wl","terminal":"sse_truncated","nonce_finished":false,"state_divergent":false,"local_fault":false,"gateway_pressure":false,"content_chunks":1,"stream_chunks":2,"output_bytes":136,"usage_tokens":0,"chat_frames":4,"chat_frames_signed":3,"chat_frame_token_counts":[0,0,0],"receipt_ms":102,"first_token_ms":106,"attempt_ms":108}`,
		// v7 run, compose.log:32842
		`gateway-1                       | {"time":"2026-12-23T20:13:51.737102579Z","level":"WARN","msg":"host cut off after transport faults","host":"mj6qg8wl","model":"model-a","reason":"consecutive_transport_faults","backoff_count":1,"cut_off_for_ms":5179}`,
	)
	// v7 run, requests.jsonl:673
	var request RequestResult
	require.NoError(t, json.Unmarshal([]byte(`{"client_refusal_status":422,"request_id":"faults-attribution-1515-000679","gateway_request_id":"db28321a9283b359beb93b8c2a0dad50","started_at":"2026-12-23T20:13:51.62365902Z","duration":114048605,"status":503,"outcome":"error","error":"{\"error\":{\"message\":\"upstream hosts are overloaded; retry the request\"}}\n","error_category":"http_503","model":"model-a","max_tokens":32}`), &request))
	c := newInvariantContext(InvariantInputs{Attribution: evidence, Requests: []RequestResult{request}})
	index := newPenaltyIndex(c)
	require.Len(t, evidence.Restrictions, 1)
	restriction := evidence.Restrictions[0]
	span, known := c.restrictionRange(index, restriction)
	require.True(t, known)
	require.Equal(t, request.StartedAt, span.From)
	require.Equal(t, restriction.At, span.To)
	// No request ID is recovered merely because the logs are neighbours.
	require.Empty(t, restriction.Request)
}
