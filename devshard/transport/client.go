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
	"devshard/gatewayprotocol/sseclass"
	"devshard/heightsync"
	"devshard/host"
	"devshard/internal/jsonshape"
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

var sharedTransports sync.Map // baseURL -> *http.Transport

// upstreamRequestFaults are the errors a host reports for a diff it could not apply. See race.md, "The outcome".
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
	// Dial-time SSRF guard: baseURL is a participant-controlled peer URL, so
	// every dial is vetted against the private/internal ranges unless the
	// process explicitly opts out (dev/test). See common/httpguard.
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

// DefaultRoutePrefix returns the versioned URL prefix clients use when none is configured.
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

// DefaultMaxSSEEventBytes is the hard default cap for a single SSE line/event read by the transport client.
const DefaultMaxSSEEventBytes = MaxJSONResponseBytes

// DefaultMaxSSEStreamBytes caps what one inference stream may decode to.
const DefaultMaxSSEStreamBytes int64 = 256 << 20

// sseReaderBufferSize is the bufio.Reader size used by parseSSEResponse.
// Oversize aborts after at most DefaultMaxSSEEventBytes + this much unread
// data in the reader buffer (not the full attacker payload).
const sseReaderBufferSize = 64 << 10

const (
	sseReceiptField    = "devshard_receipt"
	sseMetaField       = "devshard_meta"
	sseHeightSyncField = "height_sync"
	sseLineLogBytes    = 256
)

// sseStreamLogs counts the lines one stream has already written, so a flood logs once.
type sseStreamLogs struct {
	unexpectedLine   bool
	receipt          bool
	receiptUnmarshal bool
	metaUnmarshal    bool
}

// DefaultHeightSeedTimeout is the per-attempt bound for POST /height-sync.
// QueryTimeout (30s) is far too long for a hung seed peer: one silent TCP
// connection would dominate a seed round and chew the 2-minute retry budget.
const DefaultHeightSeedTimeout = 5 * time.Second

// ClientConfig holds per-endpoint timeout settings.
type ClientConfig struct {
	InferenceTimeout time.Duration // /chat/completions, default 30m
	GossipTimeout    time.Duration // gossip/nonce, gossip/txs, default 10s
	VerifyTimeout    time.Duration // verify-timeout, default 3m
	QueryTimeout     time.Duration // diffs, mempool GETs, default 30s
	// HeightSeedTimeout bounds one POST /height-sync. Zero means
	// DefaultHeightSeedTimeout. The session seed loop owns 429/503 retry.
	HeightSeedTimeout time.Duration
	StreamCallback    func(nonce uint64, line string) // if set, receives raw SSE data lines during inference
	RoutePrefix       string                          // path prefix for all session routes; default /devshard/<version>
	// MaxSSEEventBytes caps a single SSE line (including the trailing newline).
	// Zero means DefaultMaxSSEEventBytes. Oversize lines abort with
	// ErrSSEEventTooLarge; they are never silently truncated.
	MaxSSEEventBytes int
	// MaxSSEStreamBytes caps one decoded stream. Zero means the default.
	MaxSSEStreamBytes int64
	// ParticipantKey is the canonical participant identifier passed to
	// the admission controller for both AllowRequest and ObserveResult.
	// Callers MUST use the participant's gonka validator address
	// (bech32, e.g. "gonka1abc..."); this is the same key used by
	// chain-side state (weights, PoC preservation, escrow membership).
	// Using anything else (URL host:port, IP, hostname, etc.) silently
	// breaks throttle/recovery because the admission controller's bucket
	// map will not align with the keys those other subsystems use.
	ParticipantKey string
	Admission      RequestAdmissionController

	// HeightSync enables outbound Anchor sections on inference POST bodies (protobuf envelope).
	HeightSync *heightsync.AnchorScheduler
	// HeightSyncLogOracle optional Latest() for debug logs (local height vs peer).
	HeightSyncLogOracle blocks.BlockOracle
	// HeightSyncPeerTips shares observed peer tips across multiple HTTP clients
	// in the same session (courier mode). When nil and HeightSync is set, the
	// client allocates its own cache.
	HeightSyncPeerTips *HeightSyncPeerTips
	// HeightSyncRequestMutateHook runs after Decide and peer-tip carry-forward,
	// before the request is marshaled. Tests / debug only.
	HeightSyncRequestMutateHook func(sec *heightsync.HeightSyncSection, nonce uint64)

	// RPCEndpoints names to send over Connect. A partial list or "off" is
	// ignored by ResolveRPCEndpoints: every retired session method uses
	// Connect. Empty means "not set".
	RPCEndpoints EndpointSet
	// AllowRetiredHTTPSession lets HTTPClient post the retired Echo session
	// routes. Test servers that still mount those handlers set it. Production
	// leaves it false, and the methods return ErrHTTPSessionRetired.
	AllowRetiredHTTPSession bool
	// RPCMaxConnsPerPeer is MaxConnsPerHost on the PeerConn pool. Zero uses
	// DEVSHARD_RPC_MAX_CONNS_PER_PEER or DefaultRPCMaxConnsPerPeer.
	RPCMaxConnsPerPeer int
	// RPCAdoption is the gateway adoption tracker. Nil on hosts.
	RPCAdoption          *PeerRPCAdoption
	ChatCompressMinBytes int
}

// RequestAdmissionController can reject participant-bound transport
// requests before they are sent to the remote host. The
// participantKey it receives is the gonka validator address as
// configured on ClientConfig.ParticipantKey.
type RequestAdmissionController interface {
	AllowRequest(participantKey, path string) error
	ObserveResult(participantKey, path string, statusCode int)
	// ObserveTransportFailure is called when the request never
	// received an HTTP response (dial error, connection reset, etc.).
	// Implementations decide whether to quarantine based on path kind.
	ObserveTransportFailure(participantKey, path string, err error)
}

type requestAdmissionBodyObserver interface {
	ObserveResultWithBody(participantKey, path string, statusCode int, body, devshardError, routerError string)
}

// ErrSSEStreamTruncated is returned when an SSE inference stream ends (clean EOF)
// before the upstream emitted any terminator -- neither an OpenAI-style `data: [DONE]`
// nor a protocol receipt event was observed. Treat it as truncation,
// not as a successful completion: a typical cause is a peer / middlebox closing the
// HTTP body early (HTTP/1.1 Connection: close, lying Content-Length, premature
// HTTP/2 END_STREAM, idle-timeout on a proxy, etc.) which bufio readers cannot
// distinguish from a normal end-of-response.
var ErrSSEStreamTruncated = errors.New("sse stream ended without [DONE] or devshard_receipt")

// ErrSSEEventTooLarge is returned when an SSE line exceeds the configured
// MaxSSEEventBytes before a newline arrives. The oversize payload is discarded;
// callers should treat this as a transport failure and escalate to another host.
var ErrSSEEventTooLarge = errors.New("sse event exceeds size limit")

// ErrSSEStreamTooLarge is returned when a stream decodes past MaxSSEStreamBytes.
var ErrSSEStreamTooLarge = errors.New("sse stream exceeds size limit")

// MaxJSONResponseBytes bounds non-streaming POST responses and mempool pages.
// It matches the gateway's per-request wire-body ceiling.
const MaxJSONResponseBytes = 16 << 20

// ErrResponseBodyTooLarge is returned when a non-stream response body exceeds
// MaxJSONResponseBytes.
var ErrResponseBodyTooLarge = errors.New("response body exceeds size limit")

// readBoundedResponseBody returns at most max bytes. It reads one extra byte
// to detect an oversized response and returns an error instead of truncating.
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

// maxErrorBodyBytes bounds the body kept from a failed response. It reaches an error string, a
// metric label and a log line, none of which a host's error page should be free to size.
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
	// Headers are allowlisted response headers retained for empty-body diagnostics.
	Headers map[string]string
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

// IsUpstreamEscrowNotFound reports a host that could not find the escrow on
// chain. HTTP sends 500 with that phrase. Connect sends FailedPrecondition
// and X-Devshard-Error: escrow_not_found.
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

// IsUpstreamRequestFault reports a 5xx that blames what the gateway sent rather than the host, which must not be penalised for it.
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

// IsSessionNotFound reports a host that does not hold the escrow at all, as
// opposed to holding it and disagreeing about a nonce. HTTP and Connect both
// use 404 and the phrase "session not found".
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

// IsTransientWriteError reports a failure the peer never answered, whether or not it saw the request.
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

// HTTPClient implements user.HostClient over HTTP.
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

	// oneShot is shared by every clone of this client so the hook fires exactly
	// once across all of them, and so no clone copies the mutex guarding it.
	oneShot *oneShotHooks

	// admissionOff disables admission control without mutating config, which is
	// read unsynchronized on every request. Disabling is monotonic and per
	// client, so a flag is enough and clones start from the parent's value.
	admissionOff atomic.Bool
}

// oneShotHooks holds hook state that must not be duplicated when a client is
// cloned: a hook consumed through one clone is consumed for all of them.
type oneShotHooks struct {
	mu               sync.Mutex
	heightSyncMutate func(*heightsync.HeightSyncSection, uint64)
}

// CatalogHealthzURL is GET /devshard/{version}/healthz at this client's
// public host base. The public proxy strips /devshard/ before forwarding
// to the versiond-router catalog probe; direct routers accept either form.
// Empty when the client has no valid versioned prefix or base URL. The GET
// is unsigned and is not an inference request.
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

// NewHTTPClient creates an HTTP client for the devshard transport layer.
// Uses shared transport for connection pooling, per-call context timeouts.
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

// noFollowRedirects stops Go from forwarding Authorization / session headers
// to a different host.
func noFollowRedirects(*http.Request, []*http.Request) error {
	return http.ErrUseLastResponse
}

// cloneSharing returns a copy that shares this client's HTTP transport,
// height-sync collaborators, and one-shot hook state. Fields are copied
// explicitly rather than with *c because HTTPClient carries a mutex (via
// oneShot) and an atomic that must not be copied by value.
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

// Close is a no-op. HTTPClient does not own a PeerConn; *RPCClient.Close
// releases the handshake. HostPeerClient.Close is this method or the RPC override.
func (c *HTTPClient) Close() {}

// BaseURL returns the dial base URL for this host (no route prefix).
func (c *HTTPClient) BaseURL() string {
	if c == nil {
		return ""
	}
	return c.baseURL
}

// RoutePrefix returns the versioned path prefix (e.g. /devshard/v2).
func (c *HTTPClient) RoutePrefix() string {
	if c == nil {
		return ""
	}
	return c.routePrefix
}

// WithoutAdmission returns a shallow copy of the client with admission control
// disabled. Used by finalize/signature collection paths that must reach
// quarantined hosts to complete settlement. Returns any so callers across
// package boundaries can duck-type without importing the HostClient interface.
func (c *HTTPClient) WithoutAdmission() any {
	if c == nil {
		return (*HTTPClient)(nil)
	}
	cp := c.cloneSharing()
	cp.admissionOff.Store(true)
	return cp
}

// ClearAdmission disables admission control on this client in-place.
func (c *HTTPClient) ClearAdmission() {
	if c == nil {
		return
	}
	c.admissionOff.Store(true)
}

// admissionController is the active controller, or nil when admission is off.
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

// cloneWithSigner is a new HTTP client with signer. There is no Attach
// identity, so a different key just re-signs JSON POSTs.
func (c *HTTPClient) cloneWithSigner(signer signing.Signer, timeout time.Duration) *HTTPClient {
	cfg := c.config
	cfg.Admission = nil
	if timeout > 0 {
		cfg.QueryTimeout = timeout
		cfg.GossipTimeout = timeout
	}
	return NewHTTPClient(c.baseURL, c.escrowID, signer, cfg)
}

// post sends a signed POST request, marshaling req to JSON and unmarshaling into resp.
// If resp is nil, the response body is discarded.
func (c *HTTPClient) post(ctx context.Context, path string, timeout time.Duration, req, resp any) error {
	return c.postJSON(ctx, path, timeout, req, resp, false)
}

// postOnce is post without the non-inference 429/503 retry. SeedHeightSync
// owns its own retry loop and must not nest inside doPostRaw's 5s budget.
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

// get sends a GET request and unmarshals the response into resp.
func (c *HTTPClient) get(ctx context.Context, path string, timeout time.Duration, resp any) error {
	return c.getBounded(ctx, path, timeout, 0, resp)
}

// getBounded is get with the success body capped at maxBody bytes. A body past
// the cap is ErrResponseBodyTooLarge; maxBody 0 reads the whole body.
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

// Send implements user.HostClient.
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
		// Finalize/catch-up sends only exchange protocol state, so a dead host
		// should not hold the caller for the full model inference deadline.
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

	// Backward compat: JSON response. Bounded too, otherwise the SSE event cap is
	// bypassable by a host that answers the same request with a non-stream
	// content type and then never stops writing.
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
	// An unacknowledged attempt is a refused one to everything downstream, so a host that answers JSON
	// is read as never having started: its timeout is voted as a refusal against a record the chain
	// already advanced, and every verifier rejects that. The SSE path fires on devshard_receipt; here
	// the whole response is the acknowledgement.
	if receiptHandler != nil {
		receiptHandler(response)
	}
	return response, nil
}

// parseSSEResponse reads an SSE stream and extracts protocol receipt/meta events.
// Non-protocol data lines are forwarded to stream if configured.
//
// The host writes OpenAI events (including a terminal error envelope and
// [DONE]) first, then tails the body with devshard_meta carrying the mempool
// (MsgFinishInference). This reader never stops at [DONE] or a stream-write
// error: it keeps consuming until EOF so Finish is on the response before
// Send returns. A cancelled context that wins the race with a complete meta
// tail still returns that mempool rather than dropping the artifact.
//
// Uses bufio.Reader (not bufio.Scanner) so a clean EOF that arrives *after* a
// terminator ([DONE] or devshard_receipt) can be told apart from a clean EOF
// that arrives *before* one: bufio.Scanner squashes io.EOF into a nil error, so
// the caller could not distinguish a successful completion from a peer /
// middlebox closing the body early.
//
// Line size is hard-capped by MaxSSEEventBytes (default 16 MiB). A malicious
// executor can otherwise open `data: ` and stream bytes without ever sending a
// newline; the old unbounded ReadBytes('\n') grew the returned slice for the
// whole inference deadline. Oversize aborts with ErrSSEEventTooLarge instead of
// growing unbounded or silently truncating the way Scanner would (truncating
// would mis-parse protocol events).
func (c *HTTPClient) parseSSEResponse(ctx context.Context, inferenceID uint64, r io.Reader, stream io.Writer, receiptHandler func(*host.HostResponse)) (*host.HostResponse, error) {
	br := bufio.NewReaderSize(r, sseReaderBufferSize)
	maxLine := c.maxSSEEventBytes()
	maxStream := c.maxSSEStreamBytes()
	var streamBytes int64
	var result host.HostResponse
	var writeErrLogged bool
	var streamLogs sseStreamLogs
	var sawTerminator bool // true once we observe [DONE] or a devshard_receipt event
	var sawDone bool
	var forwardedInference bool
	var sawMeta bool // true once we observe a devshard_meta tail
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
			// Handled before the bound: the line arrived whole.
			if err := c.handleSSELine(line, stream, received, receiptHandler, &result, &writeErrLogged, &streamLogs, &sawTerminator, &sawDone, &forwardedInference, &sawMeta, &pendingMeta, &chunkedMeta, &mempool); err != nil {
				return &result, err
			}
			// A finished SSE event uses the shared blank-line predicate
			// (strict `\n\n` / `\r\n\r\n`) so live NoteEvent matches the
			// executor schedule and dispute evidence recount.
			if notifier != nil {
				if end := indexSSEEventEnd(event); end == len(event) && end > 0 {
					notifier.NoteEvent(event)
					event = nil
				}
			}
			if streamBytes > maxStream {
				logging.Warn("sse_stream_too_large", "subsystem", "transport", "escrow", c.escrowID, "limit_bytes", maxStream)
				return &result, fmt.Errorf("%w: %d byte limit", ErrSSEStreamTooLarge, maxStream)
			}
		}
		if readErr != nil {
			if errors.Is(readErr, ErrSSEEventTooLarge) {
				// Returning aborts Send, whose deferred Close cancels the body so
				// the host cannot keep streaming into a discarded buffer.
				logging.Warn("sse_event_too_large", "subsystem", "transport", "escrow", c.escrowID, "limit_bytes", maxLine)
				return &result, readErr
			}
			// A broken transfer: no terminator redeems a cut trailer.
			if errors.Is(readErr, io.ErrUnexpectedEOF) {
				if ctxErr := ctx.Err(); ctxErr != nil {
					return &result, fmt.Errorf("read SSE stream: %w", ctxErr)
				}
				return &result, ErrSSEStreamTruncated
			}
			if readErr == io.EOF {
				// A cancelled context (client disconnect, race resolved, drain)
				// can surface as a clean EOF once the peer closes the body after
				// we abort the request. The receipt event sets sawTerminator
				// early, so without this check a cancelled stream that never
				// carried content would be reported as a successful empty
				// response and wrongly scored against the host. Report the
				// cancellation as the error it is — unless the host already
				// tailed devshard_meta: that mempool is the signed Finish
				// artifact and must not be dropped.
				if ctxErr := ctx.Err(); ctxErr != nil && !sawMeta {
					return &result, fmt.Errorf("read SSE stream: %w", ctxErr)
				}
				if !sawTerminator || pendingMeta {
					return &result, ErrSSEStreamTruncated
				}
				// Receipt (or [DONE]) still completes the read. A content-bearing
				// body that never emitted [DONE] is logged and is not an extra miss.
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

// readBoundedSSELine reads up to and including the next '\n', aborting as soon
// as the accumulated line would exceed max bytes. On oversize it returns
// ErrSSEEventTooLarge and drops the partial buffer rather than retaining it.
// A line that fits the reader's buffer is returned as a view valid only until the next read.
func readBoundedSSELine(br *bufio.Reader, max int) ([]byte, error) {
	if max <= 0 {
		max = DefaultMaxSSEEventBytes
	}
	var buf []byte
	for {
		// ReadSlice returns a view into the reader's own buffer, valid only until
		// the next read, so every fragment is copied out before looping.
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

// handleSSELine processes a single SSE line (terminator already stripped).
// It updates the result and flags in place and returns protocol errors in
// devshard_meta. A stream-write failure (race loser, client gone) is logged
// and ignored so the body is still drained through devshard_meta.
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
	if !strings.HasPrefix(line, "data: ") {
		received.Add(line)
		if line != "" && !strings.HasPrefix(line, ":") && !streamLogs.unexpectedLine {
			switch {
			case strings.HasPrefix(line, "event:"), strings.HasPrefix(line, "id:"), strings.HasPrefix(line, "retry:"):
			case strings.HasPrefix(line, "data:"):
				streamLogs.unexpectedLine = true
				lineLen, lineHex := sseLineBytesForLog(line)
				logging.Warn("sse_data_line_missing_space", "subsystem", "transport", "escrow", c.escrowID, "line_prefix", truncate(line, 120), "line_len", lineLen, "line_hex", lineHex)
			default:
				streamLogs.unexpectedLine = true
				lineLen, lineHex := sseLineBytesForLog(line)
				logging.Warn("sse_unexpected_line", "subsystem", "transport", "escrow", c.escrowID, "line_prefix", truncate(line, 120), "line_len", lineLen, "line_hex", lineHex)
			}
		}
		return nil
	}
	data := strings.TrimPrefix(line, "data: ")
	// Exact [DONE] only — shared with sseclass / ReceivedResponseHasher.
	if sseclass.IsExactDonePayload([]byte(data)) {
		*sawTerminator = true
		if sawDone != nil {
			*sawDone = true
		}
		forward("[DONE]")
		return nil
	}
	// After exact [DONE], keep draining protocol envelopes (devshard_meta /
	// receipt tails after the OpenAI body) but do not forward further
	// inference data: lines to the client.
	postDone := sawDone != nil && *sawDone

	// Only a line that could spell a devshard_ key, literally or escaped, is decoded as an envelope.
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
		// metaRaw is already an isolated JSON value. Calling the hook directly
		// avoids copying the body before the count check.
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

	// Inference data line -- forward to callback (never after [DONE]).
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

// NoteEvent reports one finished SSE event to the frame verifier. Write has
// already hashed the bytes.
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

// GossipNonce sends a nonce notification to a peer.
func (c *HTTPClient) GossipNonce(ctx context.Context, nonce uint64, stateHash, stateSig []byte, slotID uint32) error {
	if err := c.errIfRetiredHTTP(); err != nil {
		return err
	}
	return c.post(ctx, "/sessions/"+c.escrowID+"/gossip/nonce", c.config.GossipTimeout,
		GossipNonceRequest{Nonce: nonce, StateHash: stateHash, StateSig: stateSig, SlotID: slotID}, nil)
}

// GossipTxs sends transactions to a peer.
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

// SendVerifyTimeout asks a peer to verify a timeout (raw transport).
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

// ChallengeReceipt forwards diffs + payload to the executor and returns the
// receipt plus a snapshot of the executor mempool (recovery txs).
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

// ChallengeReceiptWires posts the payload and one page of stored wires. The
// page is not decoded. The JSON session route is retired, so this returns
// ErrHTTPSessionRetired unless the test client allows that route.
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

// ChallengeCatchUp sends one encoded page with a nil payload. The body is one
// JSON marshal of the stored bytes with the nonce field prepended.
func (c *HTTPClient) ChallengeCatchUp(ctx context.Context, inferenceID uint64, diffs []types.DiffWire, protocolVersion string) error {
	send, err := c.PrepareChallengeCatchUp(inferenceID, diffs, nil, protocolVersion)
	if err != nil {
		return err
	}
	return send(ctx)
}

// PrepareChallengeCatchUp marshals the page. The returned function posts that
// body and does not reference diffs. The body is kept for retries, so reload
// is not used.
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

// VerifyTimeout implements user.TimeoutVerifier over HTTP.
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

// RefusalQueryBudget is the tip-read budget a refused-timeout verifier uses.
func (c *HTTPClient) RefusalQueryBudget() time.Duration {
	if c == nil || c.config.QueryTimeout <= 0 {
		return 30 * time.Second
	}
	return c.config.QueryTimeout
}

// RefusalVerifyBudget bounds one refused-timeout check, including tip rechecks.
func (c *HTTPClient) RefusalVerifyBudget() time.Duration {
	if c == nil || c.config.VerifyTimeout <= 0 {
		return 3 * time.Minute
	}
	return c.config.VerifyTimeout
}

// GetDiffs fetches one page of stored diffs. A range wider than one page
// returns ErrDiffPageLimit. Walk a longer journal with GetDiffPages.
func (c *HTTPClient) GetDiffs(ctx context.Context, from, to uint64) ([]types.Diff, error) {
	diffs, err := c.getDiffWindow(ctx, from, to)
	if err != nil {
		return nil, fmt.Errorf("get diffs: %w", err)
	}
	return diffs, nil
}

// GetDiffPages fetches stored diffs from a peer and passes each page to fn
// before the next request, so the range is never held in one slice. Each
// request asks for at most one nonce page. A byte-budget rejection halves the
// window until it fits; a single diff is always one page. Windows the peer
// stores no diffs for are skipped. An error from fn stops the walk and is
// returned unwrapped.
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

// ErrDiffPageOversized is a diffs response that breaks the page rule the
// server enforces: more than DiffPageMaxNonces records, or several records
// over DiffPageMaxBytes. Only a faulty or hostile peer sends one.
var ErrDiffPageOversized = errors.New("diffs response exceeds one page")

const (
	// diffRecordJSONOverhead bounds what one record adds to the body beyond
	// its base64 txs: field names, nonce, user_sig, post_state_root and
	// state_hash.
	diffRecordJSONOverhead = 4 << 10
	// diffWireNonceBytes is the nonce field DiffToJSON adds to the stored
	// txs_proto: one tag byte and a varint.
	diffWireNonceBytes = 1 + binary.MaxVarintLen64
)

// maxDiffPageBodyBytes caps a diffs response body. A packed page is at most
// DiffPageMaxBytes of txs. A single larger diff reached the host in a request
// body of at most DefaultMaxBodySize, so the larger of the two covers it.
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

// checkDiffPageTxs counts the txs of a page, and the entries inside them,
// summed over its records, before any record is decoded. DecodeDiffWire caps
// each record at MaxDecodedTxs, so records and bytes alone admit a page of
// DiffPageMaxNonces records each at that cap. A host packs pages by bytes
// only, so an honest page of many small txs can trip this too: the error is
// ErrDiffPageLimit and GetDiffPages halves the window. A single record always
// passes, since it is held to the same budget. A record that does not parse
// is left to its decode.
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

// GetSignatures fetches accumulated signatures for a nonce from a host.
func (c *HTTPClient) GetSignatures(ctx context.Context, nonce uint64) (map[uint32][]byte, error) {
	var resp SignaturesResponse
	path := fmt.Sprintf("/sessions/%s/signatures?nonce=%d", c.escrowID, nonce)
	if err := c.get(ctx, path, c.config.QueryTimeout, &resp); err != nil {
		return nil, fmt.Errorf("get signatures: %w", err)
	}
	return resp.Signatures, nil
}

// GetMempool fetches the host's current mempool.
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

// doPostRaw sends a signed POST request and returns the raw http.Response.
// Caller is responsible for closing resp.Body. Non-inference 429/503 and
// transient dial failures retry with exponential delay up to 5s; admission
// sees only the last attempt. A router undeclared-version 503 on a
// non-inference path is not observed (SkipCatalogQuarantine).
func (c *HTTPClient) doPostRaw(ctx context.Context, path string, body []byte, contentType ...string) (*http.Response, error) {
	ct := "application/json"
	if len(contentType) > 0 && contentType[0] != "" {
		ct = contentType[0]
	}
	if isInferencePath(path) {
		return c.doPostRawOnce(ctx, path, body, ct, true)
	}
	// Admission is per logical request, not per attempt: checking it inside the
	// loop would burn one slot per retry. A rejection here is our own limiter
	// decision, so it must not reach observeNonInferenceFinal -- reporting it as
	// a host transport fault would quarantine the host we just throttled.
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

// postRawAttempt is one signed POST with no admission check. Callers that may
// retry admit once and then loop on this.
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
	// Join the host span to the gateway (or caller) trace. versiond extracts
	// W3C traceparent via EchoMiddleware on /sessions/:id/rpc and JSON routes.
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

// doPost sends a signed POST request and reads or discards its bounded response body.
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

// doGet sends a GET request and returns the response body.
// No auth signing -- GET endpoints skip auth on the server side for now.
func (c *HTTPClient) doGet(ctx context.Context, url string, maxBody int64) ([]byte, error) {
	if isInferencePath(url) {
		return c.doGetOnce(ctx, url, true, maxBody)
	}
	// See doPostRaw: admit once per logical request, and never attribute a local
	// limiter rejection to the host.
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

// getAttempt is one GET with no admission check. See postRawAttempt.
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
	// A cancelled request context is our own signal (client disconnect, race
	// resolved, drain), not a fault of the host. Attributing it as a transport
	// failure would quarantine a healthy host, so skip it.
	if errors.Is(err, context.Canceled) {
		return
	}
	admission.ObserveTransportFailure(c.config.ParticipantKey, path, err)
}
