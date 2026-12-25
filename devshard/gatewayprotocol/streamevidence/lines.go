// Package streamevidence holds which lines of an error stream are evidence and how they serialize into the payload a verifier rehashes. See README.md.
package streamevidence

import (
	"bytes"
	"encoding/json"
	"strings"

	"common/completionapi"
)

// DataLines returns the evidence lines of a read of SSE events: its data lines with a trailing carriage return trimmed, without the devshard receipt and meta envelopes.
func DataLines(events []byte) []string {
	if len(events) == 0 {
		return nil
	}
	var lines []string
	for raw := range bytes.SplitSeq(events, []byte(lineSeparator)) {
		line := strings.TrimRight(string(raw), carriageReturn)
		if _, isData := completionapi.CutDataPayload(line); !isData || isEnvelopeLine(line) {
			continue
		}
		lines = append(lines, line)
	}
	return lines
}

// IsDoneLine reports whether line is the data line that ends a stream.
func IsDoneLine(line string) bool {
	payload, isData := completionapi.CutDataPayload(line)
	return isData && completionapi.IsExactDonePayload(payload)
}

func isEnvelopeLine(line string) bool {
	data, isData := completionapi.CutDataPayload(line)
	if !isData {
		return false
	}
	if !strings.Contains(data, envelopeKeyPrefix) && !strings.Contains(data, `\u`) {
		return false
	}
	var object map[string]json.RawMessage
	if json.Unmarshal([]byte(data), &object) != nil {
		return false
	}
	_, isReceipt := object[receiptKey]
	_, isMeta := object[metaKey]
	return isReceipt || isMeta
}
