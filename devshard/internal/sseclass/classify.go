// Package sseclass is the single SSE → content-token classifier used by the
// executor signer, live gateway verifier / evidence recount, and (where
// applicable) stream parsing. Spec: docs/sse-event-token-classification.md.
//
// All honest nodes must call these helpers so signed c_i and recount never
// diverge.
package sseclass

import (
	"bytes"
	stdjson "encoding/json"
	"strings"

	json "github.com/goccy/go-json"

	"devshard/internal/jsonshape"
)

// Kind is the schedule class of one finished SSE event.
type Kind int

const (
	Ignore Kind = iota
	Content
	Terminal
	Protocol
	// Finish is finish_reason or usage with no content token; joins [DONE].
	Finish
)

// Class is one finished SSE event after all of its data: lines are folded.
type Class struct {
	Kind   Kind
	Finish bool
	Done   bool
	Failed bool
}

// LineFold is the in-progress fold across data: lines of one SSE event.
type LineFold struct {
	Class     Class
	SawFinish bool
	Stop      bool
}

var (
	DataPrefix        = []byte("data: ")
	doneToken         = []byte("[DONE]")
	devshardPrefix    = []byte("devshard_")
	unicodeEscape     = []byte(`\u`)
	jsonNullBytes     = []byte("null")
	jsonEmptyStrBytes = []byte(`""`)
	jsonFalseBytes    = []byte("false")
	receiptField      = "devshard_receipt"
	metaField         = "devshard_meta"
)

// ContentToken reports whether a finished SSE event counts as one content
// token for SignEvery / event_token_counts (c_i = 1).
func ContentToken(event []byte) bool {
	return Classify(event).Kind == Content
}

// Classify reads one finished SSE event (bytes through its blank line).
func Classify(event []byte) Class {
	return FoldBytes(LineFold{}, event).Resolved()
}

// Resolved applies finish-without-content once the event has ended.
func (f LineFold) Resolved() Class {
	if f.Stop {
		return f.Class
	}
	out := f.Class
	if out.Kind == Content {
		return out
	}
	if f.SawFinish {
		out.Kind = Finish
	}
	return out
}

// FoldBytes folds every '\n'-delimited line without copying to a string.
// A trailing '\r' before '\n' (CRLF) is stripped so payloads match
// handleSSELine's TrimRight(..., "\r\n") and exact [DONE] stays Terminal.
func FoldBytes(f LineFold, data []byte) LineFold {
	for len(data) > 0 {
		var line []byte
		if idx := bytes.IndexByte(data, '\n'); idx >= 0 {
			line = data[:idx]
			data = data[idx+1:]
		} else {
			line = data
			data = nil
		}
		if len(line) > 0 && line[len(line)-1] == '\r' {
			line = line[:len(line)-1]
		}
		f = FoldLine(f, line)
	}
	return f
}

type chunk struct {
	Object  json.RawMessage `json:"object"`
	Error   json.RawMessage `json:"error"`
	Usage   json.RawMessage `json:"usage"`
	Choices []struct {
		FinishReason json.RawMessage `json:"finish_reason"`
		Delta        delta           `json:"delta"`
		Message      delta           `json:"message"`
	} `json:"choices"`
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
	return JSONArrayHasElements(d.ToolCalls)
}

// FoldLine updates the class with one SSE line (terminator already stripped).
// Content wins over a later [DONE] or error in the same event. [DONE]/error do
// not stop scanning remaining data: lines for content.
func FoldLine(f LineFold, line []byte) LineFold {
	if len(line) > 0 && line[len(line)-1] == '\r' {
		line = line[:len(line)-1]
	}
	data, ok := bytes.CutPrefix(line, DataPrefix)
	if !ok {
		return f
	}
	if len(data) == 0 {
		return f
	}
	// Exact [DONE] only — no TrimSpace (align with handleSSELine / hasher).
	if IsExactDonePayload(data) {
		f.Class.Done = true
		if f.Class.Kind != Content {
			f.Class.Kind = Terminal
		}
		return f
	}
	if IsProtocolEnvelope(data) {
		if f.Class.Kind != Content && !f.SawFinish {
			f.Class.Kind = Protocol
		}
		return f
	}
	// A payload that is not a decodable JSON object does not change the class.
	// Junk, top-level null/NaN/Infinity, and a broken object are c_i = 0.
	ch, decoded := decodeChunk(data)
	if !decoded {
		return f
	}
	if isErrorFieldPresent(ch.Error) || objectIsError(ch.Object) {
		f.Class.Failed = true
		if f.Class.Kind != Content {
			f.Class.Kind = Terminal
		}
		return f
	}
	if jsonPresent(ch.Usage) {
		f.SawFinish = true
	}
	if len(ch.Choices) == 0 {
		if f.Class.Kind != Content && !f.SawFinish {
			f.Class.Kind = Protocol
		}
		return f
	}
	for i := range ch.Choices {
		choice := &ch.Choices[i]
		if jsonPresent(choice.FinishReason) {
			f.SawFinish = true
			f.Class.Finish = true
		}
		if f.Class.Kind != Content && (choice.Delta.carriesOutput() || choice.Message.carriesOutput()) {
			f.Class.Kind = Content
		}
	}
	return f
}

// PayloadIsError reports a decodable JSON object whose error value counts, or whose object equals "error" in any case. A protocol envelope is not an error.
func PayloadIsError(payload []byte) bool {
	if IsProtocolEnvelope(payload) {
		return false
	}
	ch, decoded := decodeChunk(payload)
	return decoded && (isErrorFieldPresent(ch.Error) || objectIsError(ch.Object))
}

// ErrorValuePresent reports a JSON error value other than absent, null, "", or false.
func ErrorValuePresent(raw []byte) bool {
	return isErrorFieldPresent(raw)
}

func decodeChunk(payload []byte) (chunk, bool) {
	if !OpensAsJSONObject(payload) {
		return chunk{}, false
	}
	payload = TrimJSONSpace(payload)
	if !stdjson.Valid(payload) {
		normalized, replaced := ReplaceNonFiniteNumbers(payload)
		if !replaced || !stdjson.Valid(normalized) {
			return chunk{}, false
		}
		payload = normalized
	}
	var ch chunk
	if err := json.Unmarshal(payload, &ch); err != nil {
		return chunk{}, false
	}
	return ch, true
}

// IsExactDonePayload reports data: payload == "[DONE]" with no surrounding trim.
func IsExactDonePayload(data []byte) bool {
	return bytes.Equal(data, doneToken)
}

// OpensAsJSONObject reports a payload whose first byte after JSON whitespace is '{'.
func OpensAsJSONObject(payload []byte) bool {
	payload = TrimJSONSpace(payload)
	return len(payload) > 0 && payload[0] == '{'
}

// TrimJSONSpace strips only JSON insignificant whitespace (SP / HT / LF / CR).
// It does not strip form-feed or other Unicode spaces (unlike bytes.TrimSpace).
func TrimJSONSpace(b []byte) []byte {
	for len(b) > 0 {
		switch b[0] {
		case ' ', '\t', '\n', '\r':
			b = b[1:]
		default:
			return b
		}
	}
	return b
}

// IsProtocolEnvelope reports a JSON object with top-level devshard_receipt or
// devshard_meta (literal or \u-escaped key).
func IsProtocolEnvelope(raw []byte) bool {
	raw = TrimJSONSpace(raw)
	if !bytes.Contains(raw, devshardPrefix) && !bytes.Contains(raw, unicodeEscape) {
		return false
	}
	if !json.Valid(raw) {
		return false
	}
	var protocol bool
	jsonshape.Object(raw, func(key, _ []byte) bool {
		if jsonshape.KeyEqual(key, receiptField) || jsonshape.KeyEqual(key, metaField) {
			protocol = true
			return false
		}
		return true
	})
	return protocol
}

func jsonPresent(raw json.RawMessage) bool {
	b := bytes.TrimSpace(raw)
	return len(b) > 0 && !bytes.Equal(b, jsonNullBytes) && !bytes.Equal(b, jsonEmptyStrBytes)
}

func isErrorFieldPresent(raw json.RawMessage) bool {
	b := bytes.TrimSpace(raw)
	return len(b) > 0 && !bytes.Equal(b, jsonNullBytes) && !bytes.Equal(b, jsonEmptyStrBytes) && !bytes.Equal(b, jsonFalseBytes)
}

func objectIsError(raw json.RawMessage) bool {
	var s string
	if json.Unmarshal(bytes.TrimSpace(raw), &s) != nil {
		return false
	}
	return strings.EqualFold(s, "error")
}

// JSONArrayHasElements reports a tool_calls (or similar) array that carries at
// least one real call: a non-null JSON object with at least one field.
// [] / [null] / [{}] are not content (c_i = 0).
func JSONArrayHasElements(raw json.RawMessage) bool {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) < 2 || trimmed[0] != '[' || trimmed[len(trimmed)-1] != ']' {
		return false
	}
	var elems []json.RawMessage
	if err := json.Unmarshal(trimmed, &elems); err != nil {
		return false
	}
	for _, el := range elems {
		el = bytes.TrimSpace(el)
		if len(el) < 2 || el[0] != '{' || el[len(el)-1] != '}' {
			continue
		}
		if len(bytes.TrimSpace(el[1:len(el)-1])) > 0 {
			return true
		}
	}
	return false
}

var nonFiniteJSONLiterals = [][]byte{[]byte("-Infinity"), []byte("Infinity"), []byte("NaN")}

// ReplaceNonFiniteNumbers rewrites NaN, Infinity, and -Infinity outside strings to null.
func ReplaceNonFiniteNumbers(body []byte) ([]byte, bool) {
	carries := false
	for _, literal := range nonFiniteJSONLiterals {
		if bytes.Contains(body, literal) {
			carries = true
			break
		}
	}
	if !carries {
		return nil, false
	}
	out := make([]byte, 0, len(body))
	replaced := false
	for i := 0; i < len(body); {
		if body[i] == '"' {
			end := i + 1 + jsonStringLiteralEnd(body[i+1:])
			out = append(out, body[i:end]...)
			i = end
			continue
		}
		if n := matchNonFiniteJSONLiteral(body[i:]); n > 0 {
			out = append(out, "null"...)
			i += n
			replaced = true
			continue
		}
		out = append(out, body[i])
		i++
	}
	if !replaced {
		return nil, false
	}
	return out, true
}

func matchNonFiniteJSONLiteral(tail []byte) int {
	for _, literal := range nonFiniteJSONLiterals {
		if bytes.HasPrefix(tail, literal) {
			return len(literal)
		}
	}
	return 0
}

func jsonStringLiteralEnd(body []byte) int {
	for offset := 0; offset < len(body); {
		quote := bytes.IndexByte(body[offset:], '"')
		if quote < 0 {
			return len(body)
		}
		closing := offset + quote
		backslashes := 0
		for closing-backslashes > offset && body[closing-backslashes-1] == '\\' {
			backslashes++
		}
		if backslashes%2 == 0 {
			return closing + 1
		}
		offset = closing + 1
	}
	return len(body)
}
