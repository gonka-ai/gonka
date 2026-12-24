package mockopenai

import (
	"encoding/json"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"devshard/observability"

	"github.com/labstack/echo/v4"
)

// Fault journal kinds and replay fault settings shared with the load-test evidence reader.
const (
	FaultLogMessage         = "mock ML attribution fault"
	FaultKindClient         = "client"
	FaultKindReplay         = "replay"
	FaultKindEmptyExecution = "empty_execution"
	ReplayFaultDisabled     = ""
	ReplayFaultDelay        = "delay"
	ReplayFaultDisconnect   = "disconnect"
	ReplayFaultHTTP503      = "http_503"
	NoClientFaultStatus     = 0
	ClientErrorsEnabledEnv  = "DEVSHARD_MOCK_OPENAI_CLIENT_ERRORS_ENABLED"
)

const (
	replayDelay         = 2 * time.Second
	gatewayProbePrompt  = "."
	userRole            = "user"
	badRequestMarker    = "[client-error:400]"
	unprocessableMarker = "[client-error:422]"
	loadRequestPrefix   = " [load-request:"
	loadRequestSuffix   = "]"
	validationIDPrefix  = "validate-"
)

// FaultRecord describes the injected outcome at the mock; GatewayProbe marks the gateway's own "." prompt used to warm up an escrow or fill a skipped nonce.
type FaultRecord struct {
	Message      string    `json:"msg"`
	At           time.Time `json:"time"`
	StartedAt    time.Time `json:"started_at"`
	Request      string    `json:"load_request"`
	Upstream     string    `json:"request_id,omitempty"`
	Seed         *int      `json:"seed"`
	Kind         string    `json:"kind"`
	Mode         string    `json:"mode,omitempty"`
	Status       int       `json:"status,omitempty"`
	Error        string    `json:"error,omitempty"`
	GatewayProbe bool      `json:"gateway_probe,omitempty"`
}

// ValidReplayFault reports whether the mode is a supported replay fault setting.
func ValidReplayFault(mode string) bool {
	switch mode {
	case ReplayFaultDisabled, ReplayFaultDelay, ReplayFaultDisconnect, ReplayFaultHTTP503:
		return true
	default:
		return false
	}
}

func (s *Server) attributionFault(c echo.Context, request ChatRequest, body []byte) (bool, error) {
	s.mu.RLock()
	faults := s.fault
	if !faults.ClientErrors && faults.ReplayFault == ReplayFaultDisabled && !faults.EmptyExecutionStream {
		s.mu.RUnlock()
		return false, nil
	}
	startedAt := time.Now().UTC()
	s.mu.RUnlock()

	replay := isValidationReplay(body)
	status := NoClientFaultStatus
	if !replay && faults.ClientErrors {
		status = ClientFaultStatus(request.Messages)
	}
	upstream := c.Request().Header.Get(observability.RequestIDHeader)
	// A stale sentinel replay has neither enforced tokens nor a validation request ID, so require a nonempty execution ID.
	emptyExecution := faults.EmptyExecutionStream && request.Stream && !replay && upstream != "" && !IsValidationRequestID(upstream, request.Seed)
	if status == NoClientFaultStatus && (!replay || faults.ReplayFault == ReplayFaultDisabled) && !emptyExecution {
		return false, nil
	}
	record := FaultRecord{
		Message: FaultLogMessage, StartedAt: startedAt,
		Request: loadRequestID(request.Messages), Seed: request.Seed,
		Upstream:     upstream,
		GatewayProbe: len(request.Messages) == 1 && request.Messages[0].Role == userRole && request.Messages[0].Content == gatewayProbePrompt,
	}
	switch {
	case status != NoClientFaultStatus:
		record.Kind = FaultKindClient
		s.stats.clientFaults.Add(1)
	case emptyExecution:
		record.Kind = FaultKindEmptyExecution
		s.stats.emptyExecutionFaults.Add(1)
	default:
		record.Kind, record.Mode = FaultKindReplay, faults.ReplayFault
		s.stats.replayFaults.Add(1)
	}
	defer record.write()

	ctx := c.Request().Context()
	if err := ctx.Err(); err != nil {
		record.Error = err.Error()
		s.recordFailure(ctx)
		return true, err
	}
	var responseError error
	switch record.Kind {
	case FaultKindClient:
		record.Status = status
		responseError = c.JSON(status, OpenAIErrorBody(status, "invalid test prompt"))
	case FaultKindEmptyExecution:
		faults.EmptyStream = true
		record.Status = http.StatusOK
		responseError = s.streamCompletion(c, request, "", body, faults, nil)
	case FaultKindReplay:
		switch faults.ReplayFault {
		case ReplayFaultDelay:
			responseError = waitForLatency(ctx, replayDelay)
			if responseError == nil {
				responseError = ctx.Err()
			}
			if responseError == nil {
				record.Status = http.StatusGatewayTimeout
				responseError = c.JSON(record.Status, OpenAIErrorBody(record.Status, "validation node timed out"))
			}
		case ReplayFaultDisconnect:
			s.stats.failedResponses.Add(1)
			panic(http.ErrAbortHandler)
		case ReplayFaultHTTP503:
			record.Status = http.StatusServiceUnavailable
			responseError = c.JSON(record.Status, OpenAIErrorBody(record.Status, "validation node unavailable"))
		default:
			responseError = echo.NewHTTPError(http.StatusInternalServerError, "unknown replay_fault")
		}
	}
	if responseError == nil {
		responseError = ctx.Err()
	}
	if responseError != nil {
		record.Error = responseError.Error()
		s.recordFailure(ctx)
	} else {
		s.stats.failedResponses.Add(1)
	}
	return true, responseError
}

func (record *FaultRecord) write() {
	record.At = time.Now().UTC()
	_ = json.NewEncoder(os.Stdout).Encode(record)
}

// ClientFaultStatus reports the HTTP refusal selected by a tagged user prompt, or NoClientFaultStatus.
func ClientFaultStatus(messages []ChatMessage) int {
	for _, message := range messages {
		if message.Role != userRole {
			continue
		}
		switch {
		case strings.Contains(message.Content, badRequestMarker):
			return http.StatusBadRequest
		case strings.Contains(message.Content, unprocessableMarker):
			return http.StatusUnprocessableEntity
		}
	}
	return NoClientFaultStatus
}

// LoadRequestMarker encodes the suffix attached to the last message by the load generator.
func LoadRequestMarker(requestID string) string {
	return loadRequestPrefix + requestID + loadRequestSuffix
}

// IsValidationRequestID reports whether the host supplied the hot-path validation request ID for this seed.
func IsValidationRequestID(upstream string, seed *int) bool {
	return seed != nil && upstream == validationIDPrefix+strconv.Itoa(*seed)
}

func loadRequestID(messages []ChatMessage) string {
	if len(messages) == 0 {
		return ""
	}
	last := messages[len(messages)-1].Content
	index := strings.LastIndex(last, loadRequestPrefix)
	if index < 0 {
		return ""
	}
	requestID, found := strings.CutSuffix(last[index+len(loadRequestPrefix):], loadRequestSuffix)
	if !found || strings.ContainsAny(requestID, "[]") {
		return ""
	}
	return requestID
}
