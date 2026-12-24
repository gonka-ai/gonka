package loadtest

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"devshard/cmd/gateway/filters"

	"github.com/stretchr/testify/require"
)

const (
	collectionStart   = "2026-10-19T14:00:00Z"
	collectionCutoff  = "2026-10-19T14:00:40Z"
	collectionBarrier = "gateway-barrier"
	collectionModel   = "loadtest-attribution-barrier-example"
	collectionPrefix  = `gateway-1 | {"time":"2026-10-19T14:00:00Z","msg":"gateway started"}
gateway-1 | {"time":"2026-10-19T14:00:10Z","msg":"nonce committed","request":"gateway-request","escrow":"11","nonce":7,"host":"00000002","slot":2}
gateway-1 | {"time":"2026-10-19T14:00:30Z","msg":"host cut off after transport faults","host":"00000002","model":"model-a","reason":"consecutive_transport_faults"}
gateway-1 | {"time":"2026-10-19T14:00:35Z","msg":"nonce burned for nobody","escrow":"11","nonce":9,"host":"00000002","reason":"participant_cut_off_no_send"}
gateway-1 | {"time":"2026-10-19T14:00:36Z","msg":"host back after its cut-off","host":"00000002","model":"model-a"}
`
	collectionMarker = `gateway-1 | {"time":"2026-10-19T14:00:41Z","level":"WARN","msg":"request refused","request":"gateway-barrier","model":"loadtest-attribution-barrier-example","api_key_id":"admin","status":400,"reason":"unsupported_model","messages":1,"nodes":5,"max_members":2,"tools":0,"normalize_us":14}` + "\n"
)

func collectionTime(t *testing.T, value string) time.Time {
	t.Helper()
	parsed, err := time.Parse(time.RFC3339, value)
	require.NoError(t, err)
	return parsed
}

func readCollectionFixture(t *testing.T, log string, nodes map[string]string) (*attributionEvidence, error) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "compose.log")
	require.NoError(t, os.WriteFile(path, []byte(log), 0o644))
	evidence := &attributionEvidence{BarrierRequest: collectionBarrier, CapturedAt: collectionTime(t, collectionCutoff)}
	return evidence, evidence.readCompose(path, nodes)
}

// Test flow:
// 1. Capture the gateway journal while a requested refusal marker is absent.
// 2. Capture it again after the marker, including one later restriction.
// 3. Require only the matching marker to establish completeness and exclude later lines from the judged prefix.
func TestAttributionCollectionRequiresDeliveredMarker(t *testing.T) {
	before, err := readCollectionFixture(t, collectionPrefix, nil)
	require.NoError(t, err)
	require.False(t, before.JournalComplete)
	require.True(t, before.RenderTimeOnly)
	later := `gateway-1 | {"time":"2026-10-19T14:00:42Z","msg":"host cut off after transport faults","host":"00000003","model":"model-a","reason":"consecutive_transport_faults"}` + "\n"
	after, err := readCollectionFixture(t, collectionPrefix+collectionMarker+later, nil)
	require.NoError(t, err)
	require.True(t, after.JournalComplete)
	require.Equal(t, collectionTime(t, "2026-10-19T14:00:41Z"), after.GatewayLast)
	require.Len(t, after.Restrictions, 2)
	require.Equal(t, restrictionCutOff, after.Restrictions[0].Kind)
	require.Equal(t, restrictionCutOffLifted, after.Restrictions[1].Kind)
	require.Equal(t, "gateway-request", after.Restrictions[0].PrecedingRequest)
	require.Equal(t, "model-a", after.Restrictions[1].Model)
	require.Len(t, after.Burns, 1)
	require.Equal(t, "9", after.Burns[0].Nonce)
	require.Equal(t, collectionBarrier, findAttributionBarrier(collectionMarker, collectionModel, before.CapturedAt))
	require.Empty(t, findAttributionBarrier(collectionMarker, "unrelated-model", before.CapturedAt))
	require.Empty(t, findAttributionBarrier(strings.Replace(collectionMarker, `"status":400`, `"status":503`, 1), collectionModel, before.CapturedAt))
	require.Empty(t, findAttributionBarrier(strings.Replace(collectionMarker, `"reason":"unsupported_model"`, `"reason":"filter_rejected"`, 1), collectionModel, before.CapturedAt))
	require.Empty(t, findAttributionBarrier(strings.Replace(collectionMarker, `"request":"gateway-barrier"`, `"request":""`, 1), collectionModel, before.CapturedAt))
	require.Empty(t, findAttributionBarrier(collectionMarker, collectionModel, before.CapturedAt.Add(2*time.Second)))
}

// Test flow:
// 1. Append corrupt restriction, unassignable negative vote and unprefixed evidence to a healthy gateway log.
// 2. Read each artifact through the strict attribution decoder.
// 3. Require an error in every malformed case, preserving the full uint64 nonce in a valid record.
func TestAttributionCollectionRejectsMalformedEvidence(t *testing.T) {
	for _, line := range []string{
		`gateway-1 | {"time":"2026-10-19T14:00:41Z","msg":"host cut off after transport faults","host":"00000003"`,
		`versiond-3-1 | {"time":"2026-10-19T14:00:39Z","msg":"validation tx published","result_valid":false}`,
		`versiond-3-1 | {"time":"2026-10-19T14:00:39Z","msg":"validation tx published","escrow_id":"11","inference_id":9,"result_valid":"false"}`,
		`{"time":"2026-10-19T14:00:41Z","msg":"host denied the crown","host":"00000003"}`,
	} {
		_, err := readCollectionFixture(t, collectionPrefix+line+"\n", nil)
		require.Error(t, err)
	}
	valid := `versiond-3-1 | {"time":"2026-10-19T14:00:39Z","msg":"validation tx published","escrow_id":"11","inference_id":18446744073709551615,"result_valid":false}` + "\n"
	evidence, err := readCollectionFixture(t, collectionPrefix+valid, nil)
	require.NoError(t, err)
	require.Equal(t, []attributionNonce{{Escrow: "11", Nonce: "18446744073709551615"}}, evidence.Negative)
}

// Test flow:
// 1. Read one validator's startup, hot-path vote, retry and later heartbeat, leaving another validator absent.
// 2. Compare the observed hot-path count with real Prometheus exposition and check coverage for both validators.
// 3. Require the exact count and complete source coverage, preserving retry votes separately in the evidence.
func TestAttributionCollectionReconcilesValidatorPublications(t *testing.T) {
	log := `versiond-3-1 | {"time":"2026-10-19T14:00:00Z","msg":"devshardd starting"}
versiond-3-1 | {"time":"2026-10-19T14:00:10Z","msg":"validation tx published","escrow_id":"11","inference_id":9,"result_valid":true}
versiond-3-1 | {"time":"2026-10-19T14:00:12Z","msg":"devshardd: validation retry: validation submitted","escrow":"11","inference":10,"valid":false}
`
	heartbeat := `versiond-3-1                    | {"time":"2026-10-19T14:00:42Z","level":"INFO","msg":"header_time: applied","height":1488,"origin":"dapi","verified":true}
`
	evidence, err := readCollectionFixture(t, collectionPrefix+log+heartbeat+collectionMarker, nil)
	require.NoError(t, err)
	require.Equal(t, collectionTime(t, collectionStart), evidence.HostFirst["versiond-3"])
	require.Equal(t, collectionTime(t, "2026-10-19T14:00:42Z"), evidence.HostLast["versiond-3"])
	require.Equal(t, uint64(1), evidence.HostStarts["versiond-3"])
	require.Equal(t, []attributionNonce{{Escrow: "11", Nonce: "10"}}, evidence.Negative)
	const metrics = "# TYPE devshard_validation_total counter\ndevshard_validation_total{stage=\"vote_published\",status=\"ok\"} 1\ndevshard_validation_total{stage=\"vote_published\",status=\"error\"} 7\n"
	require.NoError(t, checkPublicationCount(metrics, evidence.HostPublications["versiond-3"]))
	require.Error(t, checkPublicationCount(metrics, evidence.HostPublications["versiond-4"]))
	require.Error(t, checkPublicationCount("", 0))
	require.Error(t, checkPublicationCount("# TYPE devshard_validation_total counter\ndevshard_validation_total{stage=\"picked\",status=\"queued\"} 3\n", 0))
	require.False(t, hostTailCoversCutoff(log, []string{"versiond-3"}, evidence.CapturedAt))
	require.True(t, hostTailCoversCutoff(log+heartbeat, []string{"versiond-3"}, evidence.CapturedAt))
	require.False(t, hostTailCoversCutoff(log+heartbeat, []string{"versiond-3", "versiond-4"}, evidence.CapturedAt))
	const reconcile = `versiond-4-1                    | 2026/10/19 14:00:43 INFO reconcile desired versions resolved oracle_versions=[v7] force_versions=[v7] desired_versions=[v7]` + "\n"
	require.True(t, hostTailCoversCutoff(log+heartbeat+reconcile, []string{"versiond-3", "versiond-4"}, evidence.CapturedAt))
}

// Test flow:
// 1. Configure two nodes whose names collide with a Compose instance suffix.
// 2. Read an actual fault log from that instance.
// 3. Require ambiguous ownership to be rejected before the record is attributed.
func TestAttributionCollectionRejectsAmbiguousMockService(t *testing.T) {
	line := `mock-openai-2-1 | {"msg":"mock ML attribution fault","time":"2026-10-19T14:00:30Z","started_at":"2026-10-19T14:00:29Z","load_request":"sample","seed":7,"kind":"replay","mode":"http_503","status":503}` + "\n"
	nodes := map[string]string{"mock-openai-2": "versiond-2", "mock-openai-2-1": "versiond-3"}
	_, err := readCollectionFixture(t, line, nodes)
	require.ErrorContains(t, err, "ambiguous")
}

// Test flow:
// 1. Fill attribution evidence to one below its record budget and parse a real commitment.
// 2. Require success at the boundary, then reject the next commitment instead of silently omitting evidence.
func TestAttributionRecordBudgetRejectsOverflow(t *testing.T) {
	evidence := attributionEvidence{Negative: make([]attributionNonce, attributionRecordLimit-1)}
	fields, err := strictAttributionFields(`{"time":"2026-10-19T14:00:10Z","msg":"nonce committed","request":"gateway-request","escrow":"11","nonce":7,"host":"00000002","slot":2}`)
	require.NoError(t, err)
	require.NoError(t, evidence.readGatewayLine(fields))
	require.ErrorContains(t, evidence.readGatewayLine(fields), "record limit")
	require.Len(t, evidence.Commits, 1)
}

// Test flow:
// 1. Read a finalized-state response at its byte limit.
// 2. Supply an oversized or truncated JSON response with the same leading data.
// 3. Require incomplete or oversized evidence to fail instead of accepting its prefix.
func TestAttributionJSONResponseBudget(t *testing.T) {
	const body = `{"escrow_id":"11","phase":"settlement"}`
	var state map[string]string
	require.NoError(t, decodeBoundedJSON(strings.NewReader(body), &state, int64(len(body))))
	require.Equal(t, "11", state["escrow_id"])
	require.ErrorContains(t, decodeBoundedJSON(strings.NewReader(body+" "), &state, int64(len(body))), "exceeds")
	require.Error(t, decodeBoundedJSON(strings.NewReader(body[:len(body)-1]), &state, int64(len(body))))
}

type attributionRoundTripper func(*http.Request) (*http.Response, error)

func (roundTrip attributionRoundTripper) RoundTrip(request *http.Request) (*http.Response, error) {
	return roundTrip(request)
}

// Test flow:
// 1. Issue the actual barrier request against a gateway serving model-a.
// 2. Return the real refusal response and record the journal line, including for malformed JSON.
// 3. Require the collector to obtain a unique correlation marker despite the absent response ID.
func TestAttributionBarrierUsesRealGatewayRefusal(t *testing.T) {
	const gatewayRequestID = "0123456789abcdef0123456789abcdef"
	var markerLog, model string
	client := &http.Client{Transport: attributionRoundTripper(func(req *http.Request) (*http.Response, error) {
		require.Equal(t, http.MethodPost, req.Method)
		require.Equal(t, "/v1/chat/completions", req.URL.Path)
		require.Equal(t, "Bearer example", req.Header.Get("Authorization"))
		require.Equal(t, "application/json", req.Header.Get("Content-Type"))
		body, err := io.ReadAll(req.Body)
		require.NoError(t, err)
		// devshard/cmd/gateway/api/routes.go:206-247,370-381 assigns its own ID,
		// normalizes, then refuses an unsupported model. api/errors.go:83-85,169-173,340-373,416-425
		// writes HTTP 400 and the JSON error envelope with Content-Type but no X-Request-Id.
		// api/refusal.go:43-46,72-90,113-118 and journal/render_request.go:50-59
		// log that generated request ID and the model (when known).
		normalized, normalizeErr := filters.NormalizeRequest(body, filters.Options{Admin: true})
		model = normalized.Model
		message := fmt.Sprintf("unsupported model %q; supported models: model-a", model)
		reason := "unsupported_model"
		if normalizeErr != nil {
			message = normalizeErr.Error()
			reason = "filter_rejected"
		}
		line := map[string]any{
			"time": time.Now().UTC(), "level": "WARN", "msg": "request refused", "request": gatewayRequestID,
			"api_key_id": "admin", "status": http.StatusBadRequest, "reason": reason,
			"messages": normalized.Shape.Messages, "nodes": normalized.Shape.Nodes,
			"max_members": normalized.Shape.MaxMembers, "tools": normalized.Shape.Tools, "normalize_us": 14,
		}
		if model != "" {
			line["model"] = model
		}
		logged, err := json.Marshal(line)
		require.NoError(t, err)
		markerLog = "gateway-1                    | " + string(logged) + "\n"
		response, err := json.Marshal(map[string]any{"error": map[string]string{"message": message}})
		require.NoError(t, err)
		return &http.Response{
			StatusCode: http.StatusBadRequest,
			Header:     http.Header{"Content-Type": {"application/json"}},
			Body:       io.NopCloser(strings.NewReader(string(response) + "\n")),
		}, nil
	})}
	cutoff, marker, err := requestAttributionBarrier(context.Background(), client, "http://gateway", "example")
	require.NoError(t, err)
	require.NotEmpty(t, model)
	require.NotEqual(t, "model-a", model)
	require.Equal(t, model, marker)
	_, line, ok := strings.Cut(markerLog, "|")
	require.True(t, ok)
	fields, err := strictAttributionFields(strings.TrimSpace(line))
	require.NoError(t, err)
	require.Equal(t, gatewayRequestID, fields["request"])
	require.Equal(t, marker, fields["model"])
	require.Equal(t, "unsupported_model", fields["reason"])
	path := filepath.Join(t.TempDir(), "compose.log")
	require.NoError(t, os.WriteFile(path, []byte(markerLog), 0o644))
	evidence := &attributionEvidence{BarrierRequest: gatewayRequestID, CapturedAt: cutoff}
	require.NoError(t, evidence.readCompose(path, nil))
	require.True(t, evidence.JournalComplete)
}

// Test flow:
// 1. Return a 400 for a different refusal or a server error to the barrier request.
// 2. Require the collector to reject both before polling any journal marker.
func TestAttributionBarrierRequiresRefusalResponse(t *testing.T) {
	for _, status := range []int{http.StatusBadRequest, http.StatusServiceUnavailable} {
		client := &http.Client{Transport: attributionRoundTripper(func(req *http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: status,
				Header:     http.Header{"Content-Type": {"application/json"}},
				Body:       io.NopCloser(strings.NewReader(`{"error":{"message":"unrelated refusal"}}`)),
			}, nil
		})}
		_, marker, err := requestAttributionBarrier(context.Background(), client, "http://gateway", "example")
		require.Error(t, err)
		require.Empty(t, marker)
	}
}

// Test flow:
// 1. Save JSONL metrics and DAPI files with valid prefixes but missing or corrupted tails.
// 2. Read the actual saved prefix boundary and poller artifacts.
// 3. Require artifact errors rather than treating the available prefix as complete evidence.
func TestAttributionSavedSourcesRejectTruncation(t *testing.T) {
	dir := t.TempDir()
	metricsPath := filepath.Join(dir, "metrics.jsonl")
	const metric = `{"at":"2026-10-19T14:00:00Z","target":"gateway","values":{"process_start_time_seconds":100}}` + "\n"
	require.NoError(t, os.WriteFile(metricsPath, []byte(metric), 0o644))
	_, err := readMetricsSamplesUpTo(dir, int64(len(metric)+1))
	require.ErrorContains(t, err, "saved boundary")
	_, err = readMetricsSamplesUpTo(dir, int64(len(metric)-1))
	require.ErrorContains(t, err, "complete record")
	require.NoError(t, os.WriteFile(metricsPath, []byte("{bad json}\n"+metric), 0o644))
	_, err = readMetricsSamplesUpTo(dir, int64(len("{bad json}\n")+len(metric)))
	require.Error(t, err)
	const file = "dapi-host-stats.jsonl"
	dapiPath := filepath.Join(dir, file)
	require.NoError(t, os.WriteFile(dapiPath, []byte(fmt.Sprintf("{\"at\":%q,\"hosts\":{}}\n{bad json}\n", collectionStart)), 0o644))
	rows, err := readSamplesStrict[DapiHostSample](dir, file)
	require.Error(t, err)
	require.Len(t, rows, 1)
}

// Test flow:
// 1. Save a judged raw Compose capture containing the attribution barrier.
// 2. Run the runner's final log collection step with a later diagnostic capture.
// 3. Require the exact judged file to survive; without attribution the runner still collects final logs.
func TestFinalComposeCollectionPreservesJudgedRawArtifact(t *testing.T) {
	path := filepath.Join(t.TempDir(), "compose.log")
	judged := collectionPrefix + collectionMarker
	require.NoError(t, os.WriteFile(path, []byte(judged), 0o644))
	capture := func() error { return os.WriteFile(path, []byte("later capture\n"), 0o644) }
	require.NoError(t, collectFinalComposeLogs(&invariantEndState{Attribution: &attributionEvidence{BarrierRequest: collectionBarrier}}, capture))
	body, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, judged, string(body))
	require.NoError(t, collectFinalComposeLogs(nil, capture))
	body, err = os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, "later capture\n", string(body))
}

// Test flow:
// 1. Save a complete replay attribution fixture with the exact metrics prefix length.
// 2. Evaluate the saved inputs successfully, then independently corrupt the DAPI tail, truncate metrics or record an interrupted workload.
// 3. Require the actual recheck evaluator to fail with the source error, even though its usable prefix remains.
func TestRecheckAttributionRejectsIncompleteArtifacts(t *testing.T) {
	for _, source := range []string{"dapi", "metrics", "interrupted run"} {
		t.Run(source, func(t *testing.T) {
			in := penaltyFixture(t, "http_503", `,"status":503`)
			scenario := Scenario{Workload: Workload{Duration: in.Workload.String()}, Topology: Topology{MockML: MockMLTopology{Nodes: []MockMLNode{{Name: "mock-openai-2", Host: "versiond-2"}, {Name: "mock-openai-3", Host: "versiond-3"}}}}}
			scenario.Assertions.Invariants.Checks = []string{replayFaultGivesNoVote}
			scenario.Assertions.Invariants.Grace = in.Settings.Grace.String()
			inputs := RunInputs{Started: in.Started, Hosts: in.Hosts, Invariants: &invariantEndState{Attribution: in.Attribution, Inferences: in.Inferences, LastLiveInferences: in.LastLiveInferences, SettleTxs: in.SettleTxs, Escrows: in.Escrows}}
			dir := t.TempDir()
			writeSavedRun(t, dir, in, inputs)
			metricPath := filepath.Join(dir, "metrics.jsonl")
			info, err := os.Stat(metricPath)
			require.NoError(t, err)
			inputs.Invariants.MetricsBytes = info.Size()
			checks, err := evaluateRunInvariants(dir, scenario, in.Events, inputs)
			require.NoError(t, err)
			require.Len(t, checks, 1)
			require.True(t, checks[0].Passed, checks[0].Details)
			if source == "dapi" {
				path := filepath.Join(dir, "dapi-host-stats.jsonl")
				body, err := os.ReadFile(path)
				require.NoError(t, err)
				require.NoError(t, os.WriteFile(path, append(body, []byte("{broken}\n")...), 0o644))
			} else if source == "metrics" {
				require.NoError(t, os.Truncate(metricPath, info.Size()-1))
			} else {
				inputs.RunError = "workload interrupted"
			}
			checks, err = evaluateRunInvariants(dir, scenario, in.Events, inputs)
			require.NoError(t, err)
			require.Len(t, checks, 1)
			require.False(t, checks[0].Passed)
			if source == "dapi" {
				require.Contains(t, checks[0].Details, "invalid character")
			} else if source == "metrics" {
				require.Contains(t, checks[0].Details, "saved boundary")
			} else {
				require.Contains(t, checks[0].Details, "workload interrupted")
			}
		})
	}
}
