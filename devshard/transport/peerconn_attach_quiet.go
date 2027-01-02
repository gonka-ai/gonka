package transport

import (
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"

	"connectrpc.com/connect"
)

const notRateLimited int64 = 0

const (
	connectGRPCStatusPrefix    = "HTTP status "
	attachLogInterval          = time.Minute
	attachRateLimitDefaultWait = 30 * time.Second
	attachRateLimitMaxWait     = 60 * time.Second
	attachBareRateLimitWait    = time.Minute
)

var rateLimitStatusPrefix = strconv.Itoa(http.StatusTooManyRequests) + " "

func isAttachRateLimited(err error) bool {
	if isQuotaResourceExhausted(err) {
		return true
	}
	var ce *connect.Error
	return errors.As(err, &ce) && ce.Code() == connect.CodeUnavailable &&
		strings.HasPrefix(strings.TrimPrefix(ce.Message(), connectGRPCStatusPrefix), rateLimitStatusPrefix)
}

func (c PeerConnConfig) attachRateLimitWait(err error) time.Duration {
	base := connectRetryAfter(err)
	if base <= 0 {
		base = attachBareRateLimitWait
		if isQuotaResourceExhausted(err) {
			base = attachRateLimitDefaultWait
		}
	}
	base = min(base, attachRateLimitMaxWait)
	wait := base + c.jitter(base) - base/2
	return min(wait, attachRateLimitMaxWait)
}

func (c *RPCClient) AttachRateLimited() (remaining time.Duration, isLimited bool) {
	if c == nil || c.conn == nil {
		return 0, false
	}
	until := c.conn.rateLimitedUntil.Load()
	if until == notRateLimited {
		return 0, false
	}
	return max(0, time.Duration(until-c.conn.cfg.now().UnixNano())), true
}

type attachFailureLog struct {
	downSince        time.Time
	totalFailures    int
	unloggedFailures int
	lastLogged       time.Time
}

func (l *attachFailureLog) failed(now time.Time) (shouldLog bool, count int) {
	if l.totalFailures == 0 {
		l.downSince = now
	}
	l.totalFailures++
	l.unloggedFailures++
	if now.Sub(l.lastLogged) < attachLogInterval {
		return false, 0
	}
	count = l.unloggedFailures
	l.unloggedFailures = 0
	l.lastLogged = now
	return true, count
}

func (l *attachFailureLog) recovered(now time.Time) (failures int, down time.Duration, ok bool) {
	if l.totalFailures == 0 {
		return 0, 0, false
	}
	failures, down = l.totalFailures, now.Sub(l.downSince)
	*l = attachFailureLog{}
	return failures, down, true
}
