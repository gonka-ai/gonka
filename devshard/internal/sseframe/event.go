// Package sseframe owns the shared SSE event-boundary predicate used by the
// executor schedule, the gateway live verifier, filters, and dispute evidence.
// All callers must agree: only LF (`\n\n`) or CRLF (`\r\n\r\n`) blank lines
// finish an event. Mixed terminators (`\r\n\n`, `\n\r\n`, …) do not.
package sseframe

import "bytes"

var (
	lfEventEnd   = []byte("\n\n")
	crlfEventEnd = []byte("\r\n\r\n")
)

// IndexEventEnd returns the end index (exclusive) of the first finished SSE
// event in p, or -1 if none. A finished event ends with a blank line that is
// either `\n\n` or `\r\n\r\n`.
func IndexEventEnd(p []byte) int {
	for i := 0; i < len(p); i++ {
		if p[i] != '\n' {
			continue
		}
		if i > 0 && p[i-1] == '\r' {
			if bytes.HasPrefix(p[i-1:], crlfEventEnd) {
				return i - 1 + len(crlfEventEnd)
			}
			continue
		}
		if bytes.HasPrefix(p[i:], lfEventEnd) {
			return i + len(lfEventEnd)
		}
	}
	return -1
}

// EndsWithEvent reports whether p ends on a finished-event blank line.
// `\n\n` counts only when the byte before it is not `\r`. `\r\n\r\n` counts.
// A reader that keeps at most one open event and appends a line at a time
// uses this instead of scanning the event from byte 0 after every line.
func EndsWithEvent(p []byte) bool {
	if bytes.HasSuffix(p, crlfEventEnd) {
		return true
	}
	return bytes.HasSuffix(p, lfEventEnd) && (len(p) == len(lfEventEnd) || p[len(p)-len(lfEventEnd)-1] != '\r')
}
