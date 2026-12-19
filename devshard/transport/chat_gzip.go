package transport

import (
	"bytes"
	"compress/gzip"
	"io"
	"sync"
	"sync/atomic"
	"time"
)

// ChatGzipCoalesceBytes is the default uncompressed cut after the first token.
const (
	chatFrameChunkMaxHold       = 15 * time.Second
	ChatGzipCoalesceBytes       = 1024
	chatGzipCoalesceMax         = 16 << 10
	maxChatFrameNewlineFreeScan = maxChatFrameEventScan + chatGzipCoalesceMax
	chatGzipLevel               = 2
	maxChatFrameEventReuseCap   = 64 << 10
	sseEventTailBytes           = 4
	sseEventScanOverlap         = 3
	firstChatFrameChunkTokens   = 1
)

var (
	chatFrameAfterFunc  = time.AfterFunc
	chatFrameHoldNow    = time.Now
	chatGzipCoalesceMin atomic.Int32
	chatGzipWriterPool  = sync.Pool{
		New: func() any {
			writer, _ := gzip.NewWriterLevel(io.Discard, chatGzipLevel)
			return writer
		},
	}
	sseBlankLF   = []byte{'\n'}
	sseBlankCRLF = []byte{'\r', '\n'}
)

// SetChatGzipCoalesce sets the uncompressed cut for frames after the first token.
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

// ChatGzipEmitter writes one gzip stream and emits each flushed chunk.
type ChatGzipEmitter struct {
	buf          bytes.Buffer
	writer       *gzip.Writer
	send         func([]byte) error
	wrote        bool
	writerFailed bool
}

// NewChatGzipEmitter starts a gzip stream that sends each flushed chunk to send.
func NewChatGzipEmitter(send func([]byte) error) *ChatGzipEmitter {
	emitter := &ChatGzipEmitter{send: send}
	writer := chatGzipWriterPool.Get().(*gzip.Writer)
	writer.Reset(&emitter.buf)
	emitter.writer = writer
	return emitter
}

// Write compresses p into the open gzip member.
func (e *ChatGzipEmitter) Write(p []byte) (int, error) {
	if e == nil || e.writer == nil {
		return 0, io.ErrClosedPipe
	}
	if len(p) > 0 {
		e.wrote = true
	}
	n, err := e.writer.Write(p)
	if err != nil {
		e.writerFailed = true
	}
	return n, err
}

// Flush emits the bytes compressed since the last flush.
func (e *ChatGzipEmitter) Flush() error {
	if e == nil || e.writer == nil {
		return io.ErrClosedPipe
	}
	if err := e.writer.Flush(); err != nil {
		e.writerFailed = true
		return err
	}
	return e.emit()
}

// Close finishes the gzip member and emits the remaining bytes.
func (e *ChatGzipEmitter) Close() error {
	if e == nil || e.writer == nil {
		return nil
	}
	writer := e.writer
	e.writer = nil
	if !e.wrote {
		if !e.writerFailed {
			writer.Reset(io.Discard)
			chatGzipWriterPool.Put(writer)
		}
		return nil
	}
	err := writer.Close()
	if err != nil {
		e.writerFailed = true
		return err
	}
	if !e.writerFailed {
		writer.Reset(io.Discard)
		chatGzipWriterPool.Put(writer)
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
