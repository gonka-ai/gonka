package transport

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	stdjson "encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	json "github.com/goccy/go-json"

	"devshard/bridge"
	"devshard/heightsync"
	"devshard/host"
	"devshard/internal/jsonshape"
	"devshard/internal/sseframe"
	"devshard/logging"
	"devshard/observability"
	"devshard/signing"
	"devshard/storage"
	"devshard/types"

	"common/chainoracle/blocks"
	"common/completionapi"
	"common/httpguard"

	devshardpkg "devshard"
)

var sharedTransports sync.Map

// See devshard/cmd/gateway/docs/race.md, "The outcome".
var upstreamRequestFaults = []error{
	bridge.ErrEscrowNotFound,
	types.ErrInvalidNonce,
	types.ErrNonceLimitExceeded,
	types.ErrInsufficientBalance,
	types.ErrSessionFinalizing,
	types.ErrPromptHashMismatch,
	types.ErrPayloadMismatch,
	types.ErrPostStateRootMismatch,
	types.ErrStateHashMismatch,
	types.ErrEscrowIDMismatch,
	types.ErrInvalidInferenceID,
}

func getTransport(baseURL string) *http.Transport {
	if t, ok := sharedTransports.Load(baseURL); ok {
		return t.(*http.Transport)
	}
	fallbackAddress := transportAddress(baseURL)
	// SSRF guard: baseURL is a participant-controlled peer URL. See devshard/docs/transport.md, "Dialing".
	dialer := httpguard.NewDialer()
	t := &http.Transport{
		MaxIdleConnsPerHost: 4,
		IdleConnTimeout:     120 * time.Second,
		TLSHandshakeTimeout: 10 * time.Second,
		DialContext:         DefaultHostConnectionTracker().TrackDialContext(dialer.DialContext, fallbackAddress),
	}
	actual, _ := sharedTransports.LoadOrStore(baseURL, t)
	return actual.(*http.Transport)
}

func DefaultRoutePrefix() string {
	return devshardpkg.DefaultRoutePrefix()
}

func transportAddress(baseURL string) string {
	parsed, err := url.Parse(strings.TrimSpace(baseURL))
	if err == nil && parsed != nil && parsed.Host != "" {
		return parsed.Hostname()
	}
	return strings.TrimSpace(baseURL)
}

// See devshard/docs/transport-streams.md, "Line and stream caps".
const DefaultMaxSSEEventBytes = MaxJSONResponseBytes

const DefaultMaxSSEStreamBytes int64 = 256 << 20

const sseReaderBufferSize = 64 << 10

const (
	sseReceiptField    = "devshard_receipt"
	sseMetaField       = "devshard_meta"
	sseHeightSyncField = "height_sync"
	sseLineLogBytes    = 256
)

// See devshard/docs/transport-streams.md, "Line and stream caps".
type sseStreamLogs struct {
	unexpectedLine   bool
	receipt          bool
	receiptUnmarshal bool
	metaUnmarshal    bool
}

const DefaultHeightSeedTimeout = 5 * time.Second

// ClientConfig: see devshard/docs/transport.md, "Grading a failure".
// See devshard/docs/transport.md, "Admission controller".
type ClientConfig struct {
	InferenceTimeout  time.Duration
	GossipTimeout     time.Duration
	VerifyTimeout     time.Duration
	QueryTimeout      time.Duration
	HeightSeedTimeout time.Duration
	StreamCallback    func(nonce uint64, line string)
	RoutePrefix       string
	MaxSSEEventBytes  int
	MaxSSEStreamBytes int64
	ParticipantKey    string
	Admission         RequestAdmissionController

	HeightSync                  *heightsync.AnchorScheduler
	HeightSyncLogOracle         blocks.BlockOracle
	HeightSyncPeerTips          *HeightSyncPeerTips
	HeightSyncRequestMutateHook func(sec *heightsync.HeightSyncSection, nonce uint64)

	RPCEndpoints            EndpointSet
	AllowRetiredHTTPSession bool
	RPCMaxConnsPerPeer      int
	RPCAdoption             *PeerRPCAdoption
	ChatCompressMinBytes    int
}

type RequestAdmissionController interface {
	AllowRequest(participantKey, path string) error
	ObserveResult(participantKey, path string, statusCode int)
	ObserveTransportFailure(participantKey, path string, err error)
}

type requestAdmissionBodyObserver interface {
	ObserveResultWithBody(participantKey, path string, statusCode int, body, devshardError, routerError string)
}

var ErrSSEStreamTruncated = errors.New("sse stream ended without [DONE] or devshard_receipt")

var ErrSSEEventTooLarge = errors.New("sse event exceeds size limit")

var ErrSSEStreamTooLarge = errors.New("sse stream exceeds size limit")

const MaxJSONResponseBytes = 16 << 20

var ErrResponseBodyTooLarge = errors.New("response body exceeds size limit")

// See devshard/docs/transport-streams.md, "A JSON answer to a streaming request".
func readBoundedResponseBody(body io.Reader, max int64) ([]byte, error) {
	if body == nil {
		return nil, nil
	}
	read, err := io.ReadAll(io.LimitReader(body, max+1))
	if err != nil {
		return nil, err
	}
	if int64(len(read)) > max {
		return nil, fmt.Errorf("%w: %d byte limit", ErrResponseBodyTooLarge, max)
	}
	return read, nil
}

const maxErrorBodyBytes = 64 << 10

func readErrorBody(body io.Reader) string {
	if body == nil {
		return ""
	}
	read, _ := io.ReadAll(io.LimitReader(body, maxErrorBodyBytes))
	return string(read)
}

type UpstreamStatusError struct {
	Path          string
	StatusCode    int
	Body          string
	DevshardError string
	RouterError   string
	Headers       map[string]string
}

func (e *UpstreamStatusError) Error() string {
	if e == nil {
		return "upstream status error"
	}
	if e.Body == "" {
		return fmt.Sprintf("http %s: status %d", e.Path, e.StatusCode)
	}
	return fmt.Sprintf("http %s: status %d: %s", e.Path, e.StatusCode, e.Body)
}

func IsUpstreamEscrowNotFound(err error) bool {
	if status, code, message, ok := ConnectApplicationStatus(err); ok {
		if strings.EqualFold(strings.TrimSpace(code), DevshardErrorEscrowNotFound) {
			return true
		}
		return status == http.StatusInternalServerError && strings.Contains(message, "escrow not found")
	}
	var ue *UpstreamStatusError
	if !errors.As(err, &ue) {
		return false
	}
	return ue.StatusCode == http.StatusInternalServerError &&
		strings.Contains(ue.Body, "escrow not found")
}

func IsUpstreamRequestFault(err error) bool {
	var ue *UpstreamStatusError
	if !errors.As(err, &ue) || ue.StatusCode < http.StatusInternalServerError {
		return false
	}
	for _, fault := range upstreamRequestFaults {
		if strings.Contains(ue.Body, fault.Error()) {
			return true
		}
	}
	return false
}

func IsSessionNotFound(err error) bool {
	if status, _, message, ok := ConnectApplicationStatus(err); ok {
		return status == http.StatusNotFound && strings.Contains(message, "session not found")
	}
	var ue *UpstreamStatusError
	if !errors.As(err, &ue) {
		return false
	}
	return ue.StatusCode == http.StatusNotFound && strings.Contains(ue.Body, "session not found")
}

func IsTransientWriteError(err error) bool {
	if err == nil {
		return false
	}
	var status *UpstreamStatusError
	if errors.As(err, &status) {
		return false
	}
	return errors.Is(err, net.ErrClosed) ||
		errors.Is(err, syscall.EPIPE) ||
		errors.Is(err, syscall.ECONNRESET) ||
		errors.Is(err, syscall.ECONNREFUSED)
}

func DefaultClientConfig() ClientConfig {
	return ClientConfig{
		InferenceTimeout:  30 * time.Minute,
		GossipTimeout:     10 * time.Second,
		VerifyTimeout:     3 * time.Minute,
		QueryTimeout:      30 * time.Second,
		HeightSeedTimeout: DefaultHeightSeedTimeout,
		RoutePrefix:       DefaultRoutePrefix(),
	}
}

// See devshard/docs/transport.md, "Routes and clients".
type HTTPClient struct {
	baseURL     string
	routePrefix string
	escrowID    string
	signer      signing.Signer
	http        *http.Client
	config      ClientConfig

	heightSync          *heightsync.AnchorScheduler
	heightSyncAudit     *heightsync.AuditRing
	heightSyncLogOracle blocks.BlockOracle
	heightSyncPeerTips  *HeightSyncPeerTips
	heightSyncVerifier  signing.Verifier

	oneShot *oneShotHooks

	admissionOff atomic.Bool
}

type oneShotHooks struct {
	mu               sync.Mutex
	heightSyncMutate func(*heightsync.HeightSyncSection, uint64)
}

func (c *HTTPClient) CatalogHealthzURL() string {
	if c == nil {
		return ""
	}
	version, err := devshardpkg.VersionForRoutePrefix(c.routePrefix)
	if err != nil || strings.TrimSpace(version) == "" {
		return ""
	}
	base := strings.TrimRight(strings.TrimSpace(c.baseURL), "/")
	if base == "" {
		return ""
	}
	return base + devshardpkg.VersionedRoutePrefix(version) + "/healthz"
}

func NewHTTPClient(baseURL, escrowID string, signer signing.Signer, cfgs ...ClientConfig) *HTTPClient {
	cfg := DefaultClientConfig()
	if len(cfgs) > 0 {
		cfg = cfgs[0]
	}
	if cfg.RoutePrefix == "" {
		cfg.RoutePrefix = DefaultRoutePrefix()
	}
	hc := &HTTPClient{
		baseURL:     baseURL,
		routePrefix: cfg.RoutePrefix,
		escrowID:    escrowID,
		signer:      signer,
		http: &http.Client{
			Transport:     DefaultHostConnectionTracker().WrapRoundTripper(getTransport(baseURL)),
			CheckRedirect: noFollowRedirects,
		},
		config:              cfg,
		heightSync:          cfg.HeightSync,
		heightSyncLogOracle: cfg.HeightSyncLogOracle,
		heightSyncVerifier:  signing.NewSecp256k1Verifier(),
		oneShot:             &oneShotHooks{},
	}
	if cfg.HeightSync != nil {
		hc.heightSyncAudit = heightsync.NewAuditRing(0)
	}
	if cfg.HeightSyncPeerTips != nil {
		hc.heightSyncPeerTips = cfg.HeightSyncPeerTips
	} else if cfg.HeightSync != nil {
		hc.heightSyncPeerTips = NewHeightSyncPeerTips()
	}
	return hc
}

// See devshard/docs/transport.md, "Dialing".
func noFollowRedirects(*http.Request, []*http.Request) error {
	return http.ErrUseLastResponse
}

// See devshard/docs/transport.md, "Client clones".
func (c *HTTPClient) cloneSharing() *HTTPClient {
	cp := &HTTPClient{
		baseURL:             c.baseURL,
		routePrefix:         c.routePrefix,
		escrowID:            c.escrowID,
		signer:              c.signer,
		http:                c.http,
		config:              c.config,
		heightSync:          c.heightSync,
		heightSyncAudit:     c.heightSyncAudit,
		heightSyncLogOracle: c.heightSyncLogOracle,
		heightSyncPeerTips:  c.heightSyncPeerTips,
		heightSyncVerifier:  c.heightSyncVerifier,
		oneShot:             c.oneShot,
	}
	cp.admissionOff.Store(c.admissionOff.Load())
	return cp
}

func (c *HTTPClient) Close() {}

func (c *HTTPClient) BaseURL() string {
	if c == nil {
		return ""
	}
	return c.baseURL
}

func (c *HTTPClient) RoutePrefix() string {
	if c == nil {
		return ""
	}
	return c.routePrefix
}

func (c *HTTPClient) WithoutAdmission() any {
	if c == nil {
		return (*HTTPClient)(nil)
	}
	cp := c.cloneSharing()
	cp.admissionOff.Store(true)
	return cp
}

func (c *HTTPClient) ClearAdmission() {
	if c == nil {
		return
	}
	c.admissionOff.Store(true)
}

func (c *HTTPClient) admissionController() RequestAdmissionController {
	if c == nil || c.admissionOff.Load() {
		return nil
	}
	return c.config.Admission
}

func (c *HTTPClient) signatureHeader() string {
	return HeaderSignature
}

func (c *HTTPClient) timestampHeader() string {
	return HeaderTimestamp
}

// See devshard/docs/peer-connections.md, "Clones with another signer".
func (c *HTTPClient) cloneWithSigner(signer signing.Signer, timeout time.Duration) *HTTPClient {
	cfg := c.config
	cfg.Admission = nil
	if timeout > 0 {
		cfg.QueryTimeout = timeout
		cfg.GossipTimeout = timeout
	}
	return NewHTTPClient(c.baseURL, c.escrowID, signer, cfg)
}

func (c *HTTPClient) post(ctx context.Context, path string, timeout time.Duration, req, resp any) error {
	return c.postJSON(ctx, path, timeout, req, resp, false)
}

// See devshard/docs/transport.md, "Retries over HTTP".
func (c *HTTPClient) postOnce(ctx context.Context, path string, timeout time.Duration, req, resp any) error {
	return c.postJSON(ctx, path, timeout, req, resp, true)
}

func (c *HTTPClient) postJSON(ctx context.Context, path string, timeout time.Duration, req, resp any, once bool) error {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	body, err := json.Marshal(req)
	if err != nil {
		return fmt.Errorf("marshal request: %w", err)
	}
	var respBody []byte
	if once {
		respBody, err = c.doPostOnce(ctx, path, body, resp == nil)
	} else {
		respBody, err = c.doPost(ctx, path, body, resp == nil)
	}
	if err != nil {
		return err
	}
	if resp != nil {
		return decodeTxListJSON(respBody, resp)
	}
	return nil
}

func (c *HTTPClient) get(ctx context.Context, path string, timeout time.Duration, resp any) error {
	return c.getBounded(ctx, path, timeout, 0, resp)
}

func (c *HTTPClient) getBounded(ctx context.Context, path string, timeout time.Duration, maxBody int64, resp any) error {
	body, err := c.getBoundedBody(ctx, path, timeout, maxBody)
	if err != nil {
		return err
	}
	return decodeTxListJSON(body, resp)
}

func (c *HTTPClient) getBoundedBody(ctx context.Context, path string, timeout time.Duration, maxBody int64) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	url := fmt.Sprintf("%s%s%s", c.baseURL, c.routePrefix, path)
	return c.doGet(ctx, url, maxBody)
}

func (c *HTTPClient) errIfRetiredHTTP() error {
	if c == nil || c.config.AllowRetiredHTTPSession {
		return nil
	}
	return ErrHTTPSessionRetired
}

func (c *HTTPClient) Send(ctx context.Context, req host.HostRequest, stream io.Writer, receiptHandler func(*host.HostResponse)) (*host.HostResponse, error) {
	if err := c.errIfRetiredHTTP(); err != nil {
		return nil, err
	}
	timeout := c.config.InferenceTimeout
	if req.Payload == nil {
		timeout = c.config.QueryTimeout
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	ir, err := HostRequestToJSON(req)
	if err != nil {
		return nil, fmt.Errorf("encode request: %w", err)
	}

	body, contentType, outboundHS, err := c.wrapInferenceRequest(ctx, req, ir)
	if err != nil {
		return nil, err
	}
	if req.Payload == nil && len(body) > MaxHostRequestBytes {
		return nil, fmt.Errorf("%w: %d bytes exceeds %d", ErrHostRequestTooLarge, len(body), MaxHostRequestBytes)
	}

	resp, err := c.doPostRaw(ctx, "/sessions/"+c.escrowID+"/chat/completions", body, contentType)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if outboundHS != nil && resp.StatusCode >= 200 && resp.StatusCode < 300 {
		c.markHeightSyncPropagated(outboundHS)
	}

	respContentType := resp.Header.Get("Content-Type")
	if strings.HasPrefix(respContentType, "text/event-stream") {
		cr := &countingReader{r: resp.Body}
		result, err := c.parseSSEResponse(ctx, req.Nonce, cr, stream, receiptHandler)
		if result != nil {
			result.StreamBytesRead = cr.n
		}
		if err != nil && result != nil {
			return result, err
		}
		return result, err
	}

	respBody, err := readBoundedResponseBody(resp.Body, MaxJSONResponseBytes)
	if err != nil {
		return nil, err
	}
	var respJSON InferenceResponse
	if err := decodeTxListJSON(respBody, &respJSON); err != nil {
		return nil, fmt.Errorf("unmarshal response: %w", err)
	}
	response, err := HostResponseFromJSON(respJSON)
	if err != nil {
		return nil, err
	}
	if receiptHandler != nil {
		receiptHandler(response)
	}
	return response, nil
}

// See devshard/docs/transport-streams.md, "The SSE reader".
// See devshard/docs/transport-streams.md, "The tail after [DONE]".
// See devshard/docs/transport-streams.md, "How a stream ends".
func (c *HTTPClient) parseSSEResponse(ctx context.Context, inferenceID uint64, r io.Reader, stream io.Writer, receiptHandler func(*host.HostResponse)) (*host.HostResponse, error) {
	br := bufio.NewReaderSize(r, sseReaderBufferSize)
	maxLine := c.maxSSEEventBytes()
	maxStream := c.maxSSEStreamBytes()
	var streamBytes int64
	var result host.HostResponse
	var writeErrLogged bool
	var streamLogs sseStreamLogs
	var sawTerminator bool
	var sawDone bool
	var forwardedInference bool
	var sawMeta bool
	var pendingMeta bool
	var chunkedMeta bool
	mempool := sseMempoolRetention{escrowID: c.escrowID, inferenceID: inferenceID, replaceFrom: maxSSEMempoolEntries - 1}
	received := completionapi.NewReceivedResponseHasher()
	defer func() { result.ReceivedResponseHashes = received.Sums() }()
	notifier, _ := r.(interface{ NoteEvent([]byte) })
	if check, ok := r.(interface{ hasVerifier() bool }); ok && !check.hasVerifier() {
		notifier = nil
	}
	var event []byte

	for {
		raw, readErr := readBoundedSSELine(br, maxLine)
		if len(raw) > 0 {
			streamBytes += int64(len(raw))
			if notifier != nil {
				if len(event)+len(raw) > maxLine {
					event = nil
					logging.Warn("sse_event_too_large", "subsystem", "transport", "escrow", c.escrowID, "limit_bytes", maxLine)
					return &result, fmt.Errorf("%w: multi-line event exceeds %d byte limit", ErrSSEEventTooLarge, maxLine)
				}
				event = append(event, raw...)
			}
			line := string(bytes.TrimRight(raw, "\r\n"))
			if err := c.handleSSELine(line, stream, received, receiptHandler, &result, &writeErrLogged, &streamLogs, &sawTerminator, &sawDone, &forwardedInference, &sawMeta, &pendingMeta, &chunkedMeta, &mempool); err != nil {
				return &result, err
			}
			if notifier != nil && sseframe.EndsWithEvent(event) {
				notifier.NoteEvent(event)
				event = nil
			}
			if streamBytes > maxStream {
				logging.Warn("sse_stream_too_large", "subsystem", "transport", "escrow", c.escrowID, "limit_bytes", maxStream)
				return &result, fmt.Errorf("%w: %d byte limit", ErrSSEStreamTooLarge, maxStream)
			}
		}
		if readErr != nil {
			if errors.Is(readErr, ErrSSEEventTooLarge) {
				logging.Warn("sse_event_too_large", "subsystem", "transport", "escrow", c.escrowID, "limit_bytes", maxLine)
				return &result, readErr
			}
			if errors.Is(readErr, io.ErrUnexpectedEOF) {
				if ctxErr := ctx.Err(); ctxErr != nil {
					return &result, fmt.Errorf("read SSE stream: %w", ctxErr)
				}
				return &result, ErrSSEStreamTruncated
			}
			if readErr == io.EOF {
				if ctxErr := ctx.Err(); ctxErr != nil && !sawMeta {
					return &result, fmt.Errorf("read SSE stream: %w", ctxErr)
				}
				if !sawTerminator || pendingMeta {
					return &result, ErrSSEStreamTruncated
				}
				if forwardedInference && !sawDone {
					logging.Error("sse_content_without_done",
						"subsystem", "transport",
						"escrow", c.escrowID,
						"nonce", result.Nonce,
						"has_receipt", len(result.Receipt) > 0,
					)
				}
				return &result, nil
			}
			return &result, fmt.Errorf("read SSE stream: %w", readErr)
		}
	}
}

func (c *HTTPClient) maxSSEEventBytes() int {
	if c != nil && c.config.MaxSSEEventBytes > 0 {
		return c.config.MaxSSEEventBytes
	}
	return DefaultMaxSSEEventBytes
}

func (c *HTTPClient) maxSSEStreamBytes() int64 {
	if c != nil && c.config.MaxSSEStreamBytes > 0 {
		return c.config.MaxSSEStreamBytes
	}
	return DefaultMaxSSEStreamBytes
}

// See devshard/docs/transport-streams.md, "Line and stream caps".
func readBoundedSSELine(br *bufio.Reader, max int) ([]byte, error) {
	if max <= 0 {
		max = DefaultMaxSSEEventBytes
	}
	var buf []byte
	for {
		fragment, err := br.ReadSlice('\n')
		if err == nil && buf == nil {
			if len(fragment) > max {
				return nil, fmt.Errorf("%w: %d byte limit", ErrSSEEventTooLarge, max)
			}
			return fragment, nil
		}
		if len(fragment) > 0 {
			if len(buf)+len(fragment) > max {
				return nil, fmt.Errorf("%w: %d byte limit", ErrSSEEventTooLarge, max)
			}
			buf = append(buf, fragment...)
		}
		switch {
		case err == nil:
			return buf, nil
		case errors.Is(err, bufio.ErrBufferFull):
			continue
		case errors.Is(err, io.EOF):
			if len(buf) == 0 {
				return nil, io.EOF
			}
			return buf, io.EOF
		default:
			return nil, err
		}
	}
}

func (c *HTTPClient) handleSSELine(
	line string,
	stream io.Writer,
	received *completionapi.ReceivedResponseHasher,
	receiptHandler func(*host.HostResponse),
	result *host.HostResponse,
	writeErrLogged *bool,
	streamLogs *sseStreamLogs,
	sawTerminator, sawDone, forwardedInference, sawMeta, pendingMeta, chunkedMeta *bool,
	mempool *sseMempoolRetention,
) error {
	forward := func(event string) {
		if event == "data" && forwardedInference != nil {
			*forwardedInference = true
		}
		received.Add(line)
		if err := writeSSELine(stream, line); err != nil && !*writeErrLogged {
			*writeErrLogged = true
			logging.Warn("sse_write_failed", "subsystem", "transport", "escrow", c.escrowID, "event", event, "error", err)
		}
	}
	data, isData := completionapi.CutDataPayload(line)
	if !isData {
		received.Add(line)
		if line != "" && !strings.HasPrefix(line, completionapi.CommentPrefix) && !streamLogs.unexpectedLine {
			switch {
			case strings.HasPrefix(line, completionapi.EventField), strings.HasPrefix(line, completionapi.IDField), strings.HasPrefix(line, completionapi.RetryField):
			default:
				streamLogs.unexpectedLine = true
				lineLen, lineHex := sseLineBytesForLog(line)
				logging.Warn("sse_unexpected_line", "subsystem", "transport", "escrow", c.escrowID, "line_prefix", truncate(line, 120), "line_len", lineLen, "line_hex", lineHex)
			}
		}
		return nil
	}
	if completionapi.IsExactDonePayload(data) {
		*sawTerminator = true
		if sawDone != nil {
			*sawDone = true
		}
		forward("[DONE]")
		return nil
	}
	postDone := sawDone != nil && *sawDone

	if !strings.Contains(data, "devshard_") && !strings.Contains(data, `\u`) {
		if postDone {
			return nil
		}
		forward("data")
		return nil
	}
	raw := []byte(data)
	if !stdjson.Valid(raw) {
		if postDone {
			return nil
		}
		forward("data")
		return nil
	}
	var receiptRaw, heightSyncRaw, metaRaw []byte
	jsonshape.Object(raw, func(key, value []byte) bool {
		switch {
		case jsonshape.KeyEqual(key, sseReceiptField):
			receiptRaw = value
		case jsonshape.KeyEqual(key, sseHeightSyncField):
			heightSyncRaw = value
		case jsonshape.KeyEqual(key, sseMetaField):
			metaRaw = value
		}
		return true
	})

	if receiptRaw != nil {
		const key = sseReceiptField
		*sawTerminator = true
		var receipt DevshardReceiptEvent
		if err := json.Unmarshal(receiptRaw, &receipt); err != nil {
			if !streamLogs.receiptUnmarshal {
				streamLogs.receiptUnmarshal = true
				logging.Warn("sse_receipt_unmarshal_failed", "subsystem", "transport", "escrow", c.escrowID, "event_key", key, "error", err)
			}
		} else {
			if receipt.MempoolChunks {
				*chunkedMeta = true
				*pendingMeta = true
			}
			hostLabel := c.config.ParticipantKey
			if len(hostLabel) > 8 {
				hostLabel = hostLabel[len(hostLabel)-8:]
			}
			if !streamLogs.receipt {
				streamLogs.receipt = true
				logging.Info("sse_devshard_receipt",
					"subsystem", "transport",
					"escrow", c.escrowID,
					"host", hostLabel,
					"event_key", key,
					"nonce", receipt.Nonce,
					"has_state_sig", len(receipt.StateSig) > 0,
					"state_sig_bytes", len(receipt.StateSig),
					"has_state_hash", len(receipt.StateHash) > 0,
					"state_hash_bytes", len(receipt.StateHash),
					"has_executor_receipt", len(receipt.Receipt) > 0,
					"executor_receipt_bytes", len(receipt.Receipt),
					"confirmed_at", receipt.ConfirmedAt,
				)
			}
			result.StateSig = receipt.StateSig
			result.StateHash = receipt.StateHash
			result.Nonce = receipt.Nonce
			result.Receipt = receipt.Receipt
			result.ConfirmedAt = receipt.ConfirmedAt
			result.ObservedHeight = receipt.ObservedHeight
			result.ObservedBlockHash = receipt.ObservedBlockHash
			result.ObservedTimeMs = receipt.ObservedTimeMs
		}
		if heightSyncRaw != nil && !bytes.Equal(heightSyncRaw, []byte("null")) {
			var hs heightsync.HeightSyncSection
			if err := json.Unmarshal(heightSyncRaw, &hs); err == nil {
				hs.Direction = "response"
				c.ingestResponseHeightSync(&hs, result.Nonce, "SSE devshard_receipt line")
				result.HasEnvelope = true
				if hs.MainnetHeight > 0 {
					result.EnvelopeHeight = uint64(hs.MainnetHeight)
				}
			}
		}
		if receiptHandler != nil {
			receiptHandler(result)
		}
		return nil
	}

	if metaRaw != nil {
		if *chunkedMeta && *sawMeta {
			return errors.New("SSE mempool metadata after final chunk")
		}
		var meta DevshardMetaEvent
		if *chunkedMeta {
			trimmed := bytes.TrimSpace(metaRaw)
			if len(trimmed) == 0 || trimmed[0] != '{' {
				return errors.New("invalid SSE mempool metadata")
			}
		}
		if err := meta.UnmarshalJSON(metaRaw); err != nil {
			if *chunkedMeta || (errors.Is(err, types.ErrDecodeLimit) && len(result.Receipt) == 0) {
				return fmt.Errorf("decode SSE mempool: %w", err)
			}
			if !streamLogs.metaUnmarshal {
				streamLogs.metaUnmarshal = true
				logging.Warn("sse_meta_unmarshal_failed", "subsystem", "transport", "escrow", c.escrowID, "event_key", sseMetaField, "error", err)
			}
		} else if *chunkedMeta {
			for i, tx := range meta.Mempool {
				if err := types.CheckDevshardTx(tx); err != nil {
					return fmt.Errorf("decode SSE mempool transaction %d: %w", i, err)
				}
			}
			result.Mempool = mempool.append(result.Mempool, decodeHostMempool(meta.Mempool))
		} else {
			result.Mempool = decodeHostMempool(meta.Mempool)
		}
		*pendingMeta = *chunkedMeta && meta.More
		if !*pendingMeta {
			if sawMeta != nil {
				*sawMeta = true
			}
			received.MarkComplete()
		}
		return nil
	}

	if postDone {
		return nil
	}
	forward("data")
	return nil
}

func writeSSELine(w io.Writer, line string) error {
	if w == nil {
		return nil
	}
	if _, err := fmt.Fprintf(w, "%s\n\n", line); err != nil {
		return err
	}
	if f, ok := w.(http.Flusher); ok {
		f.Flush()
	}
	return nil
}

type countingReader struct {
	r      io.Reader
	n      int64
	frames *ChatFrameVerifier
}

func (cr *countingReader) Read(p []byte) (int, error) {
	n, err := cr.r.Read(p)
	cr.n += int64(n)
	if cr.frames != nil && n > 0 {
		cr.frames.Write(p[:n])
	}
	return n, err
}

func (cr *countingReader) NoteEvent(ev []byte) {
	if cr.frames != nil {
		cr.frames.NoteEvent(ev)
	}
}

func (cr *countingReader) hasVerifier() bool {
	return cr != nil && cr.frames != nil
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "..."
}

func sseLineBytesForLog(line string) (int, string) {
	n := len(line)
	if n > sseLineLogBytes {
		line = line[:sseLineLogBytes]
	}
	return n, hex.EncodeToString([]byte(line))
}

func (c *HTTPClient) GossipNonce(ctx context.Context, nonce uint64, stateHash, stateSig []byte, slotID uint32) error {
	if err := c.errIfRetiredHTTP(); err != nil {
		return err
	}
	return c.post(ctx, "/sessions/"+c.escrowID+"/gossip/nonce", c.config.GossipTimeout,
		GossipNonceRequest{Nonce: nonce, StateHash: stateHash, StateSig: stateSig, SlotID: slotID}, nil)
}

func (c *HTTPClient) GossipTxs(ctx context.Context, txs []*types.DevshardTx) error {
	if err := c.errIfRetiredHTTP(); err != nil {
		return err
	}
	txBytes, err := DevshardTxsToBytes(txs)
	if err != nil {
		return fmt.Errorf("%w: encode txs: %w", types.ErrGossipBatchRejected, err)
	}
	return gossipBatchError(c.post(ctx, "/sessions/"+c.escrowID+"/gossip/txs", c.config.GossipTimeout,
		GossipTxsRequest{Txs: txBytes}, nil))
}

func (c *HTTPClient) SendVerifyTimeout(ctx context.Context, req VerifyTimeoutRequest) (*VerifyTimeoutResponse, error) {
	if err := c.errIfRetiredHTTP(); err != nil {
		return nil, err
	}
	var resp VerifyTimeoutResponse
	if err := c.post(ctx, "/sessions/"+c.escrowID+"/verify-timeout", c.config.VerifyTimeout, req, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

func (c *HTTPClient) SendVerifyErrorMiss(ctx context.Context, req VerifyErrorMissRequest) (*VerifyErrorMissResponse, error) {
	if err := c.errIfRetiredHTTP(); err != nil {
		return nil, err
	}
	var resp VerifyErrorMissResponse
	if err := c.post(ctx, "/sessions/"+c.escrowID+"/verify-error-miss", c.config.VerifyTimeout, req, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

func (c *HTTPClient) ChallengeReceipt(ctx context.Context, inferenceID uint64, payload *host.InferencePayload, diffs []types.Diff) ([]byte, []*types.DevshardTx, error) {
	if err := c.errIfRetiredHTTP(); err != nil {
		return nil, nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, c.config.VerifyTimeout)
	defer cancel()

	body, err := recordRefusalBody(false, ctx, func() ([]byte, error) {
		djList := make([]DiffJSON, len(diffs))
		for i, d := range diffs {
			dj, err := DiffToJSON(d)
			if err != nil {
				return nil, fmt.Errorf("encode diff %d: %w", i, err)
			}
			djList[i] = dj
		}
		req := ChallengeReceiptRequest{
			InferenceID:     inferenceID,
			Payload:         PayloadToJSON(payload),
			Diffs:           djList,
			ProtocolVersion: types.StartProtocolVersion(diffs),
		}
		body, err := json.Marshal(req)
		if err != nil {
			return nil, fmt.Errorf("marshal: %w", err)
		}
		return body, nil
	})
	if err != nil {
		return nil, nil, err
	}
	respBody, err := c.doPost(ctx, "/sessions/"+c.escrowID+"/challenge-receipt", body, false)
	if err != nil {
		return nil, nil, err
	}
	var resp ChallengeReceiptResponse
	if err := decodeTxListJSON(respBody, &resp); err != nil {
		return nil, nil, fmt.Errorf("unmarshal: %w", err)
	}
	mempool := decodeHostMempool(resp.Mempool)
	return resp.Receipt, mempool, nil
}

func (c *HTTPClient) ChallengeReceiptWires(ctx context.Context, inferenceID uint64, payload *host.InferencePayload, diffs []types.DiffWire, _ host.WireReload) ([]byte, []*types.DevshardTx, error) {
	if err := c.errIfRetiredHTTP(); err != nil {
		return nil, nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, c.config.VerifyTimeout)
	defer cancel()

	body, err := recordRefusalBody(false, ctx, func() ([]byte, error) {
		djList := make([]DiffJSON, len(diffs))
		for i, d := range diffs {
			djList[i] = DiffJSON{
				Nonce:         d.Nonce,
				Txs:           DiffWireTxs(d.Nonce, d.Txs),
				UserSig:       d.UserSig,
				PostStateRoot: d.PostStateRoot,
			}
		}
		encoded, err := json.Marshal(ChallengeReceiptRequest{
			InferenceID: inferenceID,
			Payload:     PayloadToJSON(payload),
			Diffs:       djList,
		})
		if err != nil {
			return nil, fmt.Errorf("marshal: %w", err)
		}
		return encoded, nil
	})
	if err != nil {
		return nil, nil, err
	}
	respBody, err := c.doPost(ctx, "/sessions/"+c.escrowID+"/challenge-receipt", body, false)
	if err != nil {
		return nil, nil, err
	}
	var resp ChallengeReceiptResponse
	if err := decodeTxListJSON(respBody, &resp); err != nil {
		return nil, nil, fmt.Errorf("unmarshal: %w", err)
	}
	mempool := decodeHostMempool(resp.Mempool)
	return resp.Receipt, mempool, nil
}

func (c *HTTPClient) ChallengeCatchUp(ctx context.Context, inferenceID uint64, diffs []types.DiffWire, protocolVersion string) error {
	send, err := c.PrepareChallengeCatchUp(inferenceID, diffs, nil, protocolVersion)
	if err != nil {
		return err
	}
	return send(ctx)
}

func (c *HTTPClient) PrepareChallengeCatchUp(inferenceID uint64, diffs []types.DiffWire, _ host.WireReload, protocolVersion string) (func(context.Context) error, error) {
	if err := c.errIfRetiredHTTP(); err != nil {
		return nil, err
	}
	body, err := recordRefusalBody(true, nil, func() ([]byte, error) {
		djList := make([]DiffJSON, len(diffs))
		for i, d := range diffs {
			djList[i] = DiffJSON{
				Nonce:         d.Nonce,
				Txs:           DiffWireTxs(d.Nonce, d.Txs),
				UserSig:       d.UserSig,
				PostStateRoot: d.PostStateRoot,
			}
		}
		body, err := json.Marshal(ChallengeReceiptRequest{
			InferenceID:     inferenceID,
			Diffs:           djList,
			ProtocolVersion: protocolVersion,
		})
		if err != nil {
			return nil, fmt.Errorf("marshal: %w", err)
		}
		return body, nil
	})
	if err != nil {
		return nil, err
	}
	return func(ctx context.Context) error {
		ctx, cancel := context.WithTimeout(ctx, c.config.VerifyTimeout)
		defer cancel()
		_, err := c.doPost(ctx, "/sessions/"+c.escrowID+"/challenge-receipt", body, true)
		return err
	}, nil
}

func (c *HTTPClient) VerifyTimeout(ctx context.Context, inferenceID uint64, reason types.TimeoutReason, payload *host.InferencePayload, diffs []types.Diff, artifacts host.TimeoutArtifacts) (bool, []byte, uint32, []*types.DevshardTx, string, error) {
	var djList []DiffJSON
	if len(diffs) > 0 {
		djList = make([]DiffJSON, len(diffs))
		for i, d := range diffs {
			dj, err := DiffToJSON(d)
			if err != nil {
				return false, nil, 0, nil, "", fmt.Errorf("encode diff %d: %w", i, err)
			}
			djList[i] = dj
		}
	}
	resp, err := c.SendVerifyTimeout(ctx, VerifyTimeoutRequest{
		InferenceID: inferenceID,
		Reason:      TimeoutReasonToString(reason),
		Payload:     timeoutVotePayload(reason, payload),
		Diffs:       djList,
	})
	if err != nil {
		return false, nil, 0, nil, "", err
	}
	mempool := decodeHostMempool(resp.Mempool)
	return resp.Accept, resp.Signature, resp.VoterSlot, mempool, resp.RejectCause, nil
}

func (c *HTTPClient) VerifyErrorMiss(ctx context.Context, inferenceID uint64, diffs []types.Diff, artifacts host.TimeoutArtifacts) (bool, []byte, uint32, []*types.DevshardTx, string, error) {
	var djList []DiffJSON
	if len(diffs) > 0 {
		djList = make([]DiffJSON, len(diffs))
		for i, d := range diffs {
			dj, err := DiffToJSON(d)
			if err != nil {
				return false, nil, 0, nil, "", fmt.Errorf("encode diff %d: %w", i, err)
			}
			djList[i] = dj
		}
	}
	resp, err := c.SendVerifyErrorMiss(ctx, VerifyErrorMissRequest{
		InferenceID:     inferenceID,
		Diffs:           djList,
		FinishTx:        artifacts.FinishTx,
		ResponsePayload: artifacts.ResponsePayload,
	})
	if err != nil {
		return false, nil, 0, nil, "", err
	}
	mempool := decodeHostMempool(resp.Mempool)
	return resp.Accept, resp.Signature, resp.VoterSlot, mempool, resp.RejectCause, nil
}

func (c *HTTPClient) RefusalQueryBudget() time.Duration {
	if c == nil || c.config.QueryTimeout <= 0 {
		return 30 * time.Second
	}
	return c.config.QueryTimeout
}

func (c *HTTPClient) RefusalVerifyBudget() time.Duration {
	if c == nil || c.config.VerifyTimeout <= 0 {
		return 3 * time.Minute
	}
	return c.config.VerifyTimeout
}

func (c *HTTPClient) GetDiffs(ctx context.Context, from, to uint64) ([]types.Diff, error) {
	diffs, err := c.getDiffWindow(ctx, from, to)
	if err != nil {
		return nil, fmt.Errorf("get diffs: %w", err)
	}
	return diffs, nil
}

// See devshard/docs/transport-streams.md, "Diff pages".
func (c *HTTPClient) GetDiffPages(ctx context.Context, fromNonce, toNonce uint64, fn func([]types.Diff) error) error {
	for from := fromNonce; from <= toNonce; {
		hi := diffPageEnd(from, toNonce, storage.DiffPageMaxNonces)
		page, err := c.getDiffWindow(ctx, from, hi)
		for err != nil && errors.Is(err, storage.ErrDiffPageLimit) && hi > from {
			hi = from + (hi-from)/2
			page, err = c.getDiffWindow(ctx, from, hi)
		}
		if err != nil {
			return fmt.Errorf("get diffs %d..%d: %w", from, hi, err)
		}
		if len(page) > 0 {
			if err := fn(page); err != nil {
				return err
			}
		}
		if hi == toNonce {
			break
		}
		from = hi + 1
	}
	return nil
}

func diffPageEnd(from, to uint64, maxNonces int) uint64 {
	if maxNonces <= 1 || to-from < uint64(maxNonces-1) {
		return to
	}
	return from + uint64(maxNonces) - 1
}

var ErrDiffPageOversized = errors.New("diffs response exceeds one page")

const (
	diffRecordJSONOverhead = 4 << 10
	diffWireNonceBytes     = 1 + binary.MaxVarintLen64
)

var maxDiffPageBodyBytes = int64(max(
	base64.StdEncoding.EncodedLen(storage.DiffPageMaxBytes+storage.DiffPageMaxNonces*diffWireNonceBytes),
	int(DefaultMaxBodySize),
) + storage.DiffPageMaxNonces*diffRecordJSONOverhead)

func checkDiffPageRecords(n int) error {
	if n > storage.DiffPageMaxNonces {
		return fmt.Errorf("%w: %d records, at most %d", ErrDiffPageOversized, n, storage.DiffPageMaxNonces)
	}
	return nil
}

func checkDiffPageTxsBytes(n, total int) error {
	if n <= 1 {
		return nil
	}
	if limit := storage.DiffPageMaxBytes + n*diffWireNonceBytes; total > limit {
		return fmt.Errorf("%w: %d records carry %d txs bytes, at most %d", ErrDiffPageOversized, n, total, limit)
	}
	return nil
}

// See devshard/docs/transport-streams.md, "Decoding within budget".
func checkDiffPageTxs(n int, txs func(i int) []byte) error {
	if n <= 1 {
		return nil
	}
	count := types.TxCount{Limits: types.PageDecodeLimits}
	for i := range n {
		if err := count.AddDiffContent(txs(i)); errors.Is(err, types.ErrDecodeLimit) {
			return fmt.Errorf("%w: %d records: %w", storage.ErrDiffPageLimit, n, err)
		}
	}
	return nil
}

func (c *HTTPClient) getDiffWindow(ctx context.Context, from, to uint64) ([]types.Diff, error) {
	type diffRecordJSON struct {
		DiffJSON  `json:"diff"`
		StateHash []byte `json:"state_hash"`
	}
	path := fmt.Sprintf("/sessions/%s/diffs?from=%d&to=%d", c.escrowID, from, to)
	body, err := c.getBoundedBody(ctx, path, c.config.QueryTimeout, maxDiffPageBodyBytes)
	if err != nil {
		var status *UpstreamStatusError
		if errors.As(err, &status) && strings.Contains(status.Body, storage.ErrDiffPageLimit.Error()) {
			return nil, fmt.Errorf("%w: %s", storage.ErrDiffPageLimit, status.Body)
		}
		return nil, err
	}
	if err := checkDiffPageRecords(countTopLevelJSONItems(body)); err != nil {
		return nil, err
	}
	var records []diffRecordJSON
	if err := json.Unmarshal(body, &records); err != nil {
		return nil, err
	}
	if err := checkDiffPageRecords(len(records)); err != nil {
		return nil, err
	}
	total := 0
	for _, rec := range records {
		total += len(rec.Txs)
	}
	if err := checkDiffPageTxsBytes(len(records), total); err != nil {
		return nil, err
	}
	if err := checkDiffPageTxs(len(records), func(i int) []byte { return records[i].Txs }); err != nil {
		return nil, err
	}

	diffs := make([]types.Diff, len(records))
	for i, rec := range records {
		d, err := DiffFromJSON(rec.DiffJSON)
		if err != nil {
			return nil, fmt.Errorf("decode diff %d: %w", i, err)
		}
		diffs[i] = d
	}
	return diffs, nil
}

func (c *HTTPClient) GetSignatures(ctx context.Context, nonce uint64) (map[uint32][]byte, error) {
	var resp SignaturesResponse
	path := fmt.Sprintf("/sessions/%s/signatures?nonce=%d", c.escrowID, nonce)
	if err := c.get(ctx, path, c.config.QueryTimeout, &resp); err != nil {
		return nil, fmt.Errorf("get signatures: %w", err)
	}
	return resp.Signatures, nil
}

func (c *HTTPClient) GetMempool(ctx context.Context) ([]*types.DevshardTx, error) {
	ctx, cancel := context.WithTimeout(ctx, c.config.QueryTimeout)
	defer cancel()
	first := mempoolFirstPage
	if c.signer == nil {
		first = ""
	}
	return readMempoolPages(first, func(after string) ([][]byte, string, error) {
		var result mempoolJSONResponse
		path := fmt.Sprintf("/sessions/%s/mempool", c.escrowID)
		if after != "" {
			path += "?after=" + after
		}
		if err := c.getBounded(ctx, path, c.config.QueryTimeout, MaxJSONResponseBytes, &result); err != nil {
			var upstream *UpstreamStatusError
			if errors.As(err, &upstream) && upstream.StatusCode == http.StatusGone {
				err = fmt.Errorf("%w: %w", ErrMempoolSnapshot, err)
			}
			return nil, "", err
		}
		return result.Txs, result.NextAfter, nil
	})
}

func (c *HTTPClient) doPostRaw(ctx context.Context, path string, body []byte, contentType ...string) (*http.Response, error) {
	ct := "application/json"
	if len(contentType) > 0 && contentType[0] != "" {
		ct = contentType[0]
	}
	if isInferencePath(path) {
		return c.doPostRawOnce(ctx, path, body, ct, true)
	}
	if err := c.allowRequest(path); err != nil {
		return nil, err
	}
	deadline := nonInferenceRetryDeadline(ctx)
	delay := nonInferenceRetryInitial
	var lastRetryable error
	for {
		resp, err := c.postRawAttempt(ctx, path, body, ct, false)
		if err == nil {
			c.observeResult(path, http.StatusOK)
			return resp, nil
		}
		if !IsRetryableNonInference(err) {
			if lastRetryable != nil && isContextFinished(err) {
				c.observeNonInferenceFinal(path, lastRetryable)
				return nil, lastRetryable
			}
			c.observeNonInferenceFinal(path, err)
			return nil, err
		}
		lastRetryable = err
		remaining := time.Until(deadline)
		if remaining <= 0 {
			c.observeNonInferenceFinal(path, err)
			return nil, err
		}
		sleep := delay
		if sleep > remaining {
			sleep = remaining
		}
		logging.Debug("non_inference_retry", "path", path, "error", err.Error(), "sleep", sleep.String())
		if sleepErr := sleepContext(ctx, sleep); sleepErr != nil {
			c.observeNonInferenceFinal(path, lastRetryable)
			return nil, lastRetryable
		}
		if delay < nonInferenceRetryBudget {
			delay *= 2
		}
	}
}

func (c *HTTPClient) doPostRawOnce(ctx context.Context, path string, body []byte, contentType string, observe bool) (*http.Response, error) {
	if err := c.allowRequest(path); err != nil {
		return nil, err
	}
	return c.postRawAttempt(ctx, path, body, contentType, observe)
}

func (c *HTTPClient) postRawAttempt(ctx context.Context, path string, body []byte, contentType string, observe bool) (*http.Response, error) {
	url := c.baseURL + c.routePrefix + path

	ts := time.Now().Unix()
	sig, err := SignRequest(c.signer, c.escrowID, body, ts)
	if err != nil {
		return nil, fmt.Errorf("sign request: %w", err)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", contentType)
	if strings.HasSuffix(path, "/chat/completions") {
		req.Header.Set(HeaderMempoolChunks, "1")
	}
	req.Header.Set(c.signatureHeader(), hex.EncodeToString(sig))
	req.Header.Set(c.timestampHeader(), strconv.FormatInt(ts, 10))
	// See devshard/docs/transport.md, "Routes and clients".
	observability.InjectOutboundHeaders(ctx, req.Header)

	resp, err := c.http.Do(req)
	if err != nil {
		if observe {
			c.observeTransportFailure(path, err)
		}
		return nil, fmt.Errorf("POST %s: %w", url, err)
	}

	if resp.StatusCode != http.StatusOK {
		respBody := readErrorBody(resp.Body)
		resp.Body.Close()
		devshardError := resp.Header.Get(HeaderDevshardError)
		routerError := resp.Header.Get(HeaderDevshardRouterError)
		if observe && shouldObserveUpstreamStatus(path, resp.StatusCode, respBody, devshardError, routerError) {
			c.observeResultWithBody(path, resp.StatusCode, respBody, devshardError, routerError)
		}
		return nil, &UpstreamStatusError{
			Path:          path,
			StatusCode:    resp.StatusCode,
			Body:          respBody,
			DevshardError: devshardError,
			RouterError:   routerError,
			Headers:       observability.FilterResponseHeaders(resp.Header),
		}
	}
	if observe {
		c.observeResult(path, resp.StatusCode)
	}
	return resp, nil
}

func (c *HTTPClient) observeNonInferenceFinal(path string, err error) {
	var status *UpstreamStatusError
	if errors.As(err, &status) {
		if shouldObserveUpstreamStatus(path, status.StatusCode, status.Body, status.DevshardError, status.RouterError) {
			c.observeResultWithBody(path, status.StatusCode, status.Body, status.DevshardError, status.RouterError)
		}
		return
	}
	c.observeTransportFailure(path, err)
}

func (c *HTTPClient) doPost(ctx context.Context, path string, body []byte, discardBody bool) ([]byte, error) {
	resp, err := c.doPostRaw(ctx, path, body)
	if err != nil {
		return nil, err
	}
	return readPostResponseBody(resp.Body, discardBody)
}

func (c *HTTPClient) doPostOnce(ctx context.Context, path string, body []byte, discardBody bool) ([]byte, error) {
	resp, err := c.doPostRawOnce(ctx, path, body, "application/json", true)
	if err != nil {
		return nil, err
	}
	return readPostResponseBody(resp.Body, discardBody)
}

func readPostResponseBody(body io.ReadCloser, discardBody bool) ([]byte, error) {
	defer body.Close()
	if !discardBody {
		return readBoundedResponseBody(body, MaxJSONResponseBytes)
	}
	n, err := io.Copy(io.Discard, io.LimitReader(body, MaxJSONResponseBytes+1))
	if n > MaxJSONResponseBytes {
		return nil, fmt.Errorf("%w: %d byte limit", ErrResponseBodyTooLarge, MaxJSONResponseBytes)
	}
	return nil, err
}

func (c *HTTPClient) doGet(ctx context.Context, url string, maxBody int64) ([]byte, error) {
	if isInferencePath(url) {
		return c.doGetOnce(ctx, url, true, maxBody)
	}
	if err := c.allowRequest(url); err != nil {
		return nil, err
	}
	deadline := nonInferenceRetryDeadline(ctx)
	delay := nonInferenceRetryInitial
	var lastRetryable error
	for {
		body, err := c.getAttempt(ctx, url, false, maxBody)
		if err == nil {
			c.observeResult(url, http.StatusOK)
			return body, nil
		}
		if !IsRetryableNonInference(err) {
			if lastRetryable != nil && isContextFinished(err) {
				c.observeNonInferenceFinal(url, lastRetryable)
				return nil, lastRetryable
			}
			c.observeNonInferenceFinal(url, err)
			return nil, err
		}
		lastRetryable = err
		remaining := time.Until(deadline)
		if remaining <= 0 {
			c.observeNonInferenceFinal(url, err)
			return nil, err
		}
		sleep := delay
		if sleep > remaining {
			sleep = remaining
		}
		logging.Debug("non_inference_retry", "path", url, "error", err.Error(), "sleep", sleep.String())
		if sleepErr := sleepContext(ctx, sleep); sleepErr != nil {
			c.observeNonInferenceFinal(url, lastRetryable)
			return nil, lastRetryable
		}
		if delay < nonInferenceRetryBudget {
			delay *= 2
		}
	}
}

func (c *HTTPClient) doGetOnce(ctx context.Context, url string, observe bool, maxBody int64) ([]byte, error) {
	if err := c.allowRequest(url); err != nil {
		return nil, err
	}
	return c.getAttempt(ctx, url, observe, maxBody)
}

func (c *HTTPClient) getAttempt(ctx context.Context, url string, observe bool, maxBody int64) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	if strings.HasSuffix(req.URL.Path, "/mempool") {
		if after := req.URL.Query().Get("after"); after != "" && c.signer != nil {
			ts := time.Now().Unix()
			sig, err := SignRequest(c.signer, c.escrowID, mempoolPageSignature(after), ts)
			if err != nil {
				return nil, fmt.Errorf("sign mempool cursor: %w", err)
			}
			req.Header.Set(c.signatureHeader(), hex.EncodeToString(sig))
			req.Header.Set(c.timestampHeader(), strconv.FormatInt(ts, 10))
		}
	}
	// See devshard/docs/transport.md, "Routes and clients".
	observability.InjectOutboundHeaders(ctx, req.Header)

	resp, err := c.http.Do(req)
	if err != nil {
		if observe {
			c.observeTransportFailure(url, err)
		}
		return nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		respBody := readErrorBody(resp.Body)
		devshardError := resp.Header.Get(HeaderDevshardError)
		routerError := resp.Header.Get(HeaderDevshardRouterError)
		if observe && shouldObserveUpstreamStatus(url, resp.StatusCode, respBody, devshardError, routerError) {
			c.observeResultWithBody(url, resp.StatusCode, respBody, devshardError, routerError)
		}
		return nil, &UpstreamStatusError{
			Path:          url,
			StatusCode:    resp.StatusCode,
			Body:          respBody,
			DevshardError: devshardError,
			RouterError:   routerError,
			Headers:       observability.FilterResponseHeaders(resp.Header),
		}
	}
	if observe {
		c.observeResult(url, resp.StatusCode)
	}
	if maxBody > 0 {
		return readBoundedResponseBody(resp.Body, maxBody)
	}
	return io.ReadAll(resp.Body)
}

func (c *HTTPClient) allowRequest(path string) error {
	admission := c.admissionController()
	if admission == nil || strings.TrimSpace(c.config.ParticipantKey) == "" {
		return nil
	}
	return admission.AllowRequest(c.config.ParticipantKey, path)
}

func (c *HTTPClient) observeResult(path string, statusCode int) {
	admission := c.admissionController()
	if admission == nil || strings.TrimSpace(c.config.ParticipantKey) == "" {
		return
	}
	admission.ObserveResult(c.config.ParticipantKey, path, statusCode)
}

func (c *HTTPClient) observeResultWithBody(path string, statusCode int, body, devshardError, routerError string) {
	admission := c.admissionController()
	if admission == nil || strings.TrimSpace(c.config.ParticipantKey) == "" {
		return
	}
	if observer, ok := admission.(requestAdmissionBodyObserver); ok {
		observer.ObserveResultWithBody(c.config.ParticipantKey, path, statusCode, body, devshardError, routerError)
		return
	}
	admission.ObserveResult(c.config.ParticipantKey, path, statusCode)
}

func (c *HTTPClient) observeTransportFailure(path string, err error) {
	admission := c.admissionController()
	if admission == nil || strings.TrimSpace(c.config.ParticipantKey) == "" {
		return
	}
	if errors.Is(err, context.Canceled) {
		return
	}
	admission.ObserveTransportFailure(c.config.ParticipantKey, path, err)
}
