package transport

import (
	"bytes"
	"io"
	"net/http"
	"sync"
	"time"

	"devshard/gatewayprotocol/sseclass"
	"devshard/host"
)

// ChatFrameSink writes SSE bytes as gzip frames and signs finished events.
type ChatFrameSink struct {
	header         http.Header
	status         int
	gzipEmitter    *ChatGzipEmitter
	send           func(chunk, signature []byte, streamBytes, tokenCount uint64, timestampUnixMs int64, chunkTokenCounts []uint64) error
	sendErr        error
	pending        int
	tail           [sseEventTailBytes]byte
	event          []byte
	wrote          bool
	schedule       *host.ChatFrameSchedule
	signer         *ChatFrameSigner
	oweFirstToken  bool
	sentFirstToken bool
	signNext       bool
	spilled        int
	scanOffset     int
	hasNewline     bool
	folded         sseFold
	oversize       sseclass.StreamLine
	openTokens     int
	chunksSent     int
	totalTokens    uint64
	signTokens     uint64
	mu             sync.Mutex
	holdDue        time.Time
	holdTimer      *time.Timer
	holdArmed      bool
}

const perEventChatFrameJoin = 1

var perEventChatFrames = &host.ChatFrameSchedule{Join: perEventChatFrameJoin}

// NewChatFrameSink emits one unsigned frame per finished event.
func NewChatFrameSink(send func([]byte) error) *ChatFrameSink {
	return NewSignedChatFrameSink(func(chunk, _ []byte, _, _ uint64, _ int64, _ []uint64) error { return send(chunk) })
}

// NewSignedChatFrameSink emits unsigned frames until SignFrames sets a signer.
func NewSignedChatFrameSink(send func(chunk, signature []byte, streamBytes, tokenCount uint64, timestampUnixMs int64, chunkTokenCounts []uint64) error) *ChatFrameSink {
	sink := &ChatFrameSink{header: make(http.Header), send: send, schedule: perEventChatFrames}
	sink.gzipEmitter = NewChatGzipEmitter(sink.emit)
	return sink
}

// SignFrames cuts frames on schedule and signs them before the first write.
func (s *ChatFrameSink) SignFrames(schedule *host.ChatFrameSchedule, signer *ChatFrameSigner) {
	if s == nil || s.wrote || s.signer != nil || signer == nil {
		return
	}
	s.signer = signer
	s.schedule = schedule
}

// Header returns the response headers the sink will send.
func (s *ChatFrameSink) Header() http.Header {
	if s.header == nil {
		s.header = make(http.Header)
	}
	return s.header
}

// WriteHeader records the HTTP status the sink will send.
func (s *ChatFrameSink) WriteHeader(status int) {
	s.status = status
}

// Write buffers SSE bytes and flushes them on the gzip cut.
func (s *ChatFrameSink) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.sendErr != nil {
		return 0, s.sendErr
	}
	if s.gzipEmitter == nil {
		return 0, io.ErrClosedPipe
	}
	if s.signer != nil {
		return s.writeSigned(p)
	}
	n, err := s.gzipEmitter.Write(p)
	if n > 0 {
		s.wrote = true
		s.note(p[:n])
	}
	if err != nil {
		return n, err
	}
	if s.pending >= chatGzipCoalesceMax {
		if flushErr := s.flushGzip(true); flushErr != nil {
			return n, flushErr
		}
	}
	return n, nil
}

func (s *ChatFrameSink) writeSigned(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	s.wrote = true
	written := len(p)
	if s.folded.oversizeLine {
		newline := bytes.IndexByte(p, '\n')
		if newline < 0 {
			s.oversize.Write(p)
			s.folded.oversizeLastCR = p[len(p)-1] == '\r'
			if err := s.commit(p); err != nil {
				return written, err
			}
			if s.pending >= chatGzipCoalesceMax {
				if err := s.flushGzip(false); err != nil {
					return written, err
				}
			}
			return written, nil
		}
		head := p[:newline+1]
		line := head[:newline]
		if len(line) > 0 && line[len(line)-1] == '\r' {
			line = line[:len(line)-1]
		}
		s.oversize.Write(line)
		endedCRLF := (newline > 0 && p[newline-1] == '\r') || (newline == 0 && s.folded.oversizeLastCR)
		if err := s.commit(head); err != nil {
			return written, err
		}
		s.folded = s.folded.withLineFold(s.oversize.Fold(s.folded.lineFold()))
		s.folded.active = true
		s.folded.oversizeLine = false
		s.folded.oversizeLastCR = false
		s.folded.carryNewline = !endedCRLF
		s.folded.carryCRLF = endedCRLF
		if s.pending >= chatGzipCoalesceMax {
			if err := s.flushGzip(false); err != nil {
				return written, err
			}
		}
		p = p[newline+1:]
		if len(p) == 0 {
			return written, nil
		}
	}

	pHasNewline := bytes.IndexByte(p, '\n') >= 0
	if !s.hasNewline && !pHasNewline && len(s.event)+len(p) > maxChatFrameNewlineFreeScan {
		if err := s.releaseOversizeLine(p); err != nil {
			return written, err
		}
		return written, nil
	}

	s.event = append(s.event, p...)
	if pHasNewline {
		s.hasNewline = true
	}
	if err := s.flushSigned(); err != nil {
		return written, err
	}
	if err := s.spillUnfinished(); err != nil {
		return written, err
	}
	return written, nil
}

func (s *ChatFrameSink) spillUnfinished() error {
	if len(s.event) > maxChatFrameEventScan && s.hasNewline {
		if err := s.flushOpenChunk(); err != nil {
			return err
		}
		if err := s.releaseFoldedLines(); err != nil {
			return err
		}
	}
	if len(s.event) > maxChatFrameNewlineFreeScan {
		return s.releaseOversizeLine(nil)
	}
	if len(s.event)-s.spilled < chatGzipCoalesceMax {
		return nil
	}
	if err := s.flushOpenChunk(); err != nil {
		return err
	}
	if err := s.commit(s.event[s.spilled:]); err != nil {
		return err
	}
	s.spilled = len(s.event)
	return s.flushGzip(false)
}

func (s *ChatFrameSink) flushOpenChunk() error {
	if s.pending > 0 && s.openTokens > 0 {
		return s.flushChunk(false)
	}
	return nil
}

func (s *ChatFrameSink) releaseFoldedLines() error {
	last := bytes.LastIndexByte(s.event, '\n')
	if last < 0 {
		s.hasNewline = false
		return nil
	}
	complete := s.event[:last+1]
	rest := append([]byte(nil), s.event[last+1:]...)
	if s.spilled < len(complete) {
		if err := s.commit(complete[s.spilled:]); err != nil {
			return err
		}
	}
	spilledRest := 0
	if s.spilled > len(complete) {
		spilledRest = s.spilled - len(complete)
	}
	s.folded = foldSSEBytes(s.folded, complete)
	s.folded.active = true
	if last > 0 && complete[last-1] == '\r' {
		s.folded.carryCRLF = true
		s.folded.carryNewline = false
	} else {
		s.folded.carryNewline = true
		s.folded.carryCRLF = false
	}
	if len(rest) == 0 {
		s.event = nil
	} else {
		s.event = rest
	}
	s.spilled = spilledRest
	s.scanOffset = 0
	s.hasNewline = false
	return s.flushGzip(false)
}

func (s *ChatFrameSink) releaseOversizeLine(extra []byte) error {
	if err := s.flushOpenChunk(); err != nil {
		return err
	}
	if s.spilled < len(s.event) {
		if err := s.commit(s.event[s.spilled:]); err != nil {
			return err
		}
	}
	if err := s.commit(extra); err != nil {
		return err
	}
	// Classify the line as it passes. A role-only or finish line past the
	// scan cap is not a content token; the bytes themselves are not kept.
	s.oversize.Reset()
	s.oversize.Write(s.event)
	s.oversize.Write(extra)
	var lastCR bool
	if len(extra) > 0 {
		lastCR = extra[len(extra)-1] == '\r'
	} else if len(s.event) > 0 {
		lastCR = s.event[len(s.event)-1] == '\r'
	}
	s.folded.active = true
	s.folded.oversizeLine = true
	s.folded.oversizeLastCR = lastCR
	s.folded.carryNewline = false
	s.folded.carryCRLF = false
	s.event = nil
	s.spilled = 0
	s.scanOffset = 0
	s.hasNewline = false
	return s.flushGzip(false)
}
