package filters

import (
	"bytes"

	"devshard/gatewayprotocol/sseframe"
)

// eachSSELine visits every "data: " line's trimmed payload, terminator included, stopping when visit says so.
// The space after data: is required (H4), matching live handleSSELine.
func eachSSELine(events []byte, visit func(payload []byte) bool) {
	for rest := events; len(rest) > 0; {
		var line []byte
		line, rest, _ = bytes.Cut(rest, sseLineSeparator)
		data, isData := bytes.CutPrefix(bytes.TrimRight(line, "\r"), sseDataPrefix)
		if !isData {
			continue
		}
		if visit(bytes.TrimSpace(data)) {
			return
		}
	}
}

// EachSSEDataPayload visits every "data:" payload, skipping empty lines and [DONE].
func EachSSEDataPayload(events []byte, visit func(payload []byte) bool) {
	eachSSELine(events, func(payload []byte) bool {
		if len(payload) == 0 || bytes.Equal(payload, sseDoneMarker) {
			return false
		}
		return visit(payload)
	})
}

// DropUpstreamErrorEvents removes every event whose joined payload carries an upstream error and reports the first one it removed.
func DropUpstreamErrorEvents(events []byte) (kept []byte, first UpstreamError, dropped bool) {
	kept, consumed := events, 0
	forEachSSEEvent(events, func(event []byte) bool {
		failure, carried := eventFailure(event)
		switch {
		case carried && !dropped:
			kept, first, dropped = append([]byte(nil), events[:consumed]...), failure, true
		case !carried && dropped:
			kept = append(kept, event...)
		}
		consumed += len(event)
		return false
	})
	return kept, first, dropped
}

func eventFailure(event []byte) (UpstreamError, bool) {
	_, payload, held := eventPayload(event)
	if !held {
		return UpstreamError{}, false
	}
	return DecodeUpstreamError(bytes.TrimSpace(payload))
}

// SSEEventTerminated reports whether these bytes end an event, so a caller does not glue the next one on.
func SSEEventTerminated(events []byte) bool {
	return sseframe.EventTerminated(events)
}

// TrimSSEDone drops every [DONE] event so the gateway writes its own. See ../api/README.md, "Streaming the reply".
func TrimSSEDone(events []byte) []byte {
	if !HasSSEDone(events) {
		return events
	}
	var kept []byte
	forEachSSEEvent(events, func(event []byte) bool {
		if !HasSSEDone(event) {
			kept = append(kept, event...)
		}
		return false
	})
	return bytes.TrimRight(kept, jsonWhitespace)
}

// HasSSEDone is line-anchored, so a "[DONE]" inside a content delta is not read as the terminator.
func HasSSEDone(events []byte) bool {
	terminated := false
	eachSSELine(events, func(payload []byte) bool {
		terminated = bytes.Equal(payload, sseDoneMarker)
		return terminated
	})
	return terminated
}

// looksLikeSSE reports a buffer that is framed as SSE (including a missing-space
// data: line) so assembleSSEBody does not treat it as a raw JSON body (H4).
func looksLikeSSE(body []byte) bool {
	trimmed := bytes.TrimSpace(body)
	return bytes.HasPrefix(trimmed, []byte("data:")) ||
		bytes.HasPrefix(trimmed, []byte("event:")) ||
		bytes.HasPrefix(trimmed, []byte("id:")) ||
		bytes.HasPrefix(trimmed, []byte("retry:")) ||
		bytes.HasPrefix(trimmed, []byte(":"))
}

// eventPayload joins the event's data lines as a client does, handing back a single-line event as a slice of it rather than a copy.
func eventPayload(event []byte) (dataLines int, payload []byte, held bool) {
	var joined []byte
	for offset := 0; offset < len(event); {
		line, lineEnd := event[offset:], len(event)
		if breakAt := bytes.IndexByte(line, '\n'); breakAt >= 0 {
			line, lineEnd = line[:breakAt], offset+breakAt+1
		}
		offset = lineEnd
		data, isData := bytes.CutPrefix(bytes.TrimRight(line, "\r"), sseDataPrefix)
		if !isData {
			continue
		}
		data = bytes.TrimLeft(data, " \t")
		dataLines++
		if dataLines == 1 {
			payload = data
			continue
		}
		if joined == nil {
			joined = append(make([]byte, 0, len(payload)+len(data)+1), payload...)
		}
		if len(joined) > 0 {
			joined = append(joined, '\n')
		}
		joined = append(joined, data...)
		payload = joined
	}
	return dataLines, payload, dataLines > 0
}

// rebuildEvent replaces the data lines and keeps every other one: a client reads event, id and retry from them.
func rebuildEvent(event, payload []byte) []byte {
	rewritten := make([]byte, 0, len(event)+len(payload))
	emitted := false
	for offset := 0; offset < len(event); {
		line, lineEnd := event[offset:], len(event)
		if breakAt := bytes.IndexByte(line, '\n'); breakAt >= 0 {
			line, lineEnd = line[:breakAt], offset+breakAt+1
		}
		if _, isData := bytes.CutPrefix(bytes.TrimRight(line, "\r"), sseDataPrefix); !isData {
			rewritten = append(rewritten, event[offset:lineEnd]...)
			offset = lineEnd
			continue
		}
		if !emitted {
			segments := 0
			for segment := range bytes.SplitSeq(payload, sseLineSeparator) {
				if segments > 0 {
					rewritten = append(rewritten, '\n')
				}
				segments++
				rewritten = append(rewritten, sseDataPrefix...)
				rewritten = append(rewritten, segment...)
			}
			rewritten = append(rewritten, event[offset+len(line):lineEnd]...)
			emitted = true
		}
		offset = lineEnd
	}
	return rewritten
}

// ForEachSSEEvent visits each complete event and then whatever trailing bytes carried no terminator.
func ForEachSSEEvent(stream []byte, visit func(event []byte) bool) {
	forEachSSEEvent(stream, visit)
}

// forEachSSEEvent visits each complete event and then whatever trailing bytes carried no terminator.
func forEachSSEEvent(stream []byte, visit func(event []byte) bool) {
	for rest := stream; len(rest) > 0; {
		offset := indexEventEnd(rest)
		if offset < 0 {
			visit(rest)
			return
		}
		if visit(rest[:offset]) {
			return
		}
		rest = rest[offset:]
	}
}

// indexEventEnd returns the offset past the first finished-event blank line, or -1.
// Shared with transport attestation via gatewayprotocol/sseframe (strict `\n\n` / `\r\n\r\n` only).
func indexEventEnd(buf []byte) int {
	return sseframe.IndexEventEnd(buf)
}
