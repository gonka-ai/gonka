package transport

import (
	"bytes"
	"compress/gzip"
	"io"
	"net/http"
	"strings"

	"devshard/host"
	"devshard/types"
)

// chatGzipCoalesceMax bounds pending bytes, so a stream that never sends a
// blank line still leaves.
const chatGzipCoalesceMax = types.ChatGzipCoalesceMax

// chatGzipLevel is the lowest level that keeps the 32 KiB window across a sync
// flush. BestSpeed starts each flushed block with an empty window, so a token
// can match only within its own frame and a per-event flush pays for the
// repeated id, object, created and model every time. Flush still ends the
// block, so a frame is readable the moment it is sent.
const chatGzipLevel = 2

// ChatGzipEmitter is one gzip.Writer (chatGzipLevel). Concatenating chunks
// reconstitutes the stream. Close with no Write emits nothing so a handler
// error before the first event is zero frames, not an empty gzip member.
type ChatGzipEmitter struct {
	buf   bytes.Buffer
	gz    *gzip.Writer
	send  func([]byte) error
	wrote bool
}

func NewChatGzipEmitter(send func([]byte) error) *ChatGzipEmitter {
	e := &ChatGzipEmitter{send: send}
	e.gz, _ = gzip.NewWriterLevel(&e.buf, chatGzipLevel)
	return e
}

func (e *ChatGzipEmitter) Write(p []byte) (int, error) {
	if e == nil || e.gz == nil {
		return 0, io.ErrClosedPipe
	}
	if len(p) > 0 {
		e.wrote = true
	}
	return e.gz.Write(p)
}

func (e *ChatGzipEmitter) Flush() error {
	if e == nil || e.gz == nil {
		return io.ErrClosedPipe
	}
	if err := e.gz.Flush(); err != nil {
		return err
	}
	return e.emit()
}

func (e *ChatGzipEmitter) Close() error {
	if e == nil || e.gz == nil {
		return nil
	}
	if !e.wrote {
		e.gz = nil
		return nil
	}
	err := e.gz.Close()
	e.gz = nil
	if err != nil {
		return err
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
// With no signer, every finished event leaves on its own. With a signer, an
// event that is neither a content token nor terminal is dropped when it is an
// empty choice, and kept when it is protocol (the receipt, devshard_meta).
// The first content token is held until the next content token arrives, and
// that next token opens the following chunk. Later chunks hold Join content
// tokens and leave when the token after the group arrives. [DONE] joins the
// open chunk and is signed with it. With nothing open, [DONE] is not a chunk.
// An error is signed even then: the receipt is already flushed, so the error
// is its own signed chunk.
// A signature lands on chunk SignEvery, 2×SignEvery, and so on, and on the
// tail. Bytes of the held-back token are not hashed until that token is
// placed into a chunk that is being sent.
//
// An unfinished tail also leaves at chatGzipCoalesceMax, so a stream that
// never sends a blank line cannot stall. That flush is not a content chunk.
// The tail is kept until the blank line, then classified once. A finished
// event is cut to the same cap before it is signed: each chunk is at most
// chatGzipCoalesceMax plaintext bytes, and a signature is written every
// SignEvery of those chunks, including in the middle of the event. The
// content token is counted on the chunk that contains the closing blank
// line. Past the 1 MiB scan, a complete line is classified and its body
// dropped; the class is applied when the blank line arrives, and later
// events are still counted. Close signs whatever is still open. No prefix
// is signed twice.
type ChatFrameSink struct {
	header  http.Header
	status  int
	gzip    *ChatGzipEmitter
	send    func(chunk, sig []byte, streamBytes, tokenCount uint64, timestampUnixMs int64, endOfStream bool) error
	sendErr error
	pending int
	tail    [2]byte
	// event holds the bytes of the event being written. With a signer that is
	// the whole event, and it is not hashed until the event is classified.
	// Without one it is kept only until the first output.
	event    []byte
	wrote    bool
	schedule *host.ChatFrameSchedule
	signer   *ChatFrameSigner
	// events counts finished events since the last signed frame. The unsigned
	// path uses it. The signed path counts content tokens instead.
	events int
	// sawOutput is set by the first event that carries output. Unsigned path.
	sawOutput bool
	signNext  bool
	// bufPending is the unfinished tail that is not yet hashed. bufTail is its
	// last two bytes. spilled is how much of event is already hashed: a tail
	// that crossed the coalesce cap left early and is classified when its
	// blank line arrives.
	bufPending int
	bufTail    [2]byte
	spilled    int
	// folded is the class of complete lines whose body has already been sent.
	// A line past the scan cap is not kept until the blank line. The class
	// is applied when that blank line arrives, and the next event is counted
	// again from an empty buffer.
	folded sseFold
	// openTokens is the content tokens in the chunk that has not been sent.
	// chunksSent is how many chunks have been sent, including a slice of a
	// large event. chunkPlain is the plaintext bytes in the open chunk.
	// totalTokens is the content tokens already hashed. signTokens is the
	// count the next signature attests.
	openTokens  int
	chunksSent  int
	chunkPlain  int
	totalTokens uint64
	signTokens  uint64
	signEnd     bool
	// completionTokens is usage.completion_tokens when the engine sent it.
	// The tail signature attests that number. Earlier signatures stay on
	// totalTokens, the sseContent event count.
	completionTokens uint64
	completionKnown  bool
	// finishHeld is a finish_reason or usage event. It is not a content
	// token. It stays out of the open chunk until [DONE], an error, or Close,
	// and then it is written into that same tail.
	finishHeld []byte
}

// perEventChatFrames is one frame per finished event, the schedule a stream
// keeps unless it is told to sign.
var perEventChatFrames = &host.ChatFrameSchedule{Join: 1}

// NewChatFrameSink emits one unsigned frame per finished event: the wire
// shape a gateway that predates signed frames reads.
func NewChatFrameSink(send func([]byte) error) *ChatFrameSink {
	return NewSignedChatFrameSink(func(chunk, _ []byte, _, _ uint64, _ int64, _ bool) error { return send(chunk) })
}

// NewSignedChatFrameSink emits one unsigned frame per finished event unless
// SignFrames sets a schedule and a signer first.
func NewSignedChatFrameSink(send func(chunk, sig []byte, streamBytes, tokenCount uint64, timestampUnixMs int64, endOfStream bool) error) *ChatFrameSink {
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
	if s.sendErr != nil {
		return 0, s.sendErr
	}
	if s.signer != nil {
		return s.writeSigned(p)
	}
	n, err := s.gzip.Write(p)
	if n > 0 {
		s.wrote = true
		s.note(p[:n])
		if !s.sawOutput && len(s.event) < chatGzipCoalesceMax {
			s.event = append(s.event, p[:n]...)
		}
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
// places it. A finished event is cut into chunks of at most
// chatGzipCoalesceMax plaintext bytes before those bytes are signed, including
// in the middle of the event. An unfinished tail leaves at the same cap and
// is not a content chunk. The token that closes an event is counted on the
// chunk that contains its blank line.
func (s *ChatFrameSink) writeSigned(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	s.wrote = true
	s.event = append(s.event, p...)
	if err := s.flushSigned(); err != nil {
		return len(p), err
	}
	if err := s.spillUnfinished(); err != nil {
		return len(p), err
	}
	return len(p), nil
}

// spillUnfinished sends an unfinished tail that has reached the coalesce cap.
// The bytes stay in event so the whole event is classified once, when its
// blank line arrives. An open content chunk leaves first, on the normal
// schedule, so the tail is not glued onto it. Past the scan cap, a complete
// line is classified and dropped; only its class stays until the blank line.
func (s *ChatFrameSink) spillUnfinished() error {
	if len(s.event) > maxChatFrameEventScan && bytes.LastIndexByte(s.event, '\n') >= 0 {
		if err := s.flushOpenChunk(); err != nil {
			return err
		}
		if err := s.releaseFoldedLines(); err != nil {
			return err
		}
	}
	for len(s.event)-s.spilled >= chatGzipCoalesceMax {
		if err := s.flushOpenChunk(); err != nil {
			return err
		}
		end := s.spilled + chatGzipCoalesceMax
		if err := s.commit(s.event[s.spilled:end]); err != nil {
			return err
		}
		s.spilled = end
		if err := s.sealFullChunk(); err != nil {
			return err
		}
	}
	return nil
}

// flushOpenChunk sends a content chunk that is already full so an unfinished
// tail is not appended to it.
func (s *ChatFrameSink) flushOpenChunk() error {
	if s.pending > 0 && s.openTokens > 0 {
		return s.flushChunk(false, false)
	}
	return nil
}

// releaseFoldedLines classifies every complete line in an oversized unfinished
// event, sends those bytes, and keeps the class. The incomplete tail stays.
// The blank line applies the class and the body is not held until then.
func (s *ChatFrameSink) releaseFoldedLines() error {
	last := bytes.LastIndexByte(s.event, '\n')
	if last < 0 {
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
	for _, line := range strings.Split(string(complete), "\n") {
		s.folded = foldSSELine(s.folded, line)
	}
	s.folded.Active = true
	s.folded.CarryNewline = true
	if len(rest) == 0 {
		s.event = nil
	} else {
		s.event = rest
	}
	s.spilled = spilledRest
	s.bufPending = 0
	s.bufTail = [2]byte{}
	return s.sealChunk(false, false)
}

func (s *ChatFrameSink) commit(p []byte) error {
	for len(p) > 0 {
		if s.chunkPlain >= chatGzipCoalesceMax {
			if err := s.sealChunk(false, false); err != nil {
				return err
			}
		}
		room := chatGzipCoalesceMax - s.chunkPlain
		if room <= 0 {
			room = chatGzipCoalesceMax
		}
		n := len(p)
		if n > room {
			n = room
		}
		wrote, err := s.writePlain(p[:n])
		if wrote > 0 {
			p = p[wrote:]
		}
		if err != nil {
			return err
		}
		if wrote == 0 {
			return io.ErrShortWrite
		}
		// The piece that finishes this commit stays open. The caller records
		// the token, then sealFullChunk signs a chunk that landed on the cap.
		if len(p) > 0 && s.chunkPlain >= chatGzipCoalesceMax {
			if err := s.sealChunk(false, false); err != nil {
				return err
			}
		}
	}
	return nil
}

func (s *ChatFrameSink) writePlain(p []byte) (int, error) {
	n, err := s.gzip.Write(p)
	if n > 0 {
		s.pending += n
		s.chunkPlain += n
		if s.signer != nil {
			s.signer.add(p[:n])
		}
	}
	return n, err
}

// sealFullChunk signs a chunk that has reached the plaintext cap. A short
// open chunk stays put until the schedule, [DONE], an error, or Close.
func (s *ChatFrameSink) sealFullChunk() error {
	if s.chunkPlain < chatGzipCoalesceMax {
		return nil
	}
	return s.sealChunk(false, false)
}

// sealChunk sends the open chunk. It is signed when force or tail is set, or
// when chunksSent is a multiple of SignEvery. tail sets end_of_stream.
func (s *ChatFrameSink) sealChunk(force, tail bool) error {
	if s.pending == 0 {
		s.chunkPlain = 0
		return nil
	}
	s.chunksSent++
	sign := force || tail || s.chunksSent%chatFrameSignEvery(s.schedule) == 0
	s.chunkPlain = 0
	s.openTokens = 0
	if s.signer != nil {
		s.signTokens = s.attest(tail)
		s.signEnd = tail
	}
	return s.flushGzip(s.signer != nil && sign)
}

func (s *ChatFrameSink) note(p []byte) {
	noteTail(&s.tail, &s.pending, p)
}

func noteTail(tail *[2]byte, pending *int, p []byte) {
	*pending += len(p)
	switch len(p) {
	case 0:
	case 1:
		tail[0] = tail[1]
		tail[1] = p[0]
	default:
		tail[0] = p[len(p)-2]
		tail[1] = p[len(p)-1]
	}
}

// eventBoundary reports a finished SSE event that this flush has not counted
// yet. A line flush can land twice on the same blank line.
func (s *ChatFrameSink) eventBoundary() bool {
	return s.pending > 0 && s.tail[0] == '\n' && s.tail[1] == '\n'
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
	if s.sendErr != nil {
		return s.sendErr
	}
	if s.gzip == nil {
		return io.ErrClosedPipe
	}
	if s.signer != nil {
		return s.flushSigned()
	}
	if !s.eventBoundary() {
		return nil
	}
	s.tail = [2]byte{}
	s.events++
	if !s.sawOutput {
		s.sawOutput = sseEventCarriesOutput(s.event)
		s.event = s.event[:0]
		if s.sawOutput {
			s.event = nil
		}
		return s.flushGzip(s.sawOutput || !s.signedAny() || s.events >= chatFrameJoin(s.schedule))
	}
	if s.events >= chatFrameJoin(s.schedule) {
		return s.flushGzip(true)
	}
	return nil
}

// flushSigned applies the content schedule to every finished SSE event in the
// buffer. One flush may carry several events: a non-streaming body writes the
// answer and [DONE] together, and a stored replay flushes once at the end.
// Each event is scheduled on its own. An unfinished tail stays in s.event.
// Bytes already sent at the coalesce cap are not committed again.
func (s *ChatFrameSink) flushSigned() error {
	for {
		// A line past the scan cap was classified and dropped, so the blank
		// line that ends it is a single '\n' with the class kept beside it.
		if s.folded.CarryNewline && len(s.event) > 0 && s.event[0] == '\n' {
			ev := []byte{'\n'}
			already := 0
			if s.spilled > 0 {
				already = 1
				s.spilled--
			}
			s.event = s.event[1:]
			if len(s.event) == 0 {
				s.event = nil
			}
			s.folded.CarryNewline = false
			if err := s.scheduleSignedEvent(ev, already); err != nil {
				s.syncSignedEventTail()
				return err
			}
			continue
		}
		i := bytes.Index(s.event, []byte("\n\n"))
		if i < 0 {
			break
		}
		ev := append([]byte(nil), s.event[:i+2]...)
		already := s.spilled
		if already > len(ev) {
			already = len(ev)
		}
		s.spilled -= already
		s.event = s.event[i+2:]
		if len(s.event) == 0 {
			s.event = nil
		}
		if err := s.scheduleSignedEvent(ev, already); err != nil {
			s.syncSignedEventTail()
			return err
		}
	}
	s.syncSignedEventTail()
	return nil
}

// syncSignedEventTail keeps the coalesce cursor aligned with the unfinished
// tail flushSigned left behind.
func (s *ChatFrameSink) syncSignedEventTail() {
	s.bufPending = len(s.event) - s.spilled
	if s.bufPending < 0 {
		s.bufPending = 0
	}
	s.bufTail = [2]byte{}
	switch n := len(s.event); {
	case n >= 2:
		s.bufTail[0] = s.event[n-2]
		s.bufTail[1] = s.event[n-1]
	case n == 1:
		s.bufTail[1] = s.event[0]
	}
}

// scheduleSignedEvent classifies one finished event. already is how many
// leading bytes were hashed when an unfinished tail crossed the coalesce cap.
func (s *ChatFrameSink) scheduleSignedEvent(ev []byte, already int) error {
	rest := ev[already:]
	// A folded line was hashed when it was released. already covers only the
	// suffix still in ev, so the body counts as sent even when rest is the
	// blank line alone.
	folded := s.folded.Active
	sc := s.takeEventClass(ev)
	if sc.CompletionKnown {
		s.completionTokens = sc.CompletionTokens
		s.completionKnown = true
	}
	kind := sc.Kind
	sent := already > 0 || folded
	switch kind {
	case sseContent:
		if s.openTokens >= s.chunkTarget() && s.pending > 0 {
			if err := s.flushChunk(false, false); err != nil {
				return err
			}
		}
		if err := s.commit(rest); err != nil {
			return err
		}
		s.openTokens++
		s.totalTokens++
		return s.sealFullChunk()
	case sseFinish:
		if sent {
			return s.commit(rest)
		}
		s.finishHeld = append(s.finishHeld, ev...)
		return nil
	case sseTerminal:
		// A bare [DONE] with nothing open is not a chunk. An error is its
		// own signed chunk: the receipt flush has already cleared pending.
		if !sc.Failed && s.pending == 0 && s.openTokens == 0 && len(s.finishHeld) == 0 && !sent {
			return nil
		}
		if err := s.commitFinish(); err != nil {
			return err
		}
		if err := s.commit(rest); err != nil {
			return err
		}
		return s.flushChunk(true, true)
	case sseProtocol:
		return s.commit(rest)
	default:
		if sent {
			return s.commit(rest)
		}
		return nil
	}
}

// takeEventClass classifies a finished event. Lines released past the scan cap
// are already in s.folded, including any completion_tokens they carried; ev
// is the suffix that was still buffered, including the blank line.
func (s *ChatFrameSink) takeEventClass(ev []byte) sseClass {
	f := s.folded
	s.folded = sseFold{}
	if !f.Active {
		return scanSSE(ev)
	}
	for _, line := range strings.Split(string(ev), "\n") {
		f = foldSSELine(f, line)
	}
	return f.Resolved()
}

// commitFinish writes the held finish_reason event into the open tail.
// It is not a content token, so the signed count does not move.
func (s *ChatFrameSink) commitFinish() error {
	if len(s.finishHeld) == 0 {
		return nil
	}
	ev := s.finishHeld
	s.finishHeld = nil
	return s.commit(ev)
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

// flushChunk sends the open content chunk. The chunk counter advances for
// every send. The chunk is signed when that counter is a multiple of
// SignEvery, or when force is set. tail sets end_of_stream: the caller
// passes it for [DONE] and for an error. Close does not. The receipt flush
// signs without being that tail.
func (s *ChatFrameSink) flushChunk(force, tail bool) error {
	if s.pending == 0 {
		s.openTokens = 0
		return nil
	}
	return s.sealChunk(force, tail)
}

// FlushNow sends the held bytes with a signature. The receipt uses this so a
// failed frame returns before RunExecution.
func (s *ChatFrameSink) FlushNow() error {
	if s == nil || s.gzip == nil {
		return io.ErrClosedPipe
	}
	if s.sendErr != nil {
		return s.sendErr
	}
	if s.signer != nil && len(s.event) > 0 {
		if s.spilled < len(s.event) {
			if err := s.commit(s.event[s.spilled:]); err != nil {
				return err
			}
		}
		s.event = nil
		s.spilled = 0
		s.folded = sseFold{}
		s.bufPending = 0
		s.bufTail = [2]byte{}
	}
	// The receipt is signed so the frame is on the wire before execution.
	// It is not the inference tail: usage has not been reported, and the
	// count stays the event count.
	if s.signer != nil && s.openTokens > 0 {
		return s.flushChunk(true, false)
	}
	s.signTokens = s.attest(false)
	s.signEnd = false
	return s.flushGzip(true)
}

// flushGzip ends the gzip block and sends it, signed when sign is true and a
// signer is set. A signed frame starts the next group.
func (s *ChatFrameSink) flushGzip(sign bool) error {
	if s.pending == 0 {
		return nil
	}
	s.pending = 0
	s.chunkPlain = 0
	s.tail = [2]byte{}
	s.signNext = sign
	if err := s.gzip.Flush(); err != nil {
		s.sendErr = err
		return err
	}
	if sign {
		s.events = 0
	}
	return nil
}

// SignedFrameTokenCount is the token_count a frame signature attests.
//
// An intermediate frame attests ContentTokens: one per sseContent event.
// The tail is the signature that ends the hashed stream: it covers [DONE],
// it covers an error, or Close signs the bytes that remain. That frame
// attests usage.completion_tokens when the engine reported it, the same
// number Finish.OutputTokens carries. A short event count is raised on
// that frame only. The receipt flush is not the tail. The hashed bytes
// do not change.
func SignedFrameTokenCount(contentEvents, completionTokens uint64, completionKnown, tail bool) uint64 {
	if tail && completionKnown {
		return completionTokens
	}
	return contentEvents
}

func (s *ChatFrameSink) attest(tail bool) uint64 {
	return SignedFrameTokenCount(s.totalTokens, s.completionTokens, s.completionKnown, tail)
}

func (s *ChatFrameSink) signedAny() bool {
	return s.signer != nil && s.signer.signedBytes > 0
}

// emit is the ChatGzipEmitter send hook. It attaches the frame's signature
// when the frame was meant to be signed and covers bytes no earlier
// signature did.
func (s *ChatFrameSink) emit(chunk []byte) error {
	sign := s.signNext
	s.signNext = false
	timestamp := chatFrameNow()
	if s.signer == nil {
		return s.send(chunk, nil, 0, 0, timestamp, false)
	}
	// Every wire frame is one chunk, signed or not. The cursor lets the
	// verifier hash that chunk on its own. The cursor is not signed. The
	// timestamp is: it is appended to the chunk before the chunk is hashed.
	s.signer.endChunk(timestamp)
	if !sign || !s.signer.hasUnsigned() {
		return s.send(chunk, nil, s.signer.streamBytes, 0, timestamp, false)
	}
	end := s.signEnd
	s.signEnd = false
	sig, streamBytes, err := s.signer.sign(s.signTokens, timestamp, end)
	if err != nil {
		return err
	}
	return s.send(chunk, sig, streamBytes, s.signTokens, timestamp, end)
}

func (s *ChatFrameSink) Close() error {
	if s == nil {
		return io.ErrClosedPipe
	}
	if s.gzip == nil {
		return s.sendErr
	}
	if s.signer != nil {
		if err := s.flushSigned(); err != nil {
			return err
		}
		// An unfinished line has no blank line, so its class is not a token.
		s.folded = sseFold{}
		if err := s.commitFinish(); err != nil {
			return err
		}
		if s.spilled < len(s.event) {
			if err := s.commit(s.event[s.spilled:]); err != nil {
				return err
			}
		}
		if err := s.sealFullChunk(); err != nil {
			return err
		}
	}
	s.pending = 0
	s.chunkPlain = 0
	s.event = nil
	// Close may still sign leftover bytes and bumps their count. It does not
	// set end_of_stream: that flag is only the [DONE] or error flush. A flag
	// on any other chunk is MsgFalseEnd.
	s.signTokens = s.attest(true)
	s.signEnd = false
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
