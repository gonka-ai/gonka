package engine

import (
	"bytes"
	stdjson "encoding/json"

	json "github.com/goccy/go-json"

	"devshard/cmd/gateway/filters"
	"devshard/cmd/gateway/internal/strictjson"
	"devshard/user"
)

const argumentObjectDepth = 1

// ServedStreamFacts pairs session evidence with the text delivered by the gateway.
type ServedStreamFacts struct {
	user.ServedStreamFacts
	Text ServedText
}

// ServedText is the local byte measurement of choice zero in one attempt.
type ServedText struct {
	Measured   bool
	Unmeasured bool
	Bytes      uint64
	ToolCalls  uint64
	Arguments  uint64
}

type streamedToolCall struct {
	Index    *int `json:"index"`
	Function struct {
		Name      string          `json:"name"`
		Arguments json.RawMessage `json:"arguments"`
	} `json:"function"`
}

type toolCallFragment struct {
	index     int
	named     bool
	arguments string
}

type toolCallScan struct {
	named     bool
	arguments argumentScan
}

type argumentScan struct {
	depth    int
	inString bool
	escaped  bool
}

func (s *chunkScan) recordServedParts(parts renderedParts) {
	s.servedBytes += uint64(len(parts.Content))
	if parts.Reasoning != "" {
		s.servedBytes += uint64(len(parts.Reasoning))
	} else {
		s.servedBytes += uint64(len(parts.ReasoningContent))
	}
	s.scanToolCalls(parts.ToolCalls)
}

func (s *chunkScan) scanToolCalls(rawCalls json.RawMessage) {
	if !toolCallsReadable(rawCalls) {
		s.Unmeasured = true
		return
	}
	if !jsonArrayHasElements(rawCalls) {
		return
	}
	decoder := stdjson.NewDecoder(bytes.NewReader(rawCalls))
	if _, err := decoder.Token(); err != nil {
		s.Unmeasured = true
		return
	}
	var encoded stdjson.RawMessage
	for position := 0; decoder.More(); position++ {
		var call streamedToolCall
		if decoder.Decode(&encoded) != nil || strictjson.Unmarshal(encoded, &call) != nil {
			s.Unmeasured = true
			return
		}
		index := position
		if call.Index != nil {
			index = *call.Index
		}
		if index < 0 {
			s.Unmeasured = true
		}
		s.servedBytes += uint64(len(call.Function.Name))
		var arguments string
		raw := call.Function.Arguments
		if len(raw) > 0 {
			if strictjson.Unmarshal(raw, &arguments) == nil {
				s.servedBytes += uint64(len(arguments))
			} else if !bytes.Equal(raw, []byte(jsonNullMarker)) {
				s.servedBytes += uint64(len(raw))
			}
		}
		if index >= 0 && (call.Function.Name != "" || arguments != "") {
			s.toolFragments = append(s.toolFragments, toolCallFragment{index: index, named: call.Function.Name != "", arguments: arguments})
		}
	}
}

func (c *sseClassifier) recordScan(scan chunkScan) {
	c.measurement.Bytes += scan.servedBytes
	for _, fragment := range scan.toolFragments {
		c.recordToolFragment(fragment.index, fragment.named, fragment.arguments)
	}
}

func measureFoldedText(body []byte, stream ServedText) ServedText {
	if len(body) == 0 {
		return stream
	}
	event, decoded := decodeEvent(body)
	if !decoded {
		stream.Unmeasured = true
		return stream
	}
	var scan chunkScan
	for _, choice := range event.Choices {
		if index, err := choice.index(); err == nil && index == primaryChoiceIndex && choice.Message != nil {
			scan.recordServedParts(*choice.Message)
		}
	}
	var folded sseClassifier
	folded.recordScan(scan)
	text := folded.measureServedText()
	text.Unmeasured = text.Unmeasured || scan.Unmeasured || stream.Unmeasured
	return text
}

func (c *sseClassifier) recordToolFragment(index int, named bool, arguments string) {
	call, exists := c.toolCalls[index]
	if !exists && len(c.toolCalls) >= filters.MaxIndexedElements {
		c.measurement.Unmeasured = true
		return
	}
	if c.toolCalls == nil {
		c.toolCalls = make(map[int]toolCallScan)
	}
	if named && !call.named {
		call.named = true
		c.measurement.ToolCalls++
	}
	c.measurement.Arguments += call.arguments.feed(arguments)
	c.toolCalls[index] = call
}

func (a *argumentScan) feed(text string) (keys uint64) {
	for i := range len(text) {
		character := text[i]
		if a.inString {
			switch {
			case a.escaped:
				a.escaped = false
			case character == '\\':
				a.escaped = true
			case character == '"':
				a.inString = false
			}
			continue
		}
		switch character {
		case '"':
			a.inString = true
		case '{', '[':
			a.depth++
		case '}', ']':
			a.depth--
		case ':':
			if a.depth == argumentObjectDepth {
				keys++
			}
		}
	}
	return keys
}

func readServedText(classifier streamClassifier) ServedText {
	if measured, ok := classifier.(interface{ measureServedText() ServedText }); ok {
		return measured.measureServedText()
	}
	return ServedText{}
}
