package transport

import (
	"errors"

	"github.com/labstack/echo/v4"
)

const HeaderDevshardError = "X-Devshard-Error"

const HeaderDevshardRouterError = "X-Devshard-Router-Error"

const (
	DevshardErrorRequestsDisabled     = "requests_disabled"
	DevshardErrorInitializing         = "initializing"
	DevshardErrorNotImplemented       = "not_implemented"
	DevshardErrorChainUnavailable     = "chain_unavailable"
	DevshardErrorEscrowSettled        = "escrow_settled"
	DevshardErrorEscrowNotFound       = "escrow_not_found"
	DevshardErrorEscrowLookupLimited  = "escrow_lookup_limited"
	DevshardErrorInvalidSessionToken  = "invalid_session_token"
	DevshardErrorUndeclaredVersion    = "undeclared_version"
	DevshardErrorHeightSeedIncomplete = "height_seed_incomplete"
	DevshardErrorCatalogPending       = "catalog_pending"
	DevshardErrorStorageBusy          = "storage_busy"
	DevshardErrorHeaderPending        = "header_pending"
	DevshardErrorHTTPSessionRetired   = "http_session_retired"
)

const HTTPSessionRetiredMessage = "peer HTTP session route retired; use Connect /sessions/{id}/rpc/"

var ErrHTTPSessionRetired = errors.New(HTTPSessionRetiredMessage)

// See devshard/docs/transport.md, "Grading a failure".
func HTTPError(c echo.Context, code int, devshardCode, message string) error {
	if devshardCode != "" {
		c.Response().Header().Set(HeaderDevshardError, devshardCode)
	}
	return echo.NewHTTPError(code, message)
}
