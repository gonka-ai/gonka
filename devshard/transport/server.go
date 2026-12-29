package transport

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	stdjson "encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	json "github.com/goccy/go-json"
	"google.golang.org/protobuf/proto"

	"github.com/labstack/echo/v4"

	"common/chainoracle/blocks"
	"common/completionapi"
	"devshard"
	"devshard/bridge"
	"devshard/gossip"
	"devshard/heightsync"
	"devshard/host"
	"devshard/logging"
	"devshard/observability"
	"devshard/signing"
	"devshard/state"
	"devshard/storage"
	"devshard/types"
)

const (
	contextKeySender = "devshard_sender"

	// DefaultMaxBodySize bounds the decompressed body auth reads.
	// The transport enforces actual bytes read, so it also covers chunked bodies
	// and deployments that expose devshardd without the public proxy.
	DefaultMaxBodySize int64 = 10 * 1024 * 1024
)

const (
	// DefaultRPCReadMaxBytes is the Connect read cap for handshake and
	// ordinary unaries (Attach, Watch, GetSignatures, gossip Nonce).
	// Matches the Connect mux request cap for those methods. Chat stays
	// DefaultMaxBodySize. GetPayload client reads default to
	// DefaultRPCPayloadMaxBytes; the handler send cap is
	// DefaultRPCPayloadSendMaxBytes.
	// Dispute unaries and Gossip Txs use DefaultRPCLargeReadMaxBytes.
	// GetDiffs / GetMempool responses use DefaultRPCQueryReadMaxBytes.
	DefaultRPCReadMaxBytes = 16 << 10

	// DefaultRPCQueryReadMaxBytes is the Connect client read cap for
	// GetDiffs and GetMempool responses. Same floor as JSON POSTs
	// (DefaultMaxBodySize). Catch-up batches exceed the 16 KiB unary cap;
	// those requests stay on DefaultRPCReadMaxBytes at the mux. HTTP GET
	// diffs/mempool is still unbounded (io.ReadAll); Connect needs a cap.
	DefaultRPCQueryReadMaxBytes = 10 << 20

	// DefaultRPCLargeReadMaxBytes is the Connect read cap for dispute
	// unaries (VerifyTimeout, VerifyErrorMiss, ChallengeReceipt) and Gossip
	// Txs. Same floor as JSON POSTs (DefaultMaxBodySize): those bodies
	// carry prompts, response payloads, and tx batches.
	DefaultRPCLargeReadMaxBytes = 10 << 20

	// DefaultRPCPayloadMaxBytes is the Connect GetPayload **client** read
	// cap when the caller did not pass a per-inference limit, and the 64 MiB
	// reuse bucket. Matches validation.MaxPayloadResponseBytes. Live fetches
	// pass PayloadReadLimit(PayloadResponseByteLimit(outputTokens)) and
	// round up to 32 / 64 / 256 / 512 MiB. Request bodies stay
	// DefaultMaxBodySize (10 MiB): GetPayloadRequest is tiny.
	DefaultRPCPayloadMaxBytes = 64 << 20

	// DefaultRPCPayloadSendMaxBytes is the PayloadService handler send cap.
	// Matches validation.MaxPayloadResponseBytesHard so an honest large job
	// is not cut off at 64 MiB. Clients still apply PayloadReadLimit.
	DefaultRPCPayloadSendMaxBytes = 512 << 20
)

var (
	// ErrNoStorage is GET diffs when the host has no store.
	ErrNoStorage = errors.New("no storage configured")
	// ErrGossipMissingStateSig is GossipNonce without a state signature.
	ErrGossipMissingStateSig = errors.New("missing state signature")
	// ErrGossipInvalidSlot is GossipNonce with a slot outside the group.
	ErrGossipInvalidSlot = errors.New("invalid slot id")
	// ErrGossipInvalidStateHash is GossipNonce whose state root is not a
	// SHA-256 digest. The same bytes fail again, so this is not a conflict.
	ErrGossipInvalidStateHash = errors.New("state hash must be 32 bytes")
	// ErrGossipInvalidStateSig is a state signature that does not recover
	// to the claimed slot (or a warm key for that slot).
	ErrGossipInvalidStateSig = errors.New("invalid gossip state signature")
	// ErrHeightSyncSeedDisabled is POST height-sync when the seed RPC is off.
	ErrHeightSyncSeedDisabled = errors.New("height-sync seed RPC disabled")
	// ErrInvalidRequesterSlot is repair with requester_slot past the group.
	ErrInvalidRequesterSlot = errors.New("invalid requester_slot")
	// ErrRequesterSlotMismatch is repair signed for a slot the sender does not own.
	ErrRequesterSlotMismatch = errors.New("requester_slot does not match sender")
	errGossipMarshal         = errors.New("marshal sig content")
)

// Server wraps a host.Host and exposes it over HTTP via Echo.
type Server struct {
	mempoolPages MempoolPager
	host         *host.Host
	store        storage.Storage
	gossip       *gossip.Gossip // nil until gossip is wired
	verifier     signing.Verifier
	userAddr     string               // session user address, allowed alongside group members
	peers        peerRoster           // slot index -> client, for timeout verification and repair
	rateLimit    *rateLimiter         // nil = no limiting
	maxBodySize  int64                // max request body bytes, 0 = no limit
	bridge       bridge.MainnetBridge // optional, for warm key verification
	receiptDelay time.Duration        // optional test hook before receipt SSE write

	heightSync          *heightsync.AnchorScheduler
	heightSyncLogOracle blocks.BlockOracle
	heightSyncAudit     *heightsync.AuditRing
	heightSyncMarks     *heightsync.MarkLog
	heightSyncSeedRPC   bool

	// coldWalks remembers, for this process only, how far a gated catch-up
	// got for each executor address. One address can own several slots.
	coldWalks *host.ColdWalks

	pendingUntrustedMu        sync.Mutex
	pendingUntrustedBySession map[string]*pendingUntrustedTip

	heightSyncResponseAfterSignHook func(sec *heightsync.HeightSyncSection, nonce uint64)
	heightSyncOriginSigner          signing.Signer // test seam; nil uses host.Signer()

	holdInferenceMu    sync.Mutex
	holdInferenceGate  chan struct{} // closed to release; non-nil while armed
	holdInferenceArmed bool
}

// ServerOption configures the Server.
type ServerOption func(*Server)

// WithRateLimit enables per-sender rate limiting.
func WithRateLimit(cfg RateLimitConfig) ServerOption {
	return func(s *Server) {
		s.rateLimit = newRateLimiter(cfg)
	}
}

// WithMaxBodySize sets the maximum request body size in bytes.
func WithMaxBodySize(n int64) ServerOption {
	return func(s *Server) {
		s.maxBodySize = n
	}
}

// WithServerGossip attaches a gossip instance for nonce/tx propagation.
func WithServerGossip(g *gossip.Gossip) ServerOption {
	return func(s *Server) { s.gossip = g }
}

// WithServerPeerClients sets executor clients for timeout verification.
func WithServerPeerClients(peers map[int]HostPeerClient) ServerOption {
	return func(s *Server) {
		s.peers.setClients(peers)
		if s.host != nil {
			s.host.SetRepairProbe(s.RepairProbe)
		}
	}
}

// WithBridge sets the bridge for warm key verification in transport auth.
func WithBridge(b bridge.MainnetBridge) ServerOption {
	return func(s *Server) { s.bridge = b }
}

// WithReceiptDelay delays the initial receipt SSE event. It is intended for
// integration tests that need to observe pre-receipt gateway timeout paths.
func WithReceiptDelay(delay time.Duration) ServerOption {
	return func(s *Server) { s.receiptDelay = delay }
}

// NewServer creates an HTTP server wrapping the given host.
// userAddr is the session user's address -- allowed alongside group members.
func NewServer(
	h *host.Host,
	store storage.Storage,
	verifier signing.Verifier,
	userAddr string,
	opts ...ServerOption,
) (*Server, error) {
	s := &Server{
		host:        h,
		store:       store,
		verifier:    verifier,
		userAddr:    userAddr,
		maxBodySize: DefaultMaxBodySize,
		coldWalks:   host.NewColdWalks(),
	}
	for _, o := range opts {
		o(s)
	}
	return s, nil
}

// Host returns the underlying host.Host.
func (s *Server) Host() *host.Host { return s.host }

// PeerClients is the slot→client roster SetPeerClients stored. Includes this
// host's slot so timeout verify can reach the executor when it is us. Slots
// the resolver filled later are included; unresolved slots are absent.
func (s *Server) PeerClients() map[int]HostPeerClient {
	s.peers.mu.Lock()
	slots := s.peers.slots
	s.peers.mu.Unlock()
	if slots == nil {
		return nil
	}
	out := make(map[int]HostPeerClient, len(slots))
	for slot, l := range slots {
		if pc, ok := l.Peek(); ok {
			out[slot] = pc
		}
	}
	return out
}

// Gossip is the outbound nonce/tx propagator, or nil if unwired.
func (s *Server) Gossip() *gossip.Gossip { return s.gossip }

// CloseOutbound stops gossip and releases RPC PeerConns. Host.Close is
// separate: call this before or with Host.Close on session teardown.
func (s *Server) CloseOutbound() {
	if s == nil {
		return
	}
	if s.gossip != nil {
		s.gossip.Stop()
		s.gossip = nil
	}
	s.peers.mu.Lock()
	slots := s.peers.slots
	s.peers.slots = nil
	s.peers.closed = true
	s.peers.mu.Unlock()
	for _, l := range slots {
		l.Close()
	}
}

// SetGossip attaches a gossip instance for nonce/tx propagation.
func (s *Server) SetGossip(g *gossip.Gossip) { s.gossip = g }

// writeJSON serializes v with goccy/go-json, bypassing Echo's default serializer.
// TODO: set a custom echo.JSONSerializer using goccy/go-json on all Echo instances
// in decentralized-api, then replace writeJSON calls with c.JSON.
func writeJSON(c echo.Context, code int, v interface{}) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return c.Blob(code, echo.MIMEApplicationJSON, b)
}

// startHandlerSpan opens an internal observability span for a handler and
// updates the request context so downstream code inherits it. The returned
// closure must be deferred to finalize the span with the handler's error.
func startHandlerSpan(c echo.Context, handlerName string) (*observability.Operation, func(*error)) {
	sessionID := c.Param("id")
	req := c.Request()
	ctx, op := observability.Request.StartHandler(req.Context(), handlerName, sessionID)
	c.SetRequest(req.WithContext(ctx))

	route := c.Path()
	if route == "" {
		route = req.URL.Path
	}
	observability.Request.SetHTTPRequest(op, req.Method, route, req.URL.RequestURI(), req.RemoteAddr, req.ContentLength)

	return op, func(errPtr *error) {
		op.FinishErr(errPtr)
	}
}

// AllowsSender reports whether addr is the session user, a group member,
// or a verified warm key for any group member.
func (s *Server) AllowsSender(addr string) bool {
	return s.isAllowedSender(addr)
}

// isAllowedSender returns true if addr is the session user, a group member,
// or a verified warm key for any group member.
func (s *Server) isAllowedSender(addr string) bool {
	if s.userAddr != "" && addr == s.userAddr {
		return true
	}
	if s.host.IsGroupMemberAddr(addr) {
		return true
	}
	return s.isWarmKeySender(addr)
}

// isWarmKeySender checks if addr is a warm key of a group member: bound in
// the history, or holding a live grant according to the bridge's copy of the
// chain's warm-key log. A bound key whose grant the bridge has seen end is
// refused even before the sequencer revokes it; a bridge that cannot answer
// leaves the history's verdict in place.
func (s *Server) isWarmKeySender(addr string) bool {
	if s.bridge == nil {
		return s.host.IsWarmKeyAddress(addr)
	}
	seen := make(map[string]bool, len(s.host.Group()))
	// boundUnanswered is set when the history binds addr to a validator
	// whose grants the bridge could not report: that binding stands. A
	// binding whose validator the bridge did answer for, without a live
	// grant, is refused; a lookup failure for an unrelated validator says
	// nothing about it.
	boundUnanswered := false
	for _, slot := range s.host.Group() {
		if seen[slot.ValidatorAddress] {
			continue
		}
		seen[slot.ValidatorAddress] = true
		ok, err := s.bridge.VerifyWarmKey(addr, slot.ValidatorAddress)
		if err == nil && ok {
			return true
		}
		if err != nil && s.host.WarmKeyBoundTo(addr, slot.ValidatorAddress) {
			boundUnanswered = true
		}
	}
	return boundUnanswered
}

// isOwner returns true if addr is the session owner (escrow creator).
func (s *Server) isOwner(addr string) bool {
	return s.userAddr != "" && addr == s.userAddr
}

// IsOwner reports whether addr is the escrow creator for this session.
func (s *Server) IsOwner(addr string) bool {
	return s.isOwner(addr)
}

// OwnerAddress is the escrow creator for this session.
func (s *Server) OwnerAddress() string {
	return s.userAddr
}

// InjectAuthContext stores a verified sender and request body for handlers
// that run after auth (HandleInference, gossip, etc.).
func InjectAuthContext(c echo.Context, sender string, body []byte) {
	c.Set(contextKeySender, sender)
	c.Set("body", body)
}

// VerifyPOSTAuth reads signature headers and body, verifies the signature, and
// returns the recovered sender address and body. It does not check group
// membership or ownership — callers enforce that.
func VerifyPOSTAuth(c echo.Context, verifier signing.Verifier, escrowID string, maxBodySize int64) (string, []byte, error) {
	sigHex := c.Request().Header.Get(HeaderSignature)
	tsStr := c.Request().Header.Get(HeaderTimestamp)
	if sigHex == "" || tsStr == "" {
		return "", nil, echo.NewHTTPError(http.StatusUnauthorized, "missing auth headers")
	}

	sig, err := hex.DecodeString(sigHex)
	if err != nil {
		return "", nil, echo.NewHTTPError(http.StatusUnauthorized, "invalid signature hex")
	}

	ts, err := strconv.ParseInt(tsStr, 10, 64)
	if err != nil {
		return "", nil, echo.NewHTTPError(http.StatusUnauthorized, "invalid timestamp")
	}

	if maxBodySize > 0 {
		c.Request().Body = http.MaxBytesReader(c.Response(), c.Request().Body, maxBodySize)
	}

	body, err := io.ReadAll(c.Request().Body)
	if err != nil {
		var maxBytesErr *http.MaxBytesError
		if errors.As(err, &maxBytesErr) {
			return "", nil, echo.NewHTTPError(
				http.StatusRequestEntityTooLarge,
				fmt.Sprintf("request body exceeds %d bytes", maxBytesErr.Limit),
			)
		}
		return "", nil, echo.NewHTTPError(http.StatusBadRequest, "read body")
	}

	addr, err := VerifyRequest(verifier, escrowID, body, sig, ts, time.Now().Unix())
	if err != nil {
		return "", nil, echo.NewHTTPError(http.StatusUnauthorized, err.Error())
	}
	return addr, body, nil
}

// isGroupMember returns true if addr is a group member or a warm key for
// a group member (excludes the user). Gossip is host-to-host; the user has
// no business gossiping.
func (s *Server) isGroupMember(addr string) bool {
	if s.host.IsGroupMemberAddr(addr) {
		return true
	}
	return s.isWarmKeySender(addr)
}

// IsGroupMember reports whether addr is a group member or a warm key for one.
func (s *Server) IsGroupMember(addr string) bool {
	return s.isGroupMember(addr)
}

// AuthMiddleware reads the body, verifies the signature, checks group membership,
// and stores the sender address in the echo context.
// GET requests skip auth intentionally (public observability).
func (s *Server) AuthMiddleware(next echo.HandlerFunc) echo.HandlerFunc {
	return func(c echo.Context) error {
		if c.Request().Method == http.MethodGet {
			return next(c)
		}

		addr, body, err := VerifyPOSTAuth(c, s.verifier, s.host.EscrowID(), s.maxBodySize)
		if err != nil {
			return err
		}

		if !s.isAllowedSender(addr) {
			return echo.NewHTTPError(http.StatusForbidden, "sender not in group")
		}

		InjectAuthContext(c, addr, body)
		return next(c)
	}
}

func getSender(c echo.Context) (string, error) {
	v, ok := c.Get(contextKeySender).(string)
	if !ok || v == "" {
		return "", echo.NewHTTPError(http.StatusUnauthorized, "missing sender")
	}
	return v, nil
}

func getBody(c echo.Context) ([]byte, error) {
	v, ok := c.Get("body").([]byte)
	if !ok {
		return nil, echo.NewHTTPError(http.StatusBadRequest, "missing body")
	}
	return v, nil
}

func (s *Server) HandleInference(c echo.Context) (err error) {
	sessionID := c.Param("id")
	ctx, op := observability.Request.StartInference(c.Request().Context(), sessionID, "")
	c.SetRequest(c.Request().WithContext(ctx))
	defer op.FinishErr(&err)
	doneInflight := observability.IncInflight(observability.StageRequest)
	defer doneInflight()

	route := c.Path()
	if route == "" {
		route = c.Request().URL.Path
	}
	observability.Request.SetHTTPRequest(op, c.Request().Method, route, c.Request().URL.RequestURI(), c.Request().RemoteAddr, c.Request().ContentLength)
	observability.Request.SetEscrowID(op, s.host.EscrowID())

	sender, err := getSender(c)
	if err != nil {
		return observability.FailNoReceipt(ctx, s.host.EscrowID(),
			observability.ReasonMissingSender, observability.WhereTransportHandleInference,
			"HandleInference: missing sender", echo.NewHTTPError(http.StatusUnauthorized, "missing sender"))
	}
	observability.Request.SetSender(op, sender)
	if !s.isOwner(sender) {
		return observability.FailNoReceipt(ctx, s.host.EscrowID(),
			observability.ReasonOwnerErr, observability.WhereTransportHandleInference,
			"HandleInference: restricted to escrow owner", echo.NewHTTPError(http.StatusForbidden, "restricted to escrow owner"))
	}

	body, err := getBody(c)
	if err != nil {
		return observability.FailNoReceipt(ctx, s.host.EscrowID(),
			observability.ReasonBodyReadErr, observability.WhereTransportHandleInference,
			"HandleInference: read body", err)
	}
	observability.Request.SetInferenceBodyBytes(op, len(body))

	return s.ServeInference(ctx, InferenceCall{
		MempoolChunks: c.Request().Header.Get(HeaderMempoolChunks) == "1",
		SessionID:     sessionID,
		Sender:        sender,
		Body:          body,
		Source:        c.Request().Method + " " + c.Path(),
		Evidence:      requestLegEvidenceFromContext(c, s.host.EscrowID()),
		Sink:          c.Response(),
		Op:            op,
		OnStreamStart: func() {
			w := c.Response()
			w.Header().Set("Content-Type", "text/event-stream")
			w.Header().Set("Cache-Control", "no-cache")
			w.Header().Set("Connection", "keep-alive")
			w.WriteHeader(http.StatusOK)
			w.Flush()
		},
	})
}

// sseErrorFlusher is implemented by ChatFrameSink. http.Flusher.Flush is void,
// so RPC gzip-buffered Send errors are only visible here.
type sseErrorFlusher interface {
	FlushErr() error
}

func flushSSE(w http.ResponseWriter) error {
	if f, ok := w.(sseErrorFlusher); ok {
		return f.FlushErr()
	}
	if f, ok := w.(http.Flusher); ok {
		f.Flush()
	}
	return nil
}

// flushSSENow sends bytes held under the chat gzip cut. Token flushes stay
// on flushSSE. The receipt uses this so the frame is on the wire before execution.
func flushSSENow(w http.ResponseWriter) error {
	if f, ok := w.(interface{ FlushNow() error }); ok {
		return f.FlushNow()
	}
	return flushSSE(w)
}

// divergenceHTTPBody is the 500 body for a post_state_root mismatch.
// message keeps the phrase gateways already match; host_state is this
// process's root inputs so the gateway can name the field that differs.
type divergenceHTTPBody struct {
	Message   string           `json:"message"`
	HostState state.RootInputs `json:"host_state"`
}

func inferenceHTTPError(err error) error {
	if div := state.AsRootDivergence(err); div != nil {
		return echo.NewHTTPError(http.StatusInternalServerError, divergenceHTTPBody{
			Message:   err.Error(),
			HostState: div.Inputs,
		}).SetInternal(err)
	}
	return echo.NewHTTPError(http.StatusInternalServerError, err.Error()).SetInternal(err)
}

var sseLineNewlineReplacer = strings.NewReplacer("\r\n", " ", "\r", " ", "\n", " ")

// replaySSEBody writes cached ML response bytes as SSE data lines, stripping
// unrequested logprobs, unwrapping stored SerializedStreamedResponse envelopes,
// and compacting/sanitizing single-object bodies so embedded newlines cannot
// split SSE framing.
func replaySSEBody(w http.ResponseWriter, body []byte) error {
	return ReplaySSEBodyForRequest(w, body, true)
}

// ReplaySSEBodyForRequest writes stored response bytes as SSE for one request.
func ReplaySSEBodyForRequest(w http.ResponseWriter, body []byte, stripLogprobs bool) error {
	if stripLogprobs {
		if stripped, err := completionapi.StripForGateway(body); err == nil {
			body = stripped
		}
	}
	if events, ok := parseSerializedStreamedEvents(body); ok {
		done := false
		for _, line := range events {
			line = sanitizeSSELine(strings.TrimSpace(line))
			if line == "" {
				continue
			}
			if payload, isData := completionapi.CutDataPayload(line); isData && completionapi.IsExactDonePayload(payload) {
				done = true
			}
			if _, err := fmt.Fprintf(w, "%s\n\n", line); err != nil {
				return err
			}
		}
		if !done {
			if _, err := fmt.Fprintf(w, "%s[DONE]\n\n", completionapi.DataPrefix); err != nil {
				return err
			}
		}
		return flushSSE(w)
	}

	payload := sanitizeSingleSSEBody(body)
	if _, err := fmt.Fprintf(w, "%s%s\n\n", completionapi.DataPrefix, payload); err != nil {
		return err
	}
	if err := flushSSE(w); err != nil {
		return err
	}
	if _, err := fmt.Fprintf(w, "%s[DONE]\n\n", completionapi.DataPrefix); err != nil {
		return err
	}
	return flushSSE(w)
}

// parseSerializedStreamedEvents matches completionapi.SerializedStreamedResponse
// envelopes (a single-key {"events":[...]} object of strings) without mistaking
// a non-streaming completion object that happens to carry an "events" field.
func parseSerializedStreamedEvents(body []byte) ([]string, bool) {
	var fields map[string]stdjson.RawMessage
	if err := stdjson.Unmarshal(body, &fields); err != nil || len(fields) != 1 {
		return nil, false
	}
	var rawEvents []stdjson.RawMessage
	if err := stdjson.Unmarshal(fields["events"], &rawEvents); err != nil || rawEvents == nil {
		return nil, false
	}
	events := make([]string, len(rawEvents))
	for i, raw := range rawEvents {
		if !bytes.HasPrefix(bytes.TrimSpace(raw), []byte(`"`)) {
			return nil, false
		}
		if err := stdjson.Unmarshal(raw, &events[i]); err != nil {
			return nil, false
		}
	}
	return events, true
}

func sanitizeSSELine(line string) string {
	if !strings.ContainsAny(line, "\r\n") {
		return line
	}
	if rest, ok := completionapi.CutDataPayload(line); ok {
		var compact bytes.Buffer
		if err := stdjson.Compact(&compact, []byte(rest)); err == nil {
			return completionapi.DataPrefix + compact.String()
		}
	}
	return sseLineNewlineReplacer.Replace(line)
}

func sanitizeSingleSSEBody(body []byte) []byte {
	trimmed := bytes.TrimSpace(body)
	var compact bytes.Buffer
	if err := stdjson.Compact(&compact, trimmed); err == nil {
		return compact.Bytes()
	}
	if !bytes.ContainsAny(body, "\r\n") {
		return body
	}
	return []byte(sseLineNewlineReplacer.Replace(string(body)))
}

// writeSSEEvent writes a single SSE data line with JSON payload.
func writeSSEEvent(w http.ResponseWriter, data interface{}) error {
	b, err := json.Marshal(data)
	if err != nil {
		return err
	}
	if _, err := fmt.Fprintf(w, "data: %s\n\n", b); err != nil {
		return err
	}
	return flushSSE(w)
}

// RateLimitMiddleware returns per-sender rate limiting for authenticated POST
// routes. Install inside AuthMiddleware so contextKeySender is set first.
// recordChatTerminal=true records throttled chat requests as terminal outcomes.
func (s *Server) RateLimitMiddleware(recordChatTerminal bool) echo.MiddlewareFunc {
	if s.rateLimit == nil {
		return func(next echo.HandlerFunc) echo.HandlerFunc { return next }
	}
	return rateLimitMiddleware(s.rateLimit, recordChatTerminal)
}

// SetPeerClients sets the executor clients for timeout verification and
// the slot→URL map reused by repair probes. Store host-signed
// SelectTransport results so RPC Attach identity matches gossip and
// RepairProbe CloneWithSigner is identity-preserving.
func (s *Server) SetPeerClients(peers map[int]HostPeerClient) {
	s.peers.setClients(peers)
	if s.host != nil {
		s.host.SetRepairProbe(s.RepairProbe)
	}
}

// CloseReadyView is the §12 producer on the hosted session.
func (s *Server) CloseReadyView() heightsync.CloseReadyView {
	if s.host == nil {
		return nil
	}
	return s.host.CloseReadyView()
}

func (s *Server) HandleVerifyTimeout(c echo.Context) (err error) {
	op, finish := startHandlerSpan(c, "verify_timeout")
	defer finish(&err)

	sender, err := getSender(c)
	if err != nil {
		return err
	}
	observability.Request.SetSender(op, sender)
	if !s.isOwner(sender) {
		return echo.NewHTTPError(http.StatusForbidden, "restricted to escrow owner")
	}

	body, err := getBody(c)
	if err != nil {
		return err
	}

	if err := CheckDiffsJSONBody(body, CatchUpLimits); err != nil {
		return echo.NewHTTPError(http.StatusBadRequest, err.Error())
	}
	var req VerifyTimeoutRequest
	if err := json.Unmarshal(body, &req); err != nil {
		return echo.NewHTTPError(http.StatusBadRequest, "invalid json")
	}

	resp, err := s.ServeVerifyTimeout(c.Request().Context(), req)
	if err != nil {
		return mapVerifyHTTP(c, err)
	}
	return writeJSON(c, http.StatusOK, resp)
}

// ServeVerifyTimeout is the transport-neutral core behind POST .../verify-timeout
// and SessionService.VerifyTimeout. Callers allow the escrow owner (gateway)
// only. A cold host CreateSession requires a creator-signed start in diffs.
// A second call for the same inference/reason replays a stored accept vote
// when one exists; a second check is never started.
func (s *Server) ServeVerifyTimeout(ctx context.Context, req VerifyTimeoutRequest) (*VerifyTimeoutResponse, error) {
	if !s.host.CompletionRequestsEnabled() {
		logging.Debug("ServeVerifyTimeout: devshard_requests_enabled=false", "subsystem", "server")
		return nil, devshard.ErrRequestsDisabled
	}

	reason, err := TimeoutReasonFromString(req.Reason)
	if err != nil {
		return nil, clientRequest(err.Error())
	}

	if len(req.Diffs) > 0 {
		diffs, dErr := decodeCatchUpDiffs(req.Diffs)
		if dErr != nil {
			return nil, dErr
		}
		s.host.ApplyCatchUpDiffs(diffs)
	}

	st, rec, ok := s.host.SnapshotForTimeout(req.InferenceID)
	if !ok || rec == nil {
		return nil, fmt.Errorf("inference %d not found", req.InferenceID)
	}
	localMempool := s.host.MempoolTxs()

	group := s.host.Group()
	executorIdx := int(req.InferenceID % uint64(len(group)))
	executorClient, err := s.timeoutExecutor(ctx, executorIdx)
	if err != nil {
		return nil, err
	}

	var accept bool
	switch reason {
	case types.TimeoutReason_TIMEOUT_REASON_REFUSED:
		accept, err = s.verifyRefusedTimeout(ctx, st, req.InferenceID, rec, PayloadFromJSON(req.Payload), localMempool, executorClient, group[executorIdx].ValidatorAddress)
	case types.TimeoutReason_TIMEOUT_REASON_EXECUTION:
		accept, err = host.VerifyExecutionTimeout(ctx, st, req.InferenceID, rec, localMempool, executorClient, s.host, s.host)
	default:
		return nil, clientRequest(fmt.Sprintf("unknown timeout reason: %s", req.Reason))
	}
	if errors.Is(err, host.ErrDuplicateChallenge) {
		if sig, slot, ok := s.host.LookupTimeoutVote(req.InferenceID, reason); ok {
			return &VerifyTimeoutResponse{Accept: true, Signature: sig, VoterSlot: slot}, nil
		}
		return &VerifyTimeoutResponse{Accept: false}, nil
	}
	if errors.Is(err, host.ErrAnswerBusy) {
		return &VerifyTimeoutResponse{Accept: false}, nil
	}
	if err != nil {
		return nil, err
	}

	resp := &VerifyTimeoutResponse{Accept: accept}
	if accept {
		slot, slotErr := s.host.SigningSlot()
		if slotErr != nil {
			return nil, slotErr
		}
		sig, voterSlot, sErr := signTimeoutVote(s.host.EscrowID(), req.InferenceID, reason, s.host.Signer(), slot)
		if sErr != nil {
			return nil, sErr
		}
		resp.Signature = sig
		resp.VoterSlot = voterSlot
		s.host.RememberTimeoutVote(req.InferenceID, reason, sig, voterSlot)
	} else {
		mempoolBytes, mErr := DevshardTxsToBytes(host.VerifiedRecoveryTxsFor(s.host, st, req.InferenceID, rec, s.host.MempoolTxs()))
		if mErr != nil {
			return nil, mErr
		}
		resp.Mempool = mempoolBytes
	}
	return resp, nil
}

// signTimeoutVote marshals and signs a TimeoutVoteContent, returning the
// signature and the voter's slot ID. Timeout votes are refused/execution only.
func signTimeoutVote(escrowID string, inferenceID uint64, reason types.TimeoutReason, signer signing.Signer, voterSlot uint32) ([]byte, uint32, error) {
	voteContent := &types.TimeoutVoteContent{
		EscrowId:    escrowID,
		InferenceId: inferenceID,
		Reason:      reason,
		Accept:      true,
	}
	voteData, err := types.CanonicalSignedBytes(voteContent)
	if err != nil {
		return nil, 0, fmt.Errorf("marshal vote: %w", err)
	}
	sig, err := signer.Sign(voteData)
	if err != nil {
		return nil, 0, fmt.Errorf("sign vote: %w", err)
	}
	return sig, voterSlot, nil
}

func signErrorMissVote(escrowID string, inferenceID uint64, signer signing.Signer, voterSlot uint32, responseHash []byte) ([]byte, uint32, error) {
	voteContent := &types.ErrorMissVoteContent{
		EscrowId:     escrowID,
		InferenceId:  inferenceID,
		Accept:       true,
		ResponseHash: responseHash,
	}
	voteData, err := types.CanonicalSignedBytes(voteContent)
	if err != nil {
		return nil, 0, fmt.Errorf("marshal vote: %w", err)
	}
	sig, err := signer.Sign(voteData)
	if err != nil {
		return nil, 0, fmt.Errorf("sign vote: %w", err)
	}
	return sig, voterSlot, nil
}

func (s *Server) HandleVerifyErrorMiss(c echo.Context) (err error) {
	op, finish := startHandlerSpan(c, "verify_error_miss")
	defer finish(&err)

	sender, err := getSender(c)
	if err != nil {
		return err
	}
	observability.Request.SetSender(op, sender)
	if !s.isOwner(sender) {
		return echo.NewHTTPError(http.StatusForbidden, "restricted to escrow owner")
	}

	body, err := getBody(c)
	if err != nil {
		return err
	}

	if err := CheckDiffsJSONBody(body, CatchUpLimits); err != nil {
		return echo.NewHTTPError(http.StatusBadRequest, err.Error())
	}
	var req VerifyErrorMissRequest
	if err := json.Unmarshal(body, &req); err != nil {
		return echo.NewHTTPError(http.StatusBadRequest, "invalid json")
	}

	resp, err := s.ServeVerifyErrorMiss(c.Request().Context(), req)
	if err != nil {
		return mapVerifyHTTP(c, err)
	}
	return writeJSON(c, http.StatusOK, resp)
}

// ServeVerifyErrorMiss is the transport-neutral core behind POST .../verify-error-miss
// and SessionService.VerifyErrorMiss. Callers allow the escrow owner (gateway)
// only. A cold host CreateSession requires a creator-signed start in diffs.
func (s *Server) ServeVerifyErrorMiss(ctx context.Context, req VerifyErrorMissRequest) (*VerifyErrorMissResponse, error) {
	_ = ctx
	if !s.host.CompletionRequestsEnabled() {
		logging.Debug("ServeVerifyErrorMiss: devshard_requests_enabled=false", "subsystem", "server")
		return nil, devshard.ErrRequestsDisabled
	}

	// The finish tx shares the diffs' budget, as on SessionService.
	diffs, dErr := decodeCatchUpDiffs(req.Diffs, req.FinishTx)
	if dErr != nil {
		return nil, dErr
	}
	if len(diffs) > 0 {
		s.host.ApplyCatchUpDiffs(diffs)
	}

	st := s.host.SnapshotState()
	localMempool := s.host.MempoolTxs()
	accept, responseHash, rejectCause, err := host.VerifyErrorMiss(st, req.InferenceID, req.FinishTx, req.ResponsePayload, localMempool, s.host)
	if err != nil {
		return nil, err
	}

	resp := &VerifyErrorMissResponse{Accept: accept, RejectCause: rejectCause}
	if accept {
		slot, slotErr := s.host.SigningSlot()
		if slotErr != nil {
			return nil, slotErr
		}
		sig, voterSlot, sErr := signErrorMissVote(s.host.EscrowID(), req.InferenceID, s.host.Signer(), slot, responseHash)
		if sErr != nil {
			return nil, sErr
		}
		resp.Signature = sig
		resp.VoterSlot = voterSlot
	} else {
		txs, recoveryErr := s.host.RecoveryTxList(req.InferenceID, nil)
		if recoveryErr != nil {
			return nil, recoveryErr
		}
		mempoolBytes, mErr := DevshardTxsToBytes(txs)
		if mErr != nil {
			return nil, mErr
		}
		resp.Mempool = mempoolBytes
	}
	return resp, nil
}

func (s *Server) HandleChallengeReceipt(c echo.Context) (err error) {
	op, finish := startHandlerSpan(c, "challenge_receipt")
	defer finish(&err)

	sender, err := getSender(c)
	if err != nil {
		return err
	}
	observability.Request.SetSender(op, sender)
	if !s.isOwner(sender) && !s.isGroupMember(sender) {
		return echo.NewHTTPError(http.StatusForbidden, "restricted to escrow owner or group member")
	}

	body, err := getBody(c)
	if err != nil {
		return err
	}

	if err := CheckDiffsJSONBody(body, PageLimits); err != nil {
		return echo.NewHTTPError(http.StatusBadRequest, err.Error())
	}
	var req ChallengeReceiptRequest
	if err := json.Unmarshal(body, &req); err != nil {
		return echo.NewHTTPError(http.StatusBadRequest, "invalid json")
	}
	observability.Request.SetInferenceID(op, req.InferenceID)
	observability.Request.SetDiffsCount(op, len(req.Diffs))

	resp, err := s.ServeChallengeReceipt(c.Request().Context(), req)
	if err != nil {
		return mapVerifyHTTP(c, err)
	}
	return writeJSON(c, http.StatusOK, resp)
}

// ServeChallengeReceipt is the transport-neutral core behind POST .../challenge-receipt
// and SessionService.ChallengeReceipt. Callers enforce owner-or-group.
func (s *Server) ServeChallengeReceipt(ctx context.Context, req ChallengeReceiptRequest) (*ChallengeReceiptResponse, error) {
	if forged, ok := forgedChallengeReceipt(s.host, req.InferenceID); ok {
		return forged, nil
	}
	predecoded := PredecodedDiffs(ctx)
	if predecoded == nil {
		// The diffs are decoded one at a time under the host lock. Bound the
		// whole page first; SessionService already did on the encoded payload.
		if err := CheckDiffsJSON(req.Diffs, PageLimits); err != nil {
			return nil, clientRequest(err.Error())
		}
	}
	wires := make([]types.DiffWire, len(req.Diffs))
	for i, dj := range req.Diffs {
		wires[i] = types.DiffWire{
			Nonce:         dj.Nonce,
			Txs:           dj.Txs,
			UserSig:       dj.UserSig,
			PostStateRoot: dj.PostStateRoot,
		}
	}

	payload := PayloadFromJSON(req.Payload)
	wantEvidence := payload != nil || len(wires) == 0
	v7 := types.RequiresMainnetHeightProof(s.host.ProtocolVersion())
	receipt, _, err := s.host.ChallengeReceiptWire(ctx, req.InferenceID, payload, wires, predecoded)
	pending := v7 && wantEvidence && errors.Is(err, types.ErrHeaderPending)
	if err != nil && !pending {
		return nil, err
	}

	// A nil payload with diffs is catch-up. The verifier discards the mempool,
	// and building it takes the host lock. An execution vote sends no diffs
	// and reads this mempool, so that call still builds it.
	var mempoolBytes [][]byte
	if wantEvidence && !v7 {
		txs, recoveryErr := s.host.RecoveryTxList(req.InferenceID, receipt)
		if recoveryErr != nil {
			return nil, recoveryErr
		}
		mempoolBytes, err = DevshardTxsToBytes(txs)
		if err != nil {
			return nil, err
		}
	} else if wantEvidence {
		recoveryTxs, readErr := s.host.RecoveryMempoolFor(req.InferenceID)
		if readErr != nil && !errors.Is(readErr, types.ErrHeaderPending) {
			return nil, readErr
		}
		pending = pending || errors.Is(readErr, types.ErrHeaderPending)
		// Receipt and ConfirmStart are one proof. Use an existing surviving
		// authorized signature, including one imported from another HA key.
		receipt = nil
		for _, tx := range recoveryTxs {
			if msg := tx.GetConfirmStart(); msg != nil {
				receipt = msg.ExecutorSig
				break
			}
		}
		mempoolBytes, err = DevshardTxsToBytes(recoveryTxs)
		if err != nil {
			return nil, err
		}
	}
	return &ChallengeReceiptResponse{Receipt: receipt, Mempool: mempoolBytes, EvidencePending: pending}, nil
}

func mapVerifyHTTP(c echo.Context, err error) error {
	if errors.Is(err, types.ErrHeaderPending) {
		return HTTPError(c, http.StatusServiceUnavailable, DevshardErrorHeaderPending, err.Error())
	}
	if errors.Is(err, devshard.ErrRequestsDisabled) {
		return HTTPError(c, http.StatusServiceUnavailable, DevshardErrorRequestsDisabled, devshard.ErrRequestsDisabled.Error())
	}
	if errors.Is(err, storage.ErrStorageBusy) {
		return HTTPError(c, http.StatusServiceUnavailable, DevshardErrorStorageBusy, err.Error())
	}
	var cre *clientRequestError
	if errors.As(err, &cre) {
		return echo.NewHTTPError(http.StatusBadRequest, cre.Error())
	}
	return echo.NewHTTPError(http.StatusInternalServerError, err.Error()).SetInternal(err)
}

type clientRequestError struct{ msg string }

func (e *clientRequestError) Error() string { return e.msg }

func clientRequest(msg string) error {
	return &clientRequestError{msg: msg}
}

// IsClientRequest is a malformed request the HTTP path maps to 400.
func IsClientRequest(err error) bool {
	var cre *clientRequestError
	return errors.As(err, &cre)
}

// decodeCatchUpDiffs decodes the catch-up diffs of a verify request within
// CatchUpLimits, the budget SessionService applies to the same request. txs
// are other encoded txs of the request that draw on that budget.
func decodeCatchUpDiffs(djs []DiffJSON, txs ...[]byte) ([]types.Diff, error) {
	diffs, err := DiffsFromJSON(djs, CatchUpLimits, txs...)
	if err != nil {
		return nil, clientRequest(err.Error())
	}
	return diffs, nil
}

func (s *Server) HandleGossipNonce(c echo.Context) (err error) {
	op, finish := startHandlerSpan(c, "gossip_nonce")
	defer finish(&err)

	sender, err := getSender(c)
	if err != nil {
		return err
	}
	observability.Request.SetSender(op, sender)
	if !s.isGroupMember(sender) {
		return echo.NewHTTPError(http.StatusForbidden, "gossip restricted to group members")
	}

	body, err := getBody(c)
	if err != nil {
		return err
	}

	var req GossipNonceRequest
	if err := json.Unmarshal(body, &req); err != nil {
		return echo.NewHTTPError(http.StatusBadRequest, "invalid json")
	}
	observability.Request.SetNonce(op, req.Nonce)
	observability.Request.SetSlotID(op, req.SlotID)
	observability.Request.SetStateHash(op, hex.EncodeToString(req.StateHash))

	if err := s.ServeGossipNonce(req); err != nil {
		return mapGossipHTTP(err)
	}
	return c.NoContent(http.StatusOK)
}

// ServeGossipNonce is the transport-neutral core behind POST .../gossip/nonce
// and GossipService.Nonce. Callers enforce group membership.
func (s *Server) ServeGossipNonce(req GossipNonceRequest) error {
	if len(req.StateSig) == 0 {
		return ErrGossipMissingStateSig
	}
	// A state root is a SHA-256 digest. The gossip seen map keeps this value.
	if len(req.StateHash) != sha256.Size {
		return ErrGossipInvalidStateHash
	}
	if req.SlotID >= uint32(len(s.host.Group())) {
		return ErrGossipInvalidSlot
	}

	// Verify stateSig recovers to an actor for the claimed slot.
	// SlotIDs are compact 0..len(group)-1 so direct index is safe after bounds check above.
	sigContent := &types.StateSignatureContent{
		StateRoot: req.StateHash,
		EscrowId:  s.host.EscrowID(),
		Nonce:     req.Nonce,
	}
	sigData, err := proto.Marshal(sigContent)
	if err != nil {
		return fmt.Errorf("%w: %v", errGossipMarshal, err)
	}
	addr, err := s.verifier.RecoverAddress(sigData, req.StateSig)
	if err != nil {
		return ErrGossipInvalidStateSig
	}
	// A nonce past this host's head may carry bindings this host has not
	// applied yet, so its signer is admitted the way next-diff messages
	// are (history plus the grant source) and the notification can start
	// the catch-up that brings those bindings in. A nonce at or below the
	// head is judged by the history at that nonce.
	if req.Nonce > s.host.LatestNonce() {
		if !s.host.SlotActors().Allows(req.SlotID, addr) && !s.futureSignerGranted(req.SlotID, addr) {
			return ErrGossipInvalidStateSig
		}
	} else if !s.host.SlotActorsAt(req.Nonce).Allows(req.SlotID, addr) {
		return ErrGossipInvalidStateSig
	}

	if s.gossip != nil {
		if err := s.gossip.OnNonceReceived(req.Nonce, req.StateHash, req.StateSig, req.SlotID); err != nil {
			return err
		}
	}

	if err := s.host.AccumulateGossipSig(req.Nonce, req.StateHash, req.StateSig, req.SlotID); err != nil {
		logging.Debug("accumulate gossip sig skipped", "subsystem", "server", "nonce", req.Nonce, "error", err)
	}
	return nil
}

// futureSignerGranted reports whether addr holds a live grant from the slot's
// validator according to the bridge: a key the history revoked may be bound
// again by a later grant in diffs this host has not applied, and a
// notification signed by it has to start that catch-up. Signature
// accumulation still checks the signer against the recovered history.
func (s *Server) futureSignerGranted(slotID uint32, addr string) bool {
	if s.bridge == nil {
		return false
	}
	group := s.host.Group()
	if int(slotID) >= len(group) {
		return false
	}
	ok, err := s.bridge.VerifyWarmKey(addr, group[slotID].ValidatorAddress)
	return err == nil && ok
}

func (s *Server) HandleGossipTxs(c echo.Context) (err error) {
	op, finish := startHandlerSpan(c, "gossip_txs")
	defer finish(&err)

	sender, err := getSender(c)
	if err != nil {
		return err
	}
	observability.Request.SetSender(op, sender)
	if !s.isGroupMember(sender) {
		return echo.NewHTTPError(http.StatusForbidden, "gossip restricted to group members")
	}

	body, err := getBody(c)
	if err != nil {
		return err
	}

	if err := CheckTxsJSONBody(body); err != nil {
		return echo.NewHTTPError(http.StatusBadRequest, err.Error())
	}
	var req GossipTxsRequest
	if err := decodeTxListJSON(body, &req); err != nil {
		if errors.Is(err, types.ErrDecodeLimit) {
			return echo.NewHTTPError(http.StatusBadRequest, err.Error())
		}
		return echo.NewHTTPError(http.StatusBadRequest, "invalid json")
	}
	observability.Request.SetGossipTxsBytes(op, len(req.Txs))

	txs, err := DevshardTxsFromBytes(req.Txs)
	if err != nil {
		return echo.NewHTTPError(http.StatusBadRequest, "decode txs: "+err.Error())
	}
	observability.Request.SetGossipTxsCount(op, len(txs))
	s.ServeGossipTxs(txs)
	return c.NoContent(http.StatusOK)
}

// ServeGossipTxs is the transport-neutral core behind POST .../gossip/txs
// and GossipService.Txs. Callers enforce group membership and decode txs.
func (s *Server) ServeGossipTxs(txs []*types.DevshardTx) {
	if s.gossip != nil {
		s.gossip.OnTxsReceived(txs)
	}
}

func mapGossipHTTP(err error) error {
	switch {
	case errors.Is(err, ErrGossipMissingStateSig), errors.Is(err, ErrGossipInvalidSlot), errors.Is(err, ErrGossipInvalidStateHash), errors.Is(err, ErrGossipInvalidStateSig):
		return echo.NewHTTPError(http.StatusBadRequest, err.Error())
	case errors.Is(err, errGossipMarshal):
		return echo.NewHTTPError(http.StatusInternalServerError, "marshal sig content")
	default:
		return echo.NewHTTPError(http.StatusConflict, err.Error())
	}
}

func (s *Server) HandleGetSignatures(c echo.Context) (err error) {
	op, finish := startHandlerSpan(c, "get_signatures")
	defer finish(&err)

	nonceStr := c.QueryParam("nonce")
	if nonceStr == "" {
		return echo.NewHTTPError(http.StatusBadRequest, "missing 'nonce' parameter")
	}
	nonce, err := strconv.ParseUint(nonceStr, 10, 64)
	if err != nil {
		return echo.NewHTTPError(http.StatusBadRequest, "invalid 'nonce' parameter")
	}
	observability.Request.SetNonce(op, nonce)

	sigs, err := s.ServeGetSignatures(nonce)
	if err != nil {
		return echo.NewHTTPError(http.StatusInternalServerError, err.Error())
	}
	observability.Request.SetSignaturesReturned(op, len(sigs))

	return writeJSON(c, http.StatusOK, SignaturesResponse{Signatures: sigs})
}

// ServeGetSignatures is the transport-neutral core behind GET .../signatures
// and SessionService.GetSignatures.
func (s *Server) ServeGetSignatures(nonce uint64) (map[uint32][]byte, error) {
	return s.host.GetSignatures(nonce)
}

// ServeGetState is the applied tip behind SessionService.GetState.
// The peer session and AllowsSender gate that RPC.
func (s *Server) ServeGetState() (uint64, []byte, error) {
	return s.host.StateHead()
}

func (s *Server) HandleGetDiffs(c echo.Context) (err error) {
	op, finish := startHandlerSpan(c, "get_diffs")
	defer finish(&err)

	fromStr := c.QueryParam("from")
	toStr := c.QueryParam("to")

	from, err := strconv.ParseUint(fromStr, 10, 64)
	if err != nil {
		return echo.NewHTTPError(http.StatusBadRequest, "invalid 'from' parameter")
	}
	to, err := strconv.ParseUint(toStr, 10, 64)
	if err != nil {
		return echo.NewHTTPError(http.StatusBadRequest, "invalid 'to' parameter")
	}
	observability.Request.SetDiffsRange(op, from, to)

	records, err := s.ServeGetDiffs(from, to)
	if errors.Is(err, storage.ErrDiffPageLimit) {
		return echo.NewHTTPError(http.StatusBadRequest, err.Error())
	}
	if err != nil {
		if errors.Is(err, ErrNoStorage) {
			return echo.NewHTTPError(http.StatusNotFound, err.Error())
		}
		return echo.NewHTTPError(http.StatusInternalServerError, err.Error())
	}
	observability.Request.SetDiffsReturned(op, len(records))

	type diffRecordJSON struct {
		DiffJSON  `json:"diff"`
		StateHash []byte `json:"state_hash"`
	}

	result := make([]diffRecordJSON, len(records))
	for i, rec := range records {
		dj, err := DiffToJSON(rec.Diff)
		if err != nil {
			return echo.NewHTTPError(http.StatusInternalServerError, fmt.Sprintf("encode diff %d: %v", rec.Nonce, err))
		}
		result[i] = diffRecordJSON{DiffJSON: dj, StateHash: rec.StateHash}
	}

	return writeJSON(c, http.StatusOK, result)
}

// ServeGetDiffs is the transport-neutral core behind GET .../diffs
// and SessionService.GetDiffs.
func (s *Server) ServeGetDiffs(from, to uint64) ([]types.DiffRecord, error) {
	if s.store == nil {
		return nil, ErrNoStorage
	}
	return storage.LoadBoundedDiffs(s.store, s.host.EscrowID(), from, to)
}

func (s *Server) HandleGetMempool(c echo.Context) (err error) {
	op, finish := startHandlerSpan(c, "get_mempool")
	defer finish(&err)

	escrow, after := s.host.EscrowID(), c.QueryParam("after")
	var sender string
	if after != "" {
		header := c.Request().Header
		sig, sigErr := hex.DecodeString(header.Get(HeaderSignature))
		ts, tsErr := strconv.ParseInt(header.Get(HeaderTimestamp), 10, 64)
		if sigErr != nil || len(sig) == 0 || tsErr != nil {
			return echo.NewHTTPError(http.StatusUnauthorized, "invalid mempool paging signature")
		}
		sender, err = VerifyRequest(s.verifier, escrow, mempoolPageSignature(after), sig, ts, time.Now().Unix())
		if err != nil {
			return echo.NewHTTPError(http.StatusUnauthorized, "invalid mempool paging signature")
		}
		if !s.isAllowedSender(sender) {
			return echo.NewHTTPError(http.StatusForbidden, "sender not in group")
		}
	}
	txs, next, err := s.mempoolPages.Page(escrow, sender, after, func() ([]*types.DevshardTx, error) {
		return s.ServeGetMempool(c.Request().Context())
	})
	if err != nil {
		if errors.Is(err, ErrMempoolSnapshot) {
			if after != mempoolFirstPage {
				return echo.NewHTTPError(http.StatusGone, err.Error())
			}
			return echo.NewHTTPError(http.StatusServiceUnavailable, err.Error())
		}
		return echo.NewHTTPError(http.StatusInternalServerError, err.Error())
	}
	observability.Request.SetMempoolSize(op, len(txs))
	data, err := DevshardTxsToBytes(txs)
	if err != nil {
		return echo.NewHTTPError(http.StatusInternalServerError, err.Error())
	}
	observability.Request.SetResponseContentLength(op, len(data))
	return writeJSON(c, http.StatusOK, mempoolJSONResponse{Txs: data, NextAfter: next})
}

// ServeGetMempool is the transport-neutral core behind GET .../mempool
// and SessionService.GetMempool.
func (s *Server) ServeGetMempool(ctx context.Context) ([]*types.DevshardTx, error) {
	if catchErr := s.host.CatchUpFromStore(ctx); catchErr != nil {
		logging.Debug("get_mempool catch-up from store failed",
			"subsystem", "transport",
			"escrow_id", s.host.EscrowID(),
			"error", catchErr)
	}
	s.host.EnqueueDueValidations()
	return s.host.MempoolTxs(), nil
}
