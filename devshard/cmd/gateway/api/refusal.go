package api

import (
	"context"
	"errors"
	"net/http"
	"time"

	"devshard/cmd/gateway/filters"
	"devshard/cmd/gateway/journal"
	"devshard/cmd/gateway/limits"
)

type refusalWriter struct {
	server        *Server
	requestID     string
	caller        string
	model         string
	shape         filters.Shape
	normalizeTime time.Duration
	cost          limits.TokenCost
}

func (s *Server) refusalWriterFor(requestID string, identity credentials) refusalWriter {
	return refusalWriter{server: s, requestID: requestID, caller: identity.caller()}
}

func (refuser refusalWriter) forModel(model string) refusalWriter {
	refuser.model = model
	return refuser
}

func (refuser refusalWriter) withShape(shape filters.Shape) refusalWriter {
	refuser.shape = shape
	return refuser
}

func (refuser refusalWriter) normalizedIn(took time.Duration) refusalWriter {
	refuser.normalizeTime = took
	return refuser
}

func (refuser refusalWriter) withCost(cost limits.TokenCost) refusalWriter {
	refuser.cost = cost
	return refuser
}

func (refuser refusalWriter) write(w http.ResponseWriter, err error) {
	refuser.logRefused(err, statusForError(err))
	refuser.server.writeErrorFor(w, err)
}

func (refuser refusalWriter) atLimiter(w http.ResponseWriter, err error) {
	status := statusForError(err)
	if label, limited := limiterRefusal(err); limited {
		refuser.server.recordLimiterRefusal(refuser.model, label)
		refuser.logThrottled(label, status)
	} else {
		refuser.logRefused(err, status)
	}
	refuser.server.writeErrorForModel(w, err, refuser.model)
}

func (refuser refusalWriter) line(status int) journal.RequestLine {
	return journal.RequestLine{
		RequestID: refuser.requestID, Model: refuser.model, APIKeyID: refuser.caller, Shape: refuser.shape, NormalizeTime: refuser.normalizeTime, Status: status,
	}
}

func (refuser refusalWriter) logThrottled(label string, status int) {
	line := refuser.line(status)
	line.LimiterReason = label
	line.InputTokens, line.OutputTokens = refuser.cost.Input, refuser.cost.Output
	refuser.server.events.RequestThrottled(line)
}

func (refuser refusalWriter) logRefused(err error, status int) {
	line := refuser.line(status)
	var unread *BodyReadError
	switch {
	case errors.As(err, &unread):
		line.BodyErr = unread.Cause
		refuser.server.events.RequestBodyUnread(line)
	case errors.Is(err, context.Canceled):
		return
	default:
		line.RefusalReason = refusalReason(err)
		refuser.server.events.RequestRefused(line)
	}
}

func refusalReason(err error) string {
	var denied *AccessDeniedError
	var unsupported *UnsupportedModelError
	var tooLong *ContextLengthError
	var blocked *BlockedError
	var oversized *http.MaxBytesError
	var rejected *filters.RejectError
	switch {
	case errors.As(err, &denied):
		return refusalAccessDenied
	case errors.Is(err, ErrCallerBodyShareFull):
		return refusalBodyShareFull
	case errors.Is(err, ErrRequestBodiesFull):
		return refusalBodyBudgetFull
	case errors.Is(err, ErrCallerMediaShareFull):
		return refusalMediaShareFull
	case errors.Is(err, ErrMediaBodiesFull):
		return refusalMediaBudgetFull
	case errors.Is(err, ErrNormalizationsFull):
		return refusalNormalizationsFull
	case errors.As(err, &oversized):
		return refusalBodyTooLarge
	case errors.As(err, &rejected) && rejected.Status == http.StatusRequestEntityTooLarge:
		return refusalBodyTooLarge
	case errors.As(err, &rejected):
		return refusalFilterRejected
	case errors.As(err, &tooLong):
		return refusalContextLength
	case errors.As(err, &unsupported):
		return refusalUnsupportedModel
	case modelUnavailable(err):
		return refusalModelUnavailable
	case errors.As(err, &blocked):
		return refusalChainBlocked
	case chainUnreadable(err):
		return refusalChainStale
	case videoHostsFull(err):
		return refusalVideoHostsFull
	}
	return refusalOther
}
