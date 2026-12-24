package mockopenai

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/labstack/echo/v4"
)

const (
	executionJournalLimit         = 65536
	journalKeyLimit               = 256
	loadMarkerPrefix              = " [load-request:"
	loadMarkerSuffix              = "]"
	validationIDPrefix            = "validate-"
	requestIDHeader               = "X-Request-Id"
	absentJournalKey              = ""
	noUsageFault                  = ""
	disabledChunkWidth            = 0
	maximumChunkWidth             = 64
	fullOutputLength              = 0
	maximumShortOutput            = 64
	minimumFaultRate              = 0
	maximumFaultRate              = 1
	overclaimMultiplier           = 4
	outputOverclaimOffset         = 64
	inputOverclaimOffset          = 512
	maximumRenderTokens           = 1 << 20
	emptyUsageCount               = 0
	renderExecutionOverheadTokens = 32
)

// FaultOutputOverclaim, FaultInputOverclaim and FaultEmptyStream label the mutually exclusive execution faults observed in the journal.
const (
	FaultOutputOverclaim = "output_overclaim"
	FaultInputOverclaim  = "input_overclaim"
	FaultEmptyStream     = "empty_stream"
)

// ExecutionRecord stores an execution's admitted identity and Produced rune count; HasUsage records the first nonempty usage successfully written.
// Complete records a successful terminal write (or JSON response); incomplete streams may already have delivered usage.
type ExecutionRecord struct {
	RequestID        string    `json:"request_id"`
	PromptRequest    string    `json:"prompt_request"`
	Seed             *int      `json:"seed,omitempty"`
	Model            string    `json:"model"`
	Replay           bool      `json:"replay"`
	StartedAt        time.Time `json:"started_at"`
	InvalidIdentity  bool      `json:"invalid_identity,omitempty"`
	MaxTokens        int       `json:"max_tokens"`
	Produced         uint64    `json:"produced"`
	ProducedBytes    uint64    `json:"produced_bytes"`
	ContentEvents    int       `json:"content_events"`
	PromptUsage      uint64    `json:"prompt_usage"`
	OutputUsage      uint64    `json:"output_usage"`
	HasUsage         bool      `json:"has_usage"`
	ConflictingUsage bool      `json:"conflicting_usage,omitempty"`
	Complete         bool      `json:"complete"`
	Fault            string    `json:"fault,omitempty"`
	TokensPerChunk   int       `json:"tokens_per_chunk"`
}

// RenderRecord identifies a successful render response without assuming a render request has a gateway request ID.
type RenderRecord struct {
	RequestID              string    `json:"request_id"`
	PromptRequest          string    `json:"prompt_request"`
	Seed                   *int      `json:"seed,omitempty"`
	Model                  string    `json:"model"`
	StartedAt              time.Time `json:"started_at"`
	InvalidIdentity        bool      `json:"invalid_identity,omitempty"`
	TokenCount             uint64    `json:"token_count"`
	AssistantTurn          bool      `json:"assistant_turn"`
	AssistantContentTokens int       `json:"assistant_content_tokens"`
}

// ExecutionJournal is a bounded snapshot of execution and render observations, including the number of unavailable rows.
type ExecutionJournal struct {
	Records       []ExecutionRecord `json:"records"`
	RenderRecords []RenderRecord    `json:"render_records"`
	Dropped       uint64            `json:"dropped"`
	Active        int               `json:"active"`
	Renders       uint64            `json:"renders"`
}

type executionJournal struct {
	mu            sync.Mutex
	records       []ExecutionRecord
	renderRecords []RenderRecord
	dropped       uint64
	renders       uint64
	activeRenders int
}

func (journal *executionJournal) add(record ExecutionRecord) {
	if !record.HasUsage && (record.Fault != FaultEmptyStream || !record.Complete) {
		record.Fault = noUsageFault
	}
	journal.mu.Lock()
	defer journal.mu.Unlock()
	if len(journal.records)+len(journal.renderRecords) >= executionJournalLimit {
		journal.dropped++
		return
	}
	journal.records = append(journal.records, record)
}

func (s *Server) handleExecutions(c echo.Context) error {
	s.mu.RLock()
	active := len(s.active)
	s.journal.mu.Lock()
	snapshot := ExecutionJournal{
		Records:       append([]ExecutionRecord{}, s.journal.records...),
		RenderRecords: append([]RenderRecord{}, s.journal.renderRecords...),
		Dropped:       s.journal.dropped, Active: active + s.journal.activeRenders, Renders: s.journal.renders,
	}
	s.journal.mu.Unlock()
	s.mu.RUnlock()
	return c.JSON(http.StatusOK, snapshot)
}

func newExecutionRecord(request *http.Request, chat ChatRequest, replay bool, started time.Time) ExecutionRecord {
	requestID, requestValid := boundedJournalKey(request.Header.Get(requestIDHeader))
	model, modelValid := boundedJournalKey(chat.Model)
	marker, markerValid := promptMarker(chat.Messages)
	record := ExecutionRecord{
		RequestID: requestID, PromptRequest: marker,
		Seed: chat.Seed, Model: model, Replay: replay, StartedAt: started,
		InvalidIdentity: !requestValid || !modelValid || !markerValid, MaxTokens: chat.MaxTokens,
	}
	return record
}

func promptMarker(messages []ChatMessage) (string, bool) {
	if len(messages) == 0 {
		return absentJournalKey, true
	}
	content := messages[len(messages)-1].Content
	start := strings.LastIndex(content, loadMarkerPrefix)
	if start < 0 {
		return absentJournalKey, true
	}
	marker, hasSuffix := strings.CutSuffix(content[start+len(loadMarkerPrefix):], loadMarkerSuffix)
	if !hasSuffix || marker == absentJournalKey || strings.Contains(marker, loadMarkerSuffix) {
		return absentJournalKey, false
	}
	return boundedJournalKey(marker)
}

func boundedJournalKey(key string) (string, bool) {
	if len(key) > journalKeyLimit {
		return absentJournalKey, false
	}
	return strings.Clone(key), true
}

func hasValidationRequestID(request *http.Request) bool {
	suffix, found := strings.CutPrefix(request.Header.Get(requestIDHeader), validationIDPrefix)
	if !found {
		return false
	}
	_, err := strconv.ParseUint(suffix, 10, 64)
	return err == nil
}

func (record *ExecutionRecord) recordUsage(input, output uint64) {
	if input == emptyUsageCount && output == emptyUsageCount {
		return
	}
	if record.HasUsage {
		record.ConflictingUsage = record.ConflictingUsage || record.PromptUsage != input || record.OutputUsage != output
		return
	}
	record.PromptUsage, record.OutputUsage, record.HasUsage = input, output, true
}

func (record *ExecutionRecord) claims(prompt, output, bodyBytes, produced int) (int, int) {
	switch record.Fault {
	case FaultOutputOverclaim:
		output = overclaimMultiplier*produced + outputOverclaimOffset
	case FaultInputOverclaim:
		prompt = overclaimMultiplier*bodyBytes + inputOverclaimOffset
	}
	return prompt, output
}

func (f FaultConfig) validateUsageFaults() error {
	var sum float64
	for _, rate := range []float64{f.OverclaimOutputRate, f.OverclaimInputRate, f.EmptyStreamRate} {
		if !(rate >= minimumFaultRate && rate <= maximumFaultRate) {
			return fmt.Errorf("usage fault rates must be between zero and one")
		}
		sum += rate
	}
	if sum > maximumFaultRate {
		return fmt.Errorf("usage fault rates sum to more than one")
	}
	if f.TokensPerChunk < disabledChunkWidth || f.TokensPerChunk > maximumChunkWidth {
		return fmt.Errorf("tokens_per_chunk must be between zero and %d", maximumChunkWidth)
	}
	if f.OverclaimOutputShortTokens < fullOutputLength || f.OverclaimOutputShortTokens > maximumShortOutput {
		return fmt.Errorf("overclaim_output_short_tokens must be between zero and %d", maximumShortOutput)
	}
	return nil
}

func (f FaultConfig) executionFault(body []byte, stream, replay bool) (FaultConfig, string) {
	if replay {
		f.TokensPerChunk = disabledChunkWidth
		return f, noUsageFault
	}
	if f.EmptyStream && stream {
		return f, FaultEmptyStream
	}
	switch {
	case (FaultConfig{FailureRate: f.EmptyStreamRate}).ShouldFail(body):
		if stream {
			f.EmptyStream, f.EmptyStreamUsage = true, true
			return f, FaultEmptyStream
		}
		return f, noUsageFault
	case (FaultConfig{FailureRate: f.EmptyStreamRate + f.OverclaimOutputRate}).ShouldFail(body):
		return f, FaultOutputOverclaim
	case (FaultConfig{FailureRate: f.EmptyStreamRate + f.OverclaimOutputRate + f.OverclaimInputRate}).ShouldFail(body):
		return f, FaultInputOverclaim
	default:
		return f, noUsageFault
	}
}

func (s *Server) handleRender(c echo.Context) error {
	started := time.Now().UTC()
	s.journal.mu.Lock()
	s.journal.activeRenders++
	s.journal.mu.Unlock()
	defer func() {
		s.journal.mu.Lock()
		s.journal.activeRenders--
		s.journal.mu.Unlock()
	}()
	body, err := readBody(c.Request())
	if err != nil {
		return echo.NewHTTPError(http.StatusBadRequest, err.Error())
	}
	var chat ChatRequest
	if err := json.Unmarshal(body, &chat); err != nil {
		return echo.NewHTTPError(http.StatusBadRequest, err.Error())
	}
	var renderBody struct {
		Messages            []map[string]json.RawMessage `json:"messages"`
		AddGenerationPrompt *bool                        `json:"add_generation_prompt"`
	}
	if err := json.Unmarshal(body, &renderBody); err != nil {
		return echo.NewHTTPError(http.StatusBadRequest, err.Error())
	}
	const assistantRole = "assistant"
	lastAssistant := len(chat.Messages) > 0 && chat.Messages[len(chat.Messages)-1].Role == assistantRole
	assistantTurn := lastAssistant && renderBody.AddGenerationPrompt != nil && !*renderBody.AddGenerationPrompt
	assistantContentTokens := 0
	// All prompt metadata contributes to the byte estimate, with an allowance for execution fields the renderer does not receive.
	metadataBytes, contentTokens := len(body), 0
	for index, message := range chat.Messages {
		encodedContentBytes := len(renderBody.Messages[index]["content"])
		metadataBytes -= encodedContentBytes
		runes := utf8.RuneCountInString(message.Content)
		if lastAssistant && index == len(chat.Messages)-1 {
			if assistantTurn {
				assistantContentTokens = runes
			}
			contentTokens += runes
		} else if runes > 0 {
			contentTokens += max(runes, promptTokenEstimateBytes(encodedContentBytes))
		}
	}
	count := promptTokenEstimateBytes(metadataBytes) + contentTokens + renderExecutionOverheadTokens
	if count > maximumRenderTokens {
		return echo.NewHTTPError(http.StatusRequestEntityTooLarge, "too many mock render tokens")
	}
	if err := c.JSON(http.StatusOK, map[string][]uint64{"token_ids": make([]uint64, count)}); err != nil {
		return err
	}
	s.journal.mu.Lock()
	defer s.journal.mu.Unlock()
	s.journal.renders++
	if len(s.journal.records)+len(s.journal.renderRecords) >= executionJournalLimit {
		s.journal.dropped++
		return nil
	}
	if assistantTurn {
		chat.Messages = chat.Messages[:len(chat.Messages)-1]
	}
	identity := newExecutionRecord(c.Request(), chat, false, started)
	s.journal.renderRecords = append(s.journal.renderRecords, RenderRecord{
		RequestID: identity.RequestID, PromptRequest: identity.PromptRequest, Seed: identity.Seed, Model: identity.Model,
		StartedAt: started, InvalidIdentity: identity.InvalidIdentity, TokenCount: uint64(count),
		AssistantTurn: assistantTurn, AssistantContentTokens: assistantContentTokens,
	})
	return nil
}
