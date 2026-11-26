// Package sseclass classifies finished SSE events for the chat-frame signer
// and the empty-chunk proof. Both sides call this fold, so a rule change
// lands once.
package sseclass

import (
	"bytes"
	"encoding/json"
	"strings"

	"devshard/types"
)

type Kind int

const (
	Ignore Kind = iota
	Content
	Terminal
	Protocol
	// Finish is a finish_reason or usage event with no content token.
	// It is held until [DONE] and written into that same tail.
	Finish
)

// The two context-window sentences. The long form is the vLLM sentence the
// gateway parses a token limit from. The short form has no limit in it.
const (
	ContextLengthLimitMarker    = "maximum context length is "
	ContextLengthExceededMarker = "context length exceeded"
)

// ContextLengthMessage reports a context-window error. It is not a generic
// terminal error: Step 12 owns it, and a signed-error miss must refuse it.
func ContextLengthMessage(msg string) bool {
	lower := strings.ToLower(msg)
	return strings.Contains(lower, ContextLengthLimitMarker) || strings.Contains(lower, ContextLengthExceededMarker)
}

// Class is one finished SSE event. Finish is a non-empty finish_reason.
// Done is [DONE]. Failed is an error object. ContextLength is a
// context-window error, still Failed, and distinct from any other error.
// CompletionTokens is usage.completion_tokens from the same parse that
// classified the event. A present zero counts as reported. The first data
// line that carries the field wins.
type Class struct {
	Kind             Kind
	Finish           bool
	Done             bool
	Failed           bool
	ContextLength    bool
	CompletionTokens uint64
	CompletionKnown  bool
}

// Fold is the class of an event built one complete line at a time.
// Active means some of those lines were already sent and dropped.
// CarryNewline means the dropped bytes ended on '\n', so the next '\n'
// ends the event. Stop means a terminal line ended the classification.
type Fold struct {
	Class            Class
	SawFinish        bool
	Active           bool
	CarryNewline     bool
	Stop             bool
	CompletionTokens uint64
	CompletionKnown  bool
}

// ChunkClass is the empty-chunk reading of one chunk. Rule1 is an empty
// data event that fits in the spill cap, including when the same chunk
// also has an error. Rule2 is a zero-content [DONE] chunk with no finish
// and no error. Failed is an error object in the chunk.
type ChunkClass struct {
	Rule1  bool
	Rule2  bool
	Failed bool
}

// ClassifyChunk reads the finished events in one chunk.
func ClassifyChunk(body []byte) ChunkClass {
	var content int
	var done, finish, failed, rule1 bool
	for _, ev := range splitEvents(body) {
		c := Scan(ev)
		if c.Kind == Content {
			content++
		}
		if c.Done {
			done = true
		}
		if c.Finish || c.Kind == Finish {
			finish = true
		}
		if c.Failed {
			failed = true
		}
		if c.Kind == Ignore && bytes.Contains(ev, []byte("data:")) && len(ev) <= types.ChatGzipCoalesceMax {
			rule1 = true
		}
	}
	return ChunkClass{
		Rule1:  rule1,
		Rule2:  content == 0 && done && !finish && !failed,
		Failed: failed,
	}
}

// SpanTokens is one pass over the finished events in a signed span.
// Content is the sseContent count. Done and Failed mark a tail: [DONE]
// or an error. CompletionTokens is the engine total when a usage event
// reported one.
type SpanTokens struct {
	Content          uint64
	Done             bool
	Failed           bool
	CompletionKnown  bool
	CompletionTokens uint64
}

// CountTokens classifies each finished event once. A trailing partial
// event is not a token.
func CountTokens(p []byte) SpanTokens {
	var out SpanTokens
	for len(p) > 0 {
		i := bytes.Index(p, []byte("\n\n"))
		if i < 0 {
			return out
		}
		c := Scan(p[:i+2])
		if c.Kind == Content {
			out.Content++
		}
		if c.Done {
			out.Done = true
		}
		if c.Failed {
			out.Failed = true
		}
		if c.CompletionKnown {
			out.CompletionKnown = true
			out.CompletionTokens = c.CompletionTokens
		}
		p = p[i+2:]
	}
	return out
}

// SpanContextLength reports a context-window error in a signed span. Other
// terminal errors are not this phrase.
func SpanContextLength(p []byte) bool {
	for len(p) > 0 {
		i := bytes.Index(p, []byte("\n\n"))
		if i < 0 {
			return false
		}
		if Scan(p[:i+2]).ContextLength {
			return true
		}
		p = p[i+2:]
	}
	return false
}

func splitEvents(p []byte) [][]byte {
	var out [][]byte
	for len(p) > 0 {
		i := bytes.Index(p, []byte("\n\n"))
		if i < 0 {
			return out
		}
		out = append(out, p[:i+2])
		p = p[i+2:]
	}
	return out
}

// Resolved applies the finish-without-content rule once the event has ended.
func (f Fold) Resolved() Class {
	if f.Stop {
		return f.withCompletion(f.Class)
	}
	out := f.Class
	if out.Kind != Content && f.SawFinish {
		out.Kind = Finish
	}
	return f.withCompletion(out)
}

func (f Fold) withCompletion(out Class) Class {
	out.CompletionTokens = f.CompletionTokens
	out.CompletionKnown = f.CompletionKnown
	return out
}

// Scan reads one finished SSE event. A content token is a non-empty
// content, reasoning, or tool-call delta, or a data line that is not JSON.
// [DONE] and an error object are terminal. A finish_reason or usage object
// with no content token is Finish: it joins [DONE] and is not a token.
// JSON with no choices and no usage is protocol. A role-only delta, an
// empty delta, and a comment are ignored.
func Scan(event []byte) Class {
	var f Fold
	for _, line := range strings.Split(string(event), "\n") {
		f = FoldLine(f, line)
	}
	return f.Resolved()
}

// FoldLine updates the class with one SSE line. A later line can still
// change it: content wins over finish. The line itself is not retained.
// usage.completion_tokens is read in this same decode. After a terminal line
// the class stays put, and a later line can still supply the first count.
func FoldLine(f Fold, line string) Fold {
	if f.Stop && f.CompletionKnown {
		return f
	}
	data, ok := strings.CutPrefix(line, "data:")
	if !ok {
		return f
	}
	data = strings.TrimSpace(data)
	if data == "" {
		return f
	}
	if data == "[DONE]" {
		if f.Stop {
			return f
		}
		f.Class.Kind = Terminal
		f.Class.Done = true
		f.Stop = true
		return f
	}
	var chunk struct {
		Error   json.RawMessage `json:"error"`
		Usage   usage           `json:"usage"`
		Choices []struct {
			FinishReason json.RawMessage `json:"finish_reason"`
			Delta        delta           `json:"delta"`
			Message      delta           `json:"message"`
		} `json:"choices"`
	}
	if err := json.Unmarshal([]byte(data), &chunk); err != nil {
		if f.Stop {
			return f
		}
		f.Class.Kind = Content
		return f
	}
	f.noteUsage(chunk.Usage)
	if f.Stop {
		return f
	}
	if len(chunk.Error) > 0 && string(chunk.Error) != "null" {
		f.Class.Kind = Terminal
		f.Class.Failed = true
		f.Class.ContextLength = contextLengthError(chunk.Error)
		f.Stop = true
		return f
	}
	if len(chunk.Choices) == 0 {
		if f.Class.Kind != Content && !f.SawFinish {
			f.Class.Kind = Protocol
		}
		return f
	}
	for _, choice := range chunk.Choices {
		if jsonPresent(choice.FinishReason) {
			f.SawFinish = true
			f.Class.Finish = true
		}
		if choice.Delta.carriesOutput() || choice.Message.carriesOutput() {
			f.Class.Kind = Content
			break
		}
	}
	return f
}

func contextLengthError(raw json.RawMessage) bool {
	var body struct {
		Message string `json:"message"`
	}
	if err := json.Unmarshal(raw, &body); err != nil {
		return false
	}
	return ContextLengthMessage(body.Message)
}

// usage is the usage object from the classify decode. present is a
// non-null usage value. known is a present completion_tokens, including zero.
type usage struct {
	present bool
	tokens  *uint64
	known   bool
}

func (u *usage) UnmarshalJSON(data []byte) error {
	raw := bytes.TrimSpace(data)
	if len(raw) == 0 || bytes.Equal(raw, []byte("null")) {
		return nil
	}
	u.present = true
	if raw[0] != '{' {
		return nil
	}
	var body struct {
		CompletionTokens *uint64 `json:"completion_tokens"`
	}
	if json.Unmarshal(raw, &body) != nil || body.CompletionTokens == nil {
		return nil
	}
	u.tokens = body.CompletionTokens
	u.known = true
	return nil
}

func (f *Fold) noteUsage(u usage) {
	if u.present {
		f.SawFinish = true
	}
	if u.known && !f.CompletionKnown {
		f.CompletionTokens = *u.tokens
		f.CompletionKnown = true
	}
}

func jsonPresent(raw json.RawMessage) bool {
	s := strings.TrimSpace(string(raw))
	return s != "" && s != "null" && s != `""`
}

type delta struct {
	Content          string          `json:"content"`
	Reasoning        string          `json:"reasoning"`
	ReasoningContent string          `json:"reasoning_content"`
	ToolCalls        json.RawMessage `json:"tool_calls"`
}

func (d delta) carriesOutput() bool {
	if d.Content != "" || d.Reasoning != "" || d.ReasoningContent != "" {
		return true
	}
	calls := strings.TrimSpace(string(d.ToolCalls))
	return calls != "" && calls != "null" && calls != "[]"
}
