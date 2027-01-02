package rpcserver

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"net/http"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"connectrpc.com/connect"

	"devshard/observability"
	"devshard/signing"
	"devshard/transport"
	"devshard/transport/rpcpb"
	"devshard/transport/rpcpb/rpcpbconnect"
)

// maxAttachRecvBytes caps the body of the unauthenticated Attach before ECDSA. See devshard/docs/rpc-admission.md, "Admission order".
const (
	defaultSessionTTL        = 2 * time.Minute
	defaultHeartbeat         = 30 * time.Second
	defaultWatchWriteTimeout = 10 * time.Second
	defaultChatReadTimeout   = 15 * time.Second
	defaultChatSendTimeout   = 30 * time.Second
	minAttachNonceBytes      = 16
	maxAttachNonceBytes      = 32

	defaultMessagesPerMin           = transport.DefaultRPCMessagesPerMin
	defaultMaxStreams               = transport.DefaultRPCMaxStreams
	defaultMaxSessions              = 10_000
	defaultAttachFloorPerMin        = transport.DefaultRPCAttachFloorPerMin
	defaultAttachBurst              = 50
	defaultAttachRefillPerSec       = 50
	defaultAttachInFlight           = 50
	defaultOriginAttachBurst        = 10
	defaultOriginAttachRefillPerSec = 10
	defaultOriginAttachInFlight     = 4
	maxOriginAttachEntries          = 4096
	originAttachEvictBatch          = 32
	maxAttachRecvBytes              = 4 << 10
	attachRetryAfterSec             = 1
)

type AllowPeer func(ctx context.Context, address string) (bool, error)

// See devshard/docs/rpc-admission.md, "Attach and session tokens".
type PeerAuthConfig struct {
	SessionTTL        time.Duration
	Heartbeat         time.Duration
	WatchWriteTimeout time.Duration
	ChatReadTimeout   time.Duration
	ChatSendTimeout   time.Duration
	MaxSessions       int
	SessionKey        []byte
	Version           string
	KeyID             byte
	AttachFloorPerMin int
	Limits            *transport.ChannelLimitConfig
	Allow             AllowPeer
	LiveSession       func(escrowID string) bool
	Now               func() time.Time
}

type PeerAuthHandler struct {
	rpcpbconnect.UnimplementedPeerAuthServiceHandler

	verifier    signing.Verifier
	hostAddress string
	cfg         PeerAuthConfig

	sessionKey []byte
	keyID      byte

	closeCh   chan struct{}
	closeOnce sync.Once
	closed    atomic.Bool

	attachMu     sync.Mutex
	attachBucket attachBucket
	origins      *originAttachTable

	limiter *channelLimiter
	traffic *transport.RPCTraffic
}

func NewPeerAuthHandler(verifier signing.Verifier, hostAddress string, cfg PeerAuthConfig) *PeerAuthHandler {
	if cfg.SessionTTL <= 0 {
		cfg.SessionTTL = defaultSessionTTL
	}
	if cfg.Heartbeat <= 0 {
		cfg.Heartbeat = defaultHeartbeat
	}
	if cfg.WatchWriteTimeout == 0 {
		cfg.WatchWriteTimeout = defaultWatchWriteTimeout
	}
	if cfg.ChatReadTimeout == 0 {
		cfg.ChatReadTimeout = defaultChatReadTimeout
	}
	if cfg.ChatSendTimeout == 0 {
		cfg.ChatSendTimeout = defaultChatSendTimeout
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if cfg.MaxSessions <= 0 {
		cfg.MaxSessions = defaultMaxSessions
	}
	limits := transport.ChannelLimitConfig{}.WithDefaults()
	if cfg.Limits != nil {
		limits = cfg.Limits.WithDefaults()
	}
	if limits.Disabled {
		cfg.AttachFloorPerMin = math.MaxInt
	} else if cfg.AttachFloorPerMin <= 0 {
		cfg.AttachFloorPerMin = limits.AttachFloorPerMin
		if cfg.AttachFloorPerMin <= 0 {
			cfg.AttachFloorPerMin = defaultAttachFloorPerMin
		}
		cfg.AttachFloorPerMin = transport.ClampAttachFloorPerMin(cfg.AttachFloorPerMin)
	} else {
		cfg.AttachFloorPerMin = transport.ClampAttachFloorPerMin(cfg.AttachFloorPerMin)
	}
	limiter := newChannelLimiter(limits, cfg.Now)
	limiter.maxWatches = cfg.MaxSessions
	key := append([]byte(nil), cfg.SessionKey...)
	if len(key) == 0 {
		key = make([]byte, 32)
		if _, err := rand.Read(key); err != nil {
			panic("devshard: peer session key: " + err.Error())
		}
	}
	keyID := cfg.KeyID
	if keyID == 0 {
		keyID = SessionKeyID
	}
	return &PeerAuthHandler{
		verifier:    verifier,
		hostAddress: hostAddress,
		cfg:         cfg,
		sessionKey:  key,
		keyID:       keyID,
		closeCh:     make(chan struct{}),
		origins:     newOriginAttachTable(),
		limiter:     limiter,
		traffic:     transport.NewRPCTraffic(cfg.Now),
	}
}

func (h *PeerAuthHandler) now() time.Time { return h.cfg.Now() }

func (h *PeerAuthHandler) Traffic() *transport.RPCTraffic {
	if h == nil {
		return nil
	}
	return h.traffic
}

func (h *PeerAuthHandler) checkAllow(ctx context.Context, addr string) error {
	if h.cfg.Allow == nil {
		return nil
	}
	if EscrowIDFromContext(ctx) == "" {
		return connect.NewError(connect.CodeInvalidArgument, errors.New("missing escrow id"))
	}
	allowed, err := h.cfg.Allow(ctx, addr)
	if err != nil {
		return mapAllowError(err)
	}
	if !allowed {
		return connect.NewError(connect.CodePermissionDenied, errors.New("peer is not a known participant"))
	}
	return nil
}

func attachDoorRequired(ctx context.Context) bool {
	id := EscrowIDFromContext(ctx)
	return id != "" && id != transport.HostRPCEscrowID
}

func (h *PeerAuthHandler) advertisedRateLimits() *rpcpb.RateLimits {
	if h == nil || h.limiter == nil {
		return advertisedRateLimits(transport.ChannelLimitConfig{}.WithDefaults())
	}
	return h.limiter.advertised()
}

func (h *PeerAuthHandler) Attach(ctx context.Context, req *connect.Request[rpcpb.AttachRequest]) (*connect.Response[rpcpb.AttachResponse], error) {
	resp, err := h.attach(ctx, req)
	h.observeAttach(ctx, err)
	if err != nil {
		observability.IncPeerRPCAttach(connect.CodeOf(err).String())
		return nil, err
	}
	observability.IncPeerRPCAttach("ok")
	return resp, nil
}

func (h *PeerAuthHandler) attach(ctx context.Context, req *connect.Request[rpcpb.AttachRequest]) (*connect.Response[rpcpb.AttachResponse], error) {
	if h.Closed() {
		return nil, hostShuttingDown()
	}
	msg := req.Msg
	if msg == nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("nil attach request"))
	}
	if msg.PeerAddress == "" {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("peer_address is required"))
	}
	if n := len(msg.AttachNonce); n < minAttachNonceBytes || n > maxAttachNonceBytes {
		return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("attach_nonce must be %d–%d bytes", minAttachNonceBytes, maxAttachNonceBytes))
	}
	if len(msg.ChannelBinding) != 0 {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("channel_binding must be empty: HTTP/1.1 has no TLS layer"))
	}
	if msg.HostAddress == "" {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("host_address is required"))
	}
	if h.hostAddress == "" || msg.HostAddress != h.hostAddress {
		return nil, connect.NewError(connect.CodeUnauthenticated, errors.New("host_address does not match"))
	}
	if msg.ProtocolVersion == "" {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("protocol_version is required"))
	}
	if msg.ProtocolVersion != transport.AttachProtocolVersion {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("unsupported protocol_version"))
	}

	// See devshard/docs/rpc-admission.md, "Attach budgets".
	tokenPeer, tokenLive, tokenExpired := h.sessionHeaderToken(req.Header())
	onHostURL := EscrowIDFromContext(ctx) == transport.HostRPCEscrowID
	if onHostURL && !tokenLive {
		return nil, hostRenewalRefused(tokenExpired)
	}
	if tokenLive {
		if err := h.limiter.takeRenewal(ctx, tokenPeer); err != nil {
			return nil, err
		}
	} else {
		release, err := h.acquireAttachVerify(req.Header())
		if err != nil {
			return nil, err
		}
		defer release()
	}

	recovered, err := transport.VerifyAttach(h.verifier, msg, h.now().Unix())
	if err != nil {
		if tokenLive {
			h.takeAttachToken()
		}
		return nil, connect.NewError(connect.CodeUnauthenticated, err)
	}
	if tokenLive && recovered != tokenPeer && !h.takeAttachToken() {
		return nil, attachFloorExhausted(attachRetryAfterSec)
	}
	if recovered != msg.PeerAddress {
		return nil, connect.NewError(connect.CodeUnauthenticated, fmt.Errorf("recovered address %s does not match peer_address", recovered))
	}
	wasLive := tokenLive && recovered == tokenPeer
	if onHostURL && !wasLive {
		return nil, hostRenewalRefused(false)
	}
	if !wasLive || attachDoorRequired(ctx) {
		if err := h.checkAllow(ctx, recovered); err != nil {
			return nil, err
		}
	}

	if h.Closed() {
		return nil, hostShuttingDown()
	}
	attachedUnix := msg.Timestamp
	if now := h.now().Unix(); now < attachedUnix {
		attachedUnix = now
	}
	token, expires, err := issueSessionToken(h.sessionKey, h.keyID, h.hostAddress, h.cfg.Version, recovered, attachedUnix, h.cfg.SessionTTL, msg.AttachNonce)
	if err != nil {
		return nil, connect.NewError(connect.CodeInternal, err)
	}
	return connect.NewResponse(&rpcpb.AttachResponse{
		SessionToken: token,
		ExpiresAt:    expires.Unix(),
		Limits:       h.advertisedRateLimits(),
	}), nil
}

func (h *PeerAuthHandler) Watch(ctx context.Context, req *connect.Request[rpcpb.WatchRequest], stream *connect.ServerStream[rpcpb.SessionEvent]) error {
	_ = req
	token := TokenFromContext(ctx)
	if _, _, err := h.openToken(token); err != nil {
		return err
	}

	sendBeat := func() error {
		if err := setWatchWriteDeadline(ctx, h.cfg.WatchWriteTimeout); err != nil {
			return err
		}
		if err := stream.Send(&rpcpb.SessionEvent{
			Event: &rpcpb.SessionEvent_Beat{
				Beat: &rpcpb.Heartbeat{UnixSeconds: h.now().Unix()},
			},
		}); err != nil {
			return err
		}
		return clearWatchWriteDeadline(ctx)
	}
	if err := sendBeat(); err != nil {
		return err
	}
	ticker := time.NewTicker(h.cfg.Heartbeat)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-h.closeCh:
			return hostShuttingDown()
		case <-ticker.C:
			if h.Closed() {
				return hostShuttingDown()
			}
			if _, _, err := h.openToken(token); err != nil {
				return err
			}
			if err := sendBeat(); err != nil {
				return err
			}
		}
	}
}

func (h *PeerAuthHandler) openToken(token []byte) (string, time.Time, error) {
	peer, exp, expired, err := openSessionToken(h.sessionKey, h.keyID, h.hostAddress, h.cfg.Version, token, h.now(), sessionTokenSkew)
	if expired {
		return "", time.Time{}, connect.NewError(connect.CodeUnauthenticated, errors.New("session expired"))
	}
	if err != nil {
		return "", time.Time{}, connect.NewError(connect.CodeUnauthenticated, errors.New("invalid or expired session token"))
	}
	return peer, exp, nil
}

func (h *PeerAuthHandler) LookupToken(token []byte) (string, bool) {
	peer, ok, _ := h.inspectToken(token)
	return peer, ok
}

func (h *PeerAuthHandler) inspectToken(token []byte) (peer string, ok, expired bool) {
	if h == nil || h.Closed() || len(token) == 0 || len(token) > maxSessionTokenBytes {
		return "", false, false
	}
	peer, _, expired, err := openSessionToken(h.sessionKey, h.keyID, h.hostAddress, h.cfg.Version, token, h.now(), sessionTokenSkew)
	if expired {
		return peer, false, true
	}
	if err != nil {
		return "", false, false
	}
	return peer, true, false
}

func (h *PeerAuthHandler) sessionHeaderToken(header http.Header) (peer string, live, expired bool) {
	if h == nil || header == nil {
		return "", false, false
	}
	enc := header.Get(transport.SessionHeader)
	if enc == "" || len(enc) > maxSessionTokenBytes*2 {
		return "", false, false
	}
	raw, err := hex.DecodeString(enc)
	if err != nil || len(raw) == 0 {
		return "", false, false
	}
	peer, live, expired = h.inspectToken(raw)
	if !live {
		return "", false, expired
	}
	return peer, true, false
}

func hostRenewalRefused(expired bool) error {
	if expired {
		return connect.NewError(connect.CodeUnauthenticated, errSessionExpired)
	}
	return handshakeRequired()
}

func (h *PeerAuthHandler) takeAttachToken() bool {
	return h.spendAttachToken(false)
}

func (h *PeerAuthHandler) spendAttachToken(inFlight bool) bool {
	burst, perSec, maxIn, unlimited := h.attachLimit()
	if unlimited {
		return true
	}
	now := h.now()
	h.attachMu.Lock()
	defer h.attachMu.Unlock()
	h.attachBucket.refill(now, burst, perSec)
	if h.attachBucket.tokens < 1 {
		if h.limiter != nil {
			h.limiter.warnBanned(context.Background(), rpcpbconnect.PeerAuthServiceAttachProcedure, zoneAttachFloor, "process")
		}
		return false
	}
	if inFlight && h.attachBucket.inFlight >= maxIn {
		if h.limiter != nil {
			h.limiter.warnBanned(context.Background(), rpcpbconnect.PeerAuthServiceAttachProcedure, zoneAttachFloor, "process")
		}
		return false
	}
	h.attachBucket.tokens--
	if inFlight {
		h.attachBucket.inFlight++
	}
	return true
}

func (h *PeerAuthHandler) attachLimit() (burst, perSec float64, maxIn int, unlimited bool) {
	n := h.cfg.AttachFloorPerMin
	if n <= 0 || n == math.MaxInt {
		return 0, 0, 0, true
	}
	if n < defaultAttachBurst {
		return float64(n), float64(n), n, false
	}
	return defaultAttachBurst, defaultAttachRefillPerSec, defaultAttachInFlight, false
}

type attachBucket struct {
	tokens   float64
	burst    float64
	perSec   float64
	last     time.Time
	ready    bool
	inFlight int
}

func (b *attachBucket) refill(now time.Time, burst, perSec float64) {
	if b == nil {
		return
	}
	if !b.ready || b.burst != burst || b.perSec != perSec {
		b.tokens = burst
		b.burst = burst
		b.perSec = perSec
		b.last = now
		b.ready = true
		return
	}
	elapsed := now.Sub(b.last).Seconds()
	if elapsed <= 0 {
		return
	}
	b.tokens += elapsed * b.perSec
	if b.tokens > b.burst {
		b.tokens = b.burst
	}
	b.last = now
}

const (
	attachProcessLimitMessage = "too many attach attempts"
	attachOriginLimitMessage  = "too many attach attempts for this address"
)

func attachFloorExhausted(retryAfterSec int) error {
	return attachExhausted(attachProcessLimitMessage, retryAfterSec)
}

func attachOriginExhausted(retryAfterSec int) error {
	return attachExhausted(attachOriginLimitMessage, retryAfterSec)
}

func attachExhausted(msg string, retryAfterSec int) error {
	err := connect.NewError(connect.CodeResourceExhausted, errors.New(msg))
	err.Meta().Set("Retry-After", strconv.Itoa(retryAfterSec))
	return err
}

func retryAfterSeconds(d time.Duration) int {
	if d < time.Second {
		return 1
	}
	sec := int((d + time.Second - 1) / time.Second)
	if sec < 1 {
		return 1
	}
	return sec
}

// See devshard/docs/rpc-admission.md, "Shutdown and statistics".
func (h *PeerAuthHandler) Close() {
	h.closeOnce.Do(func() {
		h.closed.Store(true)
		close(h.closeCh)
	})
}

func hostShuttingDown() error {
	return connect.NewError(connect.CodeFailedPrecondition, errors.New("host shutting down"))
}

func (h *PeerAuthHandler) Closed() bool {
	return h != nil && h.closed.Load()
}

func setWatchWriteDeadline(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return nil
	}
	return writeDeadline(ctx, time.Now().Add(d))
}

func clearWatchWriteDeadline(ctx context.Context) error {
	return writeDeadline(ctx, time.Time{})
}

func writeDeadline(ctx context.Context, deadline time.Time) error {
	w := responseWriterFromContext(ctx)
	if w == nil {
		return nil
	}
	err := http.NewResponseController(w).SetWriteDeadline(deadline)
	if err == nil || errors.Is(err, http.ErrNotSupported) {
		return nil
	}
	return err
}
