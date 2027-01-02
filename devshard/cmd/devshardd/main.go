package main

import (
	"context"
	"log"
	"log/slog"
	"os"
	"os/signal"
	"syscall"
	"time"

	"devshard/observability"
	"devshard/profiling"
)

// See devshard/docs/devshardd.md#identity-and-version.
var Version = "dev"

var BinaryVersion = "dev-log"

func main() {
	if code, handled := maybeInitializePostgres(context.Background(), os.Args[1:], os.Stderr); handled {
		os.Exit(code)
	}
	if code, handled := maybePrintVersion(os.Args[1:], os.Stdout, os.Stderr); handled {
		os.Exit(code)
	}
	if err := run(context.Background(), os.Args[1:], Version, BinaryVersion); err != nil {
		log.Fatalf("devshardd: %v", err)
	}
}

func run(parent context.Context, args []string, protocolVersion, binaryVersion string) error {
	initSdkBech32Prefix()

	cfg, err := loadRuntimeConfig(args, protocolVersion, binaryVersion)
	if err != nil {
		return err
	}
	profiling.ConfigureContentionProfilesFromEnv()

	installHostLogger(os.Getenv("LOG_FORMAT"), cfg.BinaryLogVersion)

	observability.SetRuntime(cfg.BinaryLogVersion, cfg.ProtocolVersion, "standalone")
	shutdownObs, err := observability.Init(parent, observability.Config{
		ServiceName:    observability.ServiceName,
		ServiceVersion: cfg.ProtocolVersion,
	})
	if err != nil {
		slog.Error("otel init", "error", err)
	}
	defer func() {
		if shutdownObs == nil {
			return
		}
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = shutdownObs(shutdownCtx)
	}()

	slog.Info("devshardd starting",
		"protocol_version", cfg.ProtocolVersion,
		"binary_log_version", cfg.BinaryLogVersion,
		"runtime_version", cfg.RuntimeVersion,
		"port", cfg.Port,
		"admin_addr", cfg.AdminAddr,
		"data-dir", cfg.DataDir)

	ctx, cancel := signal.NotifyContext(parent, syscall.SIGTERM, syscall.SIGINT)
	defer cancel()

	app, err := buildApp(ctx, cfg)
	if err != nil {
		return err
	}
	return app.Run(ctx)
}
