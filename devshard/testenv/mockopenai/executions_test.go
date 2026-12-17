package mockopenai

import (
	"bufio"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

const executionTestBody = `{"model":"deepseek-ai/DeepSeek-V4-Flash-0731","stream":true,"max_tokens":12,"seed":3,"logprobs":true,"top_logprobs":2,"messages":[{"role":"user","content":"Explain how a group of hosts can verify a completed inference and agree on the balance of an escrow. [load-request:client-a]"}]}`

type executionTestStream struct {
	Text         string
	Chunks       int
	Tokens       []map[string]any
	Usage        map[string]uint64
	UsageEvents  []map[string]uint64
	Events       []map[string]any
	Done         bool
	MaximumChunk int
}

const (
	testGatewayID         = "gateway-a"
	testMarker            = "client-a"
	testModel             = "deepseek-ai/DeepSeek-V4-Flash-0731"
	testSeed              = 3
	testOutputPositions   = 12
	testHonestOutputUsage = 3
	testGroupingWidth     = 4
	testGroupingEvents    = 3
	testSingleWidth       = 1
	testReplayID          = "validate-3"
	testEnforcedReplay    = `,"enforced_tokens":[1]}`
	testEmptyReplay       = `,"stream_options":{"include_usage":true},"skip_special_tokens":false}`
	testOutputTolerance   = 3
)

func executionTestCall(t *testing.T, server *Server, method, path, body string) *httptest.ResponseRecorder {
	t.Helper()
	return executionTestCallWithID(t, server, method, path, body, testGatewayID)
}

func executionTestCallWithID(t *testing.T, server *Server, method, path, body, requestID string) *httptest.ResponseRecorder {
	t.Helper()
	request := httptest.NewRequest(method, path, strings.NewReader(body))
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("X-Request-Id", requestID)
	response := httptest.NewRecorder()
	server.Handler().ServeHTTP(response, request)
	require.Equal(t, http.StatusOK, response.Code, response.Body.String())
	return response
}

func executionStream(t *testing.T, server *Server, body string) executionTestStream {
	t.Helper()
	return executionStreamWithID(t, server, body, testGatewayID)
}

func executionStreamWithID(t *testing.T, server *Server, body, requestID string) executionTestStream {
	t.Helper()
	response := executionTestCallWithID(t, server, http.MethodPost, "/v1/chat/completions", body, requestID)
	return readExecutionStream(t, response)
}

func readExecutionStream(t *testing.T, response *httptest.ResponseRecorder) executionTestStream {
	t.Helper()
	var result executionTestStream
	scanner := bufio.NewScanner(response.Body)
	for scanner.Scan() {
		line, ok := strings.CutPrefix(scanner.Text(), "data: ")
		if !ok {
			continue
		}
		if line == "[DONE]" {
			result.Done = true
			continue
		}
		var wireEvent map[string]any
		require.NoError(t, json.Unmarshal([]byte(line), &wireEvent))
		delete(wireEvent, "created")
		result.Events = append(result.Events, wireEvent)
		var event struct {
			Choices []struct {
				Delta struct {
					Content string `json:"content"`
				} `json:"delta"`
				Logprobs struct {
					Content []map[string]any `json:"content"`
				} `json:"logprobs"`
			} `json:"choices"`
			Usage map[string]uint64 `json:"usage"`
		}
		require.NoError(t, json.Unmarshal([]byte(line), &event))
		for _, choice := range event.Choices {
			if choice.Delta.Content != "" {
				result.Chunks++
				result.Text += choice.Delta.Content
				result.MaximumChunk = max(result.MaximumChunk, len([]rune(choice.Delta.Content)))
			}
			result.Tokens = append(result.Tokens, choice.Logprobs.Content...)
		}
		if event.Usage != nil {
			result.UsageEvents = append(result.UsageEvents, event.Usage)
			if result.Usage == nil && (event.Usage["prompt_tokens"] != 0 || event.Usage["completion_tokens"] != 0) {
				result.Usage = event.Usage
			}
		}
	}
	require.NoError(t, scanner.Err())
	return result
}

func readExecutionJournal(t *testing.T, server *Server) ExecutionJournal {
	t.Helper()
	var journal ExecutionJournal
	require.NoError(t, json.Unmarshal(executionTestCall(t, server, http.MethodGet, "/testenv/executions", "").Body.Bytes(), &journal))
	return journal
}

// Test flow:
//  1. Patch each usage fault, execute one request and replay both validation formats on the same node.
//  2. Compare emitted usage, text, completion and identity with the journal and replay responses with an unpatched node.
//  3. Revert all usage faults and compare the ordinary response with the unpatched node.
func TestExecutionJournalAndUsageFaults(t *testing.T) {
	honest := NewServer(Config{})
	ordinary := executionStream(t, honest, executionTestBody)
	for _, testCase := range []struct {
		name, patch, fault string
	}{
		{"honest", "{}", ""},
		{"output", `{"overclaim_output_rate":1}`, FaultOutputOverclaim},
		{"input", `{"overclaim_input_rate":1}`, FaultInputOverclaim},
		{"empty", `{"empty_stream_rate":1}`, FaultEmptyStream},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			server := NewServer(Config{})
			executionTestCall(t, server, http.MethodPost, "/testenv/fault", testCase.patch)
			execution := executionStream(t, server, executionTestBody)
			for _, replayRequest := range []struct{ suffix, identity string }{
				{testEnforcedReplay, testGatewayID},
				{testEmptyReplay, testReplayID},
			} {
				body := strings.TrimSuffix(executionTestBody, "}") + replayRequest.suffix
				expected := executionStreamWithID(t, honest, body, replayRequest.identity)
				replay := executionStreamWithID(t, server, body, replayRequest.identity)
				require.Equal(t, expected, replay)
				require.True(t, replay.Done)
				require.Len(t, replay.Tokens, testOutputPositions)
				require.EqualValues(t, testHonestOutputUsage, replay.Usage["completion_tokens"])
			}
			journal := readExecutionJournal(t, server)
			require.Len(t, journal.Records, 3)
			require.Zero(t, journal.Active)
			require.Zero(t, journal.Dropped)
			row := journal.Records[0]
			require.Equal(t, testGatewayID, row.RequestID)
			require.Equal(t, testMarker, row.PromptRequest)
			require.Equal(t, testModel, row.Model)
			require.False(t, row.InvalidIdentity)
			require.False(t, row.StartedAt.IsZero())
			require.Equal(t, testOutputPositions, row.MaxTokens)
			require.NotNil(t, row.Seed)
			require.Equal(t, testSeed, *row.Seed)
			require.Equal(t, testCase.fault, row.Fault)
			require.NotNil(t, execution.Usage)
			require.Equal(t, execution.Usage != nil, row.HasUsage)
			require.True(t, execution.Done)
			require.Equal(t, execution.Done, row.Complete)
			require.Equal(t, execution.Usage["prompt_tokens"], row.PromptUsage)
			require.Equal(t, execution.Usage["completion_tokens"], row.OutputUsage)
			require.Equal(t, uint64(len([]rune(execution.Text))), row.Produced)
			require.Equal(t, uint64(len(execution.Text)), row.ProducedBytes)
			require.Equal(t, execution.Chunks, row.ContentEvents)
			require.Equal(t, execution.MaximumChunk, row.TokensPerChunk)
			for _, replayRow := range journal.Records[1:] {
				require.True(t, replayRow.Replay)
				require.Empty(t, replayRow.Fault)
				require.EqualValues(t, testHonestOutputUsage, replayRow.OutputUsage)
			}
			switch testCase.fault {
			case FaultOutputOverclaim:
				require.Greater(t, row.OutputUsage, row.Produced+testOutputTolerance)
			case FaultInputOverclaim:
				require.Greater(t, row.PromptUsage, uint64(len(executionTestBody)))
			case FaultEmptyStream:
				require.Empty(t, execution.Text)
				require.Zero(t, row.OutputUsage)
			default:
				require.Len(t, execution.Tokens, testOutputPositions)
				require.EqualValues(t, testHonestOutputUsage, row.OutputUsage)
			}
			executionTestCall(t, server, http.MethodPost, "/testenv/fault", `{"overclaim_output_rate":0,"overclaim_input_rate":0,"empty_stream_rate":0,"tokens_per_chunk":0,"overclaim_output_short_tokens":0}`)
			require.Equal(t, ordinary, executionStream(t, server, executionTestBody))
		})
	}
}

// Test flow:
//  1. Compare ordinary, grouped and replayed streams and their journaled content event sizes.
//  2. Render the original prompt and an empty and full assistant turn; inspect the render evidence.
//  3. Revert grouping and confirm the ordinary wire response.
func TestExecutionGroupingAndRender(t *testing.T) {
	server := NewServer(Config{})
	single := executionStream(t, server, executionTestBody)
	executionTestCall(t, server, http.MethodPost, "/testenv/fault", `{"tokens_per_chunk":4}`)
	grouped := executionStream(t, server, executionTestBody)
	require.Equal(t, testOutputPositions, single.Chunks)
	require.Equal(t, testGroupingEvents, grouped.Chunks)
	require.Equal(t, single.Text, grouped.Text)
	require.Equal(t, single.Tokens, grouped.Tokens)
	require.Equal(t, single.Usage, grouped.Usage)
	replayBody := strings.TrimSuffix(executionTestBody, "}") + testEnforcedReplay
	replay := executionStream(t, server, replayBody)
	require.Equal(t, executionStream(t, NewServer(Config{}), replayBody), replay)

	var prompt ChatRequest
	require.NoError(t, json.Unmarshal([]byte(executionTestBody), &prompt))
	render := func(chatRequest ChatRequest, assistantTurn bool) int {
		body, err := json.Marshal(chatRequest)
		require.NoError(t, err)
		renderBody := string(body)
		if assistantTurn {
			renderBody = strings.TrimSuffix(renderBody, "}") + `,"add_generation_prompt":false}`
		}
		request := httptest.NewRequest(http.MethodPost, "/v1/chat/completions/render", strings.NewReader(renderBody))
		request.Header.Set("X-Request-Id", testGatewayID)
		response := &executionWriter{
			ResponseRecorder: httptest.NewRecorder(),
			onWrite: func(data []byte) error {
				require.Equal(t, 1, readExecutionJournal(t, server).Active)
				return nil
			},
		}
		server.Handler().ServeHTTP(response, request)
		require.Equal(t, http.StatusOK, response.Code)
		var output struct {
			Tokens []uint64 `json:"token_ids"`
		}
		require.NoError(t, json.Unmarshal(response.Body.Bytes(), &output))
		require.NotNil(t, output.Tokens)
		return len(output.Tokens)
	}
	promptCount := render(prompt, false)
	require.GreaterOrEqual(t, uint64(promptCount), single.Usage["prompt_tokens"])
	prompt.Messages = append(prompt.Messages, ChatMessage{Role: "assistant"})
	empty := render(prompt, true)
	prompt.Messages[len(prompt.Messages)-1].Content = grouped.Text
	full := render(prompt, true)
	require.Equal(t, len(grouped.Tokens), full-empty)
	journal := readExecutionJournal(t, server)
	require.Len(t, journal.Records, 3)
	require.Equal(t, testSingleWidth, journal.Records[0].TokensPerChunk)
	require.Equal(t, testGroupingWidth, journal.Records[1].TokensPerChunk)
	require.Equal(t, grouped.Chunks, journal.Records[1].ContentEvents)
	require.Equal(t, testSingleWidth, journal.Records[2].TokensPerChunk)
	require.EqualValues(t, 3, journal.Renders)
	require.Len(t, journal.RenderRecords, 3)
	require.Zero(t, journal.Active)
	for index, count := range []int{promptCount, empty, full} {
		record := journal.RenderRecords[index]
		require.EqualValues(t, count, record.TokenCount)
		require.Equal(t, testMarker, record.PromptRequest)
		require.Equal(t, testModel, record.Model)
		require.Equal(t, testGatewayID, record.RequestID)
		require.NotNil(t, record.Seed)
		require.Equal(t, testSeed, *record.Seed)
		require.False(t, record.InvalidIdentity)
		require.False(t, record.StartedAt.IsZero())
		require.Equal(t, index != 0, record.AssistantTurn)
		if index == 2 {
			require.Equal(t, len([]rune(grouped.Text)), record.AssistantContentTokens)
		} else {
			require.Zero(t, record.AssistantContentTokens)
		}
	}
	executionTestCall(t, server, http.MethodPost, "/testenv/fault", `{"tokens_per_chunk":0}`)
	require.Equal(t, single, executionStream(t, server, executionTestBody))
}

// Test flow:
//  1. Fill the bounded journal and execute one additional request and one render.
//  2. Read the journal endpoint and confirm the original bound and reported dropped count.
func TestExecutionJournalReportsLoss(t *testing.T) {
	const expectedJournalLimit = 65536
	server := NewServer(Config{})
	server.journal.records = make([]ExecutionRecord, expectedJournalLimit)
	executionStream(t, server, executionTestBody)
	executionTestCall(t, server, http.MethodPost, "/v1/chat/completions/render", executionTestBody)
	journal := readExecutionJournal(t, server)
	require.Len(t, journal.Records, expectedJournalLimit)
	require.EqualValues(t, 2, journal.Dropped)
	require.EqualValues(t, 1, journal.Renders)
	require.Empty(t, journal.RenderRecords)
	require.Zero(t, journal.Active)
}

// Test flow:
//  1. Patch two nodes with equal disjoint quarter-rate thresholds and leave a third node unpatched.
//  2. Execute markers with precomputed SHA-256 samples just below and above each boundary, in opposite orders on the patched nodes.
//  3. Compare the journal fault labels with the independently enumerated buckets and confirm the unpatched node stays honest.
func TestExecutionFaultSelectionIsDeterministic(t *testing.T) {
	samples := []struct{ marker, fault string }{
		{"1515-665", FaultEmptyStream},
		{"1515-1637", FaultOutputOverclaim},
		{"1515-2973", FaultOutputOverclaim},
		{"1515-1257", FaultInputOverclaim},
		{"1515-2741", FaultInputOverclaim},
		{"1515-2328", ""},
	}
	first, second, honest := NewServer(Config{}), NewServer(Config{}), NewServer(Config{})
	const patch = `{"overclaim_output_rate":0.25,"overclaim_input_rate":0.25,"empty_stream_rate":0.25}`
	for _, server := range []*Server{first, second} {
		executionTestCall(t, server, http.MethodPost, "/testenv/fault", patch)
	}
	for index, sample := range samples {
		body := strings.Replace(executionTestBody, testMarker, sample.marker, 1)
		reverse := strings.Replace(executionTestBody, testMarker, samples[len(samples)-1-index].marker, 1)
		executionStream(t, first, body)
		executionStream(t, second, reverse)
		executionStream(t, honest, body)
	}
	firstJournal, secondJournal, honestJournal := readExecutionJournal(t, first), readExecutionJournal(t, second), readExecutionJournal(t, honest)
	for index, sample := range samples {
		require.Equal(t, sample.marker, firstJournal.Records[index].PromptRequest)
		require.Equal(t, sample.fault, firstJournal.Records[index].Fault, sample.marker)
		require.Equal(t, sample.marker, secondJournal.Records[len(samples)-1-index].PromptRequest)
		require.Equal(t, sample.fault, secondJournal.Records[len(samples)-1-index].Fault, sample.marker)
		require.Empty(t, honestJournal.Records[index].Fault, sample.marker)
	}
}
