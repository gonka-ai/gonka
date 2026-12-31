package transport

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"sync"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/proto"

	"devshard/host"
	"devshard/transport/rpcpb"
	"devshard/transport/rpcpb/rpcpbconnect"
)

// chatReadyTimeout caps WaitReady for Chat, GetPayload and a timeout vote. A dead origin
// must not hold the attempt until InferenceTimeout or the caller's deadline.
// The validator's HTTP payload client keeps payloadFetchHeaderTimeout for
// dial, TLS, and response headers. Tests shorten this.
var chatReadyTimeout = 10 * time.Second

// Send implements user.HostClient. Opted-in Chat uses Connect frames that
// concatenate into one gzip stream, then the existing SSE parser.
func (c *RPCClient) Send(ctx context.Context, req host.HostRequest, stream io.Writer, receiptHandler func(*host.HostResponse)) (*host.HostResponse, error) {
	if !c.Uses(EndpointChat) || c.sessionChatClient() == nil {
		return c.HTTPClient.Send(ctx, req, stream, receiptHandler)
	}
	timeout := c.config.InferenceTimeout
	if req.Payload == nil {
		timeout = c.config.QueryTimeout
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	// Attach is async with SelectTransport / Start. A token-race Unauthenticated
	// retries once after WaitReady, before that attempt takes budget.
	// Admission is once per Send, matching HTTP: the retry must not spend a
	// second limiter token. A mid-stream Unauthenticated already wrote to the
	// client, so it is not retried and its peer budget stays spent.
	path := "/sessions/" + c.escrowID + "/chat/completions"
	if err := c.allowRequest(path); err != nil {
		return nil, err
	}
	var last error
	for attempt := 0; attempt < 2; attempt++ {
		if err := c.waitChatReady(ctx, path); err != nil {
			return nil, err
		}
		result, effects, err := c.sendChatOnce(ctx, req, stream, receiptHandler, path)
		if attempt == 0 && connect.CodeOf(err) == connect.CodeUnauthenticated && effects.clean() {
			c.conn.refundPeerBudget(rpcpbconnect.SessionServiceChatProcedure)
			last = err
			if sleepErr := sleepContext(ctx, unauthenticatedRetryDelay); sleepErr != nil {
				return nil, err
			}
			continue
		}
		return result, err
	}
	return nil, last
}

// chatAttemptEffects records what one Chat attempt already delivered. A
// retry is safe only when all three are still zero.
type chatAttemptEffects struct {
	frames  int
	wrote   int64
	receipt int
}

func (e chatAttemptEffects) clean() bool {
	return e.frames == 0 && e.wrote == 0 && e.receipt == 0
}

// countingWriter counts bytes that actually reach the client stream.
type countingWriter struct {
	io.Writer
	n *int64
}

func (w countingWriter) Write(p []byte) (int, error) {
	n, err := w.Writer.Write(p)
	if n > 0 && w.n != nil {
		*w.n += int64(n)
	}
	return n, err
}

func (w countingWriter) Flush() {
	if f, ok := w.Writer.(http.Flusher); ok {
		f.Flush()
	}
}

// waitChatReady bounds Attach. When this budget elapses and the caller is
// still waiting, the miss is a host transport failure. A caller cancel is not.
func (c *RPCClient) waitChatReady(ctx context.Context, path string) error {
	readyCtx, cancel := context.WithTimeout(ctx, chatReadyTimeout)
	defer cancel()
	err := c.WaitReady(readyCtx)
	if err == nil {
		return nil
	}
	if readyCtx.Err() != nil && ctx.Err() == nil {
		c.observeTransportFailure(path, err)
	}
	return err
}

func (c *RPCClient) sendChatOnce(ctx context.Context, req host.HostRequest, stream io.Writer, receiptHandler func(*host.HostResponse), path string) (*host.HostResponse, chatAttemptEffects, error) {
	var effects chatAttemptEffects
	ir, err := HostRequestToJSON(req)
	if err != nil {
		return nil, effects, fmt.Errorf("encode request: %w", err)
	}
	body, _, outboundHS, err := c.wrapInferenceRequest(ctx, req, ir)
	if err != nil {
		return nil, effects, err
	}
	env, err := c.signEnvelope(body)
	if err != nil {
		return nil, effects, err
	}
	if req.Payload == nil {
		size := proto.Size(env)
		if size > int(DefaultMaxBodySize) {
			return nil, effects, fmt.Errorf("%w: %d bytes exceeds %d", ErrHostRequestTooLarge, size, DefaultMaxBodySize)
		}
	}
	frames, err := c.chatFrameVerifier(req)
	if err != nil {
		return nil, effects, err
	}
	if err := c.conn.takePeerBudget(ctx, rpcpbconnect.SessionServiceChatProcedure); err != nil {
		return nil, effects, err
	}
	if !c.conn.acquireChatStream() {
		c.conn.refundPeerBudget(rpcpbconnect.SessionServiceChatProcedure)
		return nil, effects, connect.NewError(connect.CodeResourceExhausted, errors.New("too many concurrent streams"))
	}
	defer c.conn.releaseChatStream()

	creq, err := tokenRequest(ctx, c, env)
	if err != nil {
		c.conn.refundPeerBudget(rpcpbconnect.SessionServiceChatProcedure)
		return nil, effects, err
	}
	creq.Header().Set(HeaderMempoolChunks, "1")
	cs, err := c.sessionChatClient().Chat(ctx, creq)
	if err != nil {
		c.finishChatError(path, err)
		return nil, effects, err
	}
	defer func() { _ = cs.Close() }()
	if outboundHS != nil {
		c.markHeightSyncPropagated(outboundHS)
	}
	out := stream
	if stream != nil {
		out = countingWriter{Writer: stream, n: &effects.wrote}
	}
	if receiptHandler != nil {
		inner := receiptHandler
		receiptHandler = func(resp *host.HostResponse) {
			effects.receipt++
			inner(resp)
		}
	}
	result, err := c.parseChatStream(ctx, req.Nonce, cs, out, receiptHandler, frames, &effects)
	if err != nil && !errors.Is(err, ErrSSEStreamTruncated) && !errors.Is(err, ErrSSEEventTooLarge) && !errors.Is(err, ErrSSEStreamTooLarge) {
		c.finishChatError(path, err)
		return result, effects, err
	}
	if err == nil {
		c.observeResult(path, http.StatusOK)
	}
	return result, effects, err
}

// chatFrameVerifier checks the executor's frame signatures when the request
// names who may sign them. A Finalize or catch-up send has no answer to check.
// A payload that names a signer and omits the prompt hash is an error: the
// verifier would otherwise skip every frame.
func (c *RPCClient) chatFrameVerifier(req host.HostRequest) (*ChatFrameVerifier, error) {
	signerSet := req.FrameSignerAllowed != nil || req.FrameSignerAllowedAny != nil
	if req.Payload != nil && signerSet && len(req.PromptHash) == 0 {
		return nil, errors.New("chat frame verifier: prompt hash is empty")
	}
	if req.Payload == nil || !signerSet || len(req.PromptHash) == 0 {
		return nil, nil
	}
	v := NewChatFrameVerifier(c.escrowID, req.Nonce, req.PromptHash, req.FrameSignerAllowed)
	if req.FrameSignerAllowedAny != nil {
		v.SetAuthorizedAny(req.FrameSignerAllowedAny)
	}
	return v, nil
}

// finishChatError refunds a server quota rejection (those arrive on the first
// stream Receive, not from Chat) and grades an application status separately
// from a dial, reset, or EOF.
func (c *RPCClient) finishChatError(path string, err error) {
	if isQuotaResourceExhausted(err) && c.conn != nil {
		c.conn.refundPeerBudget(rpcpbconnect.SessionServiceChatProcedure)
	}
	c.observeConnect(path, err)
}

// observeConnect grades a Connect error the way HTTP grades a status line.
// A *connect.Error becomes that HTTP status. Dial, reset, and EOF stay a
// transport fault. A deadline is not a host fault.
func (c *RPCClient) observeConnect(path string, err error) {
	if err == nil || c == nil || c.HTTPClient == nil {
		return
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) || connect.CodeOf(err) == connect.CodeDeadlineExceeded {
		return
	}
	status, devshardCode, ok := connectResultStatus(err)
	if !ok {
		c.observeTransportFailure(path, err)
		return
	}
	body := ""
	var ce *connect.Error
	if errors.As(err, &ce) {
		body = ce.Message()
		if len(body) > maxErrorBodyBytes {
			body = body[:maxErrorBodyBytes]
		}
	}
	if shouldObserveUpstreamStatus(path, status, body, devshardCode, "") {
		c.observeResultWithBody(path, status, body, devshardCode, "")
	}
}

const (
	// maxZeroProgressChatFrames caps consecutive Chat frames that yield zero
	// decompressed bytes (for example, 5-byte empty DEFLATE stored blocks).
	maxZeroProgressChatFrames = 64
	// maxEmptyChatFrames caps Chat frames with an empty chunk across the
	// whole stream. A later decompressed byte does not reset it.
	maxEmptyChatFrames = 64
	// chatCompressedSlackBytes allows gzip header and framing overhead above
	// the decoded stream size limit.
	chatCompressedSlackBytes int64 = 1 << 20
)

// chatFrameWireMeta is the signature and per-event counts carried beside the
// gzip chunk. Those bytes are not in Chunk, so the compressed budget counts
// them on their own.
func chatFrameWireMeta(sig []byte, counts int) int64 {
	meta := int64(len(sig))
	if counts <= 0 {
		return meta
	}
	if int64(counts) > (math.MaxInt64-meta)/8 {
		return math.MaxInt64
	}
	return meta + int64(counts)*8
}

func saturatingAdd(used, extra int64) int64 {
	if extra <= 0 {
		return used
	}
	if used > math.MaxInt64-extra {
		return math.MaxInt64
	}
	return used + extra
}

var chatGzipReaderPool sync.Pool

// emptyGzipHeader is a minimal valid RFC 1952 header used to detach the
// underlying bufio.Reader from both gzip.Reader and its flate decompressor
// before returning the reader to chatGzipReaderPool.
var emptyGzipHeader = [10]byte{0x1f, 0x8b, 0x08, 0, 0, 0, 0, 0, 0, 0xff}

func acquireChatGzipReader(br *bufio.Reader) (*gzip.Reader, error) {
	if v := chatGzipReaderPool.Get(); v != nil {
		gz := v.(*gzip.Reader)
		if err := gz.Reset(br); err != nil {
			return nil, err
		}
		return gz, nil
	}
	return gzip.NewReader(br)
}

func releaseChatGzipReader(gz *gzip.Reader) {
	if gz == nil {
		return
	}
	_ = gz.Close()
	if err := gz.Reset(bytes.NewReader(emptyGzipHeader[:])); err == nil {
		chatGzipReaderPool.Put(gz)
	}
}

// preSSEFrameFailure keeps Frame diagnostics when the stream dies before
// gzip inflate. A stream that never delivered a frame still returns a bare error.
func preSSEFrameFailure(ctx context.Context, frames *ChatFrameVerifier, err error) (*host.HostResponse, error) {
	if frames != nil && frames.Check().Frames > 0 {
		frames.CloseAborted(ctx)
		return &host.HostResponse{ChatFrames: frames.Check()}, err
	}
	return nil, err
}

func (c *RPCClient) parseChatStream(ctx context.Context, inferenceID uint64, stream *connect.ServerStreamForClient[rpcpb.ChatFrame], streamWriter io.Writer, receiptHandler func(*host.HostResponse), frames *ChatFrameVerifier, effects *chatAttemptEffects) (*host.HostResponse, error) {
	cr := &countingReader{frames: frames}
	r := &chatFrameReader{
		stream:             stream,
		frames:             frames,
		effects:            effects,
		maxCompressedBytes: c.maxSSEStreamBytes() + chatCompressedSlackBytes,
		decompressed:       &cr.n,
	}
	br := bufio.NewReader(r)
	if _, err := br.Peek(1); err != nil {
		if errors.Is(err, io.EOF) {
			err = ErrSSEStreamTruncated
		}
		return preSSEFrameFailure(ctx, frames, err)
	}
	gz, err := acquireChatGzipReader(br)
	if err != nil {
		if errors.Is(err, ErrSSEStreamTooLarge) {
			return preSSEFrameFailure(ctx, frames, err)
		}
		return preSSEFrameFailure(ctx, frames, fmt.Errorf("%w: gzip header: %v", ErrSSEStreamTruncated, err))
	}
	defer releaseChatGzipReader(gz)
	cr.r = gz
	result, err := c.parseSSEResponse(ctx, inferenceID, cr, streamWriter, receiptHandler)
	if result != nil {
		result.StreamBytesRead = cr.n
		if frames != nil {
			if err != nil {
				frames.CloseAborted(ctx)
			} else {
				frames.CloseWithContext(ctx)
			}
			result.ChatFrames = frames.Check()
		}
	}
	if err != nil && result != nil {
		return result, err
	}
	return result, err
}

type chatFrameReader struct {
	stream             *connect.ServerStreamForClient[rpcpb.ChatFrame]
	frames             *ChatFrameVerifier
	effects            *chatAttemptEffects
	buf                []byte
	err                error
	maxCompressedBytes int64
	compressedBytes    int64
	decompressed       *int64
	lastDecompressed   int64
	zeroProgressFrames int
	emptyFrames        int
}

func (r *chatFrameReader) Read(p []byte) (int, error) {
	for len(r.buf) == 0 {
		if r.err != nil {
			return 0, r.err
		}
		if r.stream == nil || !r.stream.Receive() {
			if r.stream != nil {
				if err := r.stream.Err(); err != nil {
					r.err = err
					return 0, err
				}
			}
			r.err = io.EOF
			return 0, io.EOF
		}
		msg := r.stream.Msg()
		chunk := msg.GetChunk()
		if r.effects != nil {
			r.effects.frames++
		}
		r.compressedBytes = saturatingAdd(r.compressedBytes, saturatingAdd(int64(len(chunk)), chatFrameWireMeta(msg.GetSig(), len(msg.GetEventTokenCounts()))))
		maxCompressed := r.maxCompressedBytes
		if maxCompressed <= 0 {
			maxCompressed = DefaultMaxSSEStreamBytes + chatCompressedSlackBytes
		}
		if r.compressedBytes > maxCompressed {
			r.err = fmt.Errorf("%w: compressed stream exceeds %d byte limit", ErrSSEStreamTooLarge, maxCompressed)
			return 0, r.err
		}
		if len(chunk) == 0 {
			r.emptyFrames++
			if r.emptyFrames >= maxEmptyChatFrames {
				r.err = fmt.Errorf("%w: %d empty frames", ErrSSEStreamTooLarge, r.emptyFrames)
				return 0, r.err
			}
		}
		if r.decompressed != nil {
			cur := *r.decompressed
			if cur > r.lastDecompressed {
				r.lastDecompressed = cur
				r.zeroProgressFrames = 0
			} else {
				r.zeroProgressFrames++
				if r.zeroProgressFrames > maxZeroProgressChatFrames {
					r.err = fmt.Errorf("%w: %d consecutive frames produced no output", ErrSSEStreamTooLarge, r.zeroProgressFrames)
					return 0, r.err
				}
			}
		} else if len(chunk) == 0 {
			r.zeroProgressFrames++
			if r.zeroProgressFrames > maxZeroProgressChatFrames {
				r.err = fmt.Errorf("%w: %d consecutive empty frames", ErrSSEStreamTooLarge, r.zeroProgressFrames)
				return 0, r.err
			}
		}
		if r.frames != nil {
			r.frames.Frame(msg.GetSig(), msg.GetStreamBytes(), msg.GetTokenCount(), msg.GetTimestampUnixMs(), msg.GetEventTokenCounts())
		}
		if len(chunk) == 0 {
			continue
		}
		// Receive() is only called while len(r.buf) == 0, and r.buf is cleared
		// as soon as drained, so aliasing msg.GetChunk() is safe without copy.
		r.buf = chunk
	}
	n := copy(p, r.buf)
	r.buf = r.buf[n:]
	if len(r.buf) == 0 {
		r.buf = nil
	}
	return n, nil
}

// ChatBudgetWait reports how long a chat to this host would wait for the peer budget the host advertised; zero when it would go at once, chat does not use this connection, or the host advertised less than the network default.
func (c *RPCClient) ChatBudgetWait() time.Duration {
	if c == nil || c.conn == nil || !c.Uses(EndpointChat) {
		return 0
	}
	return c.conn.budget.wait(time.Now(), rpcpbconnect.SessionServiceChatProcedure)
}
