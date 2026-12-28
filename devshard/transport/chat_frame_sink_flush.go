package transport

import (
	"io"
	"time"
)

func (s *ChatFrameSink) chunkTarget() int {
	if s.chunksSent == 0 {
		return firstChatFrameChunkTokens
	}
	return chatFrameJoin(s.schedule)
}

func (s *ChatFrameSink) flushChunk(force bool) error {
	s.holdDue = time.Time{}
	if s.pending == 0 {
		if s.openTokens > 0 {
			s.chunksSent++
			s.openTokens = 0
		}
		return nil
	}
	s.chunksSent++
	sign := force || s.shouldSignByTokens()
	s.openTokens = 0
	s.signTokens = s.totalTokens
	return s.flushGzip(sign)
}

func (s *ChatFrameSink) armChunkHold() {
	if s.signer == nil || !s.holdDue.IsZero() {
		return
	}
	s.holdDue = chatFrameHoldNow().Add(chatFrameChunkMaxHold)
	if s.holdArmed {
		return
	}
	s.holdArmed = true
	if s.holdTimer == nil {
		s.holdTimer = chatFrameAfterFunc(chatFrameChunkMaxHold, s.onChunkHoldExpired)
		return
	}
	s.holdTimer.Reset(chatFrameChunkMaxHold)
}

func (s *ChatFrameSink) stopChunkHold() {
	s.holdDue = time.Time{}
	s.holdArmed = false
	if s.holdTimer != nil {
		s.holdTimer.Stop()
	}
}

func (s *ChatFrameSink) onChunkHoldExpired() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.holdArmed = false
	if s.holdDue.IsZero() || s.sendErr != nil || s.gzipEmitter == nil {
		return
	}
	if wait := s.holdDue.Sub(chatFrameHoldNow()); wait > 0 {
		s.holdArmed = true
		s.holdTimer.Reset(wait)
		return
	}
	s.holdDue = time.Time{}
	if s.openTokens > 0 {
		_ = s.flushChunk(false)
	}
}

// FlushNow sends the held bytes with a signature.
func (s *ChatFrameSink) FlushNow() error {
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
		if err := s.flushSigned(); err != nil {
			return err
		}
		if s.spilled < len(s.event) {
			if err := s.commit(s.event[s.spilled:]); err != nil {
				return err
			}
			s.spilled = len(s.event)
		}
	}
	// A content chunk released here is the tail of what is held. The receipt
	// has no content token, so it is signed without taking a chunk number.
	if s.signer != nil && s.openTokens > 0 {
		return s.flushChunk(true)
	}
	s.signTokens = s.totalTokens
	if err := s.flushGzip(true); err != nil {
		return err
	}
	// The receipt has left. The next finished event on an unsigned sink is
	// the first model token, and it leaves even under the coalesce cut.
	if s.signer == nil && !s.sentFirstToken {
		s.oweFirstToken = true
	}
	return nil
}

func (s *ChatFrameSink) flushGzip(sign bool) error {
	if s.pending == 0 {
		return nil
	}
	s.pending = 0
	s.tail = [sseEventTailBytes]byte{}
	s.signNext = sign
	if err := s.gzipEmitter.Flush(); err != nil {
		s.sendErr = err
		return err
	}
	return nil
}

func (s *ChatFrameSink) emit(chunk []byte) error {
	sign := s.signNext
	s.signNext = false
	timestamp := chatFrameNow()
	if s.signer == nil {
		return s.send(chunk, nil, 0, 0, timestamp, nil)
	}
	// Frames are transport. Signatures cover finished SSE events already
	// recorded via endEvent; unsigned mid-event spills send no signature.
	if !sign || !s.signer.hasUnsignedEvents() {
		return s.send(chunk, nil, s.signer.streamBytes, 0, timestamp, nil)
	}
	signature, streamBytes, counts, err := s.signer.sign(s.signTokens)
	if err != nil {
		return err
	}
	return s.send(chunk, signature, streamBytes, s.signTokens, timestamp, counts)
}

// Close finishes the gzip stream after the last signed flush.
func (s *ChatFrameSink) Close() error {
	if s == nil {
		return io.ErrClosedPipe
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.stopChunkHold()
	if s.sendErr != nil {
		s.gzipEmitter = nil
		s.event = nil
		s.scanOffset = 0
		s.hasNewline = false
		s.pending = 0
		s.signNext = false
		return s.sendErr
	}
	if s.gzipEmitter == nil {
		return s.sendErr
	}
	defer func() {
		s.gzipEmitter = nil
		s.event = nil
		s.scanOffset = 0
		s.hasNewline = false
		s.pending = 0
		s.signNext = false
	}()
	if s.signer != nil {
		if err := s.flushSigned(); err != nil {
			if s.sendErr == nil {
				s.sendErr = err
			}
			return err
		}
		// An unfinished line has no blank line, so its class is not a token.
		s.folded = sseFold{}
		if s.spilled < len(s.event) {
			if err := s.commit(s.event[s.spilled:]); err != nil {
				if s.sendErr == nil {
					s.sendErr = err
				}
				return err
			}
		}
	}
	s.openTokens = 0
	s.pending = 0
	s.event = nil
	s.signTokens = s.totalTokens
	s.signNext = true
	err := s.gzipEmitter.Close()
	if s.sendErr != nil {
		return s.sendErr
	}
	if err != nil {
		s.sendErr = err
	}
	return err
}
