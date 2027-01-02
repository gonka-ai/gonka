package sseframe

import "bytes"

var (
	lfEventEnd   = []byte("\n\n")
	crlfEventEnd = []byte("\r\n\r\n")
)

// See README.md, "What it owns".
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

func EndsWithEvent(p []byte) bool {
	if bytes.HasSuffix(p, crlfEventEnd) {
		return true
	}
	return bytes.HasSuffix(p, lfEventEnd) && (len(p) == len(lfEventEnd) || p[len(p)-len(lfEventEnd)-1] != '\r')
}
