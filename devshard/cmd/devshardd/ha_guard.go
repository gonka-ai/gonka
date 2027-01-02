package main

import (
	"fmt"
	"net/http"
	"os"
	"strings"

	"common/storage/mode"
	"devshard/internal/boolvalue"

	"github.com/labstack/echo/v4"
)

// See devshard/docs/devshardd.md#ha-guard.
func requireHADeploymentStorage() error {
	raw := os.Getenv(mode.EnvHADeployment)
	ha, err := boolvalue.Parse(raw)
	if err != nil {
		return fmt.Errorf("%s: %w", mode.EnvHADeployment, err)
	}
	if !ha {
		return nil
	}
	if err := mode.RequireConfiguredForHA(); err != nil {
		return fmt.Errorf("%s=%q: %w", mode.EnvHADeployment, raw, err)
	}
	return nil
}

func parseDevshardHAHeader(h http.Header) (bool, error) {
	if h == nil {
		return false, nil
	}
	values := h.Values(mode.HeaderDevshardHA)
	if len(values) == 0 {
		return false, nil
	}
	if len(values) != 1 {
		return false, fmt.Errorf("%s must have exactly one value", mode.HeaderDevshardHA)
	}

	raw := values[0]
	if strings.TrimSpace(raw) == "" {
		return true, nil
	}
	ha, err := boolvalue.Parse(raw)
	if err != nil {
		return false, fmt.Errorf("%s=%q: %w", mode.HeaderDevshardHA, raw, err)
	}
	return ha, nil
}

// See devshard/docs/devshardd.md#ha-guard.
func haStorageGuard() echo.MiddlewareFunc {
	storageErr := mode.RequireConfiguredForHA()
	return func(next echo.HandlerFunc) echo.HandlerFunc {
		return func(c echo.Context) error {
			ha, err := parseDevshardHAHeader(c.Request().Header)
			if err != nil {
				// See devshard/docs/devshardd.md#ha-guard.
				ha = true
			}
			if !ha {
				return next(c)
			}
			if storageErr != nil {
				return echo.NewHTTPError(http.StatusServiceUnavailable, storageErr.Error())
			}
			return next(c)
		}
	}
}
