package server

import (
	"net/http"
	"strings"

	"github.com/labstack/echo/v4"

	"devshard/observability"
	"devshard/transport/rpcserver"
)

const peerRPCRoute = "/sessions/:id/rpc/*"

func isPeerRPCPath(c echo.Context) bool {
	return strings.HasSuffix(c.Path(), peerRPCRoute)
}

// See README.md, "Peer RPC mount".
func skipPeerRPC(mw echo.MiddlewareFunc) echo.MiddlewareFunc {
	return func(next echo.HandlerFunc) echo.HandlerFunc {
		wrapped := mw(next)
		return func(c echo.Context) error {
			if isPeerRPCPath(c) {
				return next(c)
			}
			return wrapped(c)
		}
	}
}

func mountPeerRPC(g *echo.Group, h http.Handler) {
	observability.SetPeerRPCEnabled(true)
	g.Any(peerRPCRoute, func(c echo.Context) error {
		escrowID := c.Param("id")
		r := c.Request()
		if r.URL != nil && r.URL.RawPath != "" {
			return echo.NewHTTPError(http.StatusBadRequest, "encoded rpc path")
		}
		u := *r.URL
		u.Path = stripRPCPrefix(r.URL.Path, escrowID)
		u.RawPath = ""
		r2 := r.WithContext(rpcserver.WithEscrowID(r.Context(), escrowID))
		r2.URL = &u
		h.ServeHTTP(c.Response(), r2)
		return nil
	})
}

func stripRPCPrefix(path, escrowID string) string {
	mount := "/sessions/" + escrowID + "/rpc"
	rest := path
	if after, ok := strings.CutPrefix(path, "/devshard/"); ok {
		if i := strings.IndexByte(after, '/'); i >= 0 {
			rest = after[i:]
		}
	}
	after, ok := strings.CutPrefix(rest, mount)
	if !ok || strings.Contains(after, mount) {
		idx := strings.LastIndex(path, mount)
		if idx < 0 {
			return normalizeConnectPath(path)
		}
		after = path[idx+len(mount):]
	}
	return normalizeConnectPath(after)
}

func normalizeConnectPath(rest string) string {
	if rest == "" {
		return "/"
	}
	if !strings.HasPrefix(rest, "/") {
		return "/" + rest
	}
	return rest
}
