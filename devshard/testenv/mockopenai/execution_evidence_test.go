package mockopenai

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"common/completionapi"
	"devshard/types"

	"github.com/stretchr/testify/require"
)

// Test flow:
//  1. Submit a prompt containing a literal marker before the final load marker, a markerless prompt and two malformed markers.
//  2. Require the persisted journal to distinguish the appended marker, genuinely absent marker and unavailable identities.
func TestExecutionMarkerIdentity(t *testing.T) {
	server := NewServer(Config{})
	literalMarker := strings.Replace(executionTestBody, "Explain how", "Explain [load-request:old] please how", 1)
	markerless := strings.Replace(executionTestBody, " [load-request:client-a]", "", 1)
	overLimit := strings.Replace(executionTestBody, testMarker, strings.Repeat("x", 257), 1)
	malformed := strings.Replace(executionTestBody, "client-a]", "client-a", 1)
	for _, body := range []string{literalMarker, markerless, overLimit, malformed} {
		require.True(t, executionStream(t, server, body).Done)
	}
	journal := readExecutionJournal(t, server)
	require.Len(t, journal.Records, 4)
	require.Equal(t, testMarker, journal.Records[0].PromptRequest)
	require.False(t, journal.Records[0].InvalidIdentity)
	require.Empty(t, journal.Records[1].PromptRequest)
	require.False(t, journal.Records[1].InvalidIdentity)
	for _, record := range journal.Records[2:] {
		require.True(t, record.InvalidIdentity)
		require.Empty(t, record.PromptRequest)
	}
}

// Test flow:
//  1. Request an empty answer with normal usage followed by the wide usage event.
//  2. Parse the real SSE using the host processor and the independent wire reader.
//  3. Require the journal to retain the host's first claim, flag the conflicting usage, and preserve a lone wide claim.
func TestExecutionRecordsFirstUsage(t *testing.T) {
	for _, normalUsage := range []bool{true, false} {
		server := NewServer(Config{Faults: FaultConfig{EmptyStream: true, EmptyStreamUsage: normalUsage, WideEmptyUsage: true}})
		response := executionTestCall(t, server, http.MethodPost, "/v1/chat/completions", executionTestBody)
		processor := completionapi.NewExecutorResponseProcessor("3", true)
		scanner := bufio.NewScanner(strings.NewReader(response.Body.String()))
		for scanner.Scan() {
			_, err := processor.ProcessStreamedResponse(scanner.Text())
			require.NoError(t, err)
		}
		require.NoError(t, scanner.Err())
		usage, err := processor.GetUsage()
		require.NoError(t, err)
		stream := readExecutionStream(t, response)
		require.True(t, stream.Done)
		require.EqualValues(t, WideEmptyPromptTokens, stream.UsageEvents[len(stream.UsageEvents)-1]["prompt_tokens"])
		row := readExecutionJournal(t, server).Records[0]
		require.True(t, row.HasUsage)
		require.Equal(t, usage.PromptTokens, row.PromptUsage)
		require.Equal(t, usage.CompletionTokens, row.OutputUsage)
		require.Equal(t, normalUsage, row.ConflictingUsage)
		if normalUsage {
			require.Len(t, stream.UsageEvents, 2)
			require.Less(t, row.PromptUsage, WideEmptyPromptTokens)
		} else {
			require.Len(t, stream.UsageEvents, 1)
			require.EqualValues(t, WideEmptyPromptTokens, row.PromptUsage)
		}
	}
}

// Test flow:
//  1. Attempt initial configurations with rates or widths outside the defined range and rates whose sum exceeds one.
//  2. Submit equivalent invalid runtime patches to a node with a valid output-only patch.
//  3. Require rejection and byte-equivalent responses after each rejected patch, ignoring creation timestamps.
func TestUsageFaultValidation(t *testing.T) {
	for _, faults := range []FaultConfig{
		{TokensPerChunk: 65},
		{TokensPerChunk: -1},
		{OverclaimOutputShortTokens: 65},
		{OverclaimOutputShortTokens: -1},
		{OverclaimOutputRate: -0.01},
		{OverclaimInputRate: 1.01},
		{EmptyStreamRate: math.NaN()},
		{OverclaimOutputRate: 0.75, OverclaimInputRate: 0.5},
	} {
		_, err := NewServerWithError(Config{Faults: faults})
		require.Error(t, err)
	}
	server := NewServer(Config{Faults: FaultConfig{OverclaimOutputRate: 1}})
	before := executionStream(t, server, executionTestBody)
	for _, patch := range []string{
		`{"tokens_per_chunk":65,"overclaim_output_rate":0}`,
		`{"tokens_per_chunk":-1,"overclaim_output_rate":0}`,
		`{"overclaim_output_short_tokens":65,"overclaim_output_rate":0}`,
		`{"overclaim_output_short_tokens":-1,"overclaim_output_rate":0}`,
		`{"overclaim_output_rate":-0.01}`,
		`{"overclaim_output_rate":1.01}`,
		`{"empty_stream_rate":0.5}`,
	} {
		request := httptest.NewRequest(http.MethodPost, "/testenv/fault", strings.NewReader(patch))
		request.Header.Set("Content-Type", "application/json")
		response := httptest.NewRecorder()
		server.Handler().ServeHTTP(response, request)
		require.Equal(t, http.StatusBadRequest, response.Code, patch)
		require.Equal(t, before, executionStream(t, server, executionTestBody), patch)
	}
}

// Test flow:
//  1. Send an ordinary tool-enabled request and render its prompt without execution-only fields.
//  2. Require the tool metadata to contribute sufficient input tokens to match the normal claim with the real model allowance.
func TestRenderCountsToolMetadata(t *testing.T) {
	const descriptionLength = 2000
	prompt := `{"model":"` + testModel + `","messages":[{"role":"user","content":"a"}],"tools":[{"type":"function","function":{"name":"lookup","description":"` + strings.Repeat("x", descriptionLength) + `","parameters":{"type":"object","properties":{}}}}]}`
	server := NewServer(Config{})
	stream := executionStream(t, server, strings.TrimSuffix(prompt, "}")+`,"stream":true,"max_tokens":12}`)
	response := executionTestCall(t, server, http.MethodPost, "/v1/chat/completions/render", prompt)
	var render struct {
		Tokens []uint64 `json:"token_ids"`
	}
	require.NoError(t, json.Unmarshal(response.Body.Bytes(), &render))
	allowance, known := types.UsageAllowanceFor(testModel)
	require.True(t, known)
	require.LessOrEqual(t, stream.Usage["prompt_tokens"], uint64(len(render.Tokens))+allowance.InputSpread)
	require.Greater(t, len(render.Tokens), descriptionLength/4)
}

type executionWriter struct {
	*httptest.ResponseRecorder
	onWrite func([]byte) error
}

func (writer *executionWriter) Write(data []byte) (int, error) {
	if err := writer.onWrite(data); err != nil {
		return 0, err
	}
	return writer.ResponseRecorder.Write(data)
}

// Test flow:
//  1. Configure grouping and a pause, then cancel from the response writer on its first content write.
//  2. Observe the active journal while the stream is writing and require that cancellation stops the stream after two tokens without usage.
//  3. Exercise grouped drop-first separately and verify one whole content event was discarded.
func TestGroupedPauseAndDrop(t *testing.T) {
	const pauseTokens = 2
	server := NewServer(Config{Faults: FaultConfig{TokensPerChunk: testGroupingWidth, PauseStream: true}})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	request := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(executionTestBody)).WithContext(ctx)
	writer := &executionWriter{
		ResponseRecorder: httptest.NewRecorder(),
		onWrite: func(data []byte) error {
			require.Equal(t, 1, readExecutionJournal(t, server).Active)
			cancel()
			return nil
		},
	}
	server.Handler().ServeHTTP(writer, request)
	paused := readExecutionStream(t, writer.ResponseRecorder)
	require.Len(t, paused.Tokens, pauseTokens)
	require.Equal(t, pauseTokens, paused.Chunks)
	require.False(t, paused.Done)
	require.Empty(t, paused.Usage)
	journal := readExecutionJournal(t, server)
	require.Zero(t, journal.Active)
	require.False(t, journal.Records[0].Complete)
	require.False(t, journal.Records[0].HasUsage)
	require.EqualValues(t, pauseTokens, journal.Records[0].Produced)

	grouped := executionStream(t, NewServer(Config{Faults: FaultConfig{TokensPerChunk: testGroupingWidth}}), executionTestBody)
	dropped := executionStream(t, NewServer(Config{Faults: FaultConfig{TokensPerChunk: testGroupingWidth, DropFirstChunk: true}}), executionTestBody)
	require.Equal(t, string([]rune(grouped.Text)[testGroupingWidth:]), dropped.Text)
	require.Equal(t, grouped.Tokens[testGroupingWidth:], dropped.Tokens)
	require.Equal(t, testGroupingEvents-1, dropped.Chunks)
}

// Test flow:
//  1. Reject the terminal write of both normal and empty streams through an in-process writer.
//  2. Confirm delivered usage remains in the incomplete journal and neither response is counted as a success.
//  3. Compare a complete empty stream without usage to distinguish it from the incomplete responses.
func TestExecutionTerminalAndNoUsageEvidence(t *testing.T) {
	for _, empty := range []bool{false, true} {
		server := NewServer(Config{Faults: FaultConfig{EmptyStream: empty, EmptyStreamUsage: empty}})
		request := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(executionTestBody))
		writer := &executionWriter{
			ResponseRecorder: httptest.NewRecorder(),
			onWrite: func(data []byte) error {
				if strings.Contains(string(data), "[DONE]") {
					return errors.New("terminal write failed")
				}
				return nil
			},
		}
		server.Handler().ServeHTTP(writer, request)
		stream := readExecutionStream(t, writer.ResponseRecorder)
		require.False(t, stream.Done)
		require.NotNil(t, stream.Usage)
		var stats Stats
		require.NoError(t, json.Unmarshal(executionTestCall(t, server, http.MethodGet, "/testenv/stats", "").Body.Bytes(), &stats))
		require.Zero(t, stats.SuccessfulResponses)
		require.EqualValues(t, 1, stats.FailedResponses)
		record := readExecutionJournal(t, server).Records[0]
		require.False(t, record.Complete)
		require.True(t, record.HasUsage)
		require.Equal(t, stream.Usage["prompt_tokens"], record.PromptUsage)
		require.Equal(t, stream.Usage["completion_tokens"], record.OutputUsage)
		if empty {
			require.Equal(t, FaultEmptyStream, record.Fault)
		}
	}
	server := NewServer(Config{Faults: FaultConfig{EmptyStream: true}})
	stream := executionStream(t, server, executionTestBody)
	require.True(t, stream.Done)
	require.Empty(t, stream.Usage)
	record := readExecutionJournal(t, server).Records[0]
	require.True(t, record.Complete)
	require.False(t, record.HasUsage)
	require.Equal(t, FaultEmptyStream, record.Fault)
}

// Test flow:
//  1. Apply the short-output patch to a 96-position request and observe a four-position response with an inflated claim.
//  2. Require the claim to exceed the measured byte allowance while remaining within the requested maximum.
//  3. Confirm an enforced replay remains unchanged and zeroing the short-output field restores the full-output fault.
func TestShortOutputOverclaim(t *testing.T) {
	const requestedMaximum = 96
	const shortPositions = 4
	const expectedInflatedClaim = 80
	const gatewayByteMultiplier = 2
	body := strings.Replace(executionTestBody, `"max_tokens":12`, `"max_tokens":96`, 1)
	server := NewServer(Config{Faults: FaultConfig{OverclaimOutputRate: 1, OverclaimOutputShortTokens: shortPositions}})
	short := executionStream(t, server, body)
	require.True(t, short.Done)
	require.Len(t, short.Tokens, shortPositions)
	require.EqualValues(t, expectedInflatedClaim, short.Usage["completion_tokens"])
	allowance, known := types.UsageAllowanceFor(testModel)
	require.True(t, known)
	require.Greater(t, short.Usage["completion_tokens"], gatewayByteMultiplier*(uint64(len(short.Text))+allowance.ServiceTokens))
	require.LessOrEqual(t, short.Usage["completion_tokens"], uint64(requestedMaximum))
	record := readExecutionJournal(t, server).Records[0]
	require.Equal(t, FaultOutputOverclaim, record.Fault)
	require.Equal(t, requestedMaximum, record.MaxTokens)
	require.EqualValues(t, shortPositions, record.Produced)
	require.EqualValues(t, len(short.Text), record.ProducedBytes)
	replayBody := strings.TrimSuffix(body, "}") + testEnforcedReplay
	require.Equal(t, executionStream(t, NewServer(Config{}), replayBody), executionStream(t, server, replayBody))
	executionTestCall(t, server, http.MethodPost, "/testenv/fault", `{"overclaim_output_short_tokens":0}`)
	full := executionStream(t, server, body)
	require.Len(t, full.Tokens, requestedMaximum)
	require.Greater(t, full.Usage["completion_tokens"], uint64(requestedMaximum))
}
