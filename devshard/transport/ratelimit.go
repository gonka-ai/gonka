package transport

import (
	"net/http"
	"sync"

	"devshard/observability"

	"github.com/labstack/echo/v4"
	"golang.org/x/time/rate"
)

type RateLimitConfig struct {
	RequestsPerSecond float64
	BurstSize         int
}

func DefaultRateLimitConfig() RateLimitConfig {
	return RateLimitConfig{
		RequestsPerSecond: 100,
		BurstSize:         200,
	}
}

type rateLimiter struct {
	mu       sync.Mutex
	limiters map[string]*rate.Limiter
	config   RateLimitConfig
}

func newRateLimiter(cfg RateLimitConfig) *rateLimiter {
	return &rateLimiter{
		limiters: make(map[string]*rate.Limiter),
		config:   cfg,
	}
}

const maxLimiterEntries = 1000

func (rl *rateLimiter) allow(sender string) bool {
	rl.mu.Lock()
	if len(rl.limiters) > maxLimiterEntries {
		clear(rl.limiters)
	}
	lim, ok := rl.limiters[sender]
	if !ok {
		lim = rate.NewLimiter(rate.Limit(rl.config.RequestsPerSecond), rl.config.BurstSize)
		rl.limiters[sender] = lim
	}
	rl.mu.Unlock()
	return lim.Allow()
}

func rateLimitMiddleware(rl *rateLimiter, recordChatTerminal bool) echo.MiddlewareFunc {
	return func(next echo.HandlerFunc) echo.HandlerFunc {
		return func(c echo.Context) error {
			sender, _ := c.Get(contextKeySender).(string)
			if sender == "" {
				return next(c)
			}
			if !rl.allow(sender) {
				ctx := c.Request().Context()
				httpErr := echo.NewHTTPError(http.StatusTooManyRequests, "rate limit exceeded")
				if recordChatTerminal {
					return observability.FailNoReceipt(ctx, c.Param("id"),
						observability.ReasonRateLimited, observability.WhereTransportRateLimit,
						"rate limit exceeded", httpErr, "sender", sender)
				}
				observability.Log(ctx, observability.LevelWarn, "rate limit exceeded",
					observability.StageReceived, observability.WhereTransportRateLimit,
					c.Param("id"), observability.ReasonRateLimited, nil, "sender", sender)
				return httpErr
			}
			return next(c)
		}
	}
}
