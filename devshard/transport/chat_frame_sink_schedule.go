package transport

import (
	"bytes"
	"io"
)

func (s *ChatFrameSink) commit(p []byte) error {
	if len(p) == 0 {
		return nil
	}
	n, err := s.gzipEmitter.Write(p)
	if n > 0 {
		s.pending += n
		if s.signer != nil {
			s.signer.add(p[:n])
		}
	}
	return err
}

func (s *ChatFrameSink) note(p []byte) {
	noteTail(&s.tail, &s.pending, p)
}

func noteTail(tail *[sseEventTailBytes]byte, pending *int, p []byte) {
	*pending += len(p)
	if len(p) == 0 {
		return
	}
	if len(p) >= sseEventTailBytes {
		copy(tail[:], p[len(p)-sseEventTailBytes:])
		return
	}
	n := len(p)
	copy(tail[:], tail[n:])
	copy(tail[sseEventTailBytes-n:], p)
}

func (s *ChatFrameSink) eventBoundary() bool {
	if s.pending == 0 {
		return false
	}
	// `\n\n` finishes an event. `\r\n\n` does not: the byte before the pair is
	// `\r`, and sseframe.IndexEventEnd only accepts `\n\n` or `\r\n\r\n`.
	if s.tail[1] != '\r' && s.tail[2] == '\n' && s.tail[3] == '\n' {
		return true
	}
	return s.tail[0] == '\r' && s.tail[1] == '\n' && s.tail[2] == '\r' && s.tail[3] == '\n'
}

func (s *ChatFrameSink) eventReady() bool {
	if !s.eventBoundary() {
		return false
	}
	cut := chatGzipCut()
	return cut <= 0 || s.pending >= cut
}

func (s *ChatFrameSink) firstTokenReady() bool {
	return s.oweFirstToken && !s.sentFirstToken && s.eventBoundary()
}

// Flush runs FlushErr and drops a send error.
func (s *ChatFrameSink) Flush() {
	_ = s.FlushErr()
}

// FlushErr runs the schedule on each finished SSE event and returns a send error.
func (s *ChatFrameSink) FlushErr() error {
	if s == nil {
		return io.ErrClosedPipe
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.sendErr != nil {
		return s.sendErr
	}
	if s.gzipEmitter == nil {
		return io.ErrClosedPipe
	}
	if s.signer != nil {
		return s.flushSigned()
	}
	// Unsigned path. A cut of zero flushes every finished event. A positive
	// cut holds later events until that many bytes, after the first token.
	if s.firstTokenReady() {
		s.sentFirstToken = true
		s.oweFirstToken = false
		return s.flushGzip(false)
	}
	if s.pending >= chatGzipCoalesceMax || s.eventReady() {
		return s.flushGzip(false)
	}
	return nil
}

func (s *ChatFrameSink) flushSigned() error {
	base := s.event
	remainder := base
	peeled := false
	for {
		if s.folded.carryNewline && len(remainder) > 0 {
			if remainder[0] == '\n' {
				already := 0
				if s.spilled > 0 {
					already = len(sseBlankLF)
					s.spilled--
				}
				remainder = remainder[1:]
				s.scanOffset = 0
				s.folded.carryNewline = false
				peeled = true
				if err := s.scheduleSignedEvent(sseBlankLF, already); err != nil {
					s.compactSignedEvent(base, remainder)
					return err
				}
				continue
			}
			s.folded.carryNewline = false
		}
		if s.folded.carryCRLF && len(remainder) > 0 {
			if remainder[0] == '\r' {
				if len(remainder) < len(sseBlankCRLF) {
					s.scanOffset = len(remainder)
					break
				}
				if remainder[1] == '\n' {
					already := min(s.spilled, len(sseBlankCRLF))
					s.spilled -= already
					remainder = remainder[2:]
					s.scanOffset = 0
					s.folded.carryCRLF = false
					peeled = true
					if err := s.scheduleSignedEvent(sseBlankCRLF, already); err != nil {
						s.compactSignedEvent(base, remainder)
						return err
					}
					continue
				}
			}
			s.folded.carryCRLF = false
		}
		start := max(0, min(s.scanOffset, len(remainder))-sseEventScanOverlap)
		if start > 0 && remainder[start-1] == '\r' {
			start--
		}
		end := indexSSEEventEnd(remainder[start:])
		if end < 0 {
			s.scanOffset = len(remainder)
			break
		}
		i := start + end
		event := remainder[:i]
		already := min(s.spilled, len(event))
		s.spilled -= already
		remainder = remainder[i:]
		s.scanOffset = 0
		peeled = true
		if err := s.scheduleSignedEvent(event, already); err != nil {
			s.compactSignedEvent(base, remainder)
			return err
		}
	}
	if peeled {
		s.compactSignedEvent(base, remainder)
	}
	return nil
}

func (s *ChatFrameSink) compactSignedEvent(base, remainder []byte) {
	if len(remainder) == 0 {
		if cap(base) <= maxChatFrameEventReuseCap {
			s.event = base[:0]
		} else {
			s.event = nil
		}
	} else if cap(base) <= maxChatFrameEventReuseCap {
		n := copy(base, remainder)
		s.event = base[:n]
	} else {
		s.event = append([]byte(nil), remainder...)
	}
	s.hasNewline = bytes.IndexByte(s.event, '\n') >= 0
}

func (s *ChatFrameSink) scheduleSignedEvent(event []byte, already int) error {
	rest := event[already:]
	folded := s.folded.active
	class := s.takeEventClass(event)
	kind := class.kind
	sent := already > 0 || folded
	switch kind {
	case sseContent:
		if s.openTokens >= s.chunkTarget() && s.pending > 0 {
			if err := s.flushChunk(false); err != nil {
				return err
			}
		}
		if err := s.commit(rest); err != nil {
			return err
		}
		s.openTokens++
		s.totalTokens++
		s.armChunkHold()
		s.noteFinishedEvent(1)
		if err := s.releaseBufferedEvents(); err != nil {
			return err
		}
		// After the first content chunk has left, SignEvery may flush early
		// without waiting for Join. The first chunk still waits for the next
		// content token (openTokens >= chunkTarget on the following event).
		if s.chunksSent > 0 && s.shouldSignByTokens() && s.pending > 0 {
			return s.flushChunk(true)
		}
		return nil
	case sseFinish:
		if err := s.commit(rest); err != nil {
			return err
		}
		s.noteFinishedEvent(0)
		return s.releaseBufferedEvents()
	case sseTerminal:
		if class.done && s.pending == 0 && s.openTokens == 0 && !sent && s.chunksSent == 0 {
			return nil
		}
		if err := s.commit(rest); err != nil {
			return err
		}
		s.noteFinishedEvent(0)
		return s.flushChunk(true)
	case sseProtocol:
		if err := s.commit(rest); err != nil {
			return err
		}
		s.noteFinishedEvent(0)
		return s.releaseBufferedEvents()
	default:
		if err := s.commit(rest); err != nil {
			return err
		}
		s.noteFinishedEvent(0)
		return s.releaseBufferedEvents()
	}
}

func (s *ChatFrameSink) releaseBufferedEvents() error {
	if s.signer != nil && len(s.signer.group) >= maxEventsPerSignature {
		if s.pending > 0 {
			if s.openTokens > 0 {
				return s.flushChunk(true)
			}
			s.signTokens = s.totalTokens
			return s.flushGzip(true)
		}
		s.signTokens = s.totalTokens
		signature, streamBytes, counts, err := s.signer.sign(s.signTokens)
		if err != nil {
			s.sendErr = err
			return err
		}
		if err := s.send(nil, signature, streamBytes, s.signTokens, chatFrameNow(), counts); err != nil {
			s.sendErr = err
			return err
		}
		return nil
	}
	if s.openTokens == 0 && s.pending >= chatGzipCoalesceMax {
		return s.flushGzip(false)
	}
	return nil
}

func (s *ChatFrameSink) noteFinishedEvent(contentTokens uint64) {
	if s.signer != nil {
		s.signer.endEvent(contentTokens)
	}
}

func (s *ChatFrameSink) shouldSignByTokens() bool {
	if s.signer == nil || !s.signer.hasUnsignedEvents() {
		return false
	}
	return s.totalTokens >= s.signer.signedTokens+uint64(chatFrameSignEvery(s.schedule))
}

func (s *ChatFrameSink) takeEventClass(event []byte) sseClass {
	f := s.folded
	s.folded = sseFold{}
	if !f.active {
		return scanSSE(event)
	}
	return foldSSEBytes(f, event).resolved()
}
