package api

import (
	"context"
	"errors"
	"net/http"
	"time"

	"devshard/cmd/gateway/filters"
	"devshard/cmd/gateway/journal"
)

type refusalWriter struct {
	server        *Server
	request       *http.Request
	requestID     string
	caller        string
	model         string
	shape         filters.Shape
	normalizeTime time.Duration
}

func (s *Server) refusalWriterFor(r *http.Request, requestID string, identity credentials) refusalWriter {
	return refusalWriter{server: s, request: r, requestID: requestID, caller: identity.caller()}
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

func (refuser refusalWriter) write(w http.ResponseWriter, err error) {
	refuser.logRefused(err, statusForError(err))
	refuser.server.writeErrorFor(w, err)
}

func (refuser refusalWriter) atLimiter(w http.ResponseWriter, err error) {
	clientGone := errors.Is(err, context.Canceled)
	if clientGone && errors.Is(context.Cause(refuser.request.Context()), errGatewayStopping) {
		refuser.server.writeErrorForModel(w, err, refuser.model)
		return
	}
	status := statusForError(err)
	if clientGone {
		status = statusClientClosedRequest
	}
	if label, limited := limiterRefusal(err); limited {
		if refuser.server.rejections != nil {
			refuser.server.rejections.Rejected(refuser.model, label)
		}
		refuser.logThrottled(label, status)
	} else {
		refuser.logRefused(err, status)
	}
	if clientGone {
		writeError(w, status, "client closed the request")
		return
	}
	refuser.server.writeErrorForModel(w, err, refuser.model)
}

func (refuser refusalWriter) line(status int) journal.RequestLine {
	return journal.RequestLine{
		RequestID: refuser.requestID, TraceID: traceIDOf(refuser.request.Context()), Model: refuser.model, APIKeyID: refuser.caller, Shape: refuser.shape, NormalizeTime: refuser.normalizeTime, Status: status,
	}
}

func (refuser refusalWriter) logThrottled(label string, status int) {
	line := refuser.line(status)
	line.LimiterReason = label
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
	}
	return refusalOther
}
