// Package ssedata holds the shared SSE data-line cut and the exact [DONE] check.
package ssedata

import (
	"bytes"
	"strings"
)

const (
	DataField     = "data:"
	DataPrefix    = "data: "
	EventField    = "event:"
	IDField       = "id:"
	RetryField    = "retry:"
	CommentPrefix = ":"
	DoneMarker    = "[DONE]"
)

// CutDataPayload returns the payload of a data line after data: and one optional leading space.
func CutDataPayload(line string) (string, bool) {
	payload, ok := strings.CutPrefix(line, DataField)
	if !ok {
		return "", false
	}
	if strings.HasPrefix(payload, " ") {
		payload = payload[1:]
	}
	return payload, true
}

// CutDataPayloadBytes returns the payload of a data line after data: and one optional leading space.
func CutDataPayloadBytes(line []byte) ([]byte, bool) {
	payload, ok := bytes.CutPrefix(line, []byte(DataField))
	if !ok {
		return nil, false
	}
	if len(payload) > 0 && payload[0] == ' ' {
		payload = payload[1:]
	}
	return payload, true
}

// IsExactDonePayload reports payload == "[DONE]" with no surrounding trim.
func IsExactDonePayload(payload []byte) bool {
	return bytes.Equal(payload, []byte(DoneMarker))
}

// IsExactDonePayloadString reports payload == "[DONE]" with no surrounding trim.
func IsExactDonePayloadString(payload string) bool {
	return payload == DoneMarker
}

// TrimJSONLeft strips leading JSON whitespace (SP / HT / LF / CR).
func TrimJSONLeft(b []byte) []byte {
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

// TrimJSONSpace strips leading and trailing JSON whitespace (SP / HT / LF / CR).
func TrimJSONSpace(b []byte) []byte {
	b = TrimJSONLeft(b)
	for len(b) > 0 {
		switch b[len(b)-1] {
		case ' ', '\t', '\n', '\r':
			b = b[:len(b)-1]
		default:
			return b
		}
	}
	return b
}

// TrimJSONSpaceString strips leading and trailing JSON whitespace (SP / HT / LF / CR).
func TrimJSONSpaceString(s string) string {
	return string(TrimJSONSpace([]byte(s)))
}
