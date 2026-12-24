package completionapi

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
)

// ErrorDetails is the OpenAI-style top-level error extracted from a stored
// response payload. Fields are empty when no such object is present.
type ErrorDetails struct {
	Type    string
	Code    string
	Message string
}

// IsTerminalErrorResponse reports whether a stored response payload is not a
// usable completion — an error envelope and/or malformed `data:` JSON.
//
// This is the consensus rule for MsgErrorMiss. Every host must compile against
// this one implementation. There is no independent backstop: verifiers run the
// same predicate over the same hash-pinned bytes as the gateway, so a
// misclassification is agreed, not caught.
//
// The host fully controls the payload. A signed Finish over an error envelope
// is the proof, including when content tokens precede the error. Unparseable
// extra `data:` JSON is also a miss (the junk is the proof), not a veto.
//
// Accept when the payload is a streamed `{"events":[...]}` body and either:
//   - some event carries a top-level error object (the {"error":{code,message,type}}
//     shape, matching the gateway's sseChunkErrorPayload), regardless of prior
//     content or usage.completion_tokens; or
//   - some `data:` line is not valid JSON.
//
// Lines are taken from the serialized envelope so a junk `data:` event cannot
// veto the miss by making NewCompletionResponseFromLines fail closed.
func IsTerminalErrorResponse(responsePayload []byte) (details ErrorDetails, ok bool) {
	if len(responsePayload) == 0 {
		return ErrorDetails{}, false
	}
	var serialized SerializedStreamedResponse
	if err := json.Unmarshal(responsePayload, &serialized); err != nil || len(serialized.Events) == 0 {
		return ErrorDetails{}, false
	}
	details, hasError := terminalErrorFromLines(serialized.Events)
	if hasError {
		return details, true
	}
	if streamedLinesHaveUnparseableData(serialized.Events) {
		return ErrorDetails{}, true
	}
	return ErrorDetails{}, false
}

// IsRequestRefusal reports a stored response that is only a 400 or 422 error: the request was refused and nothing was generated.
// Executor and validators read it from the same stored bytes.
func IsRequestRefusal(responsePayload []byte) bool {
	_, _, isRefusal := parseRefusal(responsePayload)
	return isRefusal
}

// StreamedRefusal returns the error object of a refusal stored as a stream. ok is false for every other payload, a plain refusal included.
func StreamedRefusal(responsePayload []byte) (plain []byte, ok bool) {
	plain, isStream, isRefusal := parseRefusal(responsePayload)
	if !isStream || !isRefusal {
		return nil, false
	}
	return plain, true
}

// parseRefusal returns the first error object of a stored refusal.
func parseRefusal(responsePayload []byte) (refusal []byte, isStream, isRefusal bool) {
	// Quotes inside a stored stream are escaped, so only the opening one is matched.
	if !bytes.Contains(responsePayload, []byte(`"error`)) {
		return nil, false, false
	}
	var stored SerializedStreamedResponse
	if err := json.Unmarshal(responsePayload, &stored); err != nil {
		return nil, false, false
	}
	isStream = stored.Events != nil
	payloads := [][]byte{responsePayload}
	if isStream {
		payloads = make([][]byte, 0, len(stored.Events))
		for _, line := range stored.Events {
			if payload, ok := sseDataJSON(line); ok {
				payloads = append(payloads, payload)
			}
		}
	}
	for _, payload := range payloads {
		var answer struct {
			Error *struct {
				Code json.Number `json:"code"`
			} `json:"error"`
			Choices []json.RawMessage `json:"choices"`
		}
		if err := json.Unmarshal(payload, &answer); err != nil || len(answer.Choices) > 0 {
			return nil, isStream, false
		}
		if answer.Error == nil {
			continue
		}
		if code, err := answer.Error.Code.Int64(); err != nil || !IsRefusalStatus(int(code)) {
			return nil, isStream, false
		}
		if refusal == nil {
			refusal = payload
		}
	}
	return refusal, isStream, refusal != nil
}

// IsRefusalStatus reports the statuses that blame the request, and neither the node nor its load.
func IsRefusalStatus(statusCode int) bool {
	return statusCode == http.StatusBadRequest || statusCode == http.StatusUnprocessableEntity
}

// IsErrorAnswer reports a stored response, streamed or plain JSON, that carries a top-level error object.
func IsErrorAnswer(responsePayload []byte) bool {
	var stored SerializedStreamedResponse
	if err := json.Unmarshal(responsePayload, &stored); err != nil {
		return false
	}
	lines := stored.Events
	if lines == nil {
		lines = []string{"data: " + string(responsePayload)}
	}
	_, isError := terminalErrorFromLines(lines)
	return isError
}

func terminalErrorFromLines(lines []string) (ErrorDetails, bool) {
	for _, line := range lines {
		payload, ok := sseDataJSON(line)
		if !ok {
			continue
		}
		var evt struct {
			Error *struct {
				Type    string `json:"type"`
				Code    any    `json:"code"`
				Message string `json:"message"`
			} `json:"error"`
			Object  string `json:"object"`
			Type    string `json:"type"`
			Code    any    `json:"code"`
			Message string `json:"message"`
		}
		if err := json.Unmarshal(payload, &evt); err != nil {
			continue
		}
		if evt.Error != nil {
			return ErrorDetails{
				Type:    evt.Error.Type,
				Code:    stringifyErrorCode(evt.Error.Code),
				Message: evt.Error.Message,
			}, true
		}
		if evt.Object == "error" && evt.Message != "" {
			return ErrorDetails{
				Type:    evt.Type,
				Code:    stringifyErrorCode(evt.Code),
				Message: evt.Message,
			}, true
		}
	}
	return ErrorDetails{}, false
}

func stringifyErrorCode(code any) string {
	if code == nil {
		return ""
	}
	return fmt.Sprint(code)
}

func sseDataJSON(line string) ([]byte, bool) {
	trimmed := strings.TrimSpace(line)
	if !strings.HasPrefix(trimmed, "data:") {
		return nil, false
	}
	payload := strings.TrimSpace(strings.TrimPrefix(trimmed, "data:"))
	if payload == "" || payload == "[DONE]" {
		return nil, false
	}
	return []byte(payload), true
}

func streamedLinesHaveUnparseableData(lines []string) bool {
	for _, line := range lines {
		payload, ok := sseDataJSON(line)
		if !ok {
			continue
		}
		if !json.Valid(payload) {
			return true
		}
	}
	return false
}
