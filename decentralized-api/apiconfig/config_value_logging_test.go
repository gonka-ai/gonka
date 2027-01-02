package apiconfig_test

import (
	"bytes"
	"context"
	"log"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"decentralized-api/apiconfig"

	"github.com/stretchr/testify/require"
)

// Test flow:
// 1. Load a config with a worker key, set three distinct seeds and flush them to the database.
// 2. Capture the log and hydrate the config from the database.
// 3. Every hydration line is written, and none contains a seed or the private worker key.
// 4. The hydrated config still holds the real values.
func TestHydrateFromDBDoesNotLogSeedsOrWorkerKey(t *testing.T) {
	directory := t.TempDir()
	configPath := filepath.Join(directory, "config.yaml")
	require.NoError(t, os.WriteFile(configPath, []byte("ml_node_key_config:\n  worker_public: test-worker-public\n  worker_private: test-worker-private\n"), 0o600))
	manager, err := apiconfig.LoadConfigManagerWithPaths(configPath, filepath.Join(directory, "test.db"), "")
	require.NoError(t, err)

	previous := apiconfig.SeedInfo{Seed: 1111111111111111111, EpochIndex: 7001, Signature: "test-signature-previous"}
	current := apiconfig.SeedInfo{Seed: 2222222222222222222, EpochIndex: 7002, Signature: "test-signature-current"}
	upcoming := apiconfig.SeedInfo{Seed: 3333333333333333333, EpochIndex: 7003, Signature: "test-signature-upcoming"}
	require.NoError(t, manager.SetPreviousSeed(previous))
	require.NoError(t, manager.SetCurrentSeed(current))
	require.NoError(t, manager.SetUpcomingSeed(upcoming))
	require.NoError(t, manager.FlushNow(context.Background()))

	logs := captureLogs(t)
	require.NoError(t, manager.HydrateFromDB(context.Background()))
	output := logs.String()

	require.Contains(t, output, "Reading MLNodeKeyConfig from DB")
	require.Contains(t, output, "test-worker-public")
	if strings.Contains(output, "test-worker-private") {
		t.Error("the worker key line logs the private key")
	}
	for message, seed := range map[string]apiconfig.SeedInfo{
		"Reading previous seed from DB": previous,
		"Reading active seed from DB":   current,
		"Reading upcoming seed from DB": upcoming,
	} {
		require.Contains(t, output, message)
		require.Contains(t, output, seed.Signature)
		if strings.Contains(output, strconv.FormatInt(seed.Seed, 10)) {
			t.Errorf("%q logs the seed", message)
		}
	}

	require.Equal(t, previous, manager.GetPreviousSeed())
	require.Equal(t, current, manager.GetCurrentSeed())
	require.Equal(t, upcoming, manager.GetUpcomingSeed())
	require.Equal(t, "test-worker-private", manager.GetConfig().MLNodeKeyConfig.WorkerPrivateKey)
}

// Test flow:
// 1. Capture the log and set the upcoming seed.
// 2. The line is written without the seed value.
// 3. The stored seed keeps its value.
func TestSetUpcomingSeedDoesNotLogSeed(t *testing.T) {
	manager := newTestConfigManager()
	upcoming := apiconfig.SeedInfo{Seed: 4444444444444444444, EpochIndex: 7004, Signature: "test-signature-upcoming"}

	logs := captureLogs(t)
	require.NoError(t, manager.SetUpcomingSeed(upcoming))

	require.Contains(t, logs.String(), "Setting upcoming seed")
	require.Contains(t, logs.String(), upcoming.Signature)
	require.NotContains(t, logs.String(), "4444444444444444444")
	require.Equal(t, upcoming, manager.GetUpcomingSeed())
}

// captureLogs sends slog output to a buffer until the test ends. slog.SetDefault also redirects the standard log package, so that is restored as well.
func captureLogs(t *testing.T) *bytes.Buffer {
	t.Helper()
	var logs bytes.Buffer
	oldLogger, oldWriter, oldFlags := slog.Default(), log.Writer(), log.Flags()
	t.Cleanup(func() {
		slog.SetDefault(oldLogger)
		log.SetOutput(oldWriter)
		log.SetFlags(oldFlags)
	})
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	return &logs
}
