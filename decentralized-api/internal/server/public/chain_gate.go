package public

import (
	"common/logging"
	"net"
	"net/http"
	"sync"
	"sync/atomic"
	"time"

	"github.com/labstack/echo/v4"
	"github.com/productscience/inference/x/inference/types"
)

// ungatedRoutes take no gate slot. /v1/status never queries the chain. The
// participants routes query it only through queryapi's shared reads, which limit
// their own loads. Most of their callers only wait for a load that is already
// running, and with a slot each they would shut out the other gated routes.
var ungatedRoutes = map[string]bool{
	"/v1/status":                     true,
	"/v1/participants":               true,
	"/v1/epochs/:epoch/participants": true,
}

const (
	chainGateWaiters      = 256
	chainGateMaxAbandoned = 64
	chainSlotAbandonAfter = time.Minute

	chainReadSlots     = 16
	chainReadWait      = 2 * time.Second
	inferenceReadSlots = 8
	inferenceReadWait  = 2 * time.Second
	chainReadTimeout   = 10 * time.Second
)

// chainGate bounds how many requests may query the chain at once.
type chainGate struct {
	slots      chan struct{}
	wait       time.Duration
	waiters    atomic.Int64
	abandoned  atomic.Int64
	abandonTTL time.Duration
}

func newChainGate(slots int, wait time.Duration) *chainGate {
	return &chainGate{slots: make(chan struct{}, slots), wait: wait, abandonTTL: chainSlotAbandonAfter}
}

// acquire returns a hold on one slot, or nil when the gate is saturated.
func (g *chainGate) acquire(done <-chan struct{}) *gateHold {
	select {
	case g.slots <- struct{}{}:
		return g.hold()
	default:
	}
	if g.waiters.Add(1) > chainGateWaiters {
		g.waiters.Add(-1)
		return nil
	}
	defer g.waiters.Add(-1)
	wait := time.NewTimer(g.wait)
	defer wait.Stop()
	select {
	case g.slots <- struct{}{}:
		return g.hold()
	case <-wait.C:
		return nil
	case <-done:
		return nil
	}
}

// gateHold frees its slot when released, or earlier if the holder hangs.
type gateHold struct {
	gate      *chainGate
	timer     *time.Timer
	mu        sync.Mutex
	released  bool
	abandoned bool
}

func (g *chainGate) hold() *gateHold {
	h := &gateHold{gate: g}
	h.mu.Lock()
	h.timer = time.AfterFunc(g.abandonTTL, h.abandon)
	h.mu.Unlock()
	return h
}

func (h *gateHold) abandon() {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.released {
		return
	}
	if h.gate.abandoned.Add(1) > chainGateMaxAbandoned {
		h.gate.abandoned.Add(-1)
		h.timer.Reset(h.gate.abandonTTL)
		return
	}
	h.released, h.abandoned = true, true
	<-h.gate.slots
	logging.Error("Chain query is hung, slot released", types.Server, "hung", h.gate.abandoned.Load())
}

func (h *gateHold) release() {
	h.timer.Stop()
	h.mu.Lock()
	defer h.mu.Unlock()
	if !h.released {
		h.released = true
		<-h.gate.slots
	}
	if h.abandoned {
		h.abandoned = false
		h.gate.abandoned.Add(-1)
	}
}

func chainBusy(c echo.Context) error {
	c.Response().Header().Set(echo.HeaderRetryAfter, "1")
	return echo.NewHTTPError(http.StatusServiceUnavailable, "chain queries busy")
}

func gateMiddleware(gate func(echo.Context) *chainGate) echo.MiddlewareFunc {
	return func(next echo.HandlerFunc) echo.HandlerFunc {
		return func(c echo.Context) error {
			hold := gate(c).acquire(c.Request().Context().Done())
			if hold == nil {
				return chainBusy(c)
			}
			defer hold.release()
			// The slot covers the chain query, not a slow client reading the response.
			c.Response().Before(hold.release)
			return next(c)
		}
	}
}

// chainReadGate gives callers that bypass the proxy their own slots.
func (s *Server) chainReadGate(c echo.Context) *chainGate {
	if isLocalCaller(c.Request()) {
		return s.localChainReads
	}
	return s.chainReads
}

// isLocalCaller is true for a private peer without the X-Real-IP header the proxy always sets.
func isLocalCaller(r *http.Request) bool {
	if r.Header.Get(echo.HeaderXRealIP) != "" {
		return false
	}
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	ip := net.ParseIP(host)
	return ip != nil && (ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast())
}

// gatedRouter adds the gate to every route registered through it.
type gatedRouter struct {
	*echo.Echo
	gate echo.MiddlewareFunc
}

func (r gatedRouter) GET(path string, h echo.HandlerFunc, m ...echo.MiddlewareFunc) *echo.Route {
	if ungatedRoutes[path] {
		return r.Echo.GET(path, h, m...)
	}
	return r.Echo.GET(path, h, append(m, r.gate)...)
}

func (r gatedRouter) POST(path string, h echo.HandlerFunc, m ...echo.MiddlewareFunc) *echo.Route {
	return r.Echo.POST(path, h, append(m, r.gate)...)
}

// rateLimitKey groups an IPv6 client by its /64 so one subnet is one identity.
func rateLimitKey(c echo.Context) (string, error) {
	ip := net.ParseIP(c.RealIP())
	if ip == nil || ip.To4() != nil {
		return c.RealIP(), nil
	}
	return ip.Mask(net.CIDRMask(64, 128)).String(), nil
}
