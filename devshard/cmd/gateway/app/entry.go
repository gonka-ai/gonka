package app

import (
	"context"
	"errors"
	"os"
	"os/signal"
	"runtime"
	"syscall"
	"time"

	"common/httpguard"
	"common/observability"

	"devshard/cmd/gateway/env"
	"devshard/cmd/gateway/internal/logkey"
	"devshard/logging"
)

// Version is the build's version; package main copies its stamped Version here before Main runs.
var Version = "dev"

const (
	contentionMutexProfileFraction = 5
	contentionBlockProfileRate     = time.Millisecond
)

// Main runs the gateway until SIGINT or SIGTERM and exits the process with status 1 when it fails.
func Main() {
	observability.InstallLoggerWithOptions(observability.LoggerOptions{Format: env.LogFormat(), Level: observability.ParseLogLevel(env.LogLevel())})
	applyDialGuard()
	if err := serve(); err != nil {
		logging.Error("gateway exited", logkey.Error, err)
		os.Exit(1)
	}
}

// applyContentionProfiles samples lock contention and blocking for /debug/pprof when the operator asks. See ../docs/operations.md.
func applyContentionProfiles(enabled *bool) {
	if enabled == nil || !*enabled {
		return
	}
	runtime.SetMutexProfileFraction(contentionMutexProfileFraction)
	runtime.SetBlockProfileRate(int(contentionBlockProfileRate.Nanoseconds()))
	logging.Info("lock contention and blocking are sampled for /debug/pprof",
		logkey.Subsystem, "gateway", logkey.Used, "DEVSHARD_ENABLE_CONTENTION_PROFILES")
}

// applyDialGuard arms the dial-time SSRF guard before anything can dial. See ../docs/operations.md.
func applyDialGuard() {
	allowed := env.AllowPrivateAddresses()
	httpguard.SetAllowPrivate(allowed)
	if allowed {
		logging.Warn("dials to private addresses are allowed: the SSRF guard is off",
			logkey.Subsystem, "gateway", logkey.Used, env.AllowPrivateAddressesVariable)
	}
}

// serve owns the signal context so releasing it survives a panic; os.Exit skips a defer left in main.
func serve() error {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	stopTracing := startTracing(ctx)
	defer stopTracing()
	return run(ctx)
}

func run(ctx context.Context) error {
	values, err := env.Load()
	if err != nil {
		return err
	}
	applyContentionProfiles(values.ContentionProfiles)
	choice, err := chooseStore(values.StorageDir)
	if err != nil {
		return err
	}
	gatewayStore, err := choice.open(ctx)
	if err != nil {
		return err
	}
	sessionStorageDir, err := prepareStorageDir(values.StorageDir)
	if err != nil {
		return errors.Join(err, gatewayStore.Close())
	}
	values.StorageDir = &sessionStorageDir
	gateway, err := compose(ctx, values, sessionStorageDir, gatewayStore, chainBackedSessions(gatewayStore, sessionStorageDir))
	if err != nil {
		return errors.Join(err, gatewayStore.Close())
	}
	return gateway.serve(ctx)
}
