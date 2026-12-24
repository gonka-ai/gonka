package transport

import (
	"testing"

	"common/completionapi"
	"devshard/internal/sseclass"
)

// Test flow:
//  1. Cut the same data lines with sseclass.CutDataPayload and completionapi.CutDataPayload.
//  2. Assert both cuts agree on whether the line is a data line and on the payload bytes.
func TestCutDataPayloadCopiesAgree(t *testing.T) {
	lines := []string{
		`data: {"ok":true}`,
		`data:{"ok":true}`,
		`data:  {"ok":true}`,
		`data: `,
		`data:`,
		`data:[DONE]`,
		`data: [DONE]`,
		`data:  [DONE]`,
		"data:\t[DONE]",
		`event: message`,
		`database: x`,
		``,
	}
	for _, line := range lines {
		bytePayload, byteOK := sseclass.CutDataPayload([]byte(line))
		stringPayload, stringOK := completionapi.CutDataPayload(line)
		if byteOK != stringOK {
			t.Errorf("CutDataPayload(%q) ok sseclass=%v completionapi=%v", line, byteOK, stringOK)
			continue
		}
		if byteOK && string(bytePayload) != stringPayload {
			t.Errorf("CutDataPayload(%q) sseclass=%q completionapi=%q", line, bytePayload, stringPayload)
		}
	}
}
