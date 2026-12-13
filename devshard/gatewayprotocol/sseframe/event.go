// Package sseframe owns the shared SSE event-boundary predicate used by the
// executor schedule, the gateway live verifier, filters, and dispute evidence.
// All callers must agree: only LF (`\n\n`) or CRLF (`\r\n\r\n`) blank lines
// finish an event. Mixed terminators (`\r\n\n`, `\n\r\n`, …) do not.
package sseframe

// IndexEventEnd returns the end index (exclusive) of the first finished SSE
// event in p, or -1 if none. A finished event ends with a blank line that is
// either `\n\n` or `\r\n\r\n`.
func IndexEventEnd(p []byte) int {
	for i := 0; i < len(p); i++ {
		if p[i] != '\n' {
			continue
		}
		if i > 0 && p[i-1] == '\r' {
			if i+2 < len(p) && p[i+1] == '\r' && p[i+2] == '\n' {
				return i + 3
			}
			continue
		}
		if i+1 < len(p) && p[i+1] == '\n' {
			return i + 2
		}
	}
	return -1
}

// EventTerminated reports whether p ends with a finished-event blank line.
func EventTerminated(p []byte) bool {
	n := IndexEventEnd(p)
	return n == len(p) && n > 0
}
