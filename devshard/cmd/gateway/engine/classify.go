package engine

import (
	"bytes"
	"strconv"
	"strings"

	json "github.com/goccy/go-json"

	"devshard/cmd/gateway/filters"
	"devshard/cmd/gateway/internal/strictjson"
	"devshard/internal/sseclass"
)

// finishReasonStop stands in for content on an empty-answer route; LoggedFinishReason keeps at most maxLoggedFinishReason bytes. See README.md, "Classification and reassembly".
const (
	finishReasonStop      = "stop"
	maxLoggedFinishReason = 64
	primaryChoiceIndex    = 0
	jsonNullMarker        = "null"
	noErrorSource         = ""
	noContentSource       = ""
)

var (
	deltaLabels   = sourceLabels{sourceDeltaContent, sourceDeltaReasoning, sourceDeltaReasoningContent, sourceDeltaToolCalls}
	messageLabels = sourceLabels{sourceMessageContent, sourceMessageReasoning, sourceMessageReasoningContent, sourceMessageToolCalls}
)

type sseError struct {
	Source  string
	Code    string
	Type    string
	Message string
	Payload string
}

func (e sseError) present() bool { return e.Source != "" }

type chunkSignal struct {
	chunkScan
}

func (s chunkSignal) crownsWinner() bool { return s.ContentSource != "" }

func classifyChunk(events []byte, emptyAnswerCountsTokens bool) chunkSignal {
	return chunkSignal{chunkScan: scanChunk(events, emptyAnswerCountsTokens)}
}

type chunkScan struct {
	ContentSource         string
	UsageCompletionTokens int64
	UsagePromptTokens     int64
	LogprobTokens         int64
	LogprobsDecoded       bool
	FinishReason          string
	ContentEvents         int
	UnreadablePayloads    int
	Error                 sseError
	ChoiceZeroContent     bool
	Unmeasured            bool
	servedBytes           uint64
	toolFragments         []toolCallFragment
}

type streamedEvent struct {
	Choices   []streamedChoice `json:"choices"`
	Usage     *streamedUsage   `json:"usage"`
	usageLost bool
}

type streamedChoice struct {
	Index        json.RawMessage  `json:"index"`
	FinishReason json.RawMessage  `json:"finish_reason"`
	Delta        renderedParts    `json:"delta"`
	Message      *renderedParts   `json:"message"`
	Logprobs     streamedLogprobs `json:"logprobs"`
}

type streamedLogprobs struct {
	Content []struct {
		Token       string `json:"token"`
		TopLogprobs []struct {
			Token string `json:"token"`
		} `json:"top_logprobs"`
	} `json:"content"`
}

type streamedUsage struct {
	CompletionTokens int64 `json:"completion_tokens"`
	PromptTokens     int64 `json:"prompt_tokens"`
}

type looseEvent struct {
	Choices []struct {
		Index        json.RawMessage `json:"index"`
		FinishReason json.RawMessage `json:"finish_reason"`
		Delta        renderedParts   `json:"delta"`
		Message      *renderedParts  `json:"message"`
		Logprobs     json.RawMessage `json:"logprobs"`
	} `json:"choices"`
	Usage json.RawMessage `json:"usage"`
}

func (loose looseEvent) tighten() streamedEvent {
	event := streamedEvent{Choices: make([]streamedChoice, 0, len(loose.Choices))}
	var usage streamedUsage
	if len(loose.Usage) > 0 && strictjson.Unmarshal(loose.Usage, &usage) == nil {
		event.Usage = &usage
	}
	event.usageLost = len(loose.Usage) > 0 && event.Usage == nil
	for _, choice := range loose.Choices {
		tightened := streamedChoice{Index: choice.Index, FinishReason: choice.FinishReason, Delta: choice.Delta, Message: choice.Message}
		if len(choice.Logprobs) > 0 {
			_ = strictjson.Unmarshal(choice.Logprobs, &tightened.Logprobs)
		}
		event.Choices = append(event.Choices, tightened)
	}
	return event
}

func decodeEvent(payload []byte) (streamedEvent, bool) {
	var event streamedEvent
	if strictjson.Unmarshal(payload, &event) == nil {
		return event, true
	}
	if normalized, replaced := sseclass.ReplaceNonFiniteNumbers(payload); replaced {
		payload = normalized
		event = streamedEvent{}
		if strictjson.Unmarshal(payload, &event) == nil {
			return event, true
		}
	}
	var loose looseEvent
	if strictjson.Unmarshal(payload, &loose) != nil {
		return streamedEvent{}, false
	}
	return loose.tighten(), true
}

func scanChunk(events []byte, emptyAnswerCountsTokens bool) chunkScan {
	var scan chunkScan
	filters.ForEachSSEEvent(events, func(event []byte) bool {
		class := sseclass.Classify(event)
		if class.Kind == sseclass.Content {
			scan.ContentEvents++
		}
		filters.EachSSEDataPayload(event, func(payload []byte) bool {
			if failure, isErr := sseErrorFromPayload(payload); isErr {
				if !scan.Error.present() {
					scan.Error = failure
				}
				return false
			}
			if !sseclass.OpensAsJSONObject(payload) {
				scan.UnreadablePayloads++
				scan.Unmeasured = true
				return false
			}
			decodedEvent, decoded := decodeEvent(payload)
			if !decoded {
				scan.UnreadablePayloads++
				scan.Unmeasured = true
				return false
			}
			scan.Unmeasured = scan.Unmeasured || emptyAnswerCountsTokens && decodedEvent.usageLost
			tokens, prompt := int64(0), int64(0)
			if decodedEvent.Usage != nil {
				tokens, prompt = decodedEvent.Usage.CompletionTokens, decodedEvent.Usage.PromptTokens
			}
			if tokens > 0 {
				scan.UsageCompletionTokens = tokens
			}
			if prompt > 0 {
				scan.UsagePromptTokens = prompt
			}
			counts := class.Kind == sseclass.Content || class.Kind == sseclass.Finish
			for _, choice := range decodedEvent.Choices {
				finishReason := finishReasonString(choice.FinishReason)
				if finishReason != "" {
					scan.FinishReason = finishReason
				}
				index, err := choice.index()
				scan.Unmeasured = scan.Unmeasured || err != nil || index < primaryChoiceIndex
				primary := err == nil && index == primaryChoiceIndex
				// The client is sent a message in place of the delta beside it, unless the message is empty; see filters/README.md, "A complete reply on a streaming request is rewritten into chunks".
				message, served := renderedParts{}, choice.Delta
				if choice.Message != nil {
					message = *choice.Message
					if _, rendered := message.source(messageLabels); rendered {
						served = message
					}
				}
				if primary {
					scan.Unmeasured = scan.Unmeasured || !toolCallsReadable(choice.Delta.ToolCalls) || !toolCallsReadable(message.ToolCalls)
					scan.recordServedParts(served)
				}
				if counts {
					source := choiceSource(choice.Delta, message, finishReason, emptyAnswerCountsTokens && tokens > 0)
					scan.ChoiceZeroContent = scan.ChoiceZeroContent || primary && source != noContentSource && source != sourceStopWithTokens
					if scan.ContentSource == noContentSource {
						scan.ContentSource = source
					}
				}
				if !scan.LogprobsDecoded {
					scan.LogprobsDecoded = choice.Logprobs.namesDecodedTokens()
				}
				scan.LogprobTokens += int64(len(choice.Logprobs.Content))
			}
			return false
		})
		return false
	})
	return scan
}

func (c streamedChoice) index() (int, error) {
	if len(c.Index) == 0 {
		return primaryChoiceIndex, nil
	}
	return strconv.Atoi(string(c.Index))
}

func choiceSource(delta, message renderedParts, finishReason string, stopStandsInForContent bool) string {
	if source, ok := delta.source(deltaLabels); ok {
		return source
	}
	if source, ok := message.source(messageLabels); ok {
		return source
	}
	if finishReason == finishReasonStop && stopStandsInForContent {
		return sourceStopWithTokens
	}
	return ""
}

func finishReasonString(raw json.RawMessage) string {
	var s string
	if len(bytes.TrimSpace(raw)) == 0 {
		return ""
	}
	if json.Unmarshal(raw, &s) != nil {
		return ""
	}
	return LoggedFinishReason(s)
}

// LoggedFinishReason bounds a peer finish reason for a log line.
func LoggedFinishReason(reason string) string {
	if len(reason) > maxLoggedFinishReason {
		reason = reason[:maxLoggedFinishReason]
	}
	return strings.ToValidUTF8(reason, "")
}

func (l streamedLogprobs) namesDecodedTokens() bool {
	for _, entry := range l.Content {
		if !isTokenID(entry.Token) {
			return true
		}
		for _, alternative := range entry.TopLogprobs {
			if !isTokenID(alternative.Token) {
				return true
			}
		}
	}
	return false
}

func isTokenID(token string) bool {
	id, err := strconv.Atoi(token)
	return err == nil && id >= 0
}

type renderedParts struct {
	Content          string          `json:"content"`
	Reasoning        string          `json:"reasoning"`
	ReasoningContent string          `json:"reasoning_content"`
	ToolCalls        json.RawMessage `json:"tool_calls"`
}

type sourceLabels struct {
	content          string
	reasoning        string
	reasoningContent string
	toolCalls        string
}

func (p renderedParts) source(labels sourceLabels) (string, bool) {
	switch {
	case p.Content != "":
		return labels.content, true
	case p.Reasoning != "":
		return labels.reasoning, true
	case p.ReasoningContent != "":
		return labels.reasoningContent, true
	case jsonArrayHasElements(p.ToolCalls):
		return labels.toolCalls, true
	}
	return "", false
}

func sseErrorFromPayload(payload []byte) (sseError, bool) {
	upstream, ok := filters.DecodeUpstreamError(payload)
	if !ok {
		return sseError{}, false
	}
	source := "error"
	if upstream.Type != "" {
		source = "error." + upstream.Type
	}
	return sseError{
		Source:  source,
		Code:    upstream.Code,
		Type:    upstream.Type,
		Message: upstream.Message,
		Payload: string(payload),
	}, true
}

func jsonArrayHasElements(raw json.RawMessage) bool {
	return sseclass.JSONArrayHasElements(raw)
}

func toolCallsReadable(raw json.RawMessage) bool {
	value := bytes.TrimSpace(raw)
	return len(value) == 0 || value[0] == '[' || bytes.Equal(value, []byte(jsonNullMarker))
}
