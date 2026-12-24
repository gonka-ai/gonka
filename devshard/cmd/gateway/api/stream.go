package api

import (
	"bytes"
	"cmp"
	"errors"
	"fmt"
	"net/http"
	"sync"

	json "github.com/goccy/go-json"

	"devshard/cmd/gateway/engine"
	"devshard/cmd/gateway/filters"
)

// See README.md, "Streaming the reply".
const (
	maxBufferedResponseBytes = filters.MaxStreamCarryBytes
)

var sseEventSeparator = []byte("\n\n")

type clientStream struct {
	// An attempt goroutine can still write after the handler returned, when Go invalidates the writer.
	mu     sync.Mutex
	closed bool

	writer            http.ResponseWriter
	controller        *http.ResponseController
	requestID         string
	streaming         bool
	logprobs          filters.LogprobIntent
	rewriter          *filters.StreamRewriter
	folder            *filters.BodyFolder
	escrows           EscrowRegistry
	bindReply         func([]byte)
	budget            *BufferBudget
	charged           int64
	overBudget        bool
	written           int64
	started           bool
	terminated        bool
	terminatorSent    bool
	pendingEvent      bool
	replayRefusedBy   error
	answeredHostError *engine.HostApplicationError

	log        *streamLog
	rewriteErr error
}

func newClientStream(w http.ResponseWriter, requestID string, streaming, usage bool, logprobs filters.LogprobIntent, promptTokens uint64, budget *BufferBudget) *clientStream {
	stream := &clientStream{
		writer:     w,
		controller: http.NewResponseController(w),
		requestID:  requestID,
		streaming:  streaming,
		logprobs:   logprobs,
		budget:     budget,
	}
	if streaming {
		stream.rewriter = filters.NewStreamRewriter(logprobs, usage, promptTokens)
	} else {
		stream.folder = filters.NewBodyFolder(logprobs, promptTokens)
	}
	return stream
}

func (s *Server) newRaceStream(w http.ResponseWriter, requestID string, normalized filters.Result, prompt promptCount, log *streamLog) *clientStream {
	client := newClientStream(w, requestID, normalized.ClientStream, normalized.ClientUsage, normalized.Logprobs, prompt.tokens, s.buffers)
	client.escrows = s.escrows
	client.recordTo(log)
	return client
}

func (c *clientStream) Header() http.Header { return c.writer.Header() }

func (c *clientStream) delivered() (written int64, terminated bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.written, c.terminatorSent
}

func (c *clientStream) Write(chunk []byte) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return len(chunk), nil
	}
	if !c.streaming {
		written, err := c.foldLocked(chunk)
		if err != nil {
			return 0, refuse(err)
		}
		return written, nil
	}
	return c.writeStreamLocked(chunk)
}

func (c *clientStream) writeStreamLocked(chunk []byte) (int, error) {
	c.beginLocked(contentTypeEventStream)
	rewritten, err := c.rewriter.Write(chunk)
	if err != nil {
		c.rewriteErr = err
		return 0, refuse(err)
	}
	if err := c.emitHostEventsLocked(rewritten); err != nil {
		return 0, err
	}
	return len(chunk), nil
}

// WriteDeparted keeps the winner's bytes flowing into the log once the client has left. See README.md, "Resuming a stream".
func (c *clientStream) WriteDeparted(chunk []byte) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed || c.log == nil || c.rewriteErr != nil {
		return
	}
	c.log.detachSocket()
	_, _ = c.writeStreamLocked(chunk)
}

func (c *clientStream) foldLocked(chunk []byte) (int, error) {
	written, err := c.folder.Write(chunk)
	if err != nil {
		return 0, err
	}
	if held := c.folder.Held(); held > maxBufferedResponseBytes {
		return 0, fmt.Errorf("buffered response exceeds %d bytes", maxBufferedResponseBytes)
	} else if owed := held - c.charged; owed > 0 {
		if !c.budget.reserve(owed) {
			c.overBudget = true
			return 0, ErrResponseBufferFull
		}
		c.charged += owed
	}
	return written, nil
}

func refuse(err error) error { return fmt.Errorf("%w: %w", engine.ErrReplyRefused, err) }

func (c *clientStream) Flush() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.flushLocked()
}

func (c *clientStream) flushLocked() {
	if c.started && !c.closed && c.log.socketAttached() {
		_ = c.controller.Flush()
	}
}

// BindFoldedReply holds the winner's session until the handler delivers or discards the reply.
func (c *clientStream) BindFoldedReply(escrowID string, bind func([]byte)) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.folder == nil || c.closed || c.overBudget {
		return false
	}
	_, release, held := c.escrows.HoldSettlement(escrowID)
	if !held {
		return false
	}
	c.bindReply = func(body []byte) {
		defer release()
		bind(body)
	}
	return true
}

func (c *clientStream) unlockAndBind(body []byte) {
	bind := c.bindReply
	c.bindReply = nil
	c.mu.Unlock()
	if bind != nil {
		bind(body)
	}
}

func (c *clientStream) Close() error {
	var delivered []byte
	c.mu.Lock()
	defer func() { c.unlockAndBind(delivered) }()
	if c.closed {
		return nil
	}
	defer func() { c.closed = true }()
	if c.streaming {
		return c.closeStreamLocked()
	}
	if c.overBudget {
		writeError(c.writer, http.StatusServiceUnavailable, ErrResponseBufferFull.Error())
		c.started = true
		return refuse(ErrResponseBufferFull)
	}
	folded := c.folder.Body()
	status, reply, hostErr := assembleReply(folded)
	if hostErr != nil {
		c.answeredHostError = hostErr
		if refusal := filters.CacheRefusal(status, folded); refusal != filters.CacheStorable {
			c.replayRefusedBy = hostBodyRefusedError{refusal: refusal}
		}
	}
	c.beginStatusLocked("application/json", status)
	written, err := c.writer.Write(reply)
	c.written += int64(written)
	if status == http.StatusOK && err == nil && written == len(reply) {
		delivered = folded
	}
	return err
}

func (c *clientStream) closeStreamLocked() error {
	tailErr := c.flushTailLocked()
	if c.answeredHostError != nil {
		if _, err := c.emitLocked(errorEvent(c.answeredHostError)); err != nil {
			return err
		}
	}
	if err := c.terminateLocked(); err != nil {
		return err
	}
	return tailErr
}

func (c *clientStream) discard() {
	c.mu.Lock()
	defer c.unlockAndBind(nil)
	c.closed = true
	c.budget.release(c.charged)
	c.charged = 0
	if c.folder != nil {
		c.folder.Discard()
	}
}

func (c *clientStream) closeUnstarted() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.started {
		return false
	}
	c.closed = true
	return true
}

func (c *clientStream) Fail(cause error) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed || !c.streaming || !c.started {
		return nil
	}
	defer func() { c.closed = true }()
	return c.failStreamLocked(cause)
}

func (c *clientStream) failStreamLocked(cause error) error {
	tailErr := c.flushTailLocked()
	if _, err := c.emitLocked(errorEvent(cause)); err != nil {
		return err
	}
	if errors.Is(cause, engine.ErrAnswerTruncated) {
		c.flushLocked()
		return tailErr
	}
	if err := c.terminateLocked(); err != nil {
		return err
	}
	return tailErr
}

func (c *clientStream) flushTailLocked() error {
	tail, err := c.rewriter.Close()
	c.rewriteErr = cmp.Or(c.rewriteErr, err)
	if writeErr := c.emitHostEventsLocked(tail); writeErr != nil {
		return writeErr
	}
	return err
}

func (c *clientStream) emitHostEventsLocked(rewritten []byte) error {
	if c.rewriter.LastOutputMayCarryUpstreamError() {
		kept, failure, dropped := filters.DropUpstreamErrorEvents(rewritten)
		if dropped && c.answeredHostError == nil {
			c.answeredHostError = hostErrorFrom(failure)
		}
		rewritten = kept
	}
	forwarded := filters.TrimSSEDone(rewritten)
	if len(forwarded) == 0 {
		return nil
	}
	_, err := c.emitLocked(forwarded)
	return err
}

func (c *clientStream) terminateLocked() error {
	var err error
	if !c.terminated {
		_, err = c.emitLocked(filters.SSEDoneEvent)
	}
	c.flushLocked()
	return err
}

func (c *clientStream) emitLocked(events []byte) (int, error) {
	c.beginLocked(contentTypeEventStream)
	// A host's last event without its blank line would otherwise have the next one glued onto it.
	var separatorErr error
	if c.pendingEvent {
		_, _, separatorErr = c.sendLocked(sseEventSeparator)
	}
	carriesTerminator := filters.HasSSEDone(events)
	c.terminated = c.terminated || carriesTerminator
	c.pendingEvent = !filters.SSEEventTerminated(events)
	written, reachedSocket, err := c.sendLocked(events)
	c.terminatorSent = c.terminatorSent || (carriesTerminator && reachedSocket && err == nil)
	return written, cmp.Or(separatorErr, err)
}

func (c *clientStream) sendLocked(data []byte) (written int, reachedSocket bool, err error) {
	if !c.log.append(data) {
		return len(data), false, nil
	}
	written, err = c.writer.Write(data)
	c.written += int64(written)
	if err != nil {
		c.log.detachSocket()
	}
	return written, true, err
}

func errorEvent(cause error) []byte {
	payload, err := json.Marshal(errorEnvelope{Error: detailForError(cause)})
	if err != nil {
		return nil
	}
	return append(append([]byte("data: "), payload...), '\n', '\n')
}

// One place for every chat reply header, so a cache replay and a live race cannot answer differently.
func writeChatHeaders(header http.Header, requestID, escrowID, contentType string, streaming bool) {
	if requestID != "" {
		header.Set(RequestIDHeader, requestID)
	}
	if escrowID != "" {
		header.Set(EscrowHeader, escrowID)
	}
	header.Set("Content-Type", cmp.Or(contentType, "application/json"))
	if streaming {
		header.Set("Cache-Control", "no-cache")
		header.Set("Connection", "keep-alive")
	}
}

func assembleReply(body []byte) (status int, reply []byte, hostErr *engine.HostApplicationError) {
	if bytes.Equal(body, filters.TruncatedResponseBody) || bytes.Equal(body, filters.NoResponseDataBody) {
		return http.StatusBadGateway, body, nil
	}
	failure, carried := filters.UpstreamFailure(body)
	if !carried {
		return http.StatusOK, body, nil
	}
	hostErr = hostErrorFrom(failure)
	reply, err := json.Marshal(errorEnvelope{Error: detailForError(hostErr)})
	if err != nil {
		return http.StatusBadGateway, filters.NoResponseDataBody, hostErr
	}
	return hostErr.HTTPStatus(), reply, hostErr
}

func hostErrorFrom(failure filters.UpstreamError) *engine.HostApplicationError {
	return &engine.HostApplicationError{Code: failure.Code, Type: failure.Type, Message: failure.Message}
}

func (c *clientStream) replayRefusal() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.replayRefusedBy
}

func (c *clientStream) answeredHostFailure() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.answeredHostError == nil {
		return nil
	}
	return c.answeredHostError
}

func (c *clientStream) beginLocked(contentType string) {
	c.beginStatusLocked(contentType, http.StatusOK)
}

func (c *clientStream) beginStatusLocked(contentType string, status int) {
	if c.started {
		return
	}
	c.started = true
	if !c.log.socketAttached() {
		return
	}
	writeChatHeaders(c.writer.Header(), c.requestID, "", contentType, c.streaming)
	c.writer.WriteHeader(status)
}
