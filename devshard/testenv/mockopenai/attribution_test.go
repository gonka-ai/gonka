package mockopenai

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
)

const (
	attributionCompletionPath = "/v1/chat/completions"
	attributionFaultPath      = "/testenv/fault"
	attributionStatsPath      = "/testenv/stats"
	attributionSeed           = 7
	attributionReplayBody     = `{"model":"model-a","stream":true,"seed":7,"max_tokens":1,"messages":[{"role":"user","content":"Hi [load-request:sample]"}],"enforced_tokens":{"tokens":[{"token":"5"}]}}`
	attributionExecuteBody    = `{"model":"model-a","stream":true,"seed":7,"max_tokens":1,"messages":[{"role":"user","content":"Hi [load-request:sample]"}]}`
	attributionValidationID   = "validate-7"
	attributionExecutionID    = "gateway-execution"
	expectedReplayDelay       = 2 * time.Second
)

func sendAttributionRequest(node *Server, path, body, upstream string) *httptest.ResponseRecorder {
	request := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("X-Request-Id", upstream)
	response := httptest.NewRecorder()
	node.Handler().ServeHTTP(response, request)
	return response
}

func attributionStats(t *testing.T, node *Server) map[string]any {
	t.Helper()
	response := httptest.NewRecorder()
	node.Handler().ServeHTTP(response, httptest.NewRequest(http.MethodGet, attributionStatsPath, nil))
	require.Equal(t, http.StatusOK, response.Code)
	var stats map[string]any
	require.NoError(t, json.Unmarshal(response.Body.Bytes(), &stats))
	return stats
}

func captureAttributionRecords(t *testing.T, run func()) []json.RawMessage {
	t.Helper()
	output, err := os.CreateTemp(t.TempDir(), "mock-faults-")
	require.NoError(t, err)
	originalOutput := os.Stdout
	defer func() {
		os.Stdout = originalOutput
		require.NoError(t, output.Close())
	}()
	os.Stdout = output
	run()
	os.Stdout = originalOutput
	_, err = output.Seek(0, io.SeekStart)
	require.NoError(t, err)
	var records []json.RawMessage
	decoder := json.NewDecoder(output)
	for {
		var raw json.RawMessage
		if err := decoder.Decode(&raw); err == io.EOF {
			return records
		} else {
			require.NoError(t, err)
		}
		var message struct {
			Message string `json:"msg"`
		}
		require.NoError(t, json.Unmarshal(raw, &message))
		if message.Message == "mock ML attribution fault" {
			records = append(records, raw)
		}
	}
}

func requireAttributionRecord(t *testing.T, actual json.RawMessage, expected map[string]any) {
	t.Helper()
	encoded, err := json.Marshal(expected)
	require.NoError(t, err)
	require.JSONEq(t, string(encoded), string(actual))
}

func requireNormalStream(t *testing.T, response *httptest.ResponseRecorder) {
	t.Helper()
	require.Equal(t, http.StatusOK, response.Code)
	require.Contains(t, response.Body.String(), `"content":"m"`)
	require.Contains(t, response.Body.String(), `"usage":`)
	require.Contains(t, response.Body.String(), "data: [DONE]\n\n")
}

type timedAttributionRecorder struct {
	*httptest.ResponseRecorder
	firstWriteAt time.Time
}

func (recorder *timedAttributionRecorder) WriteHeader(status int) {
	if recorder.firstWriteAt.IsZero() {
		recorder.firstWriteAt = time.Now().UTC()
	}
	recorder.ResponseRecorder.WriteHeader(status)
}

func (recorder *timedAttributionRecorder) Write(body []byte) (int, error) {
	if recorder.firstWriteAt.IsZero() {
		recorder.firstWriteAt = time.Now().UTC()
	}
	return recorder.ResponseRecorder.Write(body)
}

// Test flow:
// 1. Send ordinary, tagged streaming, enforced replay, sentinel replay and non-user marker requests to two enabled ML nodes.
// 2. Require the exact 400/422 responses only for the tagged user prompts without enforced tokens.
// 3. Check every emitted JSON fault record and the public stats counters, including the final load-request marker and upstream ID.
func TestClientErrorsFollowPromptAcrossNodes(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		body := func(role, content string, seed int) string {
			return fmt.Sprintf(`{"model":"model-a","stream":true,"seed":%d,"max_tokens":1,"messages":[{"role":%q,"content":%q}]}`, seed, role, content)
		}
		nodes := []*Server{
			NewServer(Config{Faults: FaultConfig{ClientErrors: true}}),
			NewServer(Config{Faults: FaultConfig{ClientErrors: true}}),
		}
		for nodeIndex, node := range nodes {
			seed := attributionSeed + nodeIndex
			rejectedBody := body("user", "Reject [load-request:old] [client-error:400] [load-request:bad]", seed)
			unprocessableBody := body("user", "Reject [client-error:422] [load-request:unprocessable]", seed)
			enforced := strings.TrimSuffix(rejectedBody, "}") + `,"enforced_tokens":{"tokens":[{"token":"5"}]}}`
			validationID := fmt.Sprintf("validate-%d", seed)
			started := time.Now().UTC()
			records := captureAttributionRecords(t, func() {
				requireNormalStream(t, sendAttributionRequest(node, attributionCompletionPath, body("user", "A normal prompt [load-request:good]", seed), attributionExecutionID))
				for _, test := range []struct {
					body, upstream string
					status         int
				}{
					{rejectedBody, attributionExecutionID, http.StatusBadRequest},
					{unprocessableBody, attributionExecutionID, http.StatusUnprocessableEntity},
					{unprocessableBody, validationID, http.StatusUnprocessableEntity},
				} {
					response := sendAttributionRequest(node, attributionCompletionPath, test.body, test.upstream)
					require.Equal(t, test.status, response.Code)
					require.JSONEq(t, fmt.Sprintf(`{"error":{"code":%d,"message":"invalid test prompt","param":null,"type":"BadRequestError"}}`, test.status), response.Body.String())
				}
				requireNormalStream(t, sendAttributionRequest(node, attributionCompletionPath, enforced, validationID))
				requireNormalStream(t, sendAttributionRequest(node, attributionCompletionPath, body("assistant", "Reject [client-error:400] [load-request:other-role]", seed), attributionExecutionID))
			})
			require.Len(t, records, 3)
			for index, expected := range []struct {
				request, upstream string
				status            int
			}{
				{"bad", attributionExecutionID, http.StatusBadRequest},
				{"unprocessable", attributionExecutionID, http.StatusUnprocessableEntity},
				{"unprocessable", validationID, http.StatusUnprocessableEntity},
			} {
				requireAttributionRecord(t, records[index], map[string]any{
					"msg": "mock ML attribution fault", "started_at": started, "time": started,
					"load_request": expected.request, "request_id": expected.upstream, "seed": seed,
					"kind": "client", "status": expected.status,
				})
			}
			stats := attributionStats(t, node)
			require.EqualValues(t, 3, stats["client_faults"])
			require.EqualValues(t, 3, stats["failed_responses"])
			require.EqualValues(t, 3, stats["successful_responses"])
			require.NotContains(t, stats, "replay_faults")
		}
	})
}

// Test flow:
// 1. Send each fault marker to a mock with the new settings disabled, with deterministic one-token streaming and JSON responses.
// 2. Compare the entire responses to the ordinary mock formats and require no fault journal entries.
// 3. Check that the zero fault counters are omitted from the public stats response.
func TestAttributionFaultsDisabledPreserveResponse(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		node := NewServer(Config{})
		records := captureAttributionRecords(t, func() {
			for _, marker := range []string{"[client-error:400]", "[client-error:422]"} {
				body := fmt.Sprintf(`{"model":"model-a","stream":true,"max_tokens":1,"messages":[{"role":"user","content":"%s"}]}`, marker)
				response := sendAttributionRequest(node, attributionCompletionPath, body, attributionExecutionID)
				created := time.Now().Unix()
				promptTokens := len(body) / 4
				expected := fmt.Sprintf("data: {\"choices\":[{\"delta\":{\"content\":\"m\"},\"finish_reason\":null,\"index\":0,\"logprobs\":null}],\"created\":%d,\"id\":\"chatcmpl-mockopenai\",\"model\":\"model-a\",\"object\":\"chat.completion.chunk\"}\n\n"+
					"data: {\"choices\":[{\"delta\":{\"content\":\"\"},\"finish_reason\":\"stop\",\"index\":0,\"logprobs\":null}],\"created\":%d,\"id\":\"chatcmpl-mockopenai\",\"model\":\"model-a\",\"object\":\"chat.completion.chunk\"}\n\n"+
					"data: {\"choices\":[{\"delta\":{},\"finish_reason\":\"stop\",\"index\":0}],\"created\":%d,\"id\":\"chatcmpl-mockopenai\",\"model\":\"model-a\",\"object\":\"chat.completion.chunk\",\"usage\":{\"completion_tokens\":1,\"prompt_tokens\":%d,\"total_tokens\":%d}}\n\ndata: [DONE]\n\n", created, created, created, promptTokens, promptTokens+1)
				require.Equal(t, http.StatusOK, response.Code)
				require.Equal(t, expected, response.Body.String())
				jsonBody := strings.Replace(body, `"stream":true`, `"stream":false`, 1)
				jsonResponse := sendAttributionRequest(node, attributionCompletionPath, jsonBody, attributionExecutionID)
				promptTokens = len(jsonBody) / 4
				expectedJSON := fmt.Sprintf(`{"choices":[{"finish_reason":"stop","index":0,"logprobs":null,"message":{"content":"m","role":"assistant"}}],"created":%d,"id":"chatcmpl-mockopenai","model":"model-a","object":"chat.completion","usage":{"completion_tokens":1,"prompt_tokens":%d,"total_tokens":%d}}`+"\n", created, promptTokens, promptTokens+1)
				require.Equal(t, http.StatusOK, jsonResponse.Code)
				require.Equal(t, expectedJSON, jsonResponse.Body.String())
			}
			requireNormalStream(t, sendAttributionRequest(node, attributionCompletionPath, attributionReplayBody, attributionValidationID))
		})
		require.Empty(t, records)
		stats := attributionStats(t, node)
		require.NotContains(t, stats, "client_faults")
		require.NotContains(t, stats, "replay_faults")
		require.NotContains(t, stats, "empty_execution_faults")
		require.EqualValues(t, 5, stats["successful_responses"])
	})
}

// Test flow:
// 1. Apply each replay fault via the HTTP patch route and require ordinary streaming and non-streaming execution to remain healthy.
// 2. Verify each fault's injected outcome, including the precise virtual delay boundary and the disconnect panic.
// 3. Verify the journal identities, outcomes and times, classify a real gateway probe independently and check public counters and worker release.
// 4. Clear the patch and require replay to be healthy again without new fault records.
func TestReplayFaultPatchAppliesOnlyToEnforcedReplay(t *testing.T) {
	for _, mode := range []string{ReplayFaultDelay, ReplayFaultDisconnect, ReplayFaultHTTP503} {
		t.Run(mode, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				node := NewServer(Config{Workers: 1})
				require.Equal(t, http.StatusBadRequest, sendAttributionRequest(node, attributionFaultPath, `{"replay_fault":"unknown"}`, "").Code)
				require.Equal(t, http.StatusOK, sendAttributionRequest(node, attributionFaultPath, fmt.Sprintf(`{"replay_fault":%q}`, mode), "").Code)
				require.Equal(t, http.StatusOK, sendAttributionRequest(node, attributionCompletionPath, strings.Replace(attributionExecuteBody, `"stream":true`, `"stream":false`, 1), attributionExecutionID).Code)
				requireNormalStream(t, sendAttributionRequest(node, attributionCompletionPath, attributionExecuteBody, attributionExecutionID))
				started := time.Now().UTC()
				expectedStatus := http.StatusServiceUnavailable
				expectedEnd := started
				records := captureAttributionRecords(t, func() {
					switch mode {
					case ReplayFaultDelay:
						expectedStatus = http.StatusGatewayTimeout
						expectedEnd = started.Add(expectedReplayDelay)
						request := httptest.NewRequest(http.MethodPost, attributionCompletionPath, strings.NewReader(attributionReplayBody))
						request.Header.Set("X-Request-Id", attributionValidationID)
						response := &timedAttributionRecorder{ResponseRecorder: httptest.NewRecorder()}
						// The virtual clock advances during ServeHTTP; inspect the response only after it returns.
						node.Handler().ServeHTTP(response, request)
						require.Equal(t, expectedEnd, response.firstWriteAt, "no response before the delay")
						require.Equal(t, expectedEnd, time.Now().UTC(), "replay finishes when the delay ends")
						require.Equal(t, expectedStatus, response.Code)
						require.JSONEq(t, `{"error":{"code":504,"message":"validation node timed out","param":null,"type":"InternalServerError"}}`, response.Body.String())
					case ReplayFaultDisconnect:
						expectedStatus = 0
						require.PanicsWithValue(t, http.ErrAbortHandler, func() {
							sendAttributionRequest(node, attributionCompletionPath, attributionReplayBody, attributionValidationID)
						})
					case ReplayFaultHTTP503:
						require.Equal(t, expectedStatus, sendAttributionRequest(node, attributionCompletionPath, attributionReplayBody, attributionValidationID).Code)
						probeBody := strings.Replace(attributionReplayBody, "Hi [load-request:sample]", ".", 1)
						require.Equal(t, expectedStatus, sendAttributionRequest(node, attributionCompletionPath, probeBody, attributionValidationID).Code)
					}
					requireNormalStream(t, sendAttributionRequest(node, attributionCompletionPath, attributionExecuteBody, attributionExecutionID))
					require.Equal(t, http.StatusOK, sendAttributionRequest(node, attributionFaultPath, `{"replay_fault":""}`, "").Code)
					requireNormalStream(t, sendAttributionRequest(node, attributionCompletionPath, attributionReplayBody, attributionValidationID))
				})
				expectedCount := 1
				if mode == ReplayFaultHTTP503 {
					expectedCount = 2
				}
				require.Len(t, records, expectedCount)
				expected := map[string]any{
					"msg": "mock ML attribution fault", "started_at": started, "time": expectedEnd,
					"load_request": "sample", "request_id": attributionValidationID, "seed": attributionSeed,
					"kind": "replay", "mode": mode,
				}
				if expectedStatus != 0 {
					expected["status"] = expectedStatus
				}
				requireAttributionRecord(t, records[0], expected)
				if mode == ReplayFaultHTTP503 {
					expected["load_request"] = ""
					expected["gateway_probe"] = true
					requireAttributionRecord(t, records[1], expected)
				}
				stats := attributionStats(t, node)
				require.EqualValues(t, expectedCount, stats["replay_faults"])
				require.EqualValues(t, expectedCount, stats["failed_responses"])
				require.Zero(t, stats["active_requests"])
			})
		})
	}
}

// Test flow:
// 1. Cancel a replay before handling starts or while it is waiting in the injected delay.
// 2. Require the mock to emit cancellation evidence without a 504 outcome.
// 3. Check cancellation accounting and confirm that the next request can use the worker slot.
func TestCancelledDelayDoesNotRecordInjectedResponse(t *testing.T) {
	for _, cancelBeforeStart := range []bool{true, false} {
		t.Run(fmt.Sprintf("cancel_before_start=%t", cancelBeforeStart), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				config := Config{Faults: FaultConfig{ReplayFault: ReplayFaultDelay}}
				if !cancelBeforeStart {
					config.Workers = 1
				}
				node := NewServer(config)
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				request := httptest.NewRequest(http.MethodPost, attributionCompletionPath, strings.NewReader(attributionReplayBody)).WithContext(ctx)
				request.Header.Set("X-Request-Id", attributionValidationID)
				started := time.Now().UTC()
				expectedEnd := started
				if cancelBeforeStart {
					cancel()
				}
				response := httptest.NewRecorder()
				records := captureAttributionRecords(t, func() {
					done := make(chan struct{})
					go func() {
						node.Handler().ServeHTTP(response, request)
						close(done)
					}()
					// Join the handler before restoring stdout, even if an assertion fails.
					defer func() {
						cancel()
						<-done
					}()
					synctest.Wait()
					if !cancelBeforeStart {
						require.EqualValues(t, 1, attributionStats(t, node)["active_requests"])
						time.Sleep(expectedReplayDelay / 2)
						expectedEnd = time.Now().UTC()
						cancel()
					}
				})
				require.NotEqual(t, http.StatusGatewayTimeout, response.Code)
				require.Len(t, records, 1)
				requireAttributionRecord(t, records[0], map[string]any{
					"msg": "mock ML attribution fault", "started_at": started, "time": expectedEnd,
					"load_request": "sample", "request_id": attributionValidationID, "seed": attributionSeed,
					"kind": "replay", "mode": "delay", "error": "context canceled",
				})
				stats := attributionStats(t, node)
				require.EqualValues(t, 1, stats["replay_faults"])
				require.EqualValues(t, 1, stats["timeouts"])
				require.Zero(t, stats["active_requests"])
				requireNormalStream(t, sendAttributionRequest(node, attributionCompletionPath, attributionExecuteBody, attributionExecutionID))
			})
		})
	}
}

type attributionBoundaryReader struct {
	io.Reader
	firstRead func()
}

func (reader *attributionBoundaryReader) Read(buffer []byte) (int, error) {
	if reader.firstRead != nil {
		callback := reader.firstRead
		reader.firstRead = nil
		callback()
	}
	return reader.Reader.Read(buffer)
}

// Test flow:
// 1. Change the replay fault in both directions while a replay request's body is being read.
// 2. Advance virtual time after patching so the request decision is distinguishable from its entry time.
// 3. Require the response and recorded start time to agree with the configuration at the decision boundary.
func TestReplayFaultDecisionTracksPatchDuringBodyRead(t *testing.T) {
	for _, enabled := range []bool{true, false} {
		t.Run(fmt.Sprintf("enabled_at_decision=%t", enabled), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				before, after := ReplayFaultHTTP503, ReplayFaultDisabled
				if enabled {
					before, after = after, before
				}
				node := NewServer(Config{Faults: FaultConfig{ReplayFault: before}})
				body := &attributionBoundaryReader{Reader: strings.NewReader(attributionReplayBody), firstRead: func() {
					require.Equal(t, http.StatusOK, sendAttributionRequest(node, attributionFaultPath, fmt.Sprintf(`{"replay_fault":%q}`, after), "").Code)
					time.Sleep(time.Millisecond)
				}}
				request := httptest.NewRequest(http.MethodPost, attributionCompletionPath, body)
				request.Header.Set("X-Request-Id", attributionValidationID)
				response := httptest.NewRecorder()
				records := captureAttributionRecords(t, func() { node.Handler().ServeHTTP(response, request) })
				if enabled {
					require.Equal(t, http.StatusServiceUnavailable, response.Code)
					require.Len(t, records, 1)
					decision := time.Now().UTC()
					requireAttributionRecord(t, records[0], map[string]any{
						"msg": "mock ML attribution fault", "started_at": decision, "time": decision,
						"load_request": "sample", "request_id": attributionValidationID, "seed": attributionSeed,
						"kind": "replay", "mode": "http_503", "status": http.StatusServiceUnavailable,
					})
				} else {
					requireNormalStream(t, response)
					require.Empty(t, records)
				}
			})
		})
	}
}

// Test flow:
// 1. Apply the execution-scoped empty-stream patch via the admin route.
// 2. Require only an ordinary streaming execution to emit an empty stream and its correlated fault record, while enforced replay, sentinel replay and non-streaming requests remain healthy.
// 3. Revert the patch, require normal streams again and check that the inherited empty_stream knob still applies to replay.
func TestEmptyExecutionFaultLeavesReplayAndLegacyPatchIntact(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		node := NewServer(Config{})
		started := time.Now().UTC()
		records := captureAttributionRecords(t, func() {
			require.Equal(t, http.StatusOK, sendAttributionRequest(node, attributionFaultPath, `{"empty_execution_stream":true}`, "").Code)
			execution := sendAttributionRequest(node, attributionCompletionPath, attributionExecuteBody, attributionExecutionID)
			require.Equal(t, http.StatusOK, execution.Code)
			require.Contains(t, execution.Body.String(), `"finish_reason":"stop"`)
			require.Contains(t, execution.Body.String(), "data: [DONE]\n\n")
			require.NotContains(t, execution.Body.String(), `"content":`)
			require.NotContains(t, execution.Body.String(), `"usage":`)
			requireNormalStream(t, sendAttributionRequest(node, attributionCompletionPath, attributionReplayBody, attributionValidationID))
			requireNormalStream(t, sendAttributionRequest(node, attributionCompletionPath, attributionExecuteBody, attributionValidationID))
			requireNormalStream(t, sendAttributionRequest(node, attributionCompletionPath, attributionExecuteBody, ""))
			require.Equal(t, http.StatusOK, sendAttributionRequest(node, attributionCompletionPath, strings.Replace(attributionExecuteBody, `"stream":true`, `"stream":false`, 1), attributionExecutionID).Code)
			require.Equal(t, http.StatusOK, sendAttributionRequest(node, attributionFaultPath, `{"empty_execution_stream":false}`, "").Code)
			requireNormalStream(t, sendAttributionRequest(node, attributionCompletionPath, attributionExecuteBody, attributionExecutionID))
			require.Equal(t, http.StatusOK, sendAttributionRequest(node, attributionFaultPath, `{"empty_stream":true}`, "").Code)
			legacyReplay := sendAttributionRequest(node, attributionCompletionPath, attributionReplayBody, attributionValidationID)
			require.Equal(t, http.StatusOK, legacyReplay.Code)
			require.NotContains(t, legacyReplay.Body.String(), `"usage":`)
		})
		require.Len(t, records, 1)
		requireAttributionRecord(t, records[0], map[string]any{
			"msg": "mock ML attribution fault", "started_at": started, "time": started,
			"load_request": "sample", "request_id": attributionExecutionID, "seed": attributionSeed,
			"kind": "empty_execution", "status": http.StatusOK,
		})
		stats := attributionStats(t, node)
		require.EqualValues(t, 1, stats["empty_execution_faults"])
		require.EqualValues(t, 2, stats["failed_responses"])
	})
}

const failedDoneWrite = "cannot deliver final SSE marker"

type failedDoneWriter struct {
	*httptest.ResponseRecorder
}

func (writer *failedDoneWriter) Write(data []byte) (int, error) {
	if string(data) == "data: [DONE]\n\n" {
		return 0, errors.New(failedDoneWrite)
	}
	return writer.ResponseRecorder.Write(data)
}

// Test flow:
// 1. Inject an empty execution with a response writer that fails to deliver its final SSE marker.
// 2. Require the journal to record the write error even though HTTP 200 has already been sent.
// 3. Check that the fault counter still reconciles with the failed injection record.
func TestEmptyExecutionIncompleteResponseRecordsError(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		node := NewServer(Config{Faults: FaultConfig{EmptyExecutionStream: true}})
		request := httptest.NewRequest(http.MethodPost, attributionCompletionPath, strings.NewReader(attributionExecuteBody))
		request.Header.Set("X-Request-Id", attributionExecutionID)
		writer := &failedDoneWriter{ResponseRecorder: httptest.NewRecorder()}
		started := time.Now().UTC()
		records := captureAttributionRecords(t, func() { node.Handler().ServeHTTP(writer, request) })
		require.Equal(t, http.StatusOK, writer.Code)
		require.NotContains(t, writer.Body.String(), "data: [DONE]")
		require.Len(t, records, 1)
		requireAttributionRecord(t, records[0], map[string]any{
			"msg": "mock ML attribution fault", "started_at": started, "time": started,
			"load_request": "sample", "request_id": attributionExecutionID, "seed": attributionSeed,
			"kind": "empty_execution", "status": http.StatusOK, "error": failedDoneWrite,
		})
		stats := attributionStats(t, node)
		require.EqualValues(t, 1, stats["empty_execution_faults"])
		require.EqualValues(t, 1, stats["failed_responses"])
	})
}
