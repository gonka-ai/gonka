package observability

import (
	"context"
	"time"

	commonobs "common/observability"
)

const (
	envEnabled = "DEVSHARD_OTEL_ENABLED"
)

type Config struct {
	ServiceName    string
	ServiceVersion string
}

// See README.md, "Tracing and propagation".
func Init(ctx context.Context, cfg Config) (func(context.Context) error, error) {
	serviceName := valueOrDefault(cfg.ServiceName, ServiceName)
	result, err := commonobs.Init(ctx, commonobs.Config{
		ServiceName:    serviceName,
		ServiceVersion: cfg.ServiceVersion,
		EnabledEnv:     envEnabled,
		BatchTimeout:   5 * time.Second,
		OnMalformedHeader: func(reason, key string) {
			args := []any{"reason", reason}
			if key != "" {
				args = append(args, "key", key)
			}
			logWarn("config.invalid_header", "Skipping malformed OTLP header", args...)
		},
		LogInfo:  logInfo,
		LogWarn:  logWarn,
		LogError: logError,
	})
	if err != nil {
		if result.Shutdown == nil {
			return func(context.Context) error { return nil }, err
		}
		return result.Shutdown, err
	}
	if result.Ready && serviceName == ServiceName {
		ensureMetrics()
		SetBuildInfo(serviceName, valueOrDefault(cfg.ServiceVersion, "unknown"), "")
	}
	return result.Shutdown, nil
}

func valueOrDefault(value, fallback string) string {
	if value == "" {
		return fallback
	}
	return value
}
