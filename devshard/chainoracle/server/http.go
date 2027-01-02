package server

import (
	"context"
	"net/http"

	"common/chainoracle/blocks"
	blockserver "common/chainoracle/blocks/server"

	"github.com/labstack/echo/v4"
)

type Version struct {
	Name   string `json:"name"`
	Binary string `json:"binary"`
	SHA256 string `json:"sha256,omitempty"`
	Port   int    `json:"port,omitempty"`
}

type VersionConfig struct {
	Versions []Version `json:"versions"`
}

type VersionProvider interface {
	Versions(context.Context) ([]Version, error)
}

type VersionProviderFunc func(context.Context) ([]Version, error)

func (f VersionProviderFunc) Versions(ctx context.Context) ([]Version, error) {
	return f(ctx)
}

type Config struct {
	Blocks          blocks.BlockOracle
	OmitBlocks      bool
	Versions        []Version
	VersionProvider VersionProvider
}

// See devshard/docs/chainoracle.md#http-client-and-server.
func Mount(g *echo.Group, cfg Config) {
	if g == nil {
		panic("chainoracle/server: nil echo group")
	}
	if cfg.OmitBlocks {
		g.GET("/healthz", func(c echo.Context) error {
			return c.String(http.StatusOK, "ok")
		})
	} else {
		if cfg.Blocks == nil {
			panic("chainoracle/server: Blocks oracle is required")
		}
		blockserver.Mount(g, cfg.Blocks)
	}
	if cfg.VersionProvider != nil {
		g.GET("/versions", handleVersionProvider(cfg.VersionProvider))
	} else {
		g.GET("/versions", handleVersions(cfg.Versions))
	}
}

func handleVersions(versions []Version) echo.HandlerFunc {
	return func(c echo.Context) error {
		return c.JSON(http.StatusOK, VersionConfig{Versions: versions})
	}
}

func handleVersionProvider(provider VersionProvider) echo.HandlerFunc {
	return func(c echo.Context) error {
		versions, err := provider.Versions(c.Request().Context())
		if err != nil {
			return echo.NewHTTPError(http.StatusBadGateway, err.Error())
		}
		return c.JSON(http.StatusOK, VersionConfig{Versions: versions})
	}
}
