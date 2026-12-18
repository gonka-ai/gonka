package transport

import (
	"bytes"
	"compress/gzip"
	"io"
	"net/http"
	"sync"
	"sync/atomic"
	"time"

	"devshard/gatewayprotocol/sseclass"
	"devshard/host"
)

// chatFrameChunkMaxHold is how long an open content chunk may wait for Join
// before it is flushed, so the gateway's per-minute output floor sees tokens
// at the rate they are made. A full Join still flushes sooner.
const chatFrameChunkMaxHold = 15 * time.Second

// Overridable in tests so a partial-chunk flush does not sleep for 15s.
var (
	chatFrameAfterFunc = time.AfterFunc
	chatFrameHoldNow   = time.Now
)

// ChatGzipCoalesceBytes is the aggregation cut: about five vLLM token events.
// The live cut defaults to zero, so every finished SSE event is its own frame.
// SetChatGzipCoalesce(ChatGzipCoalesceBytes) packs later events to this size.
// The first model token after FlushNow still leaves on its own.
// chatGzipCoalesceMax bounds a stream that never sends a blank line.
const (
	ChatGzipCoalesceBytes = 1024
	chatGzipCoalesceMax   = 16 << 10
	// maxChatFrameNewlineFreeScan bounds a single unfinished line with no '\n'.
	// The extra coalesce margin above maxChatFrameEventScan keeps a ~1 MiB JSON
	// line split right before its trailing '\n' buffered for exact parsing
	// while preventing unbounded memory growth on newline-free streams.
	maxChatFrameNewlineFreeScan = maxChatFrameEventScan + chatGzipCoalesceMax
)

// chatGzipCoalesceMin is the live cut. Zero flushes every finished SSE event.
var chatGzipCoalesceMin atomic.Int32

// SetChatGzipCoalesce sets the uncompressed cut for frames after the first
// token. Zero is per token. ChatGzipCoalesceBytes packs about five tokens.
func SetChatGzipCoalesce(n int) {
	if n < 0 {
		n = 0
	}
	if n > chatGzipCoalesceMax {
		n = chatGzipCoalesceMax
	}
	chatGzipCoalesceMin.Store(int32(n))
}

func chatGzipCut() int {
	return int(chatGzipCoalesceMin.Load())
}

// chatGzipLevel is the lowest level that keeps the 32 KiB window across a sync
// flush. BestSpeed starts each flushed block with an empty window, so a token
// can match only within its own frame and a per-event flush pays for the
// repeated id, object, created and model every time. Flush still ends the
// block, so a frame is readable the moment it is sent.
const chatGzipLevel = 2

// chatGzipWriterPool reuses level-2 gzip writers across Chat streams so each
// stream avoids allocating the ~800 KiB deflate compressor tables.
var chatGzipWriterPool = sync.Pool{
	New: func() any {
		gz, _ := gzip.NewWriterLevel(io.Discard, chatGzipLevel)
		return gz
	},
}

// maxChatFrameEventReuseCap caps the capacity of ChatFrameSink.event kept for
// in-place reuse across events; larger buffers are dropped so oversized events
// are not pinned for the lifetime of the stream.
const maxChatFrameEventReuseCap = 64 << 10

var (
	sseBlankLF   = []byte{'\n'}
	sseBlankCRLF = []byte{'\r', '\n'}
)

// ChatGzipEmitter is one gzip.Writer (chatGzipLevel). Concatenating chunks
// reconstitutes the stream. Close with no Write emits nothing so a handler
// error before the first event is zero frames, not an empty gzip member.
type ChatGzipEmitter struct {
	buf   bytes.Buffer
	gz    *gzip.Writer
	send  func([]byte) error
	wrote bool
	gzErr bool
}

func NewChatGzipEmitter(send func([]byte) error) *ChatGzipEmitter {
	e := &ChatGzipEmitter{send: send}
	gz := chatGzipWriterPool.Get().(*gzip.Writer)
	gz.Reset(&e.buf)
	e.gz = gz
	return e
}

func (e *ChatGzipEmitter) Write(p []byte) (int, error) {
	if e == nil || e.gz == nil {
		return 0, io.ErrClosedPipe
	}
	if len(p) > 0 {
		e.wrote = true
	}
	n, err := e.gz.Write(p)
	if err != nil {
		e.gzErr = true
	}
	return n, err
}

func (e *ChatGzipEmitter) Flush() error {
	if e == nil || e.gz == nil {
		return io.ErrClosedPipe
	}
	if err := e.gz.Flush(); err != nil {
		e.gzErr = true
		return err
	}
	return e.emit()
}

func (e *ChatGzipEmitter) Close() error {
	if e == nil || e.gz == nil {
		return nil
	}
	gz := e.gz
	e.gz = nil
	if !e.wrote {
		if !e.gzErr {
			gz.Reset(io.Discard)
			chatGzipWriterPool.Put(gz)
		}
		return nil
	}
	err := gz.Close()
	if err != nil {
		e.gzErr = true
		return err
	}
	if !e.gzErr {
		gz.Reset(io.Discard)
		chatGzipWriterPool.Put(gz)
	}
	return e.emit()
}

func (e *ChatGzipEmitter) emit() error {
	if e.buf.Len() == 0 {
		return nil
	}
	chunk := append([]byte(nil), e.buf.Bytes()...)
	e.buf.Reset()
	if e.send == nil {
		return nil
	}
	return e.send(chunk)
}

// ChatFrameSink writes uncompressed SSE bytes into ChatGzipEmitter as if it
// were an http.ResponseWriter. ExecutionJob.ResponseWriter uses this.
//
// The executor still flushes every scanner line, so one token is two writes:
// the data line, then a blank line. The data-line flush is not a frame. The
// blank line finishes that same event, and the two lines leave together.
//
// With no signer, every finished event leaves on its own. With a signer,
// non-content events (role-only deltas, empty deltas, comments, finish/usage,
// and protocol envelopes such as the receipt and devshard_meta) stay on the
// wire and are event-hashed with a 0 content-token count so the gateway's
// received hash still matches the executor's served hash, without moving Join
// or SignEvery.
// The first content token is held until the next content token arrives, and
// that next token opens the following chunk. Later chunks hold Join content
// tokens and leave when the token after the group arrives, or after
// chatFrameChunkMaxHold if the group is still short. [DONE] and an error are
// appended to the open chunk, which is sent immediately and signed.
// A signature lands when content tokens since the last signature reach
// SignEvery, and on the tail. Attestation hashes finished SSE events, not
// gzip frames; mid-event spills stay unsigned transport. Bytes of a
// held-back token are not event-hashed until that event is finished.
//
// An unfinished tail also leaves at chatGzipCoalesceMax, so a stream that
// never sends a blank line cannot stall. That flush is not a content chunk.
// The tail is kept until the blank line, then classified once. A finished
// event is scheduled before the cap is considered, including one larger than
// the cap. Past the 1 MiB scan, a complete line is classified and its body
// dropped; the class is applied when the blank line arrives, and later
// events are still counted. Close signs whatever is still open. No prefix
// is signed twice.
type ChatFrameSink struct {
	header  http.Header
	status  int
	gzip    *ChatGzipEmitter
	send    func(chunk, sig []byte, streamBytes, tokenCount uint64, timestampUnixMs int64, chunkTokenCounts []uint64) error
	sendErr error
	pending int
	tail    [4]byte
	// event holds the bytes of the event being written on the signed path.
	// It is not hashed until the event is classified or spilled at the cap.
	event    []byte
	wrote    bool
	schedule *host.ChatFrameSchedule
	signer   *ChatFrameSigner
	// oweFirstToken is set by FlushNow on the unsigned path. The next finished
	// event is the first model token and must not wait for the coalesce cut.
	oweFirstToken  bool
	sentFirstToken bool
	signNext       bool
	// spilled is how much of event is already hashed: a tail that crossed the
	// coalesce cap left early and is classified when its blank line arrives.
	// scanOffset is how far flushSigned has already scanned s.event without
	// finding an event terminator. hasNewline reports whether s.event currently
	// contains any '\n' byte.
	spilled    int
	scanOffset int
	hasNewline bool
	// folded is the class of complete lines whose body has already been sent.
	// A line past the scan cap is not kept until the blank line. The class
	// is applied when that blank line arrives, and the next event is counted
	// again from an empty buffer.
	folded   sseFold
	oversize sseclass.StreamLine
	// openTokens is the content tokens in the chunk that has not been sent.
	// chunksSent is how many content chunks have been sent. totalTokens is
	// the content tokens already hashed. signTokens is the count the next
	// signature attests.
	openTokens  int
	chunksSent  int
	totalTokens uint64
	signTokens  uint64
	// mu guards every sink method against the Join max-hold timer, which
	// flushes from its own goroutine.
	mu sync.Mutex
	// holdDue is when the open content chunk leaves even short of Join; zero
	// when no chunk is held. holdTimer is one timer for the whole stream: it
	// rechecks holdDue when it fires, so a flush never has to stop it.
	holdDue   time.Time
	holdTimer *time.Timer
	holdArmed bool
}

// perEventChatFrames is one frame per finished event, the schedule a stream
// keeps unless it is told to sign.
var perEventChatFrames = &host.ChatFrameSchedule{Join: 1}

// NewChatFrameSink emits one unsigned frame per finished event: the wire
// shape a gateway that predates signed frames reads.
func NewChatFrameSink(send func([]byte) error) *ChatFrameSink {
	return NewSignedChatFrameSink(func(chunk, _ []byte, _, _ uint64, _ int64, _ []uint64) error { return send(chunk) })
}

// NewSignedChatFrameSink emits one unsigned frame per finished event unless
// SignFrames sets a schedule and a signer first.
func NewSignedChatFrameSink(send func(chunk, sig []byte, streamBytes, tokenCount uint64, timestampUnixMs int64, chunkTokenCounts []uint64) error) *ChatFrameSink {
	sink := &ChatFrameSink{header: make(http.Header), send: send, schedule: perEventChatFrames}
	sink.gzip = NewChatGzipEmitter(sink.emit)
	return sink
}

// SignFrames cuts frames on schedule, a nil schedule being the default, and
// signs them. It must come before the first write: a signature covers the
// stream from its first byte, so a sink that has already written stays
// unsigned.
func (s *ChatFrameSink) SignFrames(schedule *host.ChatFrameSchedule, signer *ChatFrameSigner) {
	if s == nil || s.wrote || s.signer != nil || signer == nil {
		return
	}
	s.signer = signer
	s.schedule = schedule
}

func (s *ChatFrameSink) Header() http.Header {
	if s.header == nil {
		s.header = make(http.Header)
	}
	return s.header
}

func (s *ChatFrameSink) WriteHeader(status int) {
	s.status = status
}

func (s *ChatFrameSink) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.sendErr != nil {
		return 0, s.sendErr
	}
	if s.gzip == nil {
		return 0, io.ErrClosedPipe
	}
	if s.signer != nil {
		return s.writeSigned(p)
	}
	n, err := s.gzip.Write(p)
	if n > 0 {
		s.wrote = true
		s.note(p[:n])
	}
	if err != nil {
		return n, err
	}
	if s.pending >= chatGzipCoalesceMax {
		if ferr := s.flushGzip(true); ferr != nil {
			return n, ferr
		}
	}
	return n, nil
}

// writeSigned keeps a finished event out of the gzip writer until the schedule
// places it. A complete event is peeled before the coalesce cap, so a finished
// event larger than the cap is held, counted, and signed like a short one.
// Only an unfinished tail is sent at the cap, and that send is not a content
// chunk. The token that closes a chunk is therefore not in the chunk it
// closes, and it is not in the hash until its own chunk is sent.
func (s *ChatFrameSink) writeSigned(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	s.wrote = true
	written := len(p)
	if s.folded.oversizeLine {
		nl := bytes.IndexByte(p, '\n')
		if nl < 0 {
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
		head := p[:nl+1]
		line := head[:nl]
		if len(line) > 0 && line[len(line)-1] == '\r' {
			line = line[:len(line)-1]
		}
		s.oversize.Write(line)
		endedCRLF := (nl > 0 && p[nl-1] == '\r') || (nl == 0 && s.folded.oversizeLastCR)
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
		p = p[nl+1:]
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

// spillUnfinished sends an unfinished tail that has reached the coalesce cap.
// The bytes stay in event so the whole event is classified once, when its
// blank line arrives. An open content chunk leaves first, on the normal
// schedule, so the tail is not glued onto it. Past the scan cap, a complete
// line is classified and dropped; only its class stays until the blank line.
// A single newline-free line past maxChatFrameNewlineFreeScan is similarly
// dropped after recording its prefix class so memory stays bounded.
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

// flushOpenChunk sends a content chunk that is already full so an unfinished
// tail is not appended to it.
func (s *ChatFrameSink) flushOpenChunk() error {
	if s.pending > 0 && s.openTokens > 0 {
		return s.flushChunk(false)
	}
	return nil
}

// releaseFoldedLines classifies every complete line in an oversized unfinished
// event, sends those bytes, and keeps the class. The incomplete tail stays.
// The blank line applies the class and the body is not held until then.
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

// releaseOversizeLine commits and drops an unfinished newline-free line that
// exceeded maxChatFrameNewlineFreeScan. extra holds newly arrived bytes not
// yet appended to s.event.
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

func (s *ChatFrameSink) commit(p []byte) error {
	if len(p) == 0 {
		return nil
	}
	n, err := s.gzip.Write(p)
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

func noteTail(tail *[4]byte, pending *int, p []byte) {
	*pending += len(p)
	if len(p) == 0 {
		return
	}
	if len(p) >= 4 {
		copy(tail[:], p[len(p)-4:])
		return
	}
	n := len(p)
	copy(tail[:], tail[n:])
	copy(tail[4-n:], p)
}

// eventBoundary reports a finished SSE event that this flush has not counted
// yet. A line flush can land twice on the same blank line.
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

// eventReady is a finished event the unsigned path may send. A cut of zero
// sends every finished event. A positive cut holds it until that many
// uncompressed bytes are pending.
func (s *ChatFrameSink) eventReady() bool {
	if !s.eventBoundary() {
		return false
	}
	cut := chatGzipCut()
	return cut <= 0 || s.pending >= cut
}

// firstTokenReady is the model event the gateway times. The receipt uses
// FlushNow and does not count. Size does not matter: a short first token
// leaves on its own.
func (s *ChatFrameSink) firstTokenReady() bool {
	return s.oweFirstToken && !s.sentFirstToken && s.eventBoundary()
}

func (s *ChatFrameSink) Flush() {
	_ = s.FlushErr()
}

// FlushErr runs the schedule on each finished SSE event. http.Flusher.Flush
// cannot return stream.Send errors. The receipt calls FlushNow so a failed
// frame still returns before execution.
func (s *ChatFrameSink) FlushErr() error {
	if s == nil {
		return io.ErrClosedPipe
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.sendErr != nil {
		return s.sendErr
	}
	if s.gzip == nil {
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

// flushSigned applies the content schedule to every finished SSE event in the
// buffer. One flush may carry several events: a non-streaming body writes the
// answer and [DONE] together, and a stored replay flushes once at the end.
// Each event is scheduled on its own. An unfinished tail stays in s.event.
// Bytes already sent at the coalesce cap are not committed again.
func (s *ChatFrameSink) flushSigned() error {
	base := s.event
	rem := base
	peeled := false
	for {
		// A line past the scan cap was classified and dropped, so the blank
		// line that ends it is a single '\n' (or "\r\n" after a CRLF line)
		// with the class kept beside it.
		if s.folded.carryNewline && len(rem) > 0 {
			if rem[0] == '\n' {
				already := 0
				if s.spilled > 0 {
					already = 1
					s.spilled--
				}
				rem = rem[1:]
				s.scanOffset = 0
				s.folded.carryNewline = false
				peeled = true
				if err := s.scheduleSignedEvent(sseBlankLF, already); err != nil {
					s.compactSignedEvent(base, rem)
					return err
				}
				continue
			}
			s.folded.carryNewline = false
		}
		if s.folded.carryCRLF && len(rem) > 0 {
			if rem[0] == '\r' {
				if len(rem) < 2 {
					s.scanOffset = len(rem)
					break
				}
				if rem[1] == '\n' {
					already := min(s.spilled, 2)
					s.spilled -= already
					rem = rem[2:]
					s.scanOffset = 0
					s.folded.carryCRLF = false
					peeled = true
					if err := s.scheduleSignedEvent(sseBlankCRLF, already); err != nil {
						s.compactSignedEvent(base, rem)
						return err
					}
					continue
				}
			}
			s.folded.carryCRLF = false
		}
		start := max(0, min(s.scanOffset, len(rem))-3)
		if start > 0 && rem[start-1] == '\r' {
			start--
		}
		idx := indexSSEEventEnd(rem[start:])
		if idx < 0 {
			s.scanOffset = len(rem)
			break
		}
		i := start + idx
		ev := rem[:i]
		already := min(s.spilled, len(ev))
		s.spilled -= already
		rem = rem[i:]
		s.scanOffset = 0
		peeled = true
		if err := s.scheduleSignedEvent(ev, already); err != nil {
			s.compactSignedEvent(base, rem)
			return err
		}
	}
	if peeled {
		s.compactSignedEvent(base, rem)
	}
	return nil
}

// compactSignedEvent resets or compacts s.event after flushSigned peels one or
// more finished events, reusing the backing array when cap <= maxChatFrameEventReuseCap
// and dropping oversized buffers.
func (s *ChatFrameSink) compactSignedEvent(base, rem []byte) {
	if len(rem) == 0 {
		if cap(base) <= maxChatFrameEventReuseCap {
			s.event = base[:0]
		} else {
			s.event = nil
		}
	} else if cap(base) <= maxChatFrameEventReuseCap {
		n := copy(base, rem)
		s.event = base[:n]
	} else {
		s.event = append([]byte(nil), rem...)
	}
	s.hasNewline = bytes.IndexByte(s.event, '\n') >= 0
}

// scheduleSignedEvent classifies one finished event. already is how many
// leading bytes were hashed when an unfinished tail crossed the coalesce cap.
func (s *ChatFrameSink) scheduleSignedEvent(ev []byte, already int) error {
	rest := ev[already:]
	// A folded line was hashed when it was released. already covers only the
	// suffix still in ev, so the body counts as sent even when rest is the
	// blank line alone.
	folded := s.folded.active
	class := s.takeEventClass(ev)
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
		// A lone [DONE] on a stream that has sent nothing is not a frame.
		// An error is always forwarded and signed; [DONE] is forwarded once
		// anything (including an error) has been committed or sent. An
		// interrupted stream has no [DONE], so none is emitted.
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
		// Role-only deltas, empty content deltas, and comments are not tokens
		// and do not move Join/SignEvery. They still leave once the gzip
		// buffer or the unsigned event window is full, so the executor does
		// not retain them until [DONE].
		if err := s.commit(rest); err != nil {
			return err
		}
		s.noteFinishedEvent(0)
		return s.releaseBufferedEvents()
	}
}

// releaseBufferedEvents sends non-content bytes once they fill a gzip block,
// and signs the open event window once it reaches the verifier's ceiling.
func (s *ChatFrameSink) releaseBufferedEvents() error {
	if s.signer != nil && len(s.signer.group) >= maxEventsPerSig {
		if s.pending > 0 {
			if s.openTokens > 0 {
				return s.flushChunk(true)
			}
			s.signTokens = s.totalTokens
			return s.flushGzip(true)
		}
		s.signTokens = s.totalTokens
		sig, streamBytes, counts, err := s.signer.sign(s.signTokens)
		if err != nil {
			s.sendErr = err
			return err
		}
		if err := s.send(nil, sig, streamBytes, s.signTokens, chatFrameNow(), counts); err != nil {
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

// noteFinishedEvent finalizes the open event digest on the attestation chain.
func (s *ChatFrameSink) noteFinishedEvent(contentTokens uint64) {
	if s.signer != nil {
		s.signer.endEvent(contentTokens)
	}
}

// shouldSignByTokens reports whether content tokens since the last signature
// have reached SignEvery.
func (s *ChatFrameSink) shouldSignByTokens() bool {
	if s.signer == nil || !s.signer.hasUnsignedEvents() {
		return false
	}
	return s.totalTokens >= s.signer.signedTokens+uint64(chatFrameSignEvery(s.schedule))
}

// takeEventClass classifies a finished event. Lines released past the scan cap
// are already in s.folded; ev is the suffix that was still buffered, including
// the blank line.
func (s *ChatFrameSink) takeEventClass(ev []byte) sseClass {
	f := s.folded
	s.folded = sseFold{}
	if !f.active {
		return scanSSE(ev)
	}
	return foldSSEBytes(f, ev).resolved()
}

// chunkTarget is 1 for the first content chunk and Join for every chunk
// after it. The chunk is sent when the next content token arrives, so the
// open chunk reaches this many tokens and then waits.
func (s *ChatFrameSink) chunkTarget() int {
	if s.chunksSent == 0 {
		return 1
	}
	return chatFrameJoin(s.schedule)
}

// flushChunk sends the open content chunk. Join still sizes wire frames.
// The frame is signed when force is set (tail/FlushNow) or when content
// tokens since the last signature have reached SignEvery.
func (s *ChatFrameSink) flushChunk(force bool) error {
	s.holdDue = time.Time{}
	if s.pending == 0 {
		// The bytes already left (a spill). Still count the chunk, or the
		// next token is treated as the first of the stream again.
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

// armChunkHold sets the max-hold deadline of the open content chunk if it has
// none, and makes sure the stream's timer will fire by then. Caller holds s.mu.
func (s *ChatFrameSink) armChunkHold() {
	if s.signer == nil || !s.holdDue.IsZero() {
		return
	}
	s.holdDue = chatFrameHoldNow().Add(chatFrameChunkMaxHold)
	if s.holdArmed {
		// The timer fires at an earlier deadline and re-arms for this one.
		return
	}
	s.holdArmed = true
	if s.holdTimer == nil {
		s.holdTimer = chatFrameAfterFunc(chatFrameChunkMaxHold, s.onChunkHoldExpired)
		return
	}
	s.holdTimer.Reset(chatFrameChunkMaxHold)
}

// stopChunkHold stops the stream's hold timer for good. Caller holds s.mu.
func (s *ChatFrameSink) stopChunkHold() {
	s.holdDue = time.Time{}
	s.holdArmed = false
	if s.holdTimer != nil {
		s.holdTimer.Stop()
	}
}

// onChunkHoldExpired flushes an open content chunk that never filled Join. A
// firing left over from a chunk that already left finds a later deadline (or
// none) and re-arms or stops, so it never flushes a younger chunk.
func (s *ChatFrameSink) onChunkHoldExpired() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.holdArmed = false
	if s.holdDue.IsZero() || s.sendErr != nil || s.gzip == nil {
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

// FlushNow sends the held bytes with a signature. The receipt uses this so a
// failed frame returns before RunExecution.
func (s *ChatFrameSink) FlushNow() error {
	if s == nil {
		return io.ErrClosedPipe
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.sendErr != nil {
		return s.sendErr
	}
	if s.gzip == nil {
		return io.ErrClosedPipe
	}
	if s.signer != nil {
		// Sign finished events first. An unfinished tail is spilled but kept,
		// so the rest of the line still classifies as its own event.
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

// flushGzip ends the gzip block and sends it, signed when sign is true and a
// signer is set.
func (s *ChatFrameSink) flushGzip(sign bool) error {
	if s.pending == 0 {
		return nil
	}
	s.pending = 0
	s.tail = [4]byte{}
	s.signNext = sign
	if err := s.gzip.Flush(); err != nil {
		s.sendErr = err
		return err
	}
	return nil
}

// emit is the ChatGzipEmitter send hook. It attaches the frame's signature
// when the frame was meant to be signed and covers bytes no earlier
// signature did.
func (s *ChatFrameSink) emit(chunk []byte) error {
	sign := s.signNext
	s.signNext = false
	timestamp := chatFrameNow()
	if s.signer == nil {
		return s.send(chunk, nil, 0, 0, timestamp, nil)
	}
	// Frames are transport. Signatures cover finished SSE events already
	// recorded via endEvent; unsigned mid-event spills send no sig.
	if !sign || !s.signer.hasUnsignedEvents() {
		return s.send(chunk, nil, s.signer.streamBytes, 0, timestamp, nil)
	}
	sig, streamBytes, counts, err := s.signer.sign(s.signTokens)
	if err != nil {
		return err
	}
	return s.send(chunk, sig, streamBytes, s.signTokens, timestamp, counts)
}

func (s *ChatFrameSink) Close() error {
	if s == nil {
		return io.ErrClosedPipe
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.stopChunkHold()
	if s.sendErr != nil {
		s.gzip = nil
		s.event = nil
		s.scanOffset = 0
		s.hasNewline = false
		s.pending = 0
		s.signNext = false
		return s.sendErr
	}
	if s.gzip == nil {
		return s.sendErr
	}
	defer func() {
		s.gzip = nil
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
	err := s.gzip.Close()
	if s.sendErr != nil {
		return s.sendErr
	}
	if err != nil {
		s.sendErr = err
	}
	return err
}
