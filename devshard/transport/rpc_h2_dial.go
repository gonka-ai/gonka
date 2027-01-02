package transport

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net"
	"net/url"
	"os"
	"strings"
	"sync"
	"syscall"
	"time"

	"connectrpc.com/connect"

	"devshard/logging"

	"golang.org/x/net/http2"
)

const (
	envRPCH2Upgrade = "DEVSHARD_RPC_H2_UPGRADE"
	envRPCH2GRPC    = "DEVSHARD_RPC_GRPC"

	PeerRPCALPN = "gonka-rpc/1"

	DefaultRPCH2MissTTL = 30 * time.Minute

	DefaultRPCH2MissTTLJitter = 0.10

	DefaultRPCH2ProbeTimeout = 3 * time.Second

	DefaultRPCH2IdleConnTimeout = 120 * time.Second

	DefaultRPCH2ReadIdleTimeout = 15 * time.Second

	DefaultRPCH2PingTimeout = 5 * time.Second
)

// See devshard/docs/peer-connections.md, "Dial set".
type PeerRPCDialSet struct {
	InferenceURL string
	H2URL        string
}

func (s PeerRPCDialSet) Origins() []string {
	out := make([]string, 0, 2)
	if s.InferenceURL != "" {
		out = append(out, s.InferenceURL)
	}
	if s.H2URL != "" {
		out = append(out, s.H2URL)
	}
	return out
}

func RPCH2UpgradeEnabled(raw string) bool {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "0", "false", "no", "off":
		return false
	default:
		return true
	}
}

func RPCH2GRPCEnabled(raw string) bool {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "1", "true", "yes", "on":
		return true
	default:
		return false
	}
}

func PeerRPCDialSetFromEnv(inferenceURL string) (PeerRPCDialSet, error) {
	return PeerRPCDialSetFrom(inferenceURL, os.Getenv(envRPCH2Upgrade))
}

func PeerRPCDialSetFrom(inferenceURL, upgrade string) (PeerRPCDialSet, error) {
	out := PeerRPCDialSet{InferenceURL: strings.TrimSpace(inferenceURL)}
	if out.InferenceURL == "" {
		return PeerRPCDialSet{}, fmt.Errorf("inference URL is empty")
	}
	origin, err := inferenceOrigin(out.InferenceURL)
	if err != nil {
		return PeerRPCDialSet{}, err
	}
	if !RPCH2UpgradeEnabled(upgrade) {
		return out, nil
	}
	out.H2URL = origin
	return out, nil
}

func inferenceOrigin(base string) (string, error) {
	u, err := url.Parse(strings.TrimSpace(base))
	if err != nil {
		return "", fmt.Errorf("inference URL: %w", err)
	}
	if u.Scheme == "" || u.Host == "" {
		return "", fmt.Errorf("inference URL %q has no host", base)
	}
	switch strings.ToLower(u.Scheme) {
	case "http", "https":
	default:
		return "", fmt.Errorf("inference URL %q: scheme %q is not http or https", base, u.Scheme)
	}
	u.Path = ""
	u.RawPath = ""
	u.RawQuery = ""
	u.Fragment = ""
	return u.String(), nil
}

func inferenceHostKey(raw string) string {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Hostname() == "" {
		return ""
	}
	scheme := strings.ToLower(u.Scheme)
	port := u.Port()
	if port == "" {
		switch scheme {
		case "http":
			port = "80"
		case "https":
			port = "443"
		default:
			return ""
		}
	}
	host := strings.ToLower(u.Hostname())
	if ip := net.ParseIP(host); ip != nil {
		host = ip.String()
	}
	return scheme + "://" + net.JoinHostPort(host, port)
}

func rpcH2ServerName(inferenceURL string) string {
	u, err := url.Parse(strings.TrimSpace(inferenceURL))
	if err != nil || u == nil {
		return ""
	}
	return u.Hostname()
}

const DefaultRPCH2CloseBackoff = 30 * time.Second

// See devshard/docs/peer-connections.md, "What counts as a miss".
type h2MissEntry struct {
	until      time.Time
	backoff    time.Duration
	generation uint64
	probing    bool
	done       chan struct{}
}
type h2MissCache struct {
	mu      sync.Mutex
	entries map[string]h2MissEntry
	serial  uint64
	now     func() time.Time
	ttl     time.Duration
	jitter  func(time.Duration) time.Duration
}

func newH2MissCache(ttl time.Duration, now func() time.Time) *h2MissCache {
	if ttl <= 0 {
		ttl = DefaultRPCH2MissTTL
	}
	if now == nil {
		now = time.Now
	}
	return &h2MissCache{entries: make(map[string]h2MissEntry), now: now, ttl: ttl, jitter: jitterRPCH2MissTTL}
}

func jitterRPCH2MissTTL(ttl time.Duration) time.Duration {
	if ttl <= 0 {
		return ttl
	}
	span := time.Duration(float64(ttl) * DefaultRPCH2MissTTLJitter)
	if span <= 0 {
		return ttl
	}
	off := time.Duration(rand.Int64N(int64(2*span+1))) - span
	return ttl + off
}

func (c *h2MissCache) skip(key string) bool {
	if c == nil || key == "" {
		return false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	e := c.entries[key]
	return e.probing || c.now().Before(e.until)
}

func (c *h2MissCache) begin(key string) (uint64, bool) {
	if c == nil || key == "" {
		return 0, false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	e := c.entries[key]
	if e.probing || c.now().Before(e.until) {
		return 0, false
	}
	if _, found := c.entries[key]; !found && len(c.entries) >= 4096 {
		oldestKey := ""
		var oldest time.Time
		for k, v := range c.entries {
			if !v.probing && (oldestKey == "" || v.until.Before(oldest)) {
				oldestKey, oldest = k, v.until
			}
		}
		if oldestKey == "" {
			return 0, false
		}
		delete(c.entries, oldestKey)
	}
	c.serial++
	e.generation, e.probing = c.serial, true
	e.done = make(chan struct{})
	c.entries[key] = e
	return e.generation, true
}

func (c *h2MissCache) acquire(ctx context.Context, key string) (uint64, bool) {
	for {
		if ctx.Err() != nil {
			return 0, false
		}
		if generation, ok := c.begin(key); ok {
			return generation, true
		}
		c.mu.Lock()
		e := c.entries[key]
		c.mu.Unlock()
		if !e.probing {
			return 0, false
		}
		select {
		case <-e.done:
		case <-ctx.Done():
			return 0, false
		}
	}
}

func (c *h2MissCache) finish(key string, generation uint64, err error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	e, ok := c.entries[key]
	if !ok || !e.probing || e.generation != generation {
		return
	}
	close(e.done)
	if err == nil {
		delete(c.entries, key)
		return
	}
	e.probing = false
	var wait time.Duration
	switch classifyRPCH2Miss(err) {
	case h2ProtocolMiss:
		wait = c.ttl
	case h2Closed:
		if e.backoff == 0 {
			e.backoff = min(DefaultRPCH2CloseBackoff, c.ttl)
		} else {
			e.backoff = min(e.backoff*2, c.ttl)
		}
		wait = e.backoff
	}
	if wait == 0 && e.backoff == 0 {
		delete(c.entries, key)
		return
	}
	if c.jitter != nil {
		wait = c.jitter(wait)
		if e.backoff > 0 {
			wait = min(wait, c.ttl)
		}
	}
	e.until = c.now().Add(wait)
	c.entries[key] = e
}

var rpch2Miss = newH2MissCache(DefaultRPCH2MissTTL, nil)

type h2MissLog struct {
	mu    sync.Mutex
	until map[string]time.Time
	now   func() time.Time
	ttl   time.Duration
}

func newH2MissLog(ttl time.Duration, now func() time.Time) *h2MissLog {
	if ttl <= 0 {
		ttl = DefaultRPCH2MissTTL
	}
	if now == nil {
		now = time.Now
	}
	return &h2MissLog{until: make(map[string]time.Time), now: now, ttl: ttl}
}

var rpch2MissLog = newH2MissLog(DefaultRPCH2MissTTL, nil)

func (l *h2MissLog) first(key string) bool {
	if l == nil || key == "" {
		return true
	}
	now := l.now()
	l.mu.Lock()
	defer l.mu.Unlock()
	if until, ok := l.until[key]; ok && now.Before(until) {
		return false
	}
	l.until[key] = now.Add(l.ttl)
	return true
}

func noteRPCH2Miss(host, h2URL string, err error) {
	kv := []any{
		"subsystem", "transport",
		"host", host,
		"h2_url", h2URL,
		"error", err,
	}
	kv = append(kv, "miss_kind", classifyRPCH2Miss(err))
	if rpch2MissLog.first(host) {
		logging.Warn("peer rpc HTTP/2 discovery deferred; using HTTP/1.1", kv...)
		return
	}
	logging.Debug("peer rpc HTTP/2 discovery deferred; using HTTP/1.1", kv...)
}

type h2MissKind uint8

const (
	h2NotMiss h2MissKind = iota
	h2ProtocolMiss
	h2Closed
)

func hasRPCWireError(err error) bool {
	for err != nil {
		if connect.IsWireError(err) {
			return true
		}
		err = errors.Unwrap(err)
	}
	return false
}

// See devshard/docs/peer-connections.md, "What counts as a miss".
func classifyRPCH2Miss(err error) h2MissKind {
	if err == nil || errors.Is(err, errAttachTTL) || isContextDone(err) || hasRPCWireError(err) {
		return h2NotMiss
	}
	var dns *net.DNSError
	var ne net.Error
	if errors.As(err, &dns) || errors.Is(err, syscall.ECONNREFUSED) || (errors.As(err, &ne) && ne.Timeout()) {
		return h2NotMiss
	}
	var stream http2.StreamError
	if errors.As(err, &stream) {
		return h2NotMiss
	}
	msg := err.Error()
	if strings.Contains(msg, "http2: unexpected ALPN protocol") ||
		strings.Contains(msg, "remote error: tls: no application protocol") ||
		strings.Contains(msg, "frame header looked like an HTTP/1.1 header") ||
		errors.Is(err, http2.ErrFrameTooLarge) ||
		strings.Contains(msg, "malformed HTTP response") {
		return h2ProtocolMiss
	}
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, syscall.ECONNRESET) || errors.Is(err, syscall.EPIPE) {
		return h2Closed
	}
	var conn http2.ConnectionError
	var goAway http2.GoAwayError
	if errors.As(err, &conn) || errors.As(err, &goAway) {
		return h2Closed
	}
	if strings.HasSuffix(msg, "http2: client conn could not be established") || strings.HasSuffix(msg, "http2: client conn is closed") || strings.HasSuffix(msg, "http2: client connection lost") || strings.HasSuffix(msg, "http2: server sent GOAWAY and closed the connection") {
		return h2Closed
	}
	return h2NotMiss
}

func isRPCH2Miss(err error) bool { return classifyRPCH2Miss(err) != h2NotMiss }

func isContextDone(err error) bool {
	return errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled)
}

func isRPCH2TransportMiss(err error) bool {
	if err == nil || errors.Is(err, errAttachTTL) || isContextDone(err) || hasRPCWireError(err) {
		return false
	}
	var op *net.OpError
	if errors.As(err, &op) {
		return true
	}
	var dns *net.DNSError
	if errors.As(err, &dns) {
		return true
	}
	var streamErr http2.StreamError
	if errors.As(err, &streamErr) {
		return true
	}
	var connErr http2.ConnectionError
	if errors.As(err, &connErr) {
		return true
	}
	return http2TransportMessage(err)
}

func http2TransportMessage(err error) bool {
	for err != nil {
		msg := err.Error()
		if strings.Contains(msg, "http2:") ||
			strings.Contains(msg, "unencrypted HTTP/2") ||
			strings.Contains(msg, "malformed HTTP response") {
			return true
		}
		u, ok := err.(interface{ Unwrap() error })
		if !ok {
			return false
		}
		err = u.Unwrap()
	}
	return false
}
