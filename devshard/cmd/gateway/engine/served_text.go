package engine

import (
	"bytes"

	json "github.com/goccy/go-json"

	"devshard/user"
)

func classifierServedText(classifier streamClassifier) user.ServedText {
	if measured, ok := classifier.(interface{ servedText() user.ServedText }); ok {
		return measured.servedText()
	}
	return user.ServedText{}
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

func (s *chunkScan) recordServedParts(parts renderedParts) {
	s.servedBytes += uint64(len(parts.Content))
	if parts.Reasoning != "" {
		s.servedBytes += uint64(len(parts.Reasoning))
	} else {
		s.servedBytes += uint64(len(parts.ReasoningContent))
	}
	if !jsonArrayHasElements(parts.ToolCalls) {
		return
	}
	var calls []streamedToolCall
	if err := json.Unmarshal(parts.ToolCalls, &calls); err != nil {
		s.Unmeasured = true
		return
	}
	for position, call := range calls {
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
			if json.Unmarshal(raw, &arguments) == nil {
				s.servedBytes += uint64(len(arguments))
			} else if !bytes.Equal(raw, []byte("null")) {
				s.servedBytes += uint64(len(raw))
			}
		}
		if index >= 0 && (call.Function.Name != "" || arguments != "") {
			s.toolFragments = append(s.toolFragments, toolCallFragment{index: index, named: call.Function.Name != "", arguments: arguments})
		}
	}
}

// maxMeasuredToolCalls bounds how many calls one attempt can track independently.
const maxMeasuredToolCalls = 1024

type toolCallScan struct {
	named     bool
	arguments argumentScan
}

func (c *sseClassifier) recordToolFragments(fragments []toolCallFragment) {
	for _, fragment := range fragments {
		call, exists := c.toolCalls[fragment.index]
		if !exists && len(c.toolCalls) >= maxMeasuredToolCalls {
			c.measurement.Unmeasured = true
			continue
		}
		if c.toolCalls == nil {
			c.toolCalls = make(map[int]toolCallScan)
		}
		if fragment.named && !call.named {
			call.named = true
			c.measurement.ToolCalls++
		}
		c.measurement.Arguments += call.arguments.feed(fragment.arguments)
		c.toolCalls[fragment.index] = call
	}
}

// argumentScan follows one call's streamed arguments far enough to count its top-level keys:
// a colon outside strings at depth one.
type argumentScan struct {
	depth    int
	inString bool
	escaped  bool
}

func (a *argumentScan) feed(text string) (keys uint64) {
	for i := range len(text) {
		c := text[i]
		if a.inString {
			switch {
			case a.escaped:
				a.escaped = false
			case c == '\\':
				a.escaped = true
			case c == '"':
				a.inString = false
			}
			continue
		}
		switch c {
		case '"':
			a.inString = true
		case '{', '[':
			a.depth++
		case '}', ']':
			a.depth--
		case ':':
			if a.depth == 1 {
				keys++
			}
		}
	}
	return keys
}
